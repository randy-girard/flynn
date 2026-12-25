package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	volumemanager "github.com/randy-girard/flynn/host/volume/manager"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// updateTestHost is a Host with an open state DB, a mock backend and a served
// TCP listener, enough for Update to reach the point where it would start
// the child.
func updateTestHost(t *testing.T) (*Host, string) {
	t.Helper()
	state := NewState("host-test", filepath.Join(t.TempDir(), "host-state-db"))
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() { state.CloseDB(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("CloseDB in cleanup timed out: a state DB reference is still held")
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// os/exec clears O_NONBLOCK on the socket a child is given, after which
	// a plain Close waits for an Accept that never returns (see
	// closeListener).
	t.Cleanup(func() { closeListener(ln) })
	h := &Host{
		id:       "host-test",
		state:    state,
		backend:  MockBackend{},
		listener: ln,
		status:   &host.HostStatus{ID: "host-test"},
		log:      log15.New(),
	}
	h.log.SetHandler(log15.DiscardHandler())
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	}))
	return h, "http://" + ln.Addr().String()
}

func setUpdateDrainTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := updateDrainTimeout
	updateDrainTimeout = d
	t.Cleanup(func() { updateDrainTimeout = old })
}

// postUpdate calls the POST /host/update handler with a child that only
// creates marker, so a test can tell whether a child was ever started.
func postUpdate(t *testing.T, h *Host, marker string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(&host.Command{Path: "/bin/sh", Args: []string{"-c", "touch " + marker}})
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/host/update", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	(&jobAPI{host: h}).Update(rr, req, nil)
	return rr
}

type updateRefusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Retry   bool   `json:"retry"`
}

// assertUpdateRefused checks the answer of an update that did not start: a
// retryable 503 that names the cause, no child, and a listener that still
// accepts.
func assertUpdateRefused(t *testing.T, rr *httptest.ResponseRecorder, cause, marker, url string) {
	t.Helper()
	var e updateRefusal
	if err := json.Unmarshal(rr.Body.Bytes(), &e); err != nil {
		t.Fatalf("update answer %d %q: %s", rr.Code, rr.Body.String(), err)
	}
	if rr.Code != http.StatusServiceUnavailable || !e.Retry {
		t.Fatalf("update answer = %d %s, want a retryable 503", rr.Code, rr.Body.String())
	}
	if !strings.Contains(e.Message, cause) {
		t.Fatalf("update error %q does not name the cause %q", e.Message, cause)
	}
	// a child would have had ample time to run by now
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a child was started although the update was refused")
	}
	res, err := (&http.Client{Timeout: 2 * time.Second}).Get(url)
	if err != nil {
		t.Fatalf("listener does not accept after the refused update: %s", err)
	}
	res.Body.Close()
}

func updateTestJob(id string) *host.Job {
	return &host.Job{ID: id, Mountspecs: []*host.Mountspec{{}}}
}

// TestUpdateAbortsWhenStateDBBusy: while something still holds the state DB,
// POST /host/update must not close the listener and wait for ever with the
// child paused (CORE-24-F1). It refuses job requests, waits up to the drain
// deadline, then gives up before starting a child, and the daemon keeps
// serving and takes jobs again.
func TestUpdateAbortsWhenStateDBBusy(t *testing.T) {
	h, url := updateTestHost(t)
	setUpdateDrainTimeout(t, time.Second)
	api := &jobAPI{host: h, addJobRateLimitBucket: NewRateLimitBucket(10)}

	// a job that is still starting holds a reference like this one
	if err := h.state.Acquire(); err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			h.state.Release()
		}
	}()

	marker := filepath.Join(t.TempDir(), "child-started")
	done := make(chan *httptest.ResponseRecorder, 1)
	start := time.Now()
	go func() { done <- postUpdate(t, h, marker) }()

	// job requests are refused while the update waits, so the count can
	// only go down
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := h.state.AcquireForRequest()
		if err == ErrDBClosing {
			break
		}
		if err == nil {
			h.state.Release()
		}
		if len(done) > 0 {
			t.Fatalf("update returned before job requests were ever refused (last err %v)", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("AcquireForRequest during the drain = %v, want ErrDBClosing", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// PUT /host/jobs/:id during the drain: a retryable 503 that takes no
	// state reference and gives its rate limit token back
	body, _ := json.Marshal(updateTestJob("job-during-drain"))
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/host/jobs/job-during-drain", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	api.AddJob(rr, req, httprouter.Params{{Key: "id", Value: "job-during-drain"}})
	var refused updateRefusal
	json.Unmarshal(rr.Body.Bytes(), &refused)
	if rr.Code != http.StatusServiceUnavailable || !refused.Retry {
		t.Fatalf("AddJob during the drain = %d %s, want a retryable 503", rr.Code, rr.Body.String())
	}
	if n := stateDBUsers(h.state); n != 1 {
		t.Fatalf("state DB users = %d after a refused AddJob, want the 1 held by the test", n)
	}
	if n := len(api.addJobRateLimitBucket.ch); n != 0 {
		t.Fatalf("a refused AddJob kept %d rate limit token(s)", n)
	}
	if h.state.GetJob("job-during-drain") != nil {
		t.Fatal("a refused AddJob added the job")
	}
	// DELETE /host/jobs/:id is refused the same way: a stop holds its
	// reference for the whole stop grace period
	err := h.StopJob("no-such-job")
	if je, ok := err.(httphelper.JSONError); !ok || je.Code != httphelper.ServiceUnavailableErrorCode || !je.Retry {
		t.Fatalf("StopJob during the drain = %v, want a retryable service_unavailable error", err)
	}
	// state changes of jobs that already run are still persisted
	if err := h.state.Acquire(); err != nil {
		t.Fatalf("Acquire during the drain = %v, want nil", err)
	}
	h.state.Release()

	select {
	case rr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("update did not return: it is waiting on the state DB with no deadline")
	}
	if d := time.Since(start); d < time.Second {
		t.Fatalf("update gave up after %s, before the drain deadline", d)
	}
	assertUpdateRefused(t, rr, "state database", marker, url)

	// the daemon takes jobs again, and the DB is still open
	if code := postAddJob(t, api, updateTestJob("job-after-drain")); code != 200 {
		t.Fatalf("AddJob after the refused update = %d, want 200", code)
	}
	if err := h.StopJob("no-such-job"); err != ErrNotFound {
		t.Fatalf("StopJob after the refused update = %v, want ErrNotFound", err)
	}
	h.state.Release()
	released = true
	deadline = time.Now().Add(2 * time.Second)
	for stateDBUsers(h.state) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := stateDBUsers(h.state); n != 0 {
		t.Fatalf("state DB users = %d after the test released everything", n)
	}
}

// TestUpdateAbortsWhenVolumeDBBusy: a volume operation (a layer import, a
// snapshot stream from another host) holds the volume DB with no bound, and
// closing that DB waits for it. The update gives up the same way, and job
// requests are taken again.
func TestUpdateAbortsWhenVolumeDBBusy(t *testing.T) {
	h, url := updateTestHost(t)
	setUpdateDrainTimeout(t, 500*time.Millisecond)
	h.vman = volumemanager.New(filepath.Join(t.TempDir(), "volumes.bolt"), h.log, func() (volume.Provider, error) { return nil, nil })
	if err := h.vman.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer h.vman.CloseDB()
	if err := h.vman.LockDB(); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			h.vman.UnlockDB()
		}
	}()

	marker := filepath.Join(t.TempDir(), "child-started")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postUpdate(t, h, marker) }()
	var rr *httptest.ResponseRecorder
	select {
	case rr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("update did not return: it is waiting on the volume DB with no deadline")
	}
	assertUpdateRefused(t, rr, "volume database", marker, url)
	if err := h.state.AcquireForRequest(); err != nil {
		t.Fatalf("AcquireForRequest after the refused update = %v", err)
	}
	h.state.Release()

	// once the operation ends, the same step succeeds and can be undone
	h.vman.UnlockDB()
	unlocked = true
	resume, err := h.quiesceForUpdate(time.Second)
	if err != nil {
		t.Fatalf("quiesceForUpdate with nothing held = %v", err)
	}
	if err := h.state.AcquireForRequest(); err != ErrDBClosing {
		t.Fatalf("AcquireForRequest while quiesced = %v, want ErrDBClosing", err)
	}
	locked := make(chan error, 1)
	go func() {
		err := h.vman.LockDB()
		if err == nil {
			h.vman.UnlockDB()
		}
		locked <- err
	}()
	select {
	case err := <-locked:
		t.Fatalf("a volume operation took the volume DB while it was held for close (err %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	resume()
	select {
	case err := <-locked:
		if err != nil {
			t.Fatalf("volume operation after resume = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("volume DB still held after resume")
	}
	if err := h.state.AcquireForRequest(); err != nil {
		t.Fatalf("AcquireForRequest after resume = %v", err)
	}
	h.state.Release()
}

// TestUpdateRefusesSecondUpdate: an update that arrives while another is
// still waiting is refused at once. It must not start a second child, and it
// must not end the first one's drain.
func TestUpdateRefusesSecondUpdate(t *testing.T) {
	h, url := updateTestHost(t)
	setUpdateDrainTimeout(t, 2*time.Second)
	if err := h.state.Acquire(); err != nil {
		t.Fatal(err)
	}
	defer h.state.Release()

	firstMarker := filepath.Join(t.TempDir(), "first-child")
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postUpdate(t, h, firstMarker) }()
	deadline := time.Now().Add(2 * time.Second)
	for h.state.AcquireForRequest() != ErrDBClosing {
		h.state.Release()
		if time.Now().After(deadline) {
			t.Fatal("the first update never started draining")
		}
		time.Sleep(5 * time.Millisecond)
	}

	secondMarker := filepath.Join(t.TempDir(), "second-child")
	start := time.Now()
	rr := postUpdate(t, h, secondMarker)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the second update took %s; it must be refused at once", d)
	}
	assertUpdateRefused(t, rr, "another host update", secondMarker, url)
	// the first update is still draining
	if err := h.state.AcquireForRequest(); err != ErrDBClosing {
		t.Fatalf("AcquireForRequest after the second update was refused = %v, want ErrDBClosing: the first drain was ended", err)
	}
	select {
	case rr = <-first:
	case <-time.After(15 * time.Second):
		t.Fatal("the first update did not return")
	}
	assertUpdateRefused(t, rr, "state database", firstMarker, url)
}

// TestUpdateProceedsOnceStateDBIsReleased: a reference released during the
// wait lets the update go on to start its child.
func TestUpdateProceedsOnceStateDBIsReleased(t *testing.T) {
	h, _ := updateTestHost(t)
	if err := h.state.Acquire(); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		h.state.Release()
	}()
	start := time.Now()
	resume, err := h.quiesceForUpdate(5 * time.Second)
	if err != nil {
		t.Fatalf("quiesceForUpdate = %v, want nil once the reference is released", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("quiesceForUpdate took %s; it did not wake on Release", d)
	}
	if err := h.state.AcquireForRequest(); err != ErrDBClosing {
		t.Fatalf("AcquireForRequest while quiesced = %v, want ErrDBClosing", err)
	}
	resume()
	if err := h.state.AcquireForRequest(); err != nil {
		t.Fatalf("AcquireForRequest after resume = %v", err)
	}
	h.state.Release()
}

// TestAddJobOnClosedStateDBIsRetryable: between the old daemon closing its
// state DB and the new one serving, a request on a kept-alive connection
// gets a retryable 503, not a 500.
func TestAddJobOnClosedStateDBIsRetryable(t *testing.T) {
	h, _ := updateTestHost(t)
	api := &jobAPI{host: h, addJobRateLimitBucket: NewRateLimitBucket(10)}
	if err := h.state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(updateTestJob("job-closed"))
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/host/jobs/job-closed", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	api.AddJob(rr, req, httprouter.Params{{Key: "id", Value: "job-closed"}})
	var e updateRefusal
	json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != http.StatusServiceUnavailable || !e.Retry {
		t.Fatalf("AddJob on a closed state DB = %d %s, want a retryable 503", rr.Code, rr.Body.String())
	}
	if n := len(api.addJobRateLimitBucket.ch); n != 0 {
		t.Fatalf("a refused AddJob kept %d rate limit token(s)", n)
	}
}

// TestDrainDB covers the state side on its own: a drain with no users returns
// at once and leaves new jobs refused until the DB is reopened or resumed; a
// drain that times out reports how many users are left.
func TestDrainDB(t *testing.T) {
	state := NewState("host-test", filepath.Join(t.TempDir(), "host-state-db"))
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer state.CloseDB()

	start := time.Now()
	if err := state.DrainDB(5 * time.Second); err != nil {
		t.Fatalf("DrainDB with no users = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("DrainDB with no users took %s", d)
	}
	if err := state.AcquireForRequest(); err != ErrDBClosing {
		t.Fatalf("AcquireForRequest after a drain = %v, want ErrDBClosing", err)
	}
	state.ResumeDB()
	if err := state.AcquireForRequest(); err != nil {
		t.Fatalf("AcquireForRequest after ResumeDB = %v", err)
	}

	// one user held: the drain times out and says so
	err := state.DrainDB(50 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "1 user") {
		t.Fatalf("DrainDB with a held reference = %v, want a timeout naming 1 user", err)
	}
	if err := state.AcquireForRequest(); err != ErrDBClosing {
		t.Fatalf("AcquireForRequest after a timed out drain = %v, want ErrDBClosing until ResumeDB", err)
	}
	state.ResumeDB()

	// a release during the wait lets the drain finish early
	go func() {
		time.Sleep(50 * time.Millisecond)
		state.Release()
	}()
	start = time.Now()
	if err := state.DrainDB(5 * time.Second); err != nil {
		t.Fatalf("DrainDB released during the wait = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("DrainDB did not wake on Release: took %s", d)
	}

	// close and reopen: a reopened DB takes jobs again
	if err := state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := state.AcquireForRequest(); err != ErrDBClosed {
		t.Fatalf("AcquireForRequest on a closed DB = %v, want ErrDBClosed", err)
	}
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	if err := state.AcquireForRequest(); err != nil {
		t.Fatalf("AcquireForRequest after reopen = %v", err)
	}
	state.Release()
}

// A shell started with the listener dup clears O_NONBLOCK. That flag is
// shared with the parent's socket, so Accept blocks in the kernel and
// Listener.Close waits forever. The duplicated fd must still accept after
// the parent closes, because the child serves on it.
func TestCloseListenerAfterShellClearsNonblock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("O_NONBLOCK sharing is observed through /proc on linux")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp := ln.(*net.TCPListener)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- http.Serve(tcp, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", tcp.Addr().String(), 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}

	f, err := tcp.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cmd := exec.Command("/bin/bash", "-c", "sleep 30")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	// Bash clears O_NONBLOCK while Accept is parked in the poller. One
	// connection wakes that wait. The following Accept then blocks in the
	// kernel, which is the state where Listener.Close waits forever.
	wake, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	wake.Close()
	deadline = time.Now().Add(2 * time.Second)
	for !acceptBlocked() {
		if time.Now().After(deadline) {
			t.Fatal("accept did not block after the shell child started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	done := make(chan error, 1)
	go func() { done <- closeListener(tcp) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closeListener blocked after a shell child cleared O_NONBLOCK")
	}

	select {
	case err := <-serveErr:
		if err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("http server did not return after the listener closed")
	}

	child, err := net.FileListener(f)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	payload := "ok"
	go func() {
		c, err := net.Dial("tcp", child.Addr().String())
		if err != nil {
			return
		}
		io.WriteString(c, payload)
		c.Close()
	}()
	child.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	for {
		c, err := child.Accept()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(c)
		c.Close()
		if err == nil && len(got) == 0 {
			continue // a connection that closeListener made to wake Accept
		}
		if err != nil || string(got) != payload {
			t.Fatalf("child listener got %q %v", got, err)
		}
		return
	}
}

func acceptBlocked() bool {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return false
	}
	for _, task := range tasks {
		wchan, err := os.ReadFile("/proc/self/task/" + task.Name() + "/wchan")
		if err != nil {
			continue
		}
		if strings.Contains(string(wchan), "accept") {
			return true
		}
	}
	return false
}
