package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// The controller ends a followed log when the login token expires or the access
// changes, and it cannot say so in the lines. flynn log -f took that for
// success and stopped without a word (CORE-79).
func TestFollowedLogSaysThatItEnded(t *testing.T) {
	prev := flagApp
	flagApp = "web-app"
	defer func() { flagApp = prev }()
	const line = `{"msg":"hello","source":"app","stream":"stdout","process_type":"web"}` + "\n"
	const run = "6cfb7c1a-cff2-4519-aca2-065e4d47edd2"

	for _, tc := range []struct {
		name   string
		follow bool
		job    string
		state  ct.JobState // of the job when the log has ended, "" when it may not be read
		after  string      // what follows the line
		abort  bool        // the connection breaks
		ended  bool
	}{
		{name: "the whole log"},
		{name: "a finished job without -f", job: run, state: ct.JobStateDown},
		{name: "followed", follow: true, ended: true},
		{name: "followed and cut in a line", follow: true, after: line[:20], ended: true},
		{name: "followed and disconnected", follow: true, abort: true, ended: true},
		{name: "a running job", follow: true, job: run, state: ct.JobStateUp, ended: true},
		{name: "a job that may not be read any more", follow: true, job: run, ended: true},
		{name: "a finished job", follow: true, job: run, state: ct.JobStateDown},
		{name: "a finished job by name", follow: true, job: "run.4821", state: ct.JobStateDown},
		// Its last lines may be missing.
		{name: "a finished job, disconnected", follow: true, job: run, state: ct.JobStateDown, abort: true, ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/apps/web-app/jobs":
					fmt.Fprint(w, "[]")
				case "/apps/web-app/jobs/" + run, "/apps/web-app/jobs/run.4821":
					if tc.state == "" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					json.NewEncoder(w).Encode(&ct.Job{UUID: run, State: tc.state})
				case "/apps/web-app/log":
					logs++
					if want := map[bool]string{true: "true"}[tc.follow]; r.FormValue("follow") != want {
						t.Errorf("follow=%q", r.FormValue("follow"))
					}
					fmt.Fprint(w, line+tc.after)
					w.(http.Flusher).Flush()
					if tc.abort {
						panic(http.ErrAbortHandler)
					}
				default:
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			client, err := controller.NewClient(srv.URL, "key")
			if err != nil {
				t.Fatal(err)
			}
			args := &docopt.Args{Bool: map[string]bool{"--follow": tc.follow, "--raw-output": true}, String: map[string]string{"--job": tc.job}}
			out := captureStdout(t, func() { err = runLog(args, client) })
			if out != "hello\n" {
				t.Errorf("printed %q", out)
			}
			if logs != 1 {
				t.Errorf("asked for the log %d times", logs)
			}
			if !tc.ended {
				if err != nil {
					t.Errorf("failed: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			if msg := err.Error(); !strings.Contains(msg, "stopped before you ended it") || strings.Contains(msg, "\n") || needsFlynnLoginHint(err) {
				t.Errorf("error %q", msg)
			}
		})
	}
}
