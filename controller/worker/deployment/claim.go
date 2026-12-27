package deployment

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/random"
)

// que gives a job to another worker when the platform Postgres was away for about 10 s, also
// while the first worker is still scaling (EDGE-78). So a worker claims the deployment too, and
// refreshes the claim while it works. A claim that is older than claimTakeoverAfter belongs to a
// worker that is gone.
//
// A worker that cannot reach the database goes on: it may be the platform Postgres itself that
// is deployed. Only before the last step, the new app release, it needs an answer. Without one it
// leaves the deployment as it is, and the next run finishes it. It never rolls back for that.
var (
	claimRefreshEvery  = 5 * time.Second
	claimTakeoverAfter = data.DeploymentClaimTimeout
	// claimAnswerWithin is how long a refresh waits. A query to a primary that is gone hangs for
	// 30 s and more.
	claimAnswerWithin = 3 * time.Second
)

// errDeploymentClaimed is returned to que, which tries the job again later.
var errDeploymentClaimed = errors.New("another worker runs this deployment")

var errNoClaimAnswer = errors.New("no answer from the database about the claim of the deployment")

type claim struct {
	store      deploymentStore
	log        log15.Logger
	deployment string
	worker     string
	again      bool // a worker had the deployment before
	done       chan struct{}
	// stop is closed when the worker must stop, or when the claim is lost.
	stop chan struct{}
	// lost is closed when another worker has the claim.
	lost     chan struct{}
	lostOnce sync.Once
	// asking has room for the refreshes that can wait for the database at the same time: one can
	// hang while the next one gets through.
	asking        chan struct{}
	every, within time.Duration
}

// claim returns errDeploymentClaimed when another worker has the deployment.
func (c *context) claim(log log15.Logger, deploymentID string, stop chan struct{}) (*claim, error) {
	cl := &claim{
		store:      c.store,
		log:        log,
		deployment: deploymentID,
		worker:     random.UUID(),
		done:       make(chan struct{}),
		stop:       make(chan struct{}),
		lost:       make(chan struct{}),
		asking:     make(chan struct{}, 2),
		every:      claimRefreshEvery,
		within:     claimAnswerWithin,
	}
	ok, again, err := c.store.Claim(deploymentID, cl.worker)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errDeploymentClaimed
	}
	cl.again = again
	go cl.refresh()
	go cl.passStop(stop)
	return cl, nil
}

// passStop does not touch the database, so the stop always comes through.
func (c *claim) passStop(stop chan struct{}) {
	select {
	case <-c.done:
		return
	case <-stop:
	case <-c.lost:
	}
	close(c.stop)
}

func (c *claim) refresh() {
	tick := time.NewTicker(c.every)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-c.lost:
			return
		case <-tick.C:
			if err := c.check(); err != nil && err != errDeploymentClaimed {
				c.log.Error("error refreshing the claim of the deployment", "err", err)
			}
		}
	}
}

// check refreshes the claim. It returns errDeploymentClaimed when another worker has it, and
// errNoClaimAnswer when the database does not say so, or not in time.
func (c *claim) check() error {
	select {
	case c.asking <- struct{}{}:
	default:
		return errNoClaimAnswer
	}
	answer := make(chan error, 1)
	go func() {
		defer func() { <-c.asking }()
		ok, err := c.store.KeepClaim(c.deployment, c.worker)
		if err != nil {
			err = fmt.Errorf("%w: %v", errNoClaimAnswer, err)
		} else if !ok {
			err = errDeploymentClaimed
			c.lostOnce.Do(func() { // also when nobody waits for the answer any more
				close(c.lost)
				select {
				case <-c.done: // given back
				default:
					c.log.Warn("another worker runs this deployment now, stopping")
				}
			})
		}
		answer <- err
	}()
	select {
	case err := <-answer:
		return err
	case <-time.After(c.within):
		return errNoClaimAnswer
	}
}

// checkForSure is check for a step that must not come after another worker's: it asks until the
// database answers.
func (c *claim) checkForSure() error {
	var claimed bool
	err := doneAttempts.Run(func() error {
		err := c.check()
		if claimed = err == errDeploymentClaimed; claimed {
			return nil
		}
		return err
	})
	if claimed {
		return errDeploymentClaimed
	}
	return err
}

func (c *claim) release() {
	close(c.done)
	if err := c.store.ReleaseClaim(c.deployment, c.worker); err != nil {
		c.log.Error("error giving back the claim of the deployment", "err", err)
	}
}
