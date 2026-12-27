package deployment

import (
	"errors"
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
// is deployed.
var (
	claimRefreshEvery  = 5 * time.Second
	claimTakeoverAfter = data.DeploymentClaimTimeout
)

// errDeploymentClaimed is returned to que, which tries the job again later.
var errDeploymentClaimed = errors.New("another worker runs this deployment")

type claim struct {
	store      deploymentStore
	log        log15.Logger
	deployment string
	worker     string
	done       chan struct{}
	// stop is closed when the worker must stop, or when the claim is lost.
	stop chan struct{}
}

// claim returns errDeploymentClaimed when another worker has the deployment.
func (c *context) claim(log log15.Logger, deploymentID string, stop chan struct{}) (*claim, error) {
	cl := &claim{c.store, log, deploymentID, random.UUID(), make(chan struct{}), make(chan struct{})}
	ok, err := c.store.Claim(deploymentID, cl.worker)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errDeploymentClaimed
	}
	go cl.keep(stop)
	return cl, nil
}

func (c *claim) keep(stop chan struct{}) {
	refresh := time.NewTicker(claimRefreshEvery)
	defer refresh.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-stop:
			close(c.stop)
			return
		case <-refresh.C:
			if c.lost() {
				close(c.stop)
				return
			}
		}
	}
}

// lost is whether another worker has the claim now.
func (c *claim) lost() bool {
	ok, err := c.store.KeepClaim(c.deployment, c.worker)
	if err != nil {
		c.log.Error("error refreshing the claim of the deployment", "err", err)
		return false
	}
	if !ok {
		c.log.Warn("another worker runs this deployment now, stopping")
	}
	return !ok
}

func (c *claim) release() {
	close(c.done)
	if err := c.store.ReleaseClaim(c.deployment, c.worker); err != nil {
		c.log.Error("error giving back the claim of the deployment", "err", err)
	}
}
