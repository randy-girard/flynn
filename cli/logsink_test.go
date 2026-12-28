package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// CORE-90: the commands use the routes of the app, and /sinks with a controller that does not
// have them yet.
func TestAppLogSinkCommands(t *testing.T) {
	const secret, shown = `{"url":"syslog://logs.example.com:514","template":"hunter2"}`, `{"url":"syslog://logs.example.com:514","template":"[redacted]"}`
	for _, tc := range []struct {
		name     string
		old      bool // the controller
		admin    bool
		requests []string // of add, list, remove
		wantErr  string
	}{
		{"a user", false, false, []string{"POST /apps/a1/sinks", "GET /apps/a1/sinks", "GET /apps/a1/sinks", "DELETE /apps/a1/sinks/s1"}, ""},
		{"an admin and an old controller", true, true, []string{
			"POST /apps/a1/sinks", "POST /sinks", "GET /apps/a1/sinks", "GET /sinks", "GET /apps/a1/sinks", "GET /sinks", "DELETE /sinks/s1"}, ""},
		// It refuses what it does not know before it looks for the route.
		{"a user and an old controller", true, false, []string{"POST /apps/a1/sinks", "GET /apps/a1/sinks", "GET /apps/a1/sinks"}, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			var added ct.Sink
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/apps/myapp" {
					httphelper.JSON(w, 200, &ct.App{ID: "a1", Name: "myapp"})
					return
				}
				requests = append(requests, r.Method+" "+r.URL.Path)
				if tc.old {
					if !tc.admin {
						httphelper.Forbidden(w, "forbidden")
						return
					}
					if strings.HasPrefix(r.URL.Path, "/apps/") {
						http.NotFound(w, r) // as httprouter does for a route that it does not have
						return
					}
				}
				config := json.RawMessage(secret)
				sink := &ct.Sink{ID: "s1", Kind: ct.SinkKindAppSyslog, AppID: "a1", Config: &config}
				switch r.Method {
				case "GET":
					list := []*ct.Sink{sink}
					if tc.old {
						sink.Kind = ct.SinkKindSyslog
						list = append(list, &ct.Sink{ID: "s2", Kind: ct.SinkKindSyslog, AppID: "a2"}, &ct.Sink{ID: "s3", Kind: ct.SinkKindSyslog})
					}
					httphelper.JSON(w, 200, list)
				case "POST":
					json.NewDecoder(r.Body).Decode(&added)
					httphelper.JSON(w, 200, sink)
				default:
					httphelper.JSON(w, 200, sink)
				}
			}))
			defer srv.Close()
			client, err := controller.NewClient(srv.URL, "key")
			if err != nil {
				t.Fatal(err)
			}
			prev := flagApp
			flagApp = "myapp"
			defer func() { flagApp = prev }()
			check := func(what string, err error) {
				t.Helper()
				if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Errorf("%s: %v, want %q", what, err, tc.wantErr)
				}
			}
			args := func(s map[string]string) *docopt.Args {
				return &docopt.Args{String: s, Bool: map[string]bool{"syslog": true}}
			}
			check("add", runAppLogSinkAdd(args(map[string]string{"<url>": "syslog://logs.example.com:514", "<prefix>": "hunter2"}), client))
			if tc.wantErr == "" && (added.AppID != "a1" || added.Kind != ct.SinkKindSyslog || !strings.Contains(string(*added.Config), "hunter2")) {
				t.Errorf("sent %+v", added)
			}
			out := captureStdout(t, func() { check("list", runAppLogSinkList(nil, client)) })
			if tc.wantErr == "" {
				want := shown
				if tc.old {
					want = secret // as before, to a cluster admin
				}
				if !strings.Contains(out, "s1") || !strings.Contains(out, want) || strings.Contains(out, "s2") || strings.Contains(out, "s3") {
					t.Errorf("the list is %s", out)
				}
			}
			check("remove", runAppLogSinkRemove(args(map[string]string{"<id>": "s1"}), client))
			if !reflect.DeepEqual(requests, tc.requests) {
				t.Errorf("requests %q, want %q", requests, tc.requests)
			}
			if tc.wantErr == "" {
				if err := runAppLogSinkRemove(args(map[string]string{"<id>": "s3"}), client); err == nil || !strings.Contains(err.Error(), "flynn-host log-sink") {
					t.Errorf("remove one of the cluster: %v", err)
				}
			}
		})
	}
}
