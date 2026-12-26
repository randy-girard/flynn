package tenantbackup_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// NEW-129: a promote leaves two resources on one instance. A backup of the one
// during a restore of the other would catalogue half-restored data.
func TestRestoreLocksEveryResourceOfTheInstance(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	dump := &lockDump{}
	in := lockInput(st, dump)
	got, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	other := lockInput(st, &lockDump{})
	other.Target.ResourceID = "res-0"
	in.Target.Siblings = []string{"res-2", "res-0"}
	during := 0
	dump.during = func() {
		during++
		if _, err := RunBackup(context.Background(), other); !errors.Is(err, ErrBusy) {
			t.Errorf("backup of the other resource during the restore: %v", err)
		}
	}
	if err := RunRestore(context.Background(), in, got.Timestamp); err != nil || during != 1 {
		t.Fatalf("restore %v, ran %d times", err, during)
	}
	if _, err := RunBackup(context.Background(), other); err != nil {
		t.Errorf("backup of the other resource after the restore: %v", err)
	}

	// The other way round, and what the restore locked first is free again.
	if ok, err := st.BeginRestore("res-2", "someone", time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	during = 0
	if err := RunRestore(context.Background(), in, got.Timestamp); !errors.Is(err, ErrBusy) || during != 0 {
		t.Errorf("restore while the other resource is busy: %v, ran %d times", err, during)
	}
	for _, id := range []string{"res-1", "res-0"} {
		if ok, err := st.BeginRestore(id, "next", time.Now()); err != nil || !ok {
			t.Errorf("%s is still locked: %v %v", id, ok, err)
		}
	}
}

// lockStatus records who refreshed a restore lock, and loses the answers of
// BeginRestore for lost.
type lockStatus struct {
	*tenantbackuptest.Status
	lost  string
	hangs string
	mu    sync.Mutex
	beats map[string]int
	hung  chan struct{}
}

func (s *lockStatus) BeginRestore(id, token string, now time.Time) (bool, error) {
	ok, err := s.Status.BeginRestore(id, token, now)
	if id == s.lost {
		return false, errors.New("the connection was closed")
	}
	return ok, err
}

func (s *lockStatus) HeartbeatRestore(id, token string, now time.Time) error {
	if id == s.hangs {
		<-s.hung
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beats[id]++
	return s.Status.HeartbeatRestore(id, token, now)
}

func (s *lockStatus) count(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beats[id]
}

// A lock that nobody refreshes is free for others after two minutes. One
// request that hangs must not keep the other locks from their refresh.
func TestRestoreRefreshesEveryLock(t *testing.T) {
	SetLockTimes(t, 5*time.Millisecond, time.Minute)
	for _, hangs := range []string{"", "res-0", "res-1", "res-2"} {
		st := &lockStatus{Status: tenantbackuptest.NewStatus(), hangs: hangs, beats: map[string]int{}, hung: make(chan struct{})}
		dump := &lockDump{}
		in := lockInput(st, dump)
		got, err := RunBackup(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		in.Target.Siblings = []string{"res-2", "res-0"}
		dump.during = func() {
			defer close(st.hung)
			for _, id := range []string{"res-0", "res-1", "res-2"} {
				for end := time.Now().Add(5 * time.Second); id != hangs && st.count(id) < 2; time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Errorf("%q hangs: %s was refreshed %d times", hangs, id, st.count(id))
						break
					}
				}
			}
		}
		if err := RunRestore(context.Background(), in, got.Timestamp); err != nil {
			t.Fatal(err)
		}
	}
}

// When the answer is lost, the controller may have taken the lock.
func TestRestoreFreesALockWhoseAnswerWasLost(t *testing.T) {
	st := &lockStatus{Status: tenantbackuptest.NewStatus(), beats: map[string]int{}}
	in := lockInput(st, &lockDump{})
	got, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Target.Siblings, st.lost = []string{"res-2"}, "res-2"
	if err := RunRestore(context.Background(), in, got.Timestamp); err == nil {
		t.Fatal("restored without the lock")
	}
	for _, id := range []string{"res-1", "res-2"} {
		if ok, err := st.Status.BeginRestore(id, "next", time.Now()); err != nil || !ok {
			t.Errorf("%s is still locked: %v %v", id, ok, err)
		}
	}
}

func TestSiblingsServeTheSameInstance(t *testing.T) {
	list := []*ct.Resource{{ID: "c"}, nil, {ID: "me"}, {ID: "b"}, {ID: "gone"}, {ID: "else"}, {ID: "follower"}, {ID: "none"}}
	broken := errors.New("status 503")
	app := func(res *ct.Resource) (string, error) {
		switch res.ID {
		case "gone":
			return "", fmt.Errorf("read the release: %w", ct.ErrNotFound)
		case "follower":
			return "", ErrFollower
		case "none":
			return "", fmt.Errorf("read the release: %w", NoInstance("it has no instance"))
		case "broken":
			return "", broken
		case "else":
			return "pg-2", nil
		}
		return "pg-1", nil
	}
	got, err := Siblings(list, Target{ResourceID: "me", App: "pg-1"}, app)
	slices.Sort(got)
	if err != nil || strings.Join(got, " ") != "b c" {
		t.Errorf("siblings %v %v", got, err)
	}
	// It may be on this instance, and its backup may start during the restore.
	if got, err := Siblings(append(list, &ct.Resource{ID: "broken"}), Target{ResourceID: "me", App: "pg-1"}, app); !errors.Is(err, broken) || !strings.Contains(err.Error(), "broken") {
		t.Errorf("a resource that cannot be read: %v %v", got, err)
	}
}
