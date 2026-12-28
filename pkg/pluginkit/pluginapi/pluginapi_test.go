package pluginapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugincaller"
)

const testKey = "test-controller-key"

func setKey(t *testing.T) {
	t.Setenv("CONTROLLER_KEY", testKey)
	t.Setenv("AUTH_KEY", "")
	t.Setenv("FLYNN_APP_ID", "redis-plugin-id")
}

// jobRequest is what the controller forwards for a plugin CLI job of app shop.
// Its starter has perms there.
func jobRequest(t *testing.T, method, uri, body, plugin string, perms ...string) *http.Request {
	t.Helper()
	v, err := plugincaller.Sign(testKey, plugincaller.Caller{
		PluginJob: &plugincaller.PluginJob{AppID: "shop-id", AppName: "shop", JobID: "h-j1", Plugin: plugin},
		AppGrants: []plugincaller.AppGrant{{AppID: "shop-id", Permissions: append([]string{"plugin:job"}, perms...)}},
	}, method, uri, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, uri, strings.NewReader(body))
	plugincaller.SetHeader(r.Header, v)
	return r
}

func TestReject(t *testing.T) {
	setKey(t)
	asked := 0
	allowed := func(r *http.Request, job *plugincaller.PluginJob) string {
		if asked++; job.AppID != "shop-id" || strings.HasSuffix(r.URL.Path, "/other") {
			return "not attached"
		}
		return ""
	}
	withKey := func(r *http.Request, key string) *http.Request { r.SetBasicAuth("", key); return r }
	plain := func(method, path string) *http.Request { return httptest.NewRequest(method, path, nil) }
	const read, write, plugin = authz.PermAppResourcesRead, authz.PermAppResourcesWrite, "redis-plugin-id"
	for _, c := range []struct {
		name  string
		r     *http.Request
		code  int // 0: let through
		says  string
		asked bool
	}{
		{"ping", plain("GET", "/ping"), 0, "", false},
		{"dashboard", plain("POST", "/dashboard/api/x"), 0, "", false},
		{"not the dashboard", plain("GET", "/dashboards"), 401, "", false},
		{"no key", plain("GET", "/instances/a"), 401, "", false},
		{"wrong key", withKey(plain("GET", "/instances/a"), "nope"), 401, "", false},
		{"key", withKey(plain("DELETE", "/instances/a"), testKey), 0, "", false},
		{"job of another plugin", jobRequest(t, "GET", "/instances/a", "", "kafka-plugin-id", read), 401, "", false},
		{"job", jobRequest(t, "GET", "/instances/a", "", plugin, read), 0, "", true},
		{"job for another resource", jobRequest(t, "GET", "/instances/other", "", plugin, read), 403, "not attached", true},
		{"starter may not read", jobRequest(t, "GET", "/instances/a", "", plugin, "app:jobs:run"), 403, read, false},
		{"starter may only read", jobRequest(t, "POST", "/instances/a/promote", "", plugin, read), 403, write, false},
		{"starter may only read, delete", jobRequest(t, "DELETE", "/instances/a", "", plugin, read), 403, write, false},
		{"starter may only read, wait", jobRequest(t, "POST", "/instances/a/wait", "", plugin, read), 0, "", true},
		{"starter may only read, a database named wait", jobRequest(t, "DELETE", "/clusters/a/databases/wait", "", plugin, read), 403, write, false},
		{"starter may only read, wait below something else", jobRequest(t, "POST", "/clusters/a/databases/wait", "", plugin, read), 403, write, false},
		{"starter may only read, delete of wait", jobRequest(t, "DELETE", "/instances/a/wait", "", plugin, read), 403, write, false},
		{"starter may write", jobRequest(t, "POST", "/instances/a/promote", "", plugin, write), 0, "", true},
		{"starter has the app", jobRequest(t, "POST", "/instances/a/promote", "", plugin, "app:write"), 0, "", true},
	} {
		asked = 0
		rec := httptest.NewRecorder()
		got := Reject(rec, c.r, nil, allowed)
		if got != (c.code != 0) || got && rec.Code != c.code || !strings.Contains(rec.Body.String(), c.says) || (asked == 1) != c.asked {
			t.Errorf("%s: rejected %v with %d %s, asked %d", c.name, got, rec.Code, rec.Body.String(), asked)
		}
		if Reject(httptest.NewRecorder(), c.r, func() bool { return true }, allowed) {
			t.Errorf("%s: an open API takes every request", c.name)
		}
	}
}

func TestMaintenanceAllowed(t *testing.T) {
	attached := func(name string) bool { return name == "a" || name == "b" }
	for body, want := range map[string]string{
		`{"instances":"a"}`:            "",
		`{"instances":"a,b"}`:          "",
		`{"instances":"a,c"}`:          "not attached",
		`{"all":true}`:                 "only maintain",
		`{"all":true,"instances":"a"}`: "only maintain",
		`{}`:                           "only maintain",
		`{"instances":`:                "invalid",
		`{"instances":"a"}` + strings.Repeat(" ", maxPeek): "invalid",
	} {
		r := httptest.NewRequest("POST", "/cluster/maintenance", strings.NewReader(body))
		got := MaintenanceAllowed(r, attached, "not attached")
		if (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%.40q: %q, want %q", body, got, want)
		}
		if after, _ := io.ReadAll(r.Body); got == "" && string(after) != body {
			t.Errorf("the handler gets %q", after)
		}
	}
}

func TestMaintenance(t *testing.T) {
	setKey(t)
	var got []string
	code, answer := 202, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, key, _ := r.BasicAuth()
		got = []string{r.Method + " " + r.URL.Path, key, r.Header.Get("Content-Type"), string(b)}
		w.WriteHeader(code)
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	for _, c := range []struct {
		args   []string
		body   string
		code   int
		answer string
		out    string
		err    string
	}{
		{[]string{"--all"}, `{"all":true,"instances":""}`, 202, `{"tasks":[],"skipped":[]}`, "no instances needed maintenance\n", ""},
		{[]string{" a ", "", "b"}, `{"all":false,"instances":"a,b"}`, 200,
			`{"tasks":[{"id":"t1","target":"a","status":"running"},{"app":"b","id":"t2","status":"queued"}],"skipped":["c: busy"]}`,
			"maintenance task t1 for a (running)\nmaintenance task t2 for b (queued)\nskipped\tc: busy\n", ""},
		{[]string{"a"}, `{"all":false,"instances":"a"}`, 202, `{"tasks":[{"app":"mongodb-a","order":["n1"]}]}`, "maintenance started for mongodb-a\n", ""},
		{[]string{"a"}, `{"all":false,"instances":"a"}`, 202, `{"tasks":[{"id":"t1","target":"a","status":"running"}]}`,
			"maintenance task t1 for a (running)\nwaited for t1\n", "t1 failed"},
		{[]string{"a"}, `{"all":false,"instances":"a"}`, 202, `{"tasks":[{"id":"t1","target":"a","status":"running","note":"apps need TLS"},{"app":"b","note":"b too"}]}`,
			"maintenance task t1 for a (running)\napps need TLS\nmaintenance started for b\nb too\n", ""},
		{[]string{"a"}, `{"all":false,"instances":"a"}`, 202, `{"tasks":null,"skipped":null,"scrubbed":["a: has its own login","app b: deployed"]}`,
			"a: has its own login\napp b: deployed\n", ""},
		{[]string{"a"}, `{"all":false,"instances":"a"}`, 503, `{"code":"x","message":"not the discoverd leader"}`, "", "not the discoverd leader"},
		{nil, `{"all":false,"instances":""}`, 502, "bad gateway", "", "maintenance 502 Bad Gateway: bad gateway"},
		{nil, `{"all":false,"instances":""}`, 200, "<html>", "", "maintenance decode"},
	} {
		code, answer = c.code, c.answer
		var out bytes.Buffer
		err := Maintenance(c.args, &out, srv.Client(), srv.URL, func(id string) error {
			fmt.Fprintln(&out, "waited for", id)
			return errors.New(id + " failed")
		})
		if want := []string{"POST /cluster/maintenance", testKey, "application/json", c.body}; !reflect.DeepEqual(got, want) {
			t.Errorf("%q sent %q", c.args, got)
		}
		if out.String() != c.out || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%q: %q %v", c.args, out.String(), err)
		}
	}
}

// In a plugin CLI job the token names the job. The key stays in the plugin.
func TestDoWithAJobToken(t *testing.T) {
	setKey(t)
	t.Setenv(ct.PluginJobTokenEnv, "job-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Header.Get("Authorization")+r.Header.Get("Content-Type"))
	}))
	defer srv.Close()
	resp, err := Do(nil, "GET", srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "Bearer job-token" {
		t.Fatalf("%s", b)
	}
}
