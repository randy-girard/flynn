package deployment

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/worker/types"
	"github.com/randy-girard/flynn/pkg/attempt"
)

// hangingKeep makes the refreshes hang as a query to a primary that is gone does: the first n, or
// all of them when n is 0.
func hangingKeep(t *testing.T, store *fakeDeployStore, n int32) {
	over := make(chan struct{})
	t.Cleanup(func() { close(over) })
	var calls atomic.Int32
	store.onKeep = func() error {
		if c := calls.Add(1); n == 0 || c <= n {
			<-over
			return errors.New("the connection is dead")
		}
		return nil
	}
}

// The stop of the worker did not reach the deployment while the refresh of the claim was waiting
// for the database.
func TestStopComesThroughWhileTheRefreshHangs(t *testing.T) {
	shortClaims(t)
	c, client, store, _ := newOutcomeFixture(false)
	hangingKeep(t, store, 0)
	job := deployQueJob(t)
	client.beforeScale = func(opts ct.ScaleOptions) error {
		time.Sleep(10 * claimRefreshEvery)
		close(job.Stop)
		select {
		case <-opts.Stop:
			return ct.ErrScalingStopped
		case <-time.After(2 * time.Second):
			return errors.New("the stop of the worker did not come through")
		}
	}
	if err := c.HandleDeployment(job); !errors.Is(err, worker.ErrStopped) {
		t.Fatalf("got %v", err)
	}
}

// One query that hangs must not make the claim stale.
func TestClaimStaysFreshWhileOneRefreshHangs(t *testing.T) {
	shortClaims(t)
	c, client, store, ops := newOutcomeFixture(false)
	hangingKeep(t, store, 1)
	c2 := &context{client: client, logger: log15.New(), store: store}
	client.beforeScale = func(ct.ScaleOptions) error {
		time.Sleep(3 * claimTakeoverAfter)
		if err := c2.HandleDeployment(deployQueJob(t)); err != errDeploymentClaimed {
			t.Errorf("the second worker: %v", err)
		}
		return nil
	}
	if err := c.HandleDeployment(deployQueJob(t)); err != nil {
		t.Fatal(err)
	}
	if store.finishCalls != 1 || indexOf(*ops, "set_release:new") < 0 {
		t.Errorf("finish calls %d, ops %v", store.finishCalls, *ops)
	}
}

// It may be the platform Postgres itself that is deployed, so a refresh that fails is not the
// loss of the claim.
func TestFailedRefreshIsNotALostClaim(t *testing.T) {
	shortClaims(t)
	c, client, store, ops := newOutcomeFixture(false)
	var down atomic.Bool
	store.onKeep = func() error {
		if down.Load() {
			return errors.New("the database is away")
		}
		return nil
	}
	client.beforeScale = func(opts ct.ScaleOptions) error {
		down.Store(true)
		defer down.Store(false)
		select {
		case <-opts.Stop:
			t.Error("the worker was told to stop")
		case <-time.After(20 * claimRefreshEvery):
		}
		return nil
	}
	if err := c.HandleDeployment(deployQueJob(t)); err != nil {
		t.Fatal(err)
	}
	if indexOf(*ops, "finish:complete") < 0 {
		t.Errorf("ops %v", *ops)
	}
}

// The database does not say in time whose deployment it is, although all processes have moved. It
// may be the platform Postgres that was deployed. Nothing is rolled back: the next run finishes it.
func TestNoAnswerAboutTheClaimRollsNothingBack(t *testing.T) {
	hangs := func(d time.Duration) error { time.Sleep(d); return nil }
	for what, away := range map[string]func(time.Duration) error{
		"hangs": hangs,
		"fails": func(time.Duration) error { return errors.New("connection refused") },
		// The answer comes late, and the controller is not back yet.
		"hangs, then the controller": hangs,
	} {
		t.Run(what, func(t *testing.T) {
			shortClaims(t)
			shortTransientBudgets(t)
			claimRefreshEvery = time.Hour
			c, client, store, ops := newOutcomeFixture(false)
			back := time.Now()
			store.onKeep = func() error {
				if d := time.Until(back); d > 0 {
					return away(d)
				}
				return nil
			}
			client.beforeScale = func(ct.ScaleOptions) error {
				store.mu.Lock()
				defer store.mu.Unlock()
				back = time.Now().Add(apiRetryBudget * 4 / 3)
				if what == "hangs, then the controller" {
					controllerBack := back
					back = time.Now().Add(apiRetryBudget / 2)
					client.onSetRelease = func() error {
						if time.Now().Before(controllerBack) {
							return errors.New("connection refused")
						}
						return nil
					}
				}
				return nil
			}
			job := deployQueJob(t)
			job.ErrorCount = 7
			err := c.HandleDeployment(job)
			if err == nil {
				t.Error("it returned nil, so que drops the job")
			}
			if job.ErrorCount != 1 {
				t.Errorf("que counts %d errors and waits long for the next run", job.ErrorCount)
			}
			if indexOf(*ops, "mark:rolling_back") >= 0 || indexOf(*ops, "restore:old") >= 0 || store.finishCalls != 0 {
				t.Fatalf("got %v, ops %v", err, *ops)
			}
			time.Sleep(time.Until(back))
			client.onSetRelease = nil
			if err := c.HandleDeployment(deployQueJob(t)); err != nil {
				t.Fatal(err)
			}
			if indexOf(*ops, "set_release:new") < 0 || indexOf(*ops, "finish:complete") < 0 {
				t.Errorf("the next run: ops %v", *ops)
			}
			if n := client.formations["new"].Processes["web"]; n != 2 {
				t.Errorf("web=%d after the next run, want 2", n)
			}
		})
	}
}

// A deploy failed, and the database does not say whose deployment it is. Another worker may have
// it, so this one neither rolls it back nor finishes it.
func TestFailedDeployWithoutAnAnswerAboutTheClaim(t *testing.T) {
	shortClaims(t)
	claimRefreshEvery = time.Hour
	defer func(s attempt.Strategy) { doneAttempts = s }(doneAttempts)
	doneAttempts = attempt.Strategy{Total: 50 * time.Millisecond, Delay: 5 * time.Millisecond}
	c, _, store, ops := newOutcomeFixture(true)
	store.onKeep = func() error { return errors.New("connection refused") }
	if err := c.HandleDeployment(deployQueJob(t)); !errors.Is(err, errNoClaimAnswer) {
		t.Errorf("got %v", err)
	}
	if indexOf(*ops, "mark:rolling_back") >= 0 || indexOf(*ops, "restore:old") >= 0 || store.finishCalls != 0 {
		t.Errorf("ops %v", *ops)
	}
}

// The deploy is done, and only the last look at the claim fails: it is asked again, so that the
// deployment does not run a second time.
func TestLastLookAtTheClaimIsRepeated(t *testing.T) {
	shortClaims(t)
	claimRefreshEvery = time.Hour
	c, client, store, ops := newOutcomeFixture(false)
	client.onSetRelease = func() error {
		var failed atomic.Bool
		store.mu.Lock()
		defer store.mu.Unlock()
		store.onKeep = func() error {
			if failed.CompareAndSwap(false, true) {
				return errors.New("the database is away")
			}
			return nil
		}
		return nil
	}
	if err := c.HandleDeployment(deployQueJob(t)); err != nil {
		t.Fatal(err)
	}
	if indexOf(*ops, "finish:complete") < 0 {
		t.Errorf("ops %v", *ops)
	}
}

// The controller is slow to take the new app release, and meanwhile another worker takes the
// deployment. This one stops at once and does not write the release after the other one.
func TestClaimLostWhileTheAppReleaseIsSet(t *testing.T) {
	shortClaims(t)
	defer func(d time.Duration) { apiRetryBackoff = d }(apiRetryBackoff)
	apiRetryBackoff = 10 * time.Second
	c, client, store, ops := newOutcomeFixture(false)
	client.onSetRelease = func() error {
		client.onSetRelease = nil
		store.stealClaim(time.Now())
		return errors.New("connection refused")
	}
	start := time.Now()
	if err := c.HandleDeployment(deployQueJob(t)); err != errDeploymentClaimed && !errors.Is(err, worker.ErrStopped) {
		t.Errorf("got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it went on for %s", d)
	}
	if indexOf(*ops, "set_release:new") >= 0 || store.finishCalls != 0 {
		t.Errorf("ops %v", *ops)
	}
}

// que waits longer after each error, up to 10 minutes after the fifth. A refusal is no error of
// the job: the worker that has the deployment can be gone 30 seconds later.
func TestRefusedJobIsTriedAgainSoon(t *testing.T) {
	c, _, store, _ := newOutcomeFixture(false)
	store.stealClaim(time.Now())
	job := deployQueJob(t)
	job.ErrorCount = 7
	if err := c.HandleDeployment(job); err != errDeploymentClaimed {
		t.Fatalf("got %v", err)
	}
	n := int(job.ErrorCount) + 1 // see que's Job.Error
	if wait := time.Duration(n*n*n*n+3) * time.Second; wait > claimTakeoverAfter {
		t.Fatalf("que waits %s, longer than a claim lasts", wait)
	}
}
