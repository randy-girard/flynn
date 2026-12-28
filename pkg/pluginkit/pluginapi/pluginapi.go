// Package pluginapi is how the API of a datastore plugin knows its callers, and
// how the plugin's own tasks call it (NEW-105).
package pluginapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"github.com/randy-girard/flynn/pkg/pluginjob"
	"github.com/randy-girard/flynn/pkg/pluginkit"
)

// Public reports whether path needs no key. The dashboard has its own sessions.
func Public(path string) bool {
	return path == "/ping" || appliancehttp.PublicStatusPath(path) ||
		path == "/dashboard" || strings.HasPrefix(path, "/dashboard/")
}

// Reject answers a request that the plugin's API does not take and reports that
// it did. It lets through the plugin's key (an operator, flynn-host, the
// controller's provider calls) and a plugin CLI job that the controller proxies
// (NEW-44). A job needs two things: its starter has app:resources:read on the
// job's app, or app:resources:write for a change (NEW-96), and jobAllowed, which
// says "" or why not, finds that the route is one for a job and the resource
// attached to its app.
//
// open is nil in production. The handler tests of a plugin set it to reach the
// routes without a key.
func Reject(w http.ResponseWriter, r *http.Request, open func() bool, jobAllowed func(*http.Request, *plugincaller.PluginJob) string) bool {
	if r == nil || Public(r.URL.Path) || open != nil && open() {
		return false
	}
	key := appliancehttp.Key()
	if appliancehttp.Authorized(r, key) {
		return false
	}
	caller, err := pluginjob.CallerFromRequest(r, key, os.Getenv("FLYNN_APP_ID"))
	if err != nil {
		appliancehttp.Unauthorized(w)
		return true
	}
	perm := authz.PermAppResourcesWrite
	if r.Method == http.MethodGet || isWait(r) {
		perm = authz.PermAppResourcesRead
	}
	reason := "the user who started this job needs " + perm + " on the app"
	if caller.Can(caller.PluginJob.AppID, perm) {
		reason = jobAllowed(r, caller.PluginJob)
	}
	if reason != "" {
		httphelper.Forbidden(w, reason)
	}
	return reason != ""
}

// maintenanceRequest is the body of POST /cluster/maintenance.
type maintenanceRequest struct {
	All       bool   `json:"all"`
	Instances string `json:"instances"`
}

// MaintenanceAllowed is jobAllowed for POST /cluster/maintenance: every resource
// that the body names is attached, and it does not ask for all of them.
func MaintenanceAllowed(r *http.Request, attached func(name string) bool, notAttached string) string {
	var body maintenanceRequest
	if !PeekJSON(r, &body) {
		return "invalid maintenance request"
	}
	only, everything, err := pluginkit.ParseMaintenanceTargets(body.All, body.Instances)
	if err != nil || everything {
		return "a plugin job may only maintain the resources attached to its app"
	}
	for name := range only {
		if !attached(name) {
			return notAttached
		}
	}
	return ""
}

// maxPeek bounds the body that PeekJSON reads. The handlers take 1 MiB too.
const maxPeek = 1 << 20

// PeekJSON decodes a small JSON body and puts it back for the handler. A larger
// body is refused, never cut short: the handler would see another one.
func PeekJSON(r *http.Request, v any) bool {
	if r.Body == nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPeek+1))
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return err == nil && len(raw) <= maxPeek && json.Unmarshal(raw, v) == nil
}

// Do is a task's call to the plugin API: through the controller with the job's
// token in a plugin CLI job, else with the plugin's key.
func Do(client *http.Client, method, url, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	pluginjob.SetAuth(req)
	if client == nil {
		client = http.DefaultClient
	}
	return client.Do(req)
}

// isWait is whether r is POST /<kind>/<id>/wait, which changes nothing.
func isWait(r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	return r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "wait"
}

// Maintenance is the task behind <plugin>:maintenance [--all] [<name> ...]. base
// is the URL of the plugin API that starts it. If it starts one task and wait is
// not nil, wait follows that task to its end.
func Maintenance(args []string, out io.Writer, client *http.Client, base string, wait func(id string) error) error {
	var body maintenanceRequest
	var names []string
	for _, arg := range args {
		switch arg = strings.TrimSpace(arg); arg {
		case "":
		case "--all", "all":
			body.All = true
		default:
			names = append(names, arg)
		}
	}
	body.Instances = strings.Join(names, ",")
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := Do(client, http.MethodPost, base+"/cluster/maintenance", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			return errors.New(e.Message)
		}
		return fmt.Errorf("maintenance %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var result struct {
		Tasks []struct {
			ID     string `json:"id"`
			Target string `json:"target"`
			App    string `json:"app"`
			Status string `json:"status"`
			// Note is what the user has to do, for example with the apps.
			Note string `json:"note"`
		} `json:"tasks"`
		Skipped []string `json:"skipped"`
		// Scrubbed says what became of followers with their leader's login.
		Scrubbed []string `json:"scrubbed"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("maintenance decode: %w", err)
	}
	if len(result.Tasks) == 0 && len(result.Skipped) == 0 && len(result.Scrubbed) == 0 {
		fmt.Fprintln(out, "no instances needed maintenance")
	}
	for _, line := range result.Scrubbed {
		fmt.Fprintln(out, line)
	}
	for _, task := range result.Tasks {
		name := task.Target
		if name == "" {
			name = task.App
		}
		if task.ID == "" {
			fmt.Fprintf(out, "maintenance started for %s\n", name)
		} else {
			fmt.Fprintf(out, "maintenance task %s for %s (%s)\n", task.ID, name, task.Status)
		}
		if task.Note != "" {
			fmt.Fprintln(out, task.Note)
		}
	}
	for _, skip := range result.Skipped {
		fmt.Fprintf(out, "skipped\t%s\n", skip)
	}
	if wait != nil && len(result.Tasks) == 1 && result.Tasks[0].ID != "" {
		return wait(result.Tasks[0].ID)
	}
	return nil
}
