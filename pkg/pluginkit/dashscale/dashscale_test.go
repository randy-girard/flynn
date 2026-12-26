package dashscale

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

type fixture struct {
	*Scale
	started  []int
	forced   bool
	release  chan error
	notified chan string
	note     string
	refuse   error
}

func newFixture() *fixture {
	f := &fixture{release: make(chan error), notified: make(chan string, 10)}
	f.Scale = &Scale{
		Field: "nodes",
		Runs:  pluginkit.NewRunsWith("foo-plugin-scales", &pluginkittest.Discoverd{}, "10.1.0.1:3000", time.Hour),
		Owned: func(instance string) (string, error) {
			switch instance {
			case "foo-1", "res-1":
				return "foo-1", nil
			case "foo-down":
				return "", errors.New("controller unavailable")
			}
			return "", nil
		},
		Start: func(app string, n int, force bool) (Started, error) {
			if f.refuse != nil && !force {
				return Started{}, f.refuse
			}
			f.started, f.forced = append(f.started, n), force
			return Started{Previous: 1, Warning: "an even number", Run: func() (string, error) { return f.note, <-f.release }}, nil
		},
		Ended: func(app string, _ int, _ error) { f.notified <- app },
	}
	return f
}

func (f *fixture) do(method, instance, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, "/dashboard/foos/"+instance+"/scale", strings.NewReader(body))
	rec := httptest.NewRecorder()
	if method == http.MethodPost {
		f.Post(rec, req, instance)
	} else {
		f.Get(rec, instance)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		out = map[string]any{"raw": rec.Body.String()}
	}
	return rec.Code, out
}

// The answer comes before the scale ends: the dashboard's proxy gives up after
// 30 seconds, and a scale takes minutes.
func TestScaleGoesOnAfterTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		err   error
		state string
		text  string
	}{{nil, "done", ""}, {errors.New("node 3 did not join"), "failed", "node 3 did not join"}} {
		f := newFixture()
		f.note = "an update was undone"
		if code, out := f.do("GET", "foo-1", ""); code != 200 || out["state"] != "" {
			t.Fatalf("before: %d %v", code, out)
		}
		code, out := f.do("POST", "res-1", `{"nodes":3}`)
		if code != http.StatusAccepted || out["state"] != "running" || out["nodes"] != 3.0 || out["previous"] != 1.0 || out["warning"] != "an even number" {
			t.Fatalf("POST: %d %v", code, out)
		}
		if code, out = f.do("GET", "foo-1", ""); code != 200 || out["state"] != "running" || out["nodes"] != 3.0 || out["warning"] != "an even number" || out["error"] != nil {
			t.Fatalf("while it runs: %d %v", code, out)
		}
		f.release <- tc.err
		if app := <-f.notified; app != "foo-1" {
			t.Fatalf("notified %q", app)
		}
		code, out = f.do("GET", "foo-1", "")
		if text, _ := out["error"].(string); code != 200 || out["state"] != tc.state || text != tc.text || (tc.err == nil) != (out["warning"] == f.note) {
			t.Fatalf("after the end: %d %v", code, out)
		}
	}
}

func TestAPanicEndsTheRun(t *testing.T) {
	f := newFixture()
	f.Start = func(string, int, bool) (Started, error) {
		return Started{Run: func() (string, error) { panic("boom") }}, nil
	}
	if code, out := f.do("POST", "foo-1", `{"nodes":3}`); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	<-f.notified
	if _, out := f.do("GET", "foo-1", ""); out["state"] != "failed" {
		t.Fatalf("%v", out)
	}
}

func TestForeignAndUnknownInstancesLookTheSame(t *testing.T) {
	f := newFixture()
	for _, method := range []string{"GET", "POST"} {
		for _, body := range []string{`{"nodes":3}`, `{"nodes":-1}`, `nonsense`} {
			code, out := f.do(method, "foo-2", body)
			if code != http.StatusNotFound || len(out) != 1 || out["error"] != "not found" {
				t.Errorf("%s %s: %d %v", method, body, code, out)
			}
		}
		if code, _ := f.do(method, "foo-down", `{"nodes":3}`); code != http.StatusServiceUnavailable {
			t.Errorf("%s while the controller is down: %d", method, code)
		}
	}
	if len(f.started) != 0 {
		t.Fatalf("started %v", f.started)
	}
}

func TestRefusedScales(t *testing.T) {
	for _, tc := range []struct {
		body  string
		err   error
		code  int
		text  string
		force bool
	}{
		{`nonsense`, nil, 400, `{"nodes": <n>}`, false},
		{`{"members":3}`, nil, 400, `{"nodes": <n>}`, false},
		{`{"nodes":"3"}`, nil, 400, `{"nodes": <n>}`, false},
		{`{"nodes":3.5}`, nil, 400, `{"nodes": <n>}`, false},
		{`{"nodes":99}`, Refuse(400, "at most 7"), 400, "at most 7", false},
		{`{"nodes":3}`, Refuse(409, "a scale runs"), 409, "a scale runs", false},
		{`{"nodes":1}`, &Refused{Status: 409, Message: "node 2 has rows", CanForce: true}, 409, "node 2 has rows", true},
		{`{"nodes":3}`, errors.New("node 1 does not answer"), 500, "node 1 does not answer", false},
	} {
		f := newFixture()
		f.refuse = tc.err
		code, out := f.do("POST", "foo-1", tc.body)
		text, _ := out["error"].(string)
		if code != tc.code || !strings.Contains(text, tc.text) || (out["can_force"] == true) != tc.force || len(f.started) != 0 {
			t.Errorf("%s: %d %v, started %v", tc.body, code, out, f.started)
		}
		if _, out := f.do("GET", "foo-1", ""); out["state"] != "" {
			t.Errorf("%s left a run: %v", tc.body, out)
		}
	}
	f := newFixture()
	f.refuse = &Refused{Status: 409, Message: "node 2 has rows", CanForce: true}
	if code, out := f.do("POST", "foo-1", `{"nodes":1,"force":true}`); code != http.StatusAccepted || !f.forced {
		t.Fatalf("force: %d %v", code, out)
	}
}

// A plugin asks each node before it starts, and one that hangs takes longer than
// the proxy waits.
func TestASlowStartStillAnswers(t *testing.T) {
	defer func(d time.Duration) { startWait = d }(startWait)
	startWait = 10 * time.Millisecond
	for _, refuse := range []error{nil, Refuse(400, "node 2 has rows")} {
		f := newFixture()
		asked := make(chan struct{})
		start := f.Start
		f.Start = func(app string, n int, force bool) (Started, error) {
			<-asked
			f.refuse = refuse
			return start(app, n, force)
		}
		code, out := f.do("POST", "foo-1", `{"nodes":3}`)
		if code != http.StatusAccepted || out["state"] != "running" || out["nodes"] != 3.0 || out["previous"] != nil {
			t.Fatalf("POST: %d %v", code, out)
		}
		close(asked)
		if refuse == nil {
			f.release <- nil
		}
		<-f.notified
		_, out = f.do("GET", "foo-1", "")
		if refuse == nil && out["state"] != "done" || refuse != nil && (out["state"] != "failed" || out["error"] != "node 2 has rows") {
			t.Fatalf("%v: %v", refuse, out)
		}
	}
}

func TestAWarningIsShownOnce(t *testing.T) {
	f := newFixture()
	f.note = "an even number"
	f.do("POST", "foo-1", `{"nodes":2}`)
	f.release <- nil
	<-f.notified
	if _, out := f.do("GET", "foo-1", ""); out["state"] != "done" || out["warning"] != nil {
		t.Fatalf("%v", out)
	}
}

func TestNothingStartsWithoutRuns(t *testing.T) {
	f := newFixture()
	f.Runs = nil
	for _, method := range []string{"POST", "GET"} {
		if code, out := f.do(method, "foo-1", `{"nodes":3}`); code != http.StatusServiceUnavailable || len(f.started) != 0 {
			t.Fatalf("%s: %d %v, started %v", method, code, out, f.started)
		}
	}
}

type resources map[string][]*ct.Resource

func (r resources) AppResourceList(app string) ([]*ct.Resource, error) {
	if app == "down" {
		return nil, errors.New("controller unavailable")
	}
	return r[app], nil
}

func TestAttached(t *testing.T) {
	foo := func(name string) *ct.Resource {
		return &ct.Resource{ID: "res-" + name, Env: map[string]string{"FLYNN_FOO": name}}
	}
	l := resources{"shop": {nil, {ID: "bare"}, foo("foo-1"), foo("foo-2")}, "blog": {foo("foo-3"), {Env: map[string]string{"FLYNN_BAR": "foo-1", "FOO_HOST": "foo-1"}}}}
	for _, tc := range []struct{ app, instance, want string }{
		{"shop", "foo-1", "foo-1"}, {"shop", "foo-2", "foo-2"}, {"shop", "foo-3", ""}, {"shop", "", ""}, {"shop", "res-foo-1", ""},
		{"blog", "foo-1", ""}, {"nobody", "foo-1", ""}, {"", "foo-1", ""},
	} {
		if got, err := Attached(l, tc.app, "FLYNN_FOO")(tc.instance); got != tc.want || err != nil {
			t.Errorf("%s of %s: %q %v", tc.instance, tc.app, got, err)
		}
	}
	if _, err := Attached(l, "down", "FLYNN_FOO")("foo-1"); err == nil {
		t.Error("no answer from the controller is not a no")
	}
	if _, err := Attached(nil, "shop", "FLYNN_FOO")("foo-1"); err == nil {
		t.Error("without a controller")
	}
}
