package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"slices"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

func init() {
	register("log-sink", runAppLogSinkList, `
usage: flynn log-sink

List log sinks for the app. A prefix is often the key of a log service, so it is not shown.
`)
	register("log-sink:add", runAppLogSinkAdd, `
usage: flynn log-sink:add syslog [--use-ids] [--insecure] [--format <format>] <url> [<prefix>]

Add a syslog log sink for the app. Supported schemes are syslog and syslog+tls.
It gets the lines of the app that come from now on, on each host where the app
runs. Lines are lost while the target is away or slow; the target gets a line
that says how many. When a host cannot connect, flynn log says why.

This needs the role Manage or Admin. The target must have a public IPv4 address
that is not one of the cluster, the prefix is plain text, and an app can have
five. A cluster admin can use any target, and a Go template of the job as prefix.

Cluster-wide and Flynn system logs use flynn-host log-sink. Cluster metrics
use the otel plugin (flynn-host otel).

Options:
	--use-ids          Use app IDs instead of app names in the syslog APP-NAME field.
	--insecure         Don't verify servers certificate chain or hostname. Should only be used for testing.
	--format=<format>  One of rfc6587, newline, or prefixed_newline. Defaults to rfc6587.

Examples:

	$ flynn log-sink:add syslog syslog+tls://rsyslog.host:514/
`)
	register("log-sink:remove", runAppLogSinkRemove, `
usage: flynn log-sink:remove <id>

Remove an app log sink with <id>.
`)
}

func runAppLogSinkList(_ *docopt.Args, client controller.Client) error {
	app, err := client.GetApp(mustApp())
	if err != nil {
		return err
	}
	sinks, _, err := appLogSinks(client, app.ID)
	if err != nil {
		return err
	}

	w := tabWriter()
	defer w.Flush()
	listRec(w, "ID", "KIND", "CONFIG")
	for _, j := range sinks {
		listRec(w, j.ID, j.Kind, j.ConfigText())
	}
	return nil
}

// appLogSinks is the log sinks of the app. old is true when the controller is from before the
// routes of an app for them: it has them on /sinks, for cluster admins only.
func appLogSinks(client controller.Client, appID string) (sinks []*ct.Sink, old bool, err error) {
	sinks, err = client.AppSinkList(appID)
	if err != controller.ErrNotFound {
		return sinks, false, err
	}
	all, err := client.ListSinks()
	for _, sink := range all {
		if sink.AppID == appID {
			sinks = append(sinks, sink)
		}
	}
	return sinks, true, err
}

func runAppLogSinkAdd(args *docopt.Args, client controller.Client) error {
	app, err := client.GetApp(mustApp())
	if err != nil {
		return err
	}
	u, err := url.Parse(args.String["<url>"])
	if err != nil {
		return fmt.Errorf("Invalid syslog URL: %s", err)
	}
	switch u.Scheme {
	case "syslog", "syslog+tls":
	default:
		return fmt.Errorf("Invalid syslog protocol: %s", u.Scheme)
	}

	var format ct.SyslogFormat
	switch args.String["--format"] {
	case "newline":
		format = ct.SyslogFormatNewline
	case "prefixed_newline":
		format = ct.SyslogFormatPrefixedNewline
	case "rfc6587", "":
		format = ct.SyslogFormatRFC6587
	default:
		return fmt.Errorf("Invalid syslog format: %s", args.String["--format"])
	}

	data, _ := json.Marshal(ct.SyslogSinkConfig{
		Prefix:   args.String["<prefix>"],
		URL:      u.String(),
		UseIDs:   args.Bool["--use-ids"],
		Insecure: args.Bool["--insecure"],
		Format:   format,
	})
	config := json.RawMessage(data)
	sink := &ct.Sink{
		Kind:   ct.SinkKindSyslog,
		AppID:  app.ID,
		Config: &config,
	}
	err = client.CreateAppSink(app.ID, sink)
	if err == controller.ErrNotFound {
		err = client.CreateSink(sink) // see appLogSinks
	}
	if err != nil {
		return err
	}
	log.Printf("Created sink %s.", sink.ID)
	return nil
}

func runAppLogSinkRemove(args *docopt.Args, client controller.Client) error {
	app, err := client.GetApp(mustApp())
	if err != nil {
		return err
	}
	id := args.String["<id>"]
	sinks, old, err := appLogSinks(client, app.ID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(sinks, func(s *ct.Sink) bool { return s.ID == id }) {
		return fmt.Errorf("the app has no log sink %s (flynn-host log-sink has those of the cluster)", id)
	}
	var res *ct.Sink
	if old {
		res, err = client.DeleteSink(id)
	} else {
		res, err = client.DeleteAppSink(app.ID, id)
	}
	if err != nil {
		return err
	}
	log.Printf("Deleted sink %s.", res.ID)
	return nil
}
