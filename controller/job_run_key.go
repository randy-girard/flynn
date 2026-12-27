package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// A run request with an idempotency key claims the key before its job goes
// to a host (EDGE-80). The claim is "started" once the host accepted the
// job. A repeat of the request finds the claim:
//
//   - started, or the job is known to the controller or to its host: the
//     repeat is answered with that job;
//   - not started and the host has no such job: the first request is still
//     on its way, or died before it reached the host. Until the claim is
//     jobRunKeyStartGrace old the repeat gets a 503 to retry; after that it
//     takes the key over and starts the job itself;
//   - not started and the host cannot be asked: 503 until the claim is
//     jobRunKeyAbandonAfter old, then the repeat takes the key over.
//
// A request renews its claim right before it sends the job to the host, so
// the grace covers only that call, and a request that lost its claim to a
// takeover sends nothing. A takeover replaces only the claim it read, so it
// loses against a renewal.
//
// Two cases remain in which a second job can start, both far outside normal
// operation. A request that stalls inside the host call for the whole grace
// (a paused controller process) and is then accepted: the controller tries
// to stop its job when the call returns, but it may have run for a moment,
// and only a host with EDGE-126 records a job stopped before its container exists
// as exit 143, an older one as exit 0. And a host that ran the job while neither the controller nor the
// scheduler could reach it for jobRunKeyAbandonAfter.
//
// These are vars so tests can shorten them.
var (
	// jobRunKeyStartGrace is longer than the host call can take
	// (runJobAttempts, 30 s, plus the last attempt's own time).
	jobRunKeyStartGrace = 2 * time.Minute
	// jobRunKeyAbandonAfter is when a job on a host that does not answer is
	// given up on.
	jobRunKeyAbandonAfter = 10 * time.Minute
)

// jobRunKeyDeploymentPrefix is the deployer's key space
// ("deployment:<id>" for a release command). Only a cluster admin or a
// system app may use it, so an app token cannot claim a deployment's key
// first and have the deploy wait on a job of its choosing.
const jobRunKeyDeploymentPrefix = "deployment:"

func jobRunKeyAllowed(app *ct.App, key string, tok *authorizer.Token) error {
	if strings.HasPrefix(key, jobRunKeyDeploymentPrefix) && !oneOffJobTrusted(app, tok) {
		return ct.ValidationError{Field: "idempotency_key", Message: fmt.Sprintf("the %q prefix is reserved for the deployer", jobRunKeyDeploymentPrefix)}
	}
	return nil
}

// jobRunRequestHash identifies what a keyed request asks for: the request
// body without its key. A key used again for something else is refused
// instead of being answered with the first job.
func jobRunRequestHash(newJob ct.NewJob) (string, error) {
	newJob.IdempotencyKey = ""
	body, err := json.Marshal(newJob)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func jobRunKeyRetry(format string, args ...interface{}) error {
	return httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: fmt.Sprintf(format, args...), Retry: true}
}

// priorJobRun looks at the claim, if any, an earlier request made for key.
// It returns the job to answer with when that request's job exists, an error
// when the caller must not start anything now (the earlier request is still
// starting its job, or the key belongs to another request), and otherwise
// stale: nil when there is no claim, or the dead claim the caller may take
// over.
func (c *controllerAPI) priorJobRun(app *ct.App, key, requestHash string) (job *ct.Job, stale *data.JobRunKey, err error) {
	// keys past their retention are forgotten
	if err := c.jobRunKeyRepo.Prune(); err != nil {
		return nil, nil, err
	}
	prior, err := c.jobRunKeyRepo.Get(app.ID, key)
	if err == data.ErrNotFound {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	return c.resolveJobRun(app, key, requestHash, prior)
}

func (c *controllerAPI) resolveJobRun(app *ct.App, key, requestHash string, prior *data.JobRunKey) (*ct.Job, *data.JobRunKey, error) {
	if prior.RequestHash != requestHash {
		return nil, nil, httphelper.JSONError{
			Code:    httphelper.ConflictErrorCode,
			Message: fmt.Sprintf("idempotency key %q was already used for a different request (job %s)", key, prior.Job.ID),
		}
	}
	if prior.Started {
		return prior.Job, nil, nil
	}
	started := func() (*ct.Job, *data.JobRunKey, error) {
		mine, err := c.jobRunKeyRepo.MarkStarted(app.ID, key, prior.Job.ID)
		if err != nil {
			return nil, nil, err
		}
		if !mine {
			// another request took the key over in the meantime
			return nil, nil, jobRunKeyRetry("idempotency key %q changed while it was read; retry", key)
		}
		return prior.Job, nil, nil
	}
	if _, err := c.jobRepo.Get(prior.Job.ID); err == nil {
		return started()
	} else if err != data.ErrNotFound {
		return nil, nil, err
	}
	takeOverAfter := jobRunKeyAbandonAfter
	h, err := c.clusterClient.Host(prior.Job.HostID)
	if err == nil {
		_, err = h.GetJob(prior.Job.ID)
		if err == nil {
			return started()
		}
		if httphelper.IsObjectNotFoundError(err) {
			takeOverAfter = jobRunKeyStartGrace
		}
	}
	if prior.Age < takeOverAfter {
		return nil, nil, jobRunKeyRetry("an earlier request with idempotency key %q is still starting job %s (host: %v); retry", key, prior.Job.ID, err)
	}
	return nil, prior, nil
}

// earlierReleaseRun looks for the release command of an earlier deployment of the same
// release whose run request got no answer (EDGE-129). The deployer looks at the job
// list, but the job may be on its host and not in the list yet. The key of the new
// deployment then gets that job, so that a repeat finds it too. An error means that the
// earlier request may still start its job. A command that ran and failed is no answer:
// the new deployment runs it again.
func (c *controllerAPI) earlierReleaseRun(app *ct.App, key, requestHash string) (*ct.Job, error) {
	if !strings.HasPrefix(key, jobRunKeyDeploymentPrefix) {
		return nil, nil
	}
	keys, err := c.jobRunKeyRepo.UnstartedKeys(app.ID, jobRunKeyDeploymentPrefix, key, requestHash)
	if err != nil {
		return nil, err
	}
	for _, earlier := range keys {
		job, _, err := c.priorJobRun(app, earlier, requestHash)
		if err != nil {
			return nil, err
		}
		if job == nil {
			continue // it never reached its host
		}
		known, err := c.jobRepo.Get(job.ID)
		if err != nil && err != data.ErrNotFound {
			return nil, err
		}
		if err == nil && known.State == ct.JobStateDown && (known.ExitStatus == nil || *known.ExitStatus != 0) {
			continue
		}
		prior, err := c.claimJobRunKey(app, key, requestHash, job)
		if err != nil || prior != nil {
			return prior, err
		}
		if _, err := c.jobRunKeyRepo.MarkStarted(app.ID, key, job.ID); err != nil {
			return nil, err
		}
		return job, nil
	}
	return nil, nil
}

// claimJobRunKey claims key for answer. A nil job means the claim is the
// caller's and it should start the job; otherwise the returned job is the
// earlier request's and nothing must be started.
func (c *controllerAPI) claimJobRunKey(app *ct.App, key, requestHash string, answer *ct.Job) (*ct.Job, error) {
	prior, claimed, err := c.jobRunKeyRepo.Claim(app.ID, key, requestHash, answer)
	if err == data.ErrJobRunKeyBusy {
		return nil, jobRunKeyRetry("idempotency key %q is changing; retry", key)
	} else if err != nil {
		return nil, err
	}
	if claimed {
		return nil, nil
	}
	job, stale, err := c.resolveJobRun(app, key, requestHash, prior)
	if err != nil || job != nil {
		return job, err
	}
	took, err := c.jobRunKeyRepo.TakeOver(stale, answer)
	if err != nil {
		return nil, err
	}
	if !took {
		return nil, jobRunKeyRetry("idempotency key %q changed while it was being taken over; retry", key)
	}
	logger.Warn("took over a job run key whose job was never started", "app", app.ID, "key", key, "old.job.id", stale.Job.ID, "new.job.id", answer.ID, "age", stale.Age)
	return nil, nil
}

// jobNotStarted reports whether a failed AddJob proves that the host did
// not start the job, so the key can be freed for a repeat (which may pick
// another host):
//
//   - the request never left: the connection to the host could not be made;
//   - the host received it and refused it (its JSON error or an error
//     status), other than "exists", which says the job is there.
//
// A timeout or a connection that broke after the request was sent proves
// nothing: the host may accept the job after the caller gave up.
func jobNotStarted(err error) bool {
	if err == nil {
		return false
	}
	var je httphelper.JSONError
	if errors.As(err, &je) {
		return je.Code != httphelper.ObjectExistsErrorCode && je.Code != httphelper.ConflictErrorCode
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	msg := err.Error()
	if strings.Contains(msg, "unexpected status 409") {
		return false
	}
	return strings.Contains(msg, "unexpected status ")
}

// scheduleError is the answer for a job that its host did not take. A request that the
// host calls invalid stays invalid: the client must not send it again.
func scheduleError(err error) error {
	e := httphelper.JSONError{Code: httphelper.UnknownErrorCode, Message: fmt.Sprintf("schedule failed: %s", err)}
	var je httphelper.JSONError
	if errors.As(err, &je) && je.Code == httphelper.ValidationErrorCode {
		e.Code, e.Message, e.Detail = je.Code, "schedule failed: "+je.Message, je.Detail
	}
	return e
}

// stopSurplusJob stops the job of a request whose key was taken over while
// the host was accepting it.
func stopSurplusJob(h interface{ StopJob(string) error }, jobID string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = h.StopJob(jobID); err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
	}
	return err
}
