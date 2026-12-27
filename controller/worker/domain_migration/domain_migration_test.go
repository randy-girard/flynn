package domain_migration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	worker "github.com/randy-girard/flynn/controller/worker/types"
	"github.com/randy-girard/flynn/pkg/sse"
)

const (
	testAppID        = "app-1"
	testDeploymentID = "deployment-1"
)

// fakeController serves the deployment list and the event stream the way the
// controller does: events have increasing ids, a stream sends what is created
// after it opened, and past=true or a Last-Event-Id replays older events
// first (streamEvents in controller/events.go). Tests use the real client
// against it, so a dropped stream is resumed as in production.
type fakeController struct {
	*httptest.Server

	mu     sync.Mutex
	events []*ct.Event
	// afterList runs once, after a deployment list was read and before it
	// is answered: the window between the list and the event stream.
	afterList func()
	// refuse is the status every new event stream is answered with.
	refuse  int
	drop    chan struct{}
	open    int
	streams int
}

func newFakeController(t *testing.T, status string) *fakeController {
	f := &fakeController{drop: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/apps/controller/deployments", f.serveDeployments)
	mux.HandleFunc("/events", f.serveEvents)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Server.Close)
	f.addEvent(testDeploymentID, "pending", "")
	if status != "pending" {
		f.addEvent(testDeploymentID, status, "an error from before the migration")
	}
	return f
}

func (f *fakeController) addEvent(deploymentID, status, errMsg string) {
	data, err := json.Marshal(ct.DeploymentEvent{DeploymentID: deploymentID, Status: status, Error: errMsg})
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, &ct.Event{
		ID:         int64(len(f.events) + 1),
		AppID:      testAppID,
		ObjectType: ct.EventTypeDeployment,
		ObjectID:   deploymentID,
		Data:       data,
	})
}

// status is the deployment's latest event's status, as deployment_status()
// in the controller database.
func (f *fakeController) status() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var e ct.DeploymentEvent
	for _, ev := range f.events {
		if ev.ObjectID == testDeploymentID {
			if err := json.Unmarshal(ev.Data, &e); err != nil {
				panic(err)
			}
		}
	}
	return e.Status
}

func (f *fakeController) serveDeployments(w http.ResponseWriter, r *http.Request) {
	list := []*ct.Deployment{
		{ID: testDeploymentID, AppID: testAppID, Status: f.status()},
		{ID: "deployment-0", AppID: testAppID, Status: "complete"},
	}
	f.mu.Lock()
	hook := f.afterList
	f.afterList = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}

func (f *fakeController) serveEvents(w http.ResponseWriter, r *http.Request) {
	lastID, _ := strconv.ParseInt(r.Header.Get("Last-Event-Id"), 10, 64)

	f.mu.Lock()
	if f.refuse != 0 {
		code := f.refuse
		f.mu.Unlock()
		http.Error(w, "refused", code)
		return
	}
	if lastID == 0 && r.FormValue("past") != "true" {
		lastID = int64(len(f.events))
	}
	drop := f.drop
	f.open++
	f.streams++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.open--
		f.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	if lastID > 0 {
		w.Header().Set(sse.LastEventIDHeader, strconv.FormatInt(lastID, 10))
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	for {
		f.mu.Lock()
		pending := f.events[lastID:]
		f.mu.Unlock()
		for _, e := range pending {
			lastID = e.ID
			if id := r.FormValue("object_id"); id != "" && id != e.ObjectID {
				continue
			}
			data, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, data)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-drop:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// dropStreams ends every open stream; the client may connect again unless
// refuse is set.
func (f *fakeController) dropStreams(refuse int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = refuse
	close(f.drop)
	f.drop = make(chan struct{})
}

func (f *fakeController) counts() (open, streams int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open, f.streams
}

func (f *fakeController) waitFor(t *testing.T, what string, cond func(open, streams int) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond(f.counts()) {
		if time.Now().After(deadline) {
			open, streams := f.counts()
			t.Fatalf("timed out waiting for %s (open streams %d, total %d)", what, open, streams)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type waitResult struct {
	f    *fakeController
	stop chan struct{}
	done chan error
}

func startWait(t *testing.T, f *fakeController) *waitResult {
	client, err := controller.NewClientWithHTTP(f.URL, "key", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	logger := log15.New()
	logger.SetHandler(log15.DiscardHandler())
	w := &waitResult{f: f, stop: make(chan struct{}), done: make(chan error, 1)}
	m := &migration{client: client, logger: logger, stop: w.stop}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				w.done <- fmt.Errorf("waitForDeployment panicked: %v", r)
			}
		}()
		w.done <- m.waitForDeployment("controller")
	}()
	return w
}

// result returns what waitForDeployment returned, and checks that it left no
// event stream open.
func (w *waitResult) result(t *testing.T) error {
	t.Helper()
	select {
	case err := <-w.done:
		w.f.waitFor(t, "the event stream to be closed", func(open, _ int) bool { return open == 0 })
		return err
	case <-time.After(5 * time.Second):
		close(w.stop)
		<-w.done
		t.Fatal("waitForDeployment was still waiting 5s later")
		return nil
	}
}

func (w *waitResult) stillWaiting(t *testing.T) {
	t.Helper()
	select {
	case err := <-w.done:
		t.Fatalf("waitForDeployment returned early: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}

// EDGE-98: a deployment that completed after the list was read and before the
// event stream opened was waited on for 2 minutes, and the migration failed.
func TestWaitForDeploymentSeesCompletionBeforeStream(t *testing.T) {
	f := newFakeController(t, "running")
	f.afterList = func() { f.addEvent(testDeploymentID, "complete", "") }
	if err := startWait(t, f).result(t); err != nil {
		t.Fatalf("err=%v, want nil for a completed deployment", err)
	}
}

// A failure in the same window is reported like one seen while waiting.
func TestWaitForDeploymentSeesFailureBeforeStream(t *testing.T) {
	f := newFakeController(t, "running")
	f.afterList = func() { f.addEvent(testDeploymentID, "failed", "boom") }
	if err := startWait(t, f).result(t); err == nil || err.Error() != "boom" {
		t.Fatalf("err=%v, want the deployment's error", err)
	}
}

// A deployment that was over before the migration started is not waited on. A
// failed one was rolled back and is not an error here: the migration deploys
// from the app's current release, and an old failure must not block every
// retry of the job.
func TestWaitForDeploymentFinishedInList(t *testing.T) {
	for _, status := range []string{"complete", "failed"} {
		t.Run(status, func(t *testing.T) {
			f := newFakeController(t, status)
			if err := startWait(t, f).result(t); err != nil {
				t.Fatalf("err=%v, want nil", err)
			}
			if _, streams := f.counts(); streams != 0 {
				t.Fatalf("opened %d event streams, want none", streams)
			}
		})
	}
}

func TestWaitForDeploymentReturnsLiveOutcome(t *testing.T) {
	for _, tc := range []struct{ status, errMsg, want string }{
		{"complete", "", ""},
		{"failed", "boom", "boom"},
		// a failure without a message must not end up as an empty error:
		// the migration event would then show none
		{"failed", "", "deployment failed"},
	} {
		t.Run(tc.status+tc.errMsg, func(t *testing.T) {
			f := newFakeController(t, "pending")
			w := startWait(t, f)
			f.waitFor(t, "the event stream", func(open, _ int) bool { return open == 1 })
			f.addEvent(testDeploymentID, "running", "")
			f.addEvent("deployment-0", "failed", "another deployment")
			f.addEvent("deployment-2", "complete", "")
			w.stillWaiting(t)

			f.addEvent(testDeploymentID, tc.status, tc.errMsg)
			got := ""
			err := w.result(t)
			if err != nil {
				got = err.Error()
			}
			if got != tc.want || (err != nil) != (tc.status == "failed") {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
		})
	}
}

// The deployment waited on is often the controller's own, so its event stream
// drops when the instance serving it is replaced.
func TestWaitForDeploymentResumesDroppedStream(t *testing.T) {
	f := newFakeController(t, "running")
	w := startWait(t, f)
	f.waitFor(t, "the event stream", func(open, _ int) bool { return open == 1 })
	f.dropStreams(http.StatusServiceUnavailable)
	f.waitFor(t, "the event stream to drop", func(open, _ int) bool { return open == 0 })
	f.addEvent(testDeploymentID, "complete", "")
	f.mu.Lock()
	f.refuse = 0
	f.mu.Unlock()
	if err := w.result(t); err != nil {
		t.Fatalf("err=%v, want nil for a completed deployment", err)
	}
}

// A stream that ends for good (the controller refuses to resume it) says
// nothing about the deployment: it is an error, not a success, a hang, or a
// nil event.
func TestWaitForDeploymentFailsWhenStreamEnds(t *testing.T) {
	f := newFakeController(t, "running")
	w := startWait(t, f)
	f.waitFor(t, "the event stream", func(open, _ int) bool { return open == 1 })
	f.dropStreams(http.StatusForbidden)
	err := w.result(t)
	if err == nil || !strings.Contains(err.Error(), "event stream ended") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err=%v, want an error that says the event stream ended and why", err)
	}
}

func TestWaitForDeploymentStops(t *testing.T) {
	f := newFakeController(t, "running")
	w := startWait(t, f)
	f.waitFor(t, "the event stream", func(open, _ int) bool { return open == 1 })
	close(w.stop)
	if err := w.result(t); err != worker.ErrStopped {
		t.Fatalf("err=%v, want ErrStopped", err)
	}
}
