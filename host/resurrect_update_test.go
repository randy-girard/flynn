package main

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	host "github.com/randy-girard/flynn/host/types"
)

// stepRunBackend starts a job when the test says so, with that answer.
type stepRunBackend struct {
	MockBackend
	started chan string
	answer  chan error
}

func (b *stepRunBackend) Run(job *host.Job, _ *RunConfig, _ *RateLimitBucket) error {
	b.started <- job.ID
	return <-b.answer
}

// resurrecting is a state that starts its one persistent job again.
func resurrecting(t *testing.T) (*State, *stepRunBackend, chan struct{}) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host-state-db")
	state := NewState("devnode2", path)
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	if err := state.AddJob(&host.Job{ID: "devnode2-old"}); err != nil {
		t.Fatal(err)
	}
	if err := state.SetPersistentSlot("discoverd", "devnode2-old"); err != nil {
		t.Fatal(err)
	}
	if err := state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	state = NewState("devnode2", path)
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	b := &stepRunBackend{started: make(chan string), answer: make(chan error)}
	resurrect, err := state.Restore(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); resurrect() }()
	return state, b, done
}

func nextStart(t *testing.T, b *stepRunBackend) string {
	t.Helper()
	select {
	case id := <-b.started:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("the job was not started")
		return ""
	}
}

// CORE-70: a host update closed the database while a job of the last boot was being
// started, and the next attempt ended flynn-host.
func TestAHostUpdateWaitsForAJobOfTheLastBoot(t *testing.T) {
	state, b, done := resurrecting(t)
	defer state.CloseDB()
	nextStart(t, b)
	if err := state.DrainDB(50 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "1 user") {
		t.Fatalf("an update while the job starts: %v, want a timeout naming 1 user", err)
	}
	state.ResumeDB()
	b.answer <- nil
	<-done
	if err := state.DrainDB(time.Second); err != nil {
		t.Fatalf("an update after the start: %v", err)
	}
}

func TestAJobOfTheLastBootStartsAfterAFailedUpdate(t *testing.T) {
	state, b, done := resurrecting(t)
	first := nextStart(t, b)
	b.answer <- errors.New("mounting root overlay: no such file or directory")

	// Between two attempts the update gets the database.
	if err := state.DrainDB(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-b.started:
		t.Fatalf("%s was started without a database", id)
	case <-done:
		t.Fatal("the job was given up; only an update that goes ahead starts it")
	case <-time.After(3 * resurrectRetryWait):
	}
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer state.CloseDB()
	if second := nextStart(t, b); second == first || state.GetJob(second) == nil {
		t.Errorf("the second attempt is %s", second)
	}
	b.answer <- nil
	<-done
}

// What does not hold the database gets an answer when it is closed.
func TestAClosedStateDatabaseIsNoPanic(t *testing.T) {
	state := NewState("devnode2", filepath.Join(t.TempDir(), "host-state-db"))
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	if err := state.AddJob(&host.Job{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	state.SetContainerIP("a", net.IPv4(100, 100, 1, 2))
	if err := state.CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := state.PersistBackendGlobalState([]byte("{}")); err != ErrDBClosed {
		t.Errorf("global state: %v", err)
	}
	if state.GetJob("a") == nil || state.GetJob("b") != nil {
		t.Error("the wrong jobs")
	}
	if got := state.ListWebhooks(); len(got) != 0 {
		t.Errorf("webhooks %v", got)
	}
}
