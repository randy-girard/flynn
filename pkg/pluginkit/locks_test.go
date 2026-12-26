package pluginkit_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

const (
	lockService = "demo-plugin-locks"
	jobA, jobB  = "10.1.0.1:3000", "10.1.0.2:3000"
)

func twoJobs() (a, b *pluginkit.Locks, d *pluginkittest.Discoverd) {
	d = &pluginkittest.Discoverd{}
	job := func(addr string) *pluginkit.Locks {
		return pluginkit.NewLocksWith(lockService, d, addr, 50*time.Millisecond, time.Millisecond)
	}
	return job(jobA), job(jobB), d
}

func acquire(t *testing.T, l *pluginkit.Locks, resource string) *pluginkit.Lock {
	t.Helper()
	k, err := l.Acquire(resource)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestLockExcludesOtherJobsAndThisOne(t *testing.T) {
	a, b, _ := twoJobs()
	k := acquire(t, a, "db-one")
	for name, l := range map[string]*pluginkit.Locks{"same job": a, "other job": b} {
		if _, err := l.Acquire("db-one"); !errors.Is(err, pluginkit.ErrLocked) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The refused job left nothing behind, and the names do not mix.
	defer acquire(t, a, "db-on-e").Release()
	defer acquire(t, b, "db-two").Release()
	if held, err := b.Held(); err != nil || len(held) != 3 || !held["db-one"] || !held["db-on-e"] || !held["db-two"] {
		t.Fatalf("held %v %v", held, err)
	}
	if err := k.Check(); err != nil {
		t.Fatal(err)
	}
	k.Release()
	k.Release()
	acquire(t, b, "db-one").Release()
}

func TestLockIsNeverHeldTwice(t *testing.T) {
	a, b, _ := twoJobs()
	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		var got [2]*pluginkit.Lock
		for n, l := range []*pluginkit.Locks{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); got[n], _ = l.Acquire("db") }()
		}
		wg.Wait()
		if got[0] != nil && got[1] != nil {
			t.Fatal("both jobs hold the lock")
		}
		for _, k := range got {
			if k != nil {
				k.Release()
			}
		}
	}
	acquire(t, a, "db").Release()
}

// A job out of contact with discoverd goes on with its work.
func TestLockHolderFindsOutThatItLostTheLock(t *testing.T) {
	a, b, d := twoJobs()
	k := acquire(t, a, "db")
	back := d.Expire(lockService, jobA)
	other := acquire(t, b, "db")
	back()
	if err := k.Check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("another job holds it: %v", err)
	}
	if err := other.Check(); err != nil {
		t.Fatalf("the new holder: %v", err)
	}
	// The other job has come and gone: the resource is not as this job left it.
	other.Release()
	if err := k.Check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("after the other job: %v", err)
	}
	k.Release()

	// Nobody took it: this job cannot know that.
	k = acquire(t, a, "db")
	d.Expire(lockService, jobA)
	if err := k.Check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("expired: %v", err)
	}
	// It is not free before this job has stopped its work.
	if _, err := b.Acquire("db"); !errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("before the release: %v", err)
	}
	k.Release()
	acquire(t, b, "db").Release()
}

func TestLockFailsClosedWithoutDiscoverd(t *testing.T) {
	a, _, d := twoJobs()
	k := acquire(t, a, "db")
	d.SetDown(true)
	if err := k.Check(); err == nil || errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("check %v", err)
	}
	if _, err := a.Acquire("other"); err == nil || errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("acquire %v", err)
	}
	if _, err := a.Held(); err == nil {
		t.Fatal("held without discoverd")
	}
	// One failed answer is not the end of the work.
	time.AfterFunc(10*time.Millisecond, func() { d.SetDown(false) })
	if err := k.Check(); err != nil {
		t.Fatal(err)
	}
	acquire(t, a, "other").Release()
}

// The discoverd server on this job's host can be behind, or cut off from the
// others, and then still shows the registration that expired.
func TestLockCheckDoesNotTrustAStaleServer(t *testing.T) {
	a, b, d := twoJobs()
	k := acquire(t, a, "db")
	stale, err := d.Instances(lockService)
	if err != nil {
		t.Fatal(err)
	}
	d.Expire(lockService, jobA)
	acquire(t, b, "db")
	d.Lag(2, stale...)
	if err := k.Check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("the server caught up: %v", err)
	}
	d.Lag(1<<30, stale...)
	if err := k.Check(); err == nil {
		t.Fatal("the server did not catch up")
	}
}

// Each check waits for its own write, so a second one must not replace it.
func TestLockChecksAtTheSameTime(t *testing.T) {
	a, _, d := twoJobs()
	k := acquire(t, a, "db")
	defer k.Release()
	second := make(chan error, 1)
	var once sync.Once
	d.OnCall = func(string) {
		once.Do(func() {
			go func() { second <- k.Check() }()
			time.Sleep(10 * time.Millisecond)
		})
	}
	if err := k.Check(); err != nil {
		t.Error(err)
	}
	if err := <-second; err != nil {
		t.Error(err)
	}
}

// The registration goes first. A new one of this job would get the old index,
// and then vanish with the old one.
func TestLockIsHeldUntilItsRegistrationIsGone(t *testing.T) {
	a, _, d := twoJobs()
	k := acquire(t, a, "db")
	var err error
	d.OnCall = func(string) {
		d.OnCall = nil
		_, err = a.Acquire("db")
	}
	k.Release()
	if !errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("err %v", err)
	}
	acquire(t, a, "db").Release()
}

// Another job must not get in between the end of the registration and the end
// of the lock in this process, and Held names both.
func TestLockReleaseWithoutDiscoverd(t *testing.T) {
	a, b, d := twoJobs()
	k := acquire(t, a, "db")
	d.Lag(1)
	if held, err := a.Held(); err != nil || !held["db"] {
		t.Fatalf("this job's own lock on a server that lags: %v %v", held, err)
	}
	d.SetDown(true)
	k.Release()
	d.SetDown(false)
	if _, err := b.Acquire("db"); !errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("the registration still stands: %v", err)
	}
	d.Expire(lockService, jobA)()
	acquire(t, b, "db").Release()
}

// A discoverd server that lags shows neither this registration nor older ones.
func TestLockWaitsForAServerThatLags(t *testing.T) {
	a, b, d := twoJobs()
	k := acquire(t, a, "db")
	d.Lag(3)
	if err := k.Check(); err != nil {
		t.Fatalf("check: %v", err)
	}
	defer k.Release()
	old := &discoverd.Instance{Addr: jobB, Index: 1, Meta: map[string]string{"FLYNN_LOCK_RESOURCE": "db", "FLYNN_LOCK_TOKEN": "of an earlier lock"}}
	d.Lag(3, old)
	if _, err := b.Acquire("db"); !errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("err %v", err)
	}
	d.Lag(1 << 30)
	if _, err := b.Acquire("db2"); err == nil || errors.Is(err, pluginkit.ErrLocked) {
		t.Fatalf("a registration that never shows: %v", err)
	}
	d.Lag(0)
	acquire(t, b, "db2").Release()
}

func TestAcquireAllTakesAllOrNone(t *testing.T) {
	a, b, d := twoJobs()
	k := acquire(t, b, "new")
	if _, _, err := a.AcquireAll("old", "new"); !errors.Is(err, pluginkit.ErrLocked) || !strings.Contains(err.Error(), "new") {
		t.Fatalf("one is taken: %v", err)
	}
	k.Release()
	check, release, err := a.AcquireAll("old", "new", "old", "")
	if err != nil {
		t.Fatal(err)
	}
	if held, err := b.Held(); err != nil || len(held) != 2 || !held["old"] || !held["new"] {
		t.Fatalf("held %v %v", held, err)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	d.Expire(lockService, jobA)
	if err := check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("after both expired: %v", err)
	}
	release()
	release()
	check, release, err = b.AcquireAll("new")
	if err != nil || check() != nil {
		t.Fatal(err)
	}
	release()
	if held, err := a.Held(); err != nil || len(held) != 0 {
		t.Fatalf("held %v %v", held, err)
	}
}
