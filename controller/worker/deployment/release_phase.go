package deployment

import (
	"errors"
	"fmt"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	worker "github.com/randy-girard/flynn/controller/worker/types"
)

// releaseRunRetryBudget is how long the run request for the release command
// is retried. It is longer than the controller's start grace for a keyed
// run (2 minutes): a request that died between claiming its key and
// reaching a host is answered with 503 until then, and the retry after that
// takes the key over. It is not cut to the app's deploy timeout, which can
// be as short as that grace. A var so tests can shorten it.
var releaseRunRetryBudget = 3 * time.Minute

// releaseNoExitGrace is how long a waited-for release job that is down
// without an exit status is given to show one (its host being followed
// again). releaseUnsettledFor is how long such a job of an earlier attempt
// keeps a deploy from starting the command again. Vars so tests can shorten
// them.
var (
	releaseNoExitGrace  = 2 * time.Minute
	releaseUnsettledFor = 10 * time.Minute
)

func (d *DeployJob) listJobsForRelease(what string, log log15.Logger) ([]*ct.Job, error) {
	var jobs []*ct.Job
	err := d.retryAPI(what, log, func() (err error) {
		jobs, err = d.client.JobList(d.AppID)
		return err
	})
	return jobs, err
}

func (d *DeployJob) runReleasePhase(log log15.Logger) error {
	req := ct.ReleasePhaseNewJob(d.newRelease)
	if req == nil {
		return nil
	}
	log = log.New("fn", "runReleasePhase")

	jobs, err := d.listJobsForRelease("list jobs before the release phase", log)
	if err != nil {
		log.Error("error listing jobs before release phase", "err", err)
		return err
	}
	if ct.ReleasePhaseCompleted(jobs, d.NewReleaseID) {
		log.Info("release command already completed")
		return nil
	}
	if running := ct.ReleasePhaseRunning(jobs, d.NewReleaseID); running != nil {
		// Started by an earlier attempt at this deployment, or by a deploy
		// that gave up on its run request: wait for it, never run two.
		log.Info("release command is already running, waiting for it", "job.id", running.ID)
		if err := d.waitReleaseJob(running.ID, log); err != nil {
			if errors.Is(err, worker.ErrStopped) {
				return err
			}
			err = d.giveUpOnReleaseJob(running.ID, err, log)
			return fmt.Errorf("%w (waited for release job %s, which was already running when this deploy started; while it runs, deploys of this release wait for it)", err, running.ID)
		}
		log.Info("release command complete")
		return nil
	}
	if unsettled := ct.ReleasePhaseUnsettled(jobs, d.NewReleaseID, releaseUnsettledFor, time.Now()); unsettled != nil {
		// Its host is not followed right now; the command may still be
		// running there. Starting it again beside that run is the one
		// thing a migration must not do.
		log.Error("an earlier release command ended without an exit status, not starting another yet", "job.id", unsettled.ID)
		return fmt.Errorf("release job %s of this release went down without an exit status less than %s ago (its host may be unreachable with the command still running); deploy again once the job shows an exit status, or after that time to run the command again", unsettled.ID, releaseUnsettledFor)
	}

	cmd := ct.ProcessDisplayCommand(d.newRelease.Processes[ct.ProcessTypeRelease])
	log.Info("running release command", "command", cmd)
	job, err := d.startReleaseJob(req, log)
	if err != nil {
		log.Error("error starting release command", "err", err)
		if errors.Is(err, worker.ErrStopped) {
			// the worker is stopping: the deployment is left for the next
			// one, whose run request (same key) is answered with this job
			return worker.ErrStopped
		}
		return fmt.Errorf("error running release command: %w", err)
	}
	if err := d.waitReleaseJob(job.ID, log); err != nil {
		if errors.Is(err, worker.ErrStopped) {
			return err
		}
		return d.giveUpOnReleaseJob(job.ID, err, log)
	}
	log.Info("release command complete")
	return nil
}

// giveUpOnReleaseJob stops a release command that the quota of the account has no room for (see
// ct.JobMetaAboveQuota) and that still runs, as the deployment fails with err. It would go on above the
// quota for as long as it likes. Any other goes on: it can be a migration.
func (d *DeployJob) giveUpOnReleaseJob(jobID string, err error, log log15.Logger) error {
	var job *ct.Job
	if getErr := d.retryAPI("get the release job", log, func() (err error) {
		job, err = d.client.GetJob(d.AppID, jobID)
		return err
	}); getErr != nil {
		log.Error("error getting the release job of a failed deployment", "job.id", jobID, "err", getErr)
		return err
	}
	if job.Meta[ct.JobMetaAboveQuota] == "" || job.State == ct.JobStateDown {
		return err
	}
	log.Warn("stopping the release command, it runs above the quota of the account", "job.id", jobID)
	if stopErr := d.retryAPI("stop the release job", log, func() error { return d.client.DeleteJob(d.AppID, jobID) }); stopErr != nil {
		log.Error("error stopping the release job", "job.id", jobID, "err", stopErr)
		return fmt.Errorf("%w; the account has no room for it beside its processes, but it could not be stopped: %v", err, stopErr)
	}
	return fmt.Errorf("%w; it was stopped, because the account has no room for it beside its processes", err)
}

// releaseRunKey is the idempotency key of this deployment's release command.
// It names the deployment, so every attempt at one deployment (a retried
// request, a second worker that takes the deployment over) gets the same
// job. A later deployment of the same release has another key; it runs the
// command again unless a run for that release already succeeded
// (ct.ReleasePhaseCompleted) or is still running.
func (d *DeployJob) releaseRunKey() string {
	if d.Deployment == nil || d.ID == "" {
		return ""
	}
	return "deployment:" + d.ID
}

// startReleaseJob sends the run request for the release command. A request
// that timed out may have started the job, and a migration must not run
// twice, so the request carries an idempotency key: the controller answers
// a repeat with the first job and starts nothing (EDGE-80). With the key the
// request is retried like the deploy's other one-off calls, for
// releaseRunRetryBudget.
//
// A controller from before EDGE-80 does not have the keyed run path and
// answers 404. The worker and the controller API are one release, so that
// is a controller instance a controller deploy has not replaced yet: the
// request is sent again until a current instance answers. There is no
// fallback to a run without a key: nothing can tell whether an earlier
// request, of this worker or of one it replaced, already started the
// command on a current instance.
func (d *DeployJob) startReleaseJob(req *ct.NewJob, log log15.Logger) (*ct.Job, error) {
	key := d.releaseRunKey()
	if key == "" {
		return d.client.RunJobDetached(d.AppID, req)
	}
	keyed := *req
	keyed.IdempotencyKey = key
	var job *ct.Job
	err := retryAPICall("start the release command", releaseRunRetryBudget, d.stop, log, func() (err error) {
		job, err = d.client.RunJobDetached(d.AppID, &keyed)
		if !keyedRunUnknown(err) {
			return err
		}
		// 404: the app or the release is gone, or an older controller
		// answered
		if _, appErr := d.client.GetApp(d.AppID); errors.Is(appErr, controller.ErrNotFound) {
			return err
		}
		if _, relErr := d.client.GetRelease(d.NewReleaseID); errors.Is(relErr, controller.ErrNotFound) {
			return err
		}
		return errKeyedRunUnknown
	})
	return job, err
}

// errKeyedRunUnknown is the 404 of a controller instance from before
// EDGE-80. It is retried.
var errKeyedRunUnknown = errors.New("this controller instance does not know POST /apps/:id/keyed-jobs (it is older than the worker); retrying until a current instance answers")

// keyedRunUnknown reports the answer of a controller from before EDGE-80
// to a keyed run request: it has no such path.
func keyedRunUnknown(err error) bool {
	return errors.Is(err, controller.ErrNotFound)
}

func (d *DeployJob) waitReleaseJob(jobID string, log log15.Logger) error {
	timeout := d.timeout
	if timeout <= 0 {
		timeout = time.Duration(ct.DefaultDeployTimeout) * time.Second
	}
	deadline := time.Now().Add(timeout)
	polls := newMissedPolls("waiting for the release command", "GetJob")
	var noExitSince time.Time
	for {
		if d.stop != nil {
			select {
			case <-d.stop:
				// The worker is stopping, the command is not: leave the
				// deployment for the next worker, which finds the job (by
				// its key, or running in the job list) and waits for it.
				return worker.ErrStopped
			default:
			}
		}
		job, err := d.client.GetJob(d.AppID, jobID)
		if err != nil {
			// A missed poll (EDGE-65). A 404 is retried here too: the
			// job's row can lag the run request. 401/403 end the wait.
			if err == controller.ErrNotFound {
				polls.miss(errors.New("job not found yet"), deadline, log)
			} else if err := polls.miss(err, deadline, log); err != nil {
				return err
			}
		} else {
			polls.answered(log)
		}
		if err == nil && job != nil && job.State == ct.JobStateDown {
			if job.ExitStatus == nil {
				// The scheduler writes this when it stops following the
				// job's host, and the row comes back up or gets its exit
				// status when the host is followed again: give it time.
				if (job.HostError == nil || *job.HostError == "") && noExitSince.IsZero() {
					noExitSince = time.Now()
					log.Warn("release job is down without an exit status, waiting for one", "job.id", jobID, "grace", releaseNoExitGrace)
				}
				if job.HostError != nil && *job.HostError != "" || time.Since(noExitSince) >= releaseNoExitGrace || time.Now().After(deadline) {
					return ct.ReleasePhaseNoExitError(job)
				}
				time.Sleep(polls.wait(time.Second))
				continue
			}
			if *job.ExitStatus != 0 {
				return ct.ReleasePhaseExitError(int(*job.ExitStatus))
			}
			return nil
		}
		if time.Now().After(deadline) {
			log.Error("release command timed out", "timeout", timeout, "err", err)
			return polls.timedOut(fmt.Sprintf("release command timed out after %s", timeout))
		}
		time.Sleep(polls.wait(time.Second))
	}
}
