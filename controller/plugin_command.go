package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/plugincaller"
)

// maxPluginCommand bounds the body of an account command.
const maxPluginCommand = 64 << 10

// maxPluginCommandResult bounds what a plugin answers to one.
const maxPluginCommandResult = 16 << 20

// pluginCommandTimeout is how long an account command may take. The router
// waits 10 minutes for the first byte of an answer; this ends before, so the
// user learns what happened from the controller. Tests shorten it.
var pluginCommandTimeout = 9*time.Minute + 30*time.Second

// How an account command ended, for the audit log.
const (
	commandOK       = "ok"
	commandFailed   = "failed"    // the plugin ran it and reports an error
	commandRefused  = "refused"   // the plugin did not take it
	commandNoAnswer = "no answer" // it may have run
)

// runPluginCommand has the plugin run the command in body for caller. The
// command may change things, so it is sent one time, with a caller identity
// that is good for this body and one time only. tok is the audit row's actor.
func (c *controllerAPI) runPluginCommand(w http.ResponseWriter, req *http.Request, pluginApp *ct.App, cli *plugin.CLI, tok *authorizer.Token, caller plugincaller.Caller, body []byte) {
	var cmd ct.PluginCommand
	if err := json.Unmarshal(body, &cmd); err != nil {
		respondWithError(w, err)
		return
	}
	const uri = "/cli"
	signed, err := plugincaller.SignOnce(c.pluginCallerKey(), caller, http.MethodPost, uri, body, time.Now())
	if err == plugincaller.ErrTooLarge {
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.PreconditionFailedErrorCode,
			Message: fmt.Sprintf("this login may use too many apps (%d) for a command of %s: ask a cluster admin to run it", len(caller.AppGrants), pluginApp.Name),
		})
		return
	} else if err != nil {
		respondWithError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), pluginCommandTimeout)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, c.pluginAPIBase(pluginApp, false)+uri, bytes.NewReader(body))
	if err != nil {
		respondWithError(w, err)
		return
	}
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept", "application/json")
	plugincaller.SetHeader(out.Header, signed)

	res, sent := c.sendToPlugin(w, pluginApp, out)
	if res == nil && !sent {
		return // sendToPlugin answered
	}
	result := &ct.PluginCommandResult{}
	outcome := commandNoAnswer
	if res != nil {
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			outcome = commandRefused
		} else if err := json.NewDecoder(io.LimitReader(res.Body, maxPluginCommandResult)).Decode(result); err != nil {
			logPluginError(pluginApp, out, err)
		} else if outcome = commandOK; result.Error != "" {
			outcome = commandFailed
		}
	}
	// Never the arguments: they may hold secrets.
	if err := c.tenancy.Audit(actorFromToken(tok), "plugin.command", "", "", map[string]interface{}{
		"plugin": pluginApp.Name, "command": pluginCommandName(cli, cmd.Args), "result": outcome,
	}); err != nil {
		logger.Error("error recording audit entry", "action", "plugin.command", "err", err)
	}

	unavailable := func(format string, args ...interface{}) {
		httphelper.Error(w, httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: fmt.Sprintf(format, args...)})
	}
	switch {
	case outcome == commandRefused:
		logger.Error("plugin refused an account command", "plugin", pluginApp.Name, "status", res.StatusCode)
		unavailable("%s did not take the command: ask a cluster admin to look at its log", pluginApp.Name)
	case outcome == commandNoAnswer && ctx.Err() == context.DeadlineExceeded:
		unavailable("the command takes longer than %s and may still be running in %s: look at what it did before you run it again", pluginCommandTimeout, pluginApp.Name)
	case outcome == commandNoAnswer:
		unavailable("%s did not finish its answer and the command may have run: look at what it did before you run it again", pluginApp.Name)
	default:
		httphelper.JSON(w, http.StatusOK, result)
	}
}

// pluginCommandName is the subcommand that args names, if the plugin has it.
func pluginCommandName(cli *plugin.CLI, args []string) string {
	if len(args) == 0 {
		return ""
	}
	if cli != nil && (slices.Contains(cli.Subcommands, args[0]) || cli.Action(args[0]) != nil) {
		return args[0]
	}
	return "(unknown)"
}

// sendToPlugin sends out to pluginApp's API. A nil response with sent false
// means that the plugin did not get the request, and that w has the answer.
// With sent true the plugin may have got it, and the caller answers. No
// message tells the user where the plugin is.
func (c *controllerAPI) sendToPlugin(w http.ResponseWriter, pluginApp *ct.App, out *http.Request) (res *http.Response, sent bool) {
	if taken, err := c.pluginServiceTaken(pluginApp, c.pluginAPIService(pluginApp)); err != nil {
		respondWithError(w, err)
		return nil, false
	} else if taken != nil {
		logger.Error("a user app has the name of a plugin's service: the plugin is not called", "plugin", pluginApp.Name, "app", taken.Name, "app.id", taken.ID)
		httphelper.ConflictError(w, fmt.Sprintf("the API of %s cannot be called: another app uses its service name. Ask a cluster admin to run flynn-host production:check", pluginApp.Name))
		return nil, false
	}
	client := c.pluginHTTP
	if client == nil {
		// No timeout: a dump streams for as long as it takes. The
		// request's context ends it.
		client = &http.Client{}
	}
	res, err := client.Do(out)
	if err == nil {
		return res, true
	}
	logPluginError(pluginApp, out, err)
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		httphelper.ServiceUnavailableError(w, fmt.Sprintf("the API of %s does not answer", pluginApp.Name))
		return nil, false
	}
	return nil, true
}

// logPluginError logs what the user is not told. The query is left out: it
// may name what the user works on.
func logPluginError(pluginApp *ct.App, out *http.Request, err error) {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	logger.Error("plugin API request failed", "plugin", pluginApp.Name, "host", out.URL.Host, "method", out.Method, "path", out.URL.Path, "err", err)
}
