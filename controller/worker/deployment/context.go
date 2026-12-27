package deployment

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/flynn/que-go"
	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/postgres"
)

type context struct {
	client controller.Client
	logger log15.Logger
	store  deploymentStore
}

func JobHandler(db *postgres.DB, client controller.Client, logger log15.Logger) func(*que.Job) error {
	return (&context{client: client, logger: logger, store: &pgDeploymentStore{db}}).HandleDeployment
}

// errRollbackInProgress is returned to que when another worker has started
// rolling the deployment back: the job stays queued and is retried later,
// when the deployment is finished (or the rollback is taken over).
var errRollbackInProgress = errors.New("another worker is rolling this deployment back")

// rollbackTakeoverAfter is how old a rollback marker must be before a worker
// that claims the job assumes the worker that wrote it is gone and rolls the
// deployment back itself. A rollback takes at most a few minutes (the
// restore wait, 30 s of delete retries, the sirenia waits of up to 2 min,
// 60 s to write the outcome).
const rollbackTakeoverAfter = 10 * time.Minute

// HandleDeployment runs a deployment job. The deployment's outcome and its
// finished_at are written together, last (EDGE-75): after the rollback of a
// failed deploy, and after SetAppRelease of a successful one. A reader that
// sees finished_at therefore sees status complete or failed, and the app's
// next queued deployment starts only once the rollback is done.
//
// Before rolling back, the worker records that it is doing so. que's lock is
// a Postgres session lock: when the platform Postgres primary moves, another
// worker can claim the same job while this one is still rolling back. That
// claim finds the marker and does not run Perform again. While this worker is in Perform,
// its claim of the deployment keeps the others away (EDGE-78). A rollback that has begun
// goes on without the claim.
func (c *context) HandleDeployment(job *que.Job) (e error) {
	log := c.logger.New("fn", "HandleDeployment")
	log.Info("handling deployment", "job_id", job.ID, "error_count", job.ErrorCount)
	defer func() {
		// que waits for (ErrorCount+1)^4+3 seconds, over 10 minutes after the fifth error. The
		// other worker can be gone long before that, and the database be back, so the job is
		// tried again after 19.
		if e == errDeploymentClaimed || e == errRollbackInProgress || errors.Is(e, errNoClaimAnswer) || errors.Is(e, errNextNotStarted) {
			job.ErrorCount = 1
		}
	}()

	var args ct.DeployID
	if err := json.Unmarshal(job.Args, &args); err != nil {
		log.Error("error unmarshaling job", "err", err)
		return err
	}

	log.Info("getting deployment record", "deployment_id", args.ID)
	deployment, err := c.client.GetDeployment(args.ID)
	if err == controller.ErrNotFound {
		log.Error("deployment record not found, dropping the job", "deployment_id", args.ID)
		return nil
	}
	if err != nil {
		// Nothing has been done yet: let que retry. (This used to set
		// finished_at with no outcome; a deployment no worker can read
		// is finished by the stale-deploy repair, deployment_stale.go.)
		log.Error("error getting deployment record", "deployment_id", args.ID, "err", err)
		return err
	}
	if deployment.FinishedAt != nil {
		// The worker that finished it perhaps could not start the next one.
		log.Info("deployment already finished, starting the next queued one")
		return c.startNextQueued(log, deployment.AppID)
	}

	log = log.New(
		"deployment_id", deployment.ID,
		"app_id", deployment.AppID,
		"strategy", deployment.Strategy,
	)

	claim, err := c.claim(log, deployment.ID, job.Stop)
	if err != nil {
		log.Error("not running the deployment", "err", err)
		return err
	}
	defer claim.release()

	startedAt, startErr, rollingBack, err := c.store.RollbackStarted(deployment.ID)
	if err != nil {
		log.Error("error reading the deployment's rollback marker", "err", err)
		return err
	}
	if rollingBack {
		return c.resumeRollback(log, deployment, startedAt, startErr, job.Stop)
	}

	// Buffer job events so a hung event_insert (postgres primary restart
	// during a sirenia deploy) cannot stall Perform on an unbuffered send.
	events := make(chan ct.DeploymentEvent, 32)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		log.Info("watching deployment events")
		for ev := range events {
			log.Info("received deployment event", "status", ev.Status, "type", ev.JobType, "state", ev.JobState)
			ev.AppID = deployment.AppID
			ev.DeploymentID = deployment.ID
			if err := c.createDeploymentEvent(ev); err != nil {
				log.Error("error creating deployment event record", "err", err)
			}
		}
		log.Info("stopped watching deployment events")
	}()
	// closeEvents waits until every progress event is written, so the
	// rollback marker and the outcome are the deployment's latest events
	// (deployment_status() is the latest event's status).
	var closeOnce sync.Once
	closeEvents := func() {
		closeOnce.Do(func() {
			close(events)
			<-drained
		})
	}
	defer closeEvents()

	var f *ct.Formation
	defer func() {
		if deploymentOutcomeFor(e) == outcomeLeaveRunning {
			return
		}
		closeEvents()
		if err := claim.checkForSure(); err != nil {
			log.Error("leaving the deployment as it is", "err", err, "deploy.err", e)
			e = err
			return
		}
		status, errMsg := "complete", ""
		if e != nil {
			status, errMsg = "failed", e.Error()
			switch {
			case IsSkipRollback(e):
				// ErrSkipRollback indicates the deploy failed in some way
				// but no further action should be taken, so set the error
				// to nil to avoid retrying the deploy
				e = nil
			case f != nil:
				if err := c.store.MarkRollingBack(deployment, errMsg); err != nil {
					// Without the marker, a worker that claimed the job
					// during the rollback would run Perform again. Roll
					// nothing back, finish nothing, and let que retry.
					log.Error("error recording the rollback, leaving the deployment for a retry", "err", err)
					e = fmt.Errorf("%s; could not record the rollback: %v", errMsg, err)
					return
				}
				log.Warn("rolling back deployment due to error", "err", e)
				e = c.rollback(log, deployment, f, job.Stop)
				if e != nil {
					// The failed event is what flynn-host update and
					// `flynn deployment` show: say what the rollback left.
					errMsg += "; rollback: " + e.Error()
				}
			default:
				e = nil
			}
		}
		if err := c.finish(log, deployment, status, errMsg); err != nil && e == nil {
			// isolate_deploys is WHERE finished_at IS NULL: a retry
			// must finish it (HA 2026-09-27: each controller process
			// opened a 20-conn pool against a 20-conn role limit).
			e = err
		}
	}()

	// for recovery purposes, fetch both formations. f stays nil until both are known, so nothing is
	// rolled back without them.
	log.Info("getting old formation")
	var oldFormation, newFormation *ct.Formation
	err = retryAPICall("get old formation "+deployment.OldReleaseID, apiRetryBudget, claim.stop, log, func() (err error) {
		oldFormation, err = c.client.GetFormation(deployment.AppID, deployment.OldReleaseID)
		return err
	})
	if err != nil {
		log.Error("error getting old formation", "release_id", deployment.OldReleaseID, "err", err)
		return err
	}
	err = retryAPICall("get new formation "+deployment.NewReleaseID, apiRetryBudget, claim.stop, log, func() (err error) {
		newFormation, err = c.client.GetFormation(deployment.AppID, deployment.NewReleaseID)
		return err
	})
	if err != nil && err != controller.ErrNotFound {
		log.Error("error getting new formation", "release_id", deployment.NewReleaseID, "err", err)
		return err
	}
	// The worker of a controller that does not write the counts can have been here too.
	again := claim.Counted || startedSince(claim.StartedAt, newFormation)
	if !again {
		if again, err = c.stoppedOne(log, claim.StartedAt, deployment, oldFormation, claim.stop); err != nil {
			log.Error("error getting the new release", "release_id", deployment.NewReleaseID, "err", err)
			return err
		}
	}
	if err := c.takeCounts(log, deployment, oldFormation, claim.Counted, !again, claim.worker); err != nil {
		log.Error("error writing the counts of the deployment", "err", err)
		return err
	}
	f = formationToRestore(deployment, oldFormation, again)
	rolled := again && movesCounts(deployment.Strategy) && !someProcess(oldFormation) && c.isCurrent(log, deployment)

	j := &DeployJob{
		Deployment:   deployment,
		client:       c.client,
		deployEvents: events,
		logger:       c.logger,
		stop:         claim.stop,
	}

	log.Info("performing deployment")
	if rolled {
		// Since then the user can have scaled the new release, also to less than it had.
		log.Info("an earlier run made the new release current, nothing is left to move")
	} else if err := j.Perform(); err != nil {
		log.Error("error performing deployment", "err", err)
		return err
	}
	log.Info("setting the app release")
	// Every process has rolled by now: a transient error here must not roll
	// the finished deploy back (EDGE-65).
	var noAnswer bool
	if err := retryAPICall("set the app release", apiRetryBudget, claim.stop, log, func() error {
		// A worker that took over has perhaps finished this deployment, and the next one too.
		if err := claim.check(); err != nil {
			noAnswer = noAnswer || errors.Is(err, errNoClaimAnswer)
			return err
		}
		return c.client.SetAppRelease(deployment.AppID, deployment.NewReleaseID)
	}); err != nil {
		if noAnswer && !permanentAPIError(err) && !errors.Is(err, errNoClaimAnswer) {
			// The wait for the database took the time that the controller had for its answer.
			err = fmt.Errorf("%w, and then: %v", errNoClaimAnswer, err)
		}
		log.Error("error setting the app release", "err", err)
		return err
	}
	log.Info("deployment complete")

	c.zeroFailedDeploymentFormations(log, deployment)

	log.Info("scheduling app garbage collection")
	if err := c.client.ScheduleAppGarbageCollection(deployment.AppID); err != nil {
		// just log the error, no need to rollback the deploy
		log.Error("error scheduling app garbage collection", "err", err)
	}

	return nil
}

// finish writes finished_at with the outcome in one write, then starts the
// app's next queued deployment. After an error que runs the job again: a finished
// deployment only starts the next one.
func (c *context) finish(log log15.Logger, deployment *ct.Deployment, status, errMsg string) error {
	log.Info("marking the deployment as done", "status", status)
	finished, err := c.store.Finish(deployment.ID, status, errMsg)
	if err != nil {
		log.Error("error marking the deployment as done", "err", err)
		return err
	}
	if !finished {
		// The worker that finished it perhaps ended before it started the next one.
		log.Warn("the deployment was already finished, not writing an outcome", "status", status)
		return c.startNextQueued(log, deployment.AppID)
	}
	c.clearAppBuilding(deployment.AppID)
	return c.startNextQueued(log, deployment.AppID)
}

var errNextNotStarted = errors.New("could not start the next queued deployment")

func (c *context) startNextQueued(log log15.Logger, appID string) error {
	if err := c.store.StartNextQueued(appID); err != nil {
		log.Error("error starting the next queued deployment", "err", err)
		return fmt.Errorf("%w: %v", errNextNotStarted, err)
	}
	return nil
}

// movesCounts says whether the strategy moves each type with the count that it has. The databases
// and discoverd have their own rules.
func movesCounts(strategy string) bool {
	return strategy != "sirenia" && strategy != "discoverd-meta"
}

// startedSince says whether the new release got its processes after the deployment started. Older
// ones are those of a failed deployment that could not be removed.
func startedSince(start time.Time, new *ct.Formation) bool {
	return someProcess(new) && changedSince(start, new)
}

func changedSince(start time.Time, f *ct.Formation) bool {
	return f.UpdatedAt == nil || !f.UpdatedAt.Before(start)
}

// stoppedOne says whether old is what a run leaves that has started nothing of the new release yet:
// an omni type is pinned to the other hosts, or some types have less than d has. Only a scale by
// the user between the start and the first run looks the same.
func (c *context) stoppedOne(log log15.Logger, start time.Time, d *ct.Deployment, old *ct.Formation, stop <-chan struct{}) (bool, error) {
	if !movesCounts(d.Strategy) || !changedSince(start, old) {
		return false, nil
	}
	for _, tags := range old.Tags {
		if _, pinned := tags[ct.FormationHostIDsTag]; pinned {
			return true, nil
		}
	}
	var types []string
	fewer := false
	for typ, n := range old.Processes {
		if d.Processes[typ] > 0 && !ct.IsReleaseProcessType(typ) {
			types = append(types, typ)
			fewer = fewer || n < d.Processes[typ]
		}
	}
	if !fewer {
		return false, nil
	}
	var release *ct.Release
	if err := retryAPICall("get new release "+d.NewReleaseID, apiRetryBudget, stop, log, func() (err error) {
		release, err = c.client.GetRelease(d.NewReleaseID)
		return err
	}); err != nil {
		return false, err
	}
	sort.Strings(types)
	return stoppedInOrder(types, d, old, release), nil
}

// stoppedInOrder follows a run through the types. It goes on to the next one without a new process
// only when the new release does not have the type. Of a type that it has, a run stops the old one
// first in a one-down-one-up, and when an omni type needs the network of its only host. In batches
// the new one is always first.
func stoppedInOrder(types []string, d *ct.Deployment, old *ct.Formation, release *ct.Release) bool {
	done := true // all types before this one are at 0
	for _, typ := range types {
		n, all := old.Processes[typ], d.Processes[typ]
		p, kept := release.Processes[typ]
		switch {
		case d.Strategy == "all-at-once":
			// The new ones of all types come first, and then all old ones go in one step.
			if kept || n > 0 {
				return false
			}
		case n == all:
			done = false
		case n > all || !done:
			return false
		case !kept:
			done = n == 0
		case p.Omni:
			if d.Strategy == "in-batches" || !p.HostNetwork || n > 0 {
				return false
			}
			done = false
		default:
			if d.Strategy != "one-down-one-up" || n != all-1 {
				return false
			}
			done = false
		}
	}
	return true
}

// isCurrent says whether the app has the new release already.
func (c *context) isCurrent(log log15.Logger, d *ct.Deployment) bool {
	release, err := c.client.GetAppRelease(d.AppID)
	if err != nil {
		log.Warn("error getting the release of the app, moving the processes again", "err", err)
		return false
	}
	return release.ID == d.NewReleaseID
}

func someProcess(f *ct.Formation) bool {
	if f != nil {
		for typ, n := range f.Processes {
			if n > 0 && !ct.IsReleaseProcessType(typ) {
				return true
			}
		}
	}
	return false
}

// takeCounts gives the deployment the counts and the tags that the app has when it starts: the user
// can have changed them since it was made, or while it was queued. They are written down before
// anything moves, so a later run and a rollback know them too. In a later run only a higher count is
// the user's for sure. The deployment keeps its count of a type that the old release does not have:
// the deployment before it took that type away.
func (c *context) takeCounts(log log15.Logger, d *ct.Deployment, old *ct.Formation, counted, first bool, worker string) error {
	started := *d
	if !movesCounts(d.Strategy) {
		first, old = false, &ct.Formation{} // only write down that a run began
	}
	if first {
		started.Tags = copyFormation(old).Tags // an omni roll changes those of old
	}
	started.Processes = make(map[string]int, len(d.Processes))
	for typ, n := range d.Processes {
		started.Processes[typ] = n
	}
	for typ, n := range old.Processes {
		if first || n > started.Processes[typ] {
			started.Processes[typ] = n
		}
	}
	if !processesEqual(started.Processes, d.Processes) {
		log.Info("the app has changed since the deployment was made", "from", d.Processes, "to", started.Processes)
	} else if counted {
		return nil
	}
	ok, err := c.store.SetCounts(&started, worker)
	if err != nil {
		return fmt.Errorf("%w: %v", errNoClaimAnswer, err) // nothing has moved: que tries again
	}
	if !ok {
		return errDeploymentClaimed
	}
	d.Processes, d.Tags = started.Processes, started.Tags
	return nil
}

// formationToRestore is what a rollback starts again. old is the formation of the old release before
// this run. In a first run that is it. An earlier run can have moved processes, and pinned an omni
// type to some hosts: the deployment knows what was there.
func formationToRestore(d *ct.Deployment, old *ct.Formation, again bool) *ct.Formation {
	if !again {
		return old
	}
	out := copyFormation(old)
	for typ, n := range d.Processes {
		if n > old.Processes[typ] {
			out.Processes[typ] = n
		}
	}
	for typ, tags := range old.Tags {
		if _, pinned := tags[ct.FormationHostIDsTag]; pinned {
			out.Tags[typ] = d.Tags[typ]
		}
	}
	return out
}

func copyFormation(f *ct.Formation) *ct.Formation {
	out := *f
	out.Processes = make(map[string]int, len(f.Processes))
	for typ, n := range f.Processes {
		out.Processes[typ] = n
	}
	out.Tags = make(map[string]map[string]string, len(f.Tags))
	for typ, tags := range f.Tags {
		inner := make(map[string]string, len(tags))
		for k, v := range tags {
			inner[k] = v
		}
		out.Tags[typ] = inner
	}
	return &out
}

// resumeRollback handles a claim of a deployment that a worker already
// started rolling back. It never runs Perform. While the marker is recent
// the rollback belongs to that worker, and the job is retried later. An old
// marker means that worker is gone: roll back again from the deployment's
// original formation (restoring it and deleting the new one are both safe to
// repeat; the sirenia rollback reads the cluster again) and finish the
// deployment as failed.
func (c *context) resumeRollback(log log15.Logger, deployment *ct.Deployment, startedAt time.Time, deployErr string, stop chan struct{}) error {
	age := time.Since(startedAt)
	if age < rollbackTakeoverAfter {
		log.Warn("another worker is rolling this deployment back, not performing it again", "rollback.started_at", startedAt, "age", age)
		return errRollbackInProgress
	}
	log.Warn("the worker that started rolling this deployment back did not finish, rolling it back again", "rollback.started_at", startedAt, "age", age)
	errMsg := deployErr
	if errMsg == "" {
		errMsg = "deployment failed"
	}
	if err := c.store.MarkRollingBack(deployment, errMsg); err != nil {
		log.Error("error recording the rollback", "err", err)
		return err
	}
	errMsg += "; the worker rolling it back did not finish, so it was rolled back again"
	original := &ct.Formation{
		AppID:     deployment.AppID,
		ReleaseID: deployment.OldReleaseID,
		Processes: deployment.Processes,
		Tags:      deployment.Tags,
	}
	rbErr := c.rollback(log, deployment, original, stop)
	if rbErr != nil {
		errMsg += "; rollback: " + rbErr.Error()
	}
	if err := c.finish(log, deployment, "failed", errMsg); err != nil {
		return err
	}
	return rbErr
}

func (c *context) rollback(l log15.Logger, deployment *ct.Deployment, original *ct.Formation, stop chan struct{}) error {
	log := l.New("fn", "rollback")
	if deployment.Strategy == "sirenia" {
		if handled, err := c.rollbackSirenia(log, deployment, original, stop); handled {
			return err
		}
	}
	if err := c.restoreOriginalFormation(log, original, original.Processes, stop); err != nil {
		return err
	}
	return c.deleteNewFormation(log, deployment)
}

// restoreOriginalFormation scales the old release back to processes with
// the original tags. It returns an error only when the old formation was
// left unchanged; then the new one must not be removed, or the app could be
// left with nothing running (the next successful deploy zeroes this release,
// zeroFailedDeploymentFormations).
func (c *context) restoreOriginalFormation(log log15.Logger, original *ct.Formation, processes map[string]int, stop chan struct{}) error {
	processes, err := c.withoutUnknownTypes(log, original, processes, stop)
	if err != nil {
		log.Error("error getting the old release", "release.id", original.ReleaseID, "err", err)
		return err
	}
	log.Info("restoring the original formation", "release.id", original.ReleaseID, "processes", processes)
	timeout := 10 * time.Second
	restoreWritten := false
	opts := ct.ScaleOptions{
		Processes: processes,
		// An omni roll pins the old formation to the hosts it has not left
		// yet (flynn-host-ids). Restore every process type's original tags
		// so the old release comes back on every host.
		Tags:    rollbackTags(original),
		Timeout: &timeout,
		Stop:    stop,
		ScaleRequestCallback: func(*ct.ScaleRequest) {
			restoreWritten = true
		},
		JobEventCallback: func(job *ct.Job) error {
			log.Info("got job event", "job.id", job.ID, "job.type", job.Type, "job.state", job.State)
			return nil
		},
	}
	// Retry a restore that was not written because of a transient error
	// (EDGE-65); once written, its outcome is handled below.
	if rerr := retryAPICall("restore the original formation", apiRetryBudget, stop, log, func() error {
		err = c.client.ScaleAppRelease(original.AppID, original.ReleaseID, opts)
		if err == nil || restoreWritten {
			return nil
		}
		return err
	}); rerr != nil {
		err = rerr
	}
	if err != nil {
		if !restoreWritten || err == ct.ErrScalingStopped {
			log.Error("error restoring the original formation", "err", err)
			return err
		}
		// The restore is written and the scheduler will converge on it.
		// Returning here (EDGE-63) left the new release's formation running
		// for good: the que retry sees finished_at and does nothing.
		log.Warn("original formation restored but not confirmed in time, going on with the rollback", "err", err)
	}
	return nil
}

// withoutUnknownTypes is processes without the types that the old release does not have. A
// deployment that was queued can have one: the deployment before it took it away. The controller
// refuses the whole request for such a type.
func (c *context) withoutUnknownTypes(log log15.Logger, original *ct.Formation, processes map[string]int, stop chan struct{}) (map[string]int, error) {
	var release *ct.Release
	if err := retryAPICall("get old release "+original.ReleaseID, apiRetryBudget, stop, log, func() (err error) {
		release, err = c.client.GetRelease(original.ReleaseID)
		return err
	}); err != nil {
		return nil, err
	}
	known := make(map[string]int, len(processes))
	for typ, n := range processes {
		if _, ok := release.Processes[typ]; ok {
			known[typ] = n
		} else {
			log.Info("the old release does not have this type", "job.type", typ)
		}
	}
	return known, nil
}

func (c *context) deleteNewFormation(log log15.Logger, deployment *ct.Deployment) error {
	log.Info("deleting the new formation")
	if err := rollbackDeleteAttempts.Run(func() error {
		err := c.client.DeleteFormation(deployment.AppID, deployment.NewReleaseID)
		if err == controller.ErrNotFound {
			return nil
		}
		return err
	}); err != nil {
		log.Error("error deleting the new formation:", "err", err)
		return err
	}

	log.Info("rollback complete")
	return nil
}

// rollbackDeleteAttempts retries removing the new formation: the controller
// API can be slow to answer while its own release is being rolled back.
var rollbackDeleteAttempts = attempt.Strategy{
	Total: 30 * time.Second,
	Delay: 500 * time.Millisecond,
}

// rollbackTags is the original formation's tags with an entry for every
// process type, so a scale request replaces any tag the deploy set.
func rollbackTags(original *ct.Formation) map[string]map[string]string {
	tags := make(map[string]map[string]string, len(original.Processes)+len(original.Tags))
	for typ := range original.Processes {
		tags[typ] = map[string]string{}
	}
	for typ, t := range original.Tags {
		inner := make(map[string]string, len(t))
		for k, v := range t {
			inner[k] = v
		}
		tags[typ] = inner
	}
	return tags
}

// zeroFailedDeploymentFormations scales to zero the formations of releases
// that a failed deployment of this app targeted and that still run
// processes (EDGE-63: a rollback that stopped early left the controller's
// failed release with scheduler=1 on every host through later deploys).
//
// It must never take capacity away from the app (EDGE-72: a leftover
// release can be the formation that actually runs the app; zeroing one
// stopped every system Postgres engine). A formation is zeroed only when
// all of these hold:
//
//   - the deploy is not a sirenia deploy and no release involved has a
//     process type with data volumes: data formations are never scaled here;
//   - its release was never the app's current release (the old release of
//     any deployment) and no deployment completed it, and it is not one of
//     this deploy's releases;
//   - for every process type it runs, the release this deploy just made
//     current has a non-zero count and at least that many jobs up right now
//     (for an omni type: an up job on every host the leftover runs one on).
//
// Anything else is left alone and logged. It runs only after Perform
// succeeded and the new release is current. Errors are logged; the deploy
// itself has succeeded.
func (c *context) zeroFailedDeploymentFormations(l log15.Logger, deployment *ct.Deployment) {
	log := l.New("fn", "zeroFailedDeploymentFormations")
	if deployment.Strategy == "sirenia" {
		log.Info("not cleaning up failed-deployment formations of a sirenia app", "strategy", deployment.Strategy)
		return
	}
	deployments, err := c.client.DeploymentList(deployment.AppID)
	if err != nil {
		log.Error("error listing deployments", "err", err)
		return
	}
	keep := map[string]bool{deployment.NewReleaseID: true, deployment.OldReleaseID: true}
	for _, d := range deployments {
		if d == nil {
			continue
		}
		if d.Status == "complete" {
			keep[d.NewReleaseID] = true
		}
		// A release a deployment started from was the app's current
		// release; the app may still run on it.
		keep[d.OldReleaseID] = true
	}
	seen := make(map[string]bool)
	var targets []string
	for _, d := range deployments {
		if d == nil || d.ID == deployment.ID || d.Status != "failed" {
			continue
		}
		rid := d.NewReleaseID
		if rid == "" || keep[rid] || seen[rid] {
			continue
		}
		seen[rid] = true
		targets = append(targets, rid)
	}
	if len(targets) == 0 {
		return
	}
	sort.Strings(targets)

	newRelease, err := c.client.GetRelease(deployment.NewReleaseID)
	if err != nil {
		log.Error("error getting the new release, leaving failed-deployment formations alone", "release.id", deployment.NewReleaseID, "err", err)
		return
	}
	if hasDataVolumes(newRelease) {
		log.Info("not cleaning up failed-deployment formations of an app with data volumes", "release.id", deployment.NewReleaseID)
		return
	}
	current, err := c.client.GetFormation(deployment.AppID, deployment.NewReleaseID)
	if err == controller.ErrNotFound {
		// A deploy of an app scaled to zero creates no new formation.
		current, err = &ct.Formation{AppID: deployment.AppID, ReleaseID: deployment.NewReleaseID}, nil
	}
	if err != nil {
		log.Error("error getting the new formation, leaving failed-deployment formations alone", "release.id", deployment.NewReleaseID, "err", err)
		return
	}
	jobs, err := c.client.JobList(deployment.AppID)
	if err != nil {
		log.Error("error listing jobs, leaving failed-deployment formations alone", "err", err)
		return
	}

	for _, rid := range targets {
		form, err := c.client.GetFormation(deployment.AppID, rid)
		if err == controller.ErrNotFound {
			continue
		} else if err != nil {
			log.Error("error getting formation", "release.id", rid, "err", err)
			continue
		}
		zero := make(map[string]int, len(form.Processes))
		running := false
		for typ, n := range form.Processes {
			if n > 0 {
				running = true
			}
			zero[typ] = 0
		}
		if !running {
			continue
		}
		if rel, err := c.client.GetRelease(rid); err != nil || hasDataVolumes(rel) {
			log.Warn("leaving a failed deployment's formation alone: its release has data volumes or could not be read", "release.id", rid, "processes", form.Processes, "err", err)
			continue
		}
		if reason := leftoverNotCovered(form, current, newRelease, jobs); reason != "" {
			log.Warn("leaving a failed deployment's formation alone: the current release does not cover it", "release.id", rid, "processes", form.Processes, "current.processes", current.Processes, "reason", reason)
			continue
		}
		log.Warn("scaling down a formation left by a failed deployment", "release.id", rid, "processes", form.Processes, "current.release.id", deployment.NewReleaseID, "current.processes", current.Processes)
		if err := c.client.ScaleAppRelease(deployment.AppID, rid, ct.ScaleOptions{Processes: zero, NoWait: true}); err != nil {
			log.Error("error scaling down a failed deployment's formation", "release.id", rid, "err", err)
		}
	}
}

// leftoverNotCovered says why zeroing leftover could leave a process type
// of the app with fewer jobs than the current release's formation asks for,
// or "" when the current release already runs every type leftover runs.
func leftoverNotCovered(leftover, current *ct.Formation, currentRelease *ct.Release, jobs []*ct.Job) string {
	up := make(map[string]int)
	upHosts := make(map[string]map[string]bool)
	leftHosts := make(map[string]map[string]bool)
	for _, j := range jobs {
		if j == nil || j.State != ct.JobStateUp {
			continue
		}
		switch j.ReleaseID {
		case current.ReleaseID:
			up[j.Type]++
			if upHosts[j.Type] == nil {
				upHosts[j.Type] = make(map[string]bool)
			}
			upHosts[j.Type][j.HostID] = true
		case leftover.ReleaseID:
			if leftHosts[j.Type] == nil {
				leftHosts[j.Type] = make(map[string]bool)
			}
			leftHosts[j.Type][j.HostID] = true
		}
	}
	types := make([]string, 0, len(leftover.Processes))
	for typ, n := range leftover.Processes {
		if n > 0 {
			types = append(types, typ)
		}
	}
	sort.Strings(types)
	for _, typ := range types {
		want := current.Processes[typ]
		if want <= 0 {
			return fmt.Sprintf("the current release runs no %s", typ)
		}
		if up[typ] < want {
			return fmt.Sprintf("the current release has %d of %d %s jobs up", up[typ], want, typ)
		}
		if currentRelease.Processes[typ].Omni {
			for h := range leftHosts[typ] {
				if !upHosts[typ][h] {
					return fmt.Sprintf("the current release has no %s job up on host %s", typ, h)
				}
			}
		}
	}
	return ""
}

// hasDataVolumes tells whether r keeps data. A volume that is deleted with its job
// is scratch space.
func hasDataVolumes(r *ct.Release) bool {
	if r == nil {
		return false
	}
	for _, p := range r.Processes {
		if p.DeprecatedData || slices.ContainsFunc(p.Volumes, func(v ct.VolumeReq) bool { return !v.DeleteOnStop }) {
			return true
		}
	}
	return false
}

func (c *context) clearAppBuilding(appID string) {
	if c == nil || c.client == nil || appID == "" {
		return
	}
	app, err := c.client.GetApp(appID)
	if err != nil || app == nil || app.Meta == nil || app.Meta[ct.MetaAppBuilding] == "" {
		return
	}
	app.Meta = ct.ClearAppBuildingMeta(app.Meta)
	if err := c.client.UpdateAppMeta(app); err != nil && c.logger != nil {
		c.logger.Error("error clearing building status", "app_id", appID, "err", err)
	}
}

func (c *context) createDeploymentEvent(e ct.DeploymentEvent) error {
	if e.Status == "" {
		e.Status = "running"
	}
	return c.store.CreateEvent(e)
}

var execAttempts = attempt.Strategy{
	Total: 10 * time.Second,
	Delay: 100 * time.Millisecond,
}

// doneAttempts is longer than execAttempts: marking finished_at (and the
// rollback marker) must survive a brief platform-postgres connection-limit
// storm or isolate_deploys sticks.
var doneAttempts = attempt.Strategy{
	Total: 60 * time.Second,
	Delay: 500 * time.Millisecond,
}
