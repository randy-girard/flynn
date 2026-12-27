package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/host/logmux"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	volumeapi "github.com/randy-girard/flynn/host/volume/api"
	volumemanager "github.com/randy-girard/flynn/host/volume/manager"
	"github.com/randy-girard/flynn/pkg/shutdown"
)

// These tests run a host update past the point where it stops taking work
// (CORE-24-F1): the three databases closed, the child resumed or failed,
// and the exits. fullUpdateHost has the databases a daemon has; exitHooks
// registers the daemon's exit handlers (only in a subprocess).
func fullUpdateHost(tb testing.TB, dir string, exitHooks bool) *Host {
	l := log15.New()
	l.SetHandler(log15.DiscardHandler())
	state := NewState("host-test", filepath.Join(dir, "host-state-db"))
	vman := volumemanager.New(filepath.Join(dir, "volumes.bolt"), l, func() (volume.Provider, error) { return nil, nil })
	mux := logmux.New("host-test", dir, l)
	sman := logmux.NewSinkManager(filepath.Join(dir, "sink.bolt"), mux, state, l)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	h := &Host{
		id: "host-test", state: state, backend: MockBackend{}, listener: ln, vman: vman, sman: sman,
		volAPI: volumeapi.NewHTTPAPI(vman), status: &host.HostStatus{ID: "host-test"}, log: l, maxJobConcurrency: 4,
	}
	if exitHooks {
		// the order host.go registers them in
		shutdown.BeforeExit(func() { state.CloseDB() })
		shutdown.BeforeExit(func() { vman.CloseDB() })
		shutdown.BeforeExit(func() { sman.CloseDB() })
		shutdown.BeforeExit(func() { h.Close() })
	}
	if err := h.OpenDBs(); err != nil {
		tb.Fatal(err)
	}
	return h
}

func hostStatusOK(h *Host) error {
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := c.Get("http://" + h.listener.Addr().String() + "/host/status")
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// assertHostWorks: the API answers, jobs are accepted and the volume
// database can be locked, each within a bound.
func assertHostWorks(t *testing.T, h *Host, when string) {
	t.Helper()
	if err := hostStatusOK(h); err != nil {
		t.Fatalf("%s: GET /host/status: %s", when, err)
	}
	if err := h.state.AcquireForRequest(); err != nil {
		t.Fatalf("%s: AcquireForRequest: %s", when, err)
	}
	h.state.Release()
	locked := make(chan error, 1)
	go func() { locked <- h.vman.LockDB() }()
	select {
	case err := <-locked:
		if err != nil {
			t.Fatalf("%s: LockDB: %s", when, err)
		}
		h.vman.UnlockDB()
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: the volume database lock is still held", when)
	}
}

func closeFullHost(t *testing.T, h *Host) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		h.Close()
		h.state.CloseDB()
		h.sman.CloseDB()
		h.vman.CloseDB()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("closing the host hung")
	}
}

// A child that cannot be started, and a child that starts but never
// resumes, both leave this daemon serving, taking jobs and with its volume
// database unlocked, as often as it happens.
func TestUpdateFailureLeavesHostWorking(t *testing.T) {
	h := fullUpdateHost(t, t.TempDir(), false)
	h.ServeHTTP()
	assertHostWorks(t, h, "before any update")
	for i := 0; i < 3; i++ {
		if err := h.Update(&host.Command{Path: "/bin/true"}); err == nil {
			t.Fatal("an update whose child exits at once returned nil")
		}
		assertHostWorks(t, h, fmt.Sprintf("after failed resume %d", i+1))
		if err := h.state.AddJob(&host.Job{ID: fmt.Sprintf("job-%d", i)}); err != nil {
			t.Fatalf("AddJob after failed resume %d: %s", i+1, err)
		}
	}
	if err := h.Update(&host.Command{Path: "/no/such/binary"}); err == nil {
		t.Fatal("an update whose child cannot be started returned nil")
	}
	assertHostWorks(t, h, "after exec failure")
	closeFullHost(t, h)
}

// A child that speaks the resume protocol takes over: Update returns nil
// with the listener and all three databases closed, which is what the old
// daemon then exits on.
func TestUpdateSuccessClosesEverything(t *testing.T) {
	h := fullUpdateHost(t, t.TempDir(), false)
	h.ServeHTTP()
	addr := h.listener.Addr().String()
	cmd := &host.Command{Path: "/bin/bash", Args: []string{"-c", `head -c 1 <&4 >/dev/null; printf '\x01' >&4; sleep 1`}}
	done := make(chan error, 1)
	go func() { done <- h.Update(cmd) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Update: %s", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Update hung (a database closed while its own lock was held?)")
	}
	if cmd.PID == 0 {
		t.Fatal("the child's PID was not recorded")
	}
	if err := h.state.AcquireForRequest(); err != ErrDBClosed {
		t.Fatalf("AcquireForRequest after a successful update = %v, want ErrDBClosed", err)
	}
	if err := h.vman.LockDB(); err == nil {
		h.vman.UnlockDB()
		t.Fatal("the volume database is still open after a successful update")
	}
	// The child still holds its copy of the socket for a second, so a
	// connection is accepted by the kernel; this process no longer
	// answers it.
	c := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}
	if res, err := c.Get("http://" + addr + "/host/status"); err == nil {
		res.Body.Close()
		t.Fatalf("the old daemon still answers after handing over: %d", res.StatusCode)
	}
}

// A release command that is stopped before its container runs did not do its work, and the
// next deploy of the release must run it (EDGE-126). For another job a stop is no crash.
func TestStoppingAReleaseJobThatHasNotStarted(t *testing.T) {
	h, _ := updateTestHost(t)
	h.backend = noContainers{}
	for typ, want := range map[string]int{"release": 143, " Release": 143, "web": 0} {
		id := "j-" + typ
		if err := h.state.AddJob(&host.Job{ID: id, Metadata: map[string]string{host.MetaControllerType: typ}}); err != nil {
			t.Fatal(err)
		}
		if err := h.StopJob(id); err != nil {
			t.Fatal(err)
		}
		job := h.state.GetJob(id)
		if job.ExitStatus == nil || *job.ExitStatus != want {
			t.Errorf("%q: status %s, exit %v, want %d", typ, job.Status, job.ExitStatus, want)
		}
	}
}

type noContainers struct{ Backend }

func (noContainers) JobExists(string) bool { return false }

// A refused stop does not mark the job with its reason, and a stop on a
// closed database is a retryable 503, not a panic, with a reason too.
func TestStopJobWithReasonWhenRefused(t *testing.T) {
	h, _ := updateTestHost(t)
	if err := h.state.AddJob(&host.Job{ID: "j1"}); err != nil {
		t.Fatal(err)
	}
	if err := h.state.DrainDB(0); err != nil {
		t.Fatal(err)
	}
	err := h.StopJobWithReason("j1", "scale-down")
	if !isRetryable503(err) {
		t.Fatalf("stop while draining = %v, want a retryable 503", err)
	}
	h.state.ResumeDB()
	if got := h.state.GetJob("j1").Job.Metadata[host.MetaControllerStopReason]; got != "" {
		t.Fatalf("the refused stop left reason %q on the job", got)
	}
	if err := h.state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("stop with a reason on a closed database panicked: %v", r)
			}
		}()
		err = h.StopJobWithReason("j1", "scale-down")
	}()
	if !isRetryable503(err) {
		t.Fatalf("stop on a closed database = %v, want a retryable 503", err)
	}
	if err := h.state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	// a stop that goes ahead still records it
	if err := h.StopJobWithReason("j1", "scale-down"); err != nil {
		t.Fatal(err)
	}
	if got := h.state.GetJob("j1").Job.Metadata[host.MetaControllerStopReason]; got != "scale-down" {
		t.Fatalf("an accepted stop recorded reason %q", got)
	}
}

func isRetryable503(err error) bool {
	var e interface{ Error() string }
	if !errors.As(err, &e) {
		return false
	}
	return strings.Contains(fmt.Sprintf("%#v", err), "service_unavailable") && strings.Contains(fmt.Sprintf("%#v", err), "Retry:true")
}

// badCloseListener fails Close, as a listener that something else closed
// does.
type badCloseListener struct{ *net.TCPListener }

func (b badCloseListener) Close() error {
	b.TCPListener.Close()
	return errors.New("injected close error")
}

// runUpdateExitScenario runs TestUpdateExitHelper in a subprocess, which
// exits through pkg/shutdown as the daemon does.
func runUpdateExitScenario(t *testing.T, scenario string, wait time.Duration) (out string, hung bool, err error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestUpdateExitHelper$")
	cmd.Env = append(os.Environ(), "UPDATE_EXIT_SCENARIO="+scenario, "UPDATE_EXIT_DIR="+t.TempDir())
	f, ferr := os.CreateTemp(t.TempDir(), "out")
	if ferr != nil {
		t.Fatal(ferr)
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(wait):
		hung = true
		cmd.Process.Kill()
		<-done
	}
	b, _ := os.ReadFile(f.Name())
	return string(b), hung, err
}

func TestUpdateExitHelper(t *testing.T) {
	scenario := os.Getenv("UPDATE_EXIT_SCENARIO")
	if scenario == "" {
		t.Skip("helper for the update exit tests")
	}
	h := fullUpdateHost(t, os.Getenv("UPDATE_EXIT_DIR"), true)
	switch {
	case scenario == "listener-close-fails":
		h.listener = badCloseListener{h.listener.(*net.TCPListener)}
		go http.Serve(h.listener, http.NotFoundHandler())
		h.Update(&host.Command{Path: "/bin/sleep", Args: []string{"60"}})
		fmt.Println("Update returned although the listener could not be closed")
		os.Exit(0)
	case strings.HasPrefix(scenario, "sigterm-"):
		var us int
		fmt.Sscanf(scenario, "sigterm-%d", &us)
		go http.Serve(h.listener, http.NotFoundHandler())
		time.Sleep(20 * time.Millisecond)
		go func() {
			time.Sleep(time.Duration(us) * time.Microsecond)
			syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		h.Update(&host.Command{Path: "/bin/sleep", Args: []string{"60"}})
		select {}
	}
}

// When the listener cannot be closed the daemon exits with a failure status
// (so a service manager starts a fresh one). It used to hang for ever in
// its exit handlers, which close the volume database the update had locked.
func TestUpdateExitsWhenListenerCloseFails(t *testing.T) {
	out, hung, err := runUpdateExitScenario(t, "listener-close-fails", 30*time.Second)
	if hung {
		t.Fatalf("the daemon did not exit:\n%s", out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1:\n%s", err, out)
	}
	if !strings.Contains(out, "error closing HTTP listener for update") {
		t.Fatalf("the exit does not say why:\n%s", out)
	}
}

// SIGTERM during an update (systemctl stop) ends the daemon. The exit
// handlers and the update both want the listener and the volume database;
// neither may wait for the other for ever.
func TestUpdateSurvivesSIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("starts 24 subprocesses")
	}
	hangs := 0
	for i := 0; i < 24; i++ {
		out, hung, _ := runUpdateExitScenario(t, fmt.Sprintf("sigterm-%d", i*250), 15*time.Second)
		if hung {
			hangs++
			if hangs == 1 {
				t.Logf("first hang, SIGTERM %dus after the update began:\n%s", i*250, out)
			}
		}
	}
	if hangs > 0 {
		t.Fatalf("%d of 24 daemons did not exit on SIGTERM during an update", hangs)
	}
}
