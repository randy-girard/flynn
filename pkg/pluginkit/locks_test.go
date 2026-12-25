package pluginkit_test

import (
	"errors"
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
	if err := k.Check(); !errors.Is(err, pluginkit.ErrLockLost) {
		t.Fatalf("expired: %v", err)
	}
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
	acquire(t, a, "db").Release()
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
