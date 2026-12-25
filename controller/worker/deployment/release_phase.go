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
// takes the key over. A var so tests can shorten it.
var releaseRunRetryBudget = 3 * time.Minute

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
			return err
		}
		log.Info("release command complete")
		return nil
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
		return err
	}
	log.Info("release command complete")
	return nil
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
// answers 404. When that is the answer to the very first request, this
// attempt started nothing, and the command is run the old way: once, without
// a key, not retried. Two cases must not fall back, because a job may
// already exist: an earlier keyed request of this attempt failed first (old
// and new controllers answering during a controller roll), or an earlier
// attempt at this deployment (a worker that was replaced) started one, which
// the job list shows once the scheduler has recorded it.
func (d *DeployJob) startReleaseJob(req *ct.NewJob, log log15.Logger) (*ct.Job, error) {
	key := d.releaseRunKey()
	if key == "" {
		return d.client.RunJobDetached(d.AppID, req)
	}
	keyed := *req
	keyed.IdempotencyKey = key
	var job *ct.Job
	attempts := 0
	budget := releaseRunRetryBudget
	if d.timeout > 0 && d.timeout < budget {
		budget = d.timeout
	}
	err := retryAPICall("start the release command", budget, d.stop, log, func() (err error) {
		attempts++
		job, err = d.client.RunJobDetached(d.AppID, &keyed)
		return err
	})
	if err == nil {
		return job, nil
	}
	if !keyedRunUnknown(err) {
		return nil, err
	}
	if attempts > 1 {
		return nil, fmt.Errorf("a run request failed and the controller that answered the retry does not know idempotency keys, so the release command may already be running; not starting it again: %s", err)
	}
	jobs, listErr := d.listJobsForRelease("list jobs before running the release command without a key", log)
	if listErr != nil {
		return nil, listErr
	}
	if ct.ReleasePhaseCompleted(jobs, d.NewReleaseID) {
		return nil, errors.New("the controller does not know idempotency keys and a release command of this release has finished in the meantime; not starting it again")
	}
	if running := ct.ReleasePhaseRunning(jobs, d.NewReleaseID); running != nil {
		log.Info("controller does not know idempotency keys, but the release command is already running; waiting for it", "job.id", running.ID)
		return running, nil
	}
	log.Warn("controller does not know idempotency keys, running the release command without one (not retried)", "err", err)
	return d.client.RunJobDetached(d.AppID, req)
}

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
			if job.ExitStatus != nil && *job.ExitStatus != 0 {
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
