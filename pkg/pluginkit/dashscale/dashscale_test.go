package dashscale

import (
	"encoding/json"
	"errors"
	"fmt"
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
	discoverd *pluginkittest.Discoverd
	locks     *pluginkit.Locks
	started   []int
	release   chan error
	notified  chan string
	note      string
	refuse    error
	// lost is what the scale would delete. The user has to confirm it.
	lost string
}

func newFixture() *fixture {
	f := &fixture{discoverd: &pluginkittest.Discoverd{}, release: make(chan error), notified: make(chan string, 10)}
	f.locks = pluginkit.NewLocksWith("foo-plugin-locks", f.discoverd, "10.1.0.1:3000", 50*time.Millisecond, time.Millisecond)
	f.Scale = &Scale{
		Field: "nodes",
		Runs:  pluginkit.NewRunsWith("foo-plugin-scales", f.discoverd, "10.1.0.1:3000", time.Hour),
		Owned: func(instance string) (string, error) {
			switch instance {
			case "foo-1", "res-1":
				return "foo-1", nil
			case "foo-down":
				return "", errors.New("controller unavailable")
			}
			return "", nil
		},
		Claim: func(app string, _ int) (*pluginkit.Lock, error) {
			lock, err := f.locks.Acquire(app)
			if errors.Is(err, pluginkit.ErrLocked) {
				err = Refuse(http.StatusConflict, "a scale runs")
			}
			return lock, err
		},
		Start: func(r Request) (Started, error) {
			if f.refuse != nil {
				return Started{}, f.refuse
			}
			if f.lost != "" && r.Confirm != "hash of "+f.lost {
				return Started{}, &Refused{Status: http.StatusConflict, Message: f.lost + " would be lost", Confirm: "hash of " + f.lost}
			}
			f.started = append(f.started, r.N)
			return Started{Previous: 1, Warning: "an even number", Run: func() (string, error) { return f.note, <-f.release }}, nil
		},
		Ended: func(app string, _ int, _ error) { f.notified <- app },
	}
	return f
}

// free is whether nobody has the lock of foo-1.
func (f *fixture) free(t *testing.T) bool {
	t.Helper()
	held, err := f.locks.Held()
	if err != nil {
		t.Fatal(err)
	}
	return !held["foo-1"]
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
		for _, instance := range []string{"foo-1", "res-1"} {
			if code, out = f.do("GET", instance, ""); code != 200 || out["state"] != "running" || out["nodes"] != 3.0 || out["warning"] != "an even number" || out["error"] != nil || out["ended"] != nil {
				t.Fatalf("while it runs, %s: %d %v", instance, code, out)
			}
		}
		f.release <- tc.err
		if app := <-f.notified; app != "foo-1" {
			t.Fatalf("notified %q", app)
		}
		code, out = f.do("GET", "foo-1", "")
		if text, _ := out["error"].(string); code != 200 || out["state"] != tc.state || text != tc.text || (tc.err == nil) != (out["warning"] == f.note) {
			t.Fatalf("after the end: %d %v", code, out)
		}
		// The page says how old it is.
		if ended, err := time.Parse(time.RFC3339, fmt.Sprint(out["ended"])); err != nil || time.Since(ended) > time.Minute || time.Since(ended) < -time.Minute {
			t.Fatalf("ended %v: %v", out["ended"], err)
		}
	}
}

// NEW-156: the lock was free before the state had the end. The next scale started,
// and then the end of the first one took its place.
func TestTheNextScaleStartsAfterTheEndOfThisOneIsKnown(t *testing.T) {
	f := newFixture()
	free := make(chan string, 1)
	f.discoverd.OnCall = func(call string) {
		if call == "close" {
			_, out := f.do("GET", "foo-1", "")
			free <- fmt.Sprint(out["state"])
		}
	}
	f.Ended = func(app string, _ int, _ error) {
		if !f.free(t) {
			t.Error("the lock is held while the plugin tells the apps about the end, which can take long")
		}
		f.notified <- app
	}
	f.do("POST", "foo-1", `{"nodes":3}`)
	if code, out := f.do("POST", "foo-1", `{"nodes":5}`); code != http.StatusConflict || out["error"] != "a scale runs" {
		t.Fatalf("a second one: %d %v", code, out)
	}
	if _, out := f.do("GET", "foo-1", ""); out["state"] != "running" || out["nodes"] != 3.0 {
		t.Fatalf("after the second one: %v", out)
	}
	f.release <- nil
	if state := <-free; state != "done" {
		t.Fatalf("the lock is free in the state %q", state)
	}
	<-f.notified
}

// The two jobs of a plugin do not have the same clock.
func TestTheOrderOfScalesIsThatOfTheirLocks(t *testing.T) {
	f := newFixture()
	var last uint64
	for range 2 {
		f.do("POST", "foo-1", `{"nodes":3}`)
		f.release <- nil
		<-f.notified
		run, err := f.Runs.Get("foo-1")
		if err != nil || run.Order <= last {
			t.Fatalf("%+v after %d: %v", run, last, err)
		}
		last = run.Order
	}
}

func TestAnswersAreNotCached(t *testing.T) {
	f := newFixture()
	rec := httptest.NewRecorder()
	f.Get(rec, "foo-1")
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q", got)
	}
}

func TestAPanicEndsTheRun(t *testing.T) {
	f := newFixture()
	f.Start = func(Request) (Started, error) {
		return Started{Run: func() (string, error) { panic("boom") }}, nil
	}
	if code, out := f.do("POST", "foo-1", `{"nodes":3}`); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	<-f.notified
	if _, out := f.do("GET", "foo-1", ""); out["state"] != "failed" || !f.free(t) {
		t.Fatalf("%v, lock free: %v", out, f.free(t))
	}
	f.Start = func(Request) (Started, error) { panic("boom") }
	if code, out := f.do("POST", "foo-1", `{"nodes":3}`); code != http.StatusInternalServerError || !f.free(t) {
		t.Fatalf("before the start: %d %v, lock free: %v", code, out, f.free(t))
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
		body string
		err  error
		code int
		text string
	}{
		{`nonsense`, nil, 400, `{"nodes": <n>}`},
		{`{"members":3}`, nil, 400, `{"nodes": <n>}`},
		{`{"nodes":"3"}`, nil, 400, `{"nodes": <n>}`},
		{`{"nodes":3.5}`, nil, 400, `{"nodes": <n>}`},
		{`{"nodes":3,"force":"yes"}`, nil, 400, `{"nodes": <n>}`},
		{`{"nodes":3,"force":true,"confirm":1}`, nil, 400, `{"nodes": <n>}`},
		{`{"nodes":99}`, Refuse(400, "at most 7"), 400, "at most 7"},
		{`{"nodes":3}`, Refuse(409, "a node is out of service"), 409, "a node is out of service"},
		{`{"nodes":3}`, errors.New("node 1 does not answer"), 500, "node 1 does not answer"},
	} {
		f := newFixture()
		f.refuse = tc.err
		code, out := f.do("POST", "foo-1", tc.body)
		text, _ := out["error"].(string)
		if code != tc.code || !strings.Contains(text, tc.text) || len(out) != 1 || len(f.started) != 0 {
			t.Errorf("%s: %d %v, started %v", tc.body, code, out, f.started)
		}
		if _, out := f.do("GET", "foo-1", ""); out["state"] != "" || !f.free(t) {
			t.Errorf("%s left a run or a lock: %v", tc.body, out)
		}
	}
}

// NEW-156: force without what it is about deleted more than the page had named.
func TestTheUserConfirmsWhatIsLost(t *testing.T) {
	f := newFixture()
	f.lost = "node 3"
	question := func(body string) string {
		t.Helper()
		code, out := f.do("POST", "foo-1", body)
		confirm, _ := out["confirm"].(string)
		if code != http.StatusConflict || out["can_force"] != true || confirm == "" || out["error"] != f.lost+" would be lost" || !f.free(t) || len(f.started) != 0 {
			t.Fatalf("%s: %d %v", body, code, out)
		}
		return confirm
	}
	first := question(`{"nodes":2}`)
	question(`{"nodes":2,"force":true}`)
	question(fmt.Sprintf(`{"nodes":2,"confirm":%q}`, first))
	f.lost = "node 2"
	second := question(fmt.Sprintf(`{"nodes":2,"force":true,"confirm":%q}`, first))
	if code, out := f.do("POST", "foo-1", fmt.Sprintf(`{"nodes":2,"force":true,"confirm":%q}`, second)); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	// What is lost can change once more after the start. The page asks then too.
	f.release <- &Refused{Status: http.StatusConflict, Message: "node 1 would be lost", Confirm: "third"}
	<-f.notified
	if _, out := f.do("GET", "foo-1", ""); out["state"] != "failed" || out["error"] != "node 1 would be lost" || out["can_force"] != true || out["confirm"] != "third" {
		t.Fatalf("%v", out)
	}
}

// A plugin asks each node before it starts, and one that hangs takes longer than
// the proxy waits.
func TestASlowStartStillAnswers(t *testing.T) {
	defer func(d time.Duration) { startWait = d }(startWait)
	startWait = 20 * time.Millisecond
	for name, set := range map[string]func(*fixture){
		"it starts":     func(*fixture) {},
		"it refuses":    func(f *fixture) { f.refuse = Refuse(400, "node 2 is too old") },
		"it has to ask": func(f *fixture) { f.lost = "node 3" },
	} {
		f := newFixture()
		asked := make(chan struct{})
		start := f.Start
		f.Start = func(r Request) (Started, error) {
			<-asked
			return start(r)
		}
		set(f)
		code, out := f.do("POST", "foo-1", `{"nodes":3}`)
		if code != http.StatusAccepted || out["state"] != "running" || out["nodes"] != 3.0 || out["previous"] != nil {
			t.Fatalf("%s: POST: %d %v", name, code, out)
		}
		if f.free(t) {
			t.Fatalf("%s: it says running without the lock", name)
		}
		close(asked)
		if name == "it starts" {
			f.release <- nil
		}
		<-f.notified
		_, out = f.do("GET", "foo-1", "")
		switch name {
		case "it starts":
			// The answer to POST could not have the warning.
			if out["state"] != "done" || out["previous"] != 1.0 || out["warning"] != "an even number" || out["can_force"] != nil {
				t.Errorf("%s: %v", name, out)
			}
		case "it refuses":
			if out["state"] != "failed" || out["error"] != "node 2 is too old" || out["can_force"] != nil {
				t.Errorf("%s: %v", name, out)
			}
		default:
			if out["state"] != "failed" || out["error"] != "node 3 would be lost" || out["can_force"] != true || out["confirm"] != "hash of node 3" {
				t.Errorf("%s: %v", name, out)
			}
		}
		if !f.free(t) {
			t.Errorf("%s: the lock stays", name)
		}
	}
}

// NEW-156: a claim that took long wrote its run first. Refused as busy, it said
// "failed" about the scale that had the lock.
func TestASlowClaimStartsNothing(t *testing.T) {
	defer func(d time.Duration) { startWait = d }(startWait)
	startWait = 20 * time.Millisecond
	for _, busy := range []bool{false, true} {
		f := newFixture()
		if busy {
			f.do("POST", "foo-1", `{"nodes":3}`)
		}
		claim, wait, claimed := f.Claim, make(chan struct{}), make(chan struct{})
		f.Claim = func(app string, n int) (*pluginkit.Lock, error) {
			defer close(claimed)
			<-wait
			return claim(app, n)
		}
		code, out := f.do("POST", "foo-1", `{"nodes":5}`)
		if text, _ := out["error"].(string); code != http.StatusServiceUnavailable || !strings.Contains(text, "try again") {
			t.Fatalf("busy %v: %d %v", busy, code, out)
		}
		close(wait)
		<-claimed
		_, out = f.do("GET", "foo-1", "")
		if busy {
			if out["state"] != "running" || out["nodes"] != 3.0 || f.free(t) {
				t.Fatalf("the scale that runs: %v", out)
			}
			f.release <- nil
			<-f.notified
			continue
		}
		if out["state"] != "" {
			t.Fatalf("%v", out)
		}
		for deadline := time.Now().Add(5 * time.Second); !f.free(t); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the lock stays")
			}
		}
	}
}

// The dashboard's proxy waits 30 seconds, for both together.
func TestClaimAndStartShareOneWait(t *testing.T) {
	defer func(d time.Duration) { startWait = d }(startWait)
	startWait = 400 * time.Millisecond
	f := newFixture()
	claim, start, asked := f.Claim, f.Start, make(chan struct{})
	f.Claim = func(app string, n int) (*pluginkit.Lock, error) {
		time.Sleep(startWait * 3 / 4)
		return claim(app, n)
	}
	f.Start = func(r Request) (Started, error) {
		<-asked
		return start(r)
	}
	begun := time.Now()
	if code, out := f.do("POST", "foo-1", `{"nodes":3}`); code != http.StatusAccepted || time.Since(begun) > startWait*3/2 {
		t.Errorf("%d %v after %s, with a limit of %s", code, out, time.Since(begun), startWait)
	}
	close(asked)
	f.release <- nil
	<-f.notified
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
