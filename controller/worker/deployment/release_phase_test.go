package deployment

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// releaseRunController is a controller whose POST /apps/<app>/jobs honours
// idempotency_key the way the real one does (EDGE-80): a key it has seen is
// answered with the first job and starts nothing.
type releaseRunController struct {
	*fakeFormationCluster

	rmu sync.Mutex
	// failAfterStart fails that many run requests after the job was started
	// (the request timed out on the way back).
	failAfterStart int
	// failBeforeStart fails that many run requests before anything started.
	failBeforeStart int
	// rejectKey answers a keyed request the way a controller from before
	// EDGE-80 does: 404, it has no keyed run path.
	rejectKey bool
	// listed is what the job list shows besides the cluster's own jobs.
	listed []*ct.Job
	// neverDone keeps every job running.
	neverDone bool
	// waited is the job ids the deploy polled.
	waited  []string
	started []*ct.Job
	keys    []string
	byKey   map[string]*ct.Job
}

var errRunTimeout = errors.New(`Post "http://controller.discoverd/apps/app/jobs": net/http: timeout awaiting response headers`)

func (r *releaseRunController) RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.keys = append(r.keys, req.IdempotencyKey)
	if r.rejectKey && req.IdempotencyKey != "" {
		return nil, controller.ErrNotFound
	}
	if r.failBeforeStart > 0 {
		r.failBeforeStart--
		return nil, errRefused
	}
	job, known := r.byKey[req.IdempotencyKey]
	if req.IdempotencyKey == "" || !known {
		job = &ct.Job{ID: fmt.Sprintf("h1-release-%d", len(r.started)+1), ReleaseID: req.ReleaseID, Type: req.Type}
		r.started = append(r.started, job)
		if req.IdempotencyKey != "" {
			if r.byKey == nil {
				r.byKey = map[string]*ct.Job{}
			}
			r.byKey[req.IdempotencyKey] = job
		}
	}
	if r.failAfterStart > 0 {
		r.failAfterStart--
		return nil, errRunTimeout
	}
	return job, nil
}

func (r *releaseRunController) GetJob(appID, jobID string) (*ct.Job, error) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.waited = append(r.waited, jobID)
	if r.neverDone {
		return &ct.Job{ID: jobID, State: ct.JobStateUp}, nil
	}
	zero := int32(0)
	return &ct.Job{ID: jobID, State: ct.JobStateDown, ExitStatus: &zero}, nil
}

// JobList is the fake cluster's jobs plus listed.
func (r *releaseRunController) JobList(appID string) ([]*ct.Job, error) {
	jobs, err := r.fakeFormationCluster.JobList(appID)
	r.rmu.Lock()
	defer r.rmu.Unlock()
	return append(jobs, r.listed...), err
}

func releasePhaseJob(client *releaseRunController) *DeployJob {
	return &DeployJob{
		Deployment: &ct.Deployment{ID: "dep-1", AppID: "app", NewReleaseID: "new"},
		client:     client, logger: log15.New(), stop: make(chan struct{}),
		newRelease: &ct.Release{ID: "new", Processes: map[string]ct.ProcessType{ct.ProcessTypeRelease: {Args: []string{"migrate"}}}},
	}
}

// EDGE-80: the run request for the release command timed out after the
// controller started the job. The deploy must send it again, and the second
// request must not start a second release command.
func TestReleasePhaseRetriesRunWithoutStartingTwice(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), failAfterStart: 1}
	d := releasePhaseJob(c)
	if err := d.runReleasePhase(log15.New()); err != nil {
		t.Fatalf("release phase failed on one timed-out run request: %v", err)
	}
	if len(c.keys) != 2 {
		t.Fatalf("run requests = %d, want 2 (one retry)", len(c.keys))
	}
	if c.keys[0] == "" || c.keys[0] != c.keys[1] {
		t.Fatalf("run requests carried keys %q, want the same non-empty key", c.keys)
	}
	if c.keys[0] != "deployment:dep-1" {
		t.Fatalf("key = %q, want deployment:dep-1", c.keys[0])
	}
	if len(c.started) != 1 {
		t.Fatalf("release command started %d times, want once", len(c.started))
	}
}

// A refused connection before anything started is retried too.
func TestReleasePhaseRetriesRefusedRun(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), failBeforeStart: 2}
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatalf("release phase failed on a refused run request: %v", err)
	}
	if len(c.started) != 1 || len(c.keys) != 3 {
		t.Fatalf("started=%d requests=%d, want 1 and 3", len(c.started), len(c.keys))
	}
}

// A controller from before EDGE-80 refuses the key. The deploy then runs the
// release command the old way: once, without a key.
func TestReleasePhaseFallsBackWhenControllerRefusesTheKey(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), rejectKey: true}
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatalf("release phase failed against a controller without idempotency_key: %v", err)
	}
	if len(c.started) != 1 || len(c.keys) != 2 || c.keys[1] != "" {
		t.Fatalf("started=%d keys=%q, want one job and a second request without a key", len(c.started), c.keys)
	}
}

// The unkeyed fallback is never retried: a timed-out unkeyed request may
// have started the job.
func TestReleasePhaseUnkeyedFallbackIsNotRetried(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), rejectKey: true, failAfterStart: 1}
	err := releasePhaseJob(c).runReleasePhase(log15.New())
	if err == nil {
		t.Fatal("a timed-out unkeyed run request was retried or ignored")
	}
	if len(c.started) != 1 {
		t.Fatalf("release command started %d times, want once", len(c.started))
	}
}

// A keyed request that failed and whose retry is then refused as unknown (a
// roll with old and new controllers) must not fall back to an unkeyed run:
// the first request may have started the job.
func TestReleasePhaseNoUnkeyedFallbackAfterATransientFailure(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), failAfterStart: 1}
	d := releasePhaseJob(c)
	// the first request reaches a new controller and times out; from then
	// on an old controller answers.
	d.client = &flipToRejecting{releaseRunController: c}
	err := d.runReleasePhase(log15.New())
	if err == nil {
		t.Fatal("want an error, the run cannot be made safe")
	}
	if len(c.started) != 1 {
		t.Fatalf("release command started %d times, want once", len(c.started))
	}
}

type flipToRejecting struct {
	*releaseRunController
	calls int
}

func (f *flipToRejecting) RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error) {
	f.calls++
	if f.calls > 1 {
		f.releaseRunController.rmu.Lock()
		f.releaseRunController.rejectKey = true
		f.releaseRunController.rmu.Unlock()
	}
	return f.releaseRunController.RunJobDetached(appID, req)
}

// The worker is told to stop while it retries the run request. The
// deployment must be left for the next worker, not rolled back: the first
// request may have started the command.
func TestReleasePhaseStopDuringRunRetryLeavesTheDeploymentRunning(t *testing.T) {
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), failBeforeStart: 1 << 20}
	d := releasePhaseJob(c)
	go func() { time.Sleep(300 * time.Millisecond); close(d.stop) }()
	err := d.runReleasePhase(log15.New())
	if got := deploymentOutcomeFor(err); got != outcomeLeaveRunning {
		t.Fatalf("outcome = %d for %v, want leave-running", got, err)
	}
}

// The same when the worker is told to stop while the command runs.
func TestReleasePhaseStopDuringWaitLeavesTheDeploymentRunning(t *testing.T) {
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), neverDone: true}
	d := releasePhaseJob(c)
	go func() { time.Sleep(300 * time.Millisecond); close(d.stop) }()
	err := d.runReleasePhase(log15.New())
	if got := deploymentOutcomeFor(err); got != outcomeLeaveRunning {
		t.Fatalf("outcome = %d for %v, want leave-running", got, err)
	}
	if len(c.started) != 1 {
		t.Fatalf("started %d", len(c.started))
	}
}

// A release job of this release that is still running (an earlier attempt
// at this deployment, or a deploy that gave up on its run request) is waited
// for; no second one is started.
func TestReleasePhaseWaitsForARunningReleaseJob(t *testing.T) {
	shortTransientBudgets(t)
	for _, state := range []ct.JobState{ct.JobStatePending, ct.JobStateStarting, ct.JobStateUp} {
		c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
		c.listed = []*ct.Job{{ID: "h1-earlier", ReleaseID: "new", Type: ct.ProcessTypeRelease, State: state}}
		if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
			t.Fatal(err)
		}
		if len(c.started) != 0 || len(c.keys) != 0 {
			t.Fatalf("state %s: started %d jobs with %d requests, want none", state, len(c.started), len(c.keys))
		}
		if len(c.waited) == 0 || c.waited[0] != "h1-earlier" {
			t.Fatalf("state %s: waited for %v, want h1-earlier", state, c.waited)
		}
	}
}

// Worker 1 started the keyed job on a new controller and was replaced.
// Worker 2 takes the deployment over and is answered by an old controller
// (404). It must not run the command a second time without a key: the job
// list shows the first one.
func TestReleasePhaseSecondWorkerOldControllerDoesNotStartAgain(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	d1 := releasePhaseJob(c)
	first, err := d1.startReleaseJob(ct.ReleasePhaseNewJob(d1.newRelease), log15.New())
	if err != nil {
		t.Fatal(err)
	}
	c.rejectKey = true
	c.listed = []*ct.Job{{ID: first.ID, ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateUp}}
	d2 := releasePhaseJob(c)
	job, err := d2.startReleaseJob(ct.ReleasePhaseNewJob(d2.newRelease), log15.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.started) != 1 || job.ID != first.ID {
		t.Fatalf("started %d jobs, second worker got %s; want the first job %s and no second start", len(c.started), job.ID, first.ID)
	}
}

// A later deployment of a release whose command already succeeded does not
// run it again; one whose command failed does.
func TestReleasePhaseLaterDeploymentOfTheSameRelease(t *testing.T) {
	shortTransientBudgets(t)
	zero, one := int32(0), int32(1)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	c.listed = []*ct.Job{{ID: "h1-old", ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateDown, ExitStatus: &zero}}
	d := releasePhaseJob(c)
	d.Deployment.ID = "dep-2"
	if err := d.runReleasePhase(log15.New()); err != nil {
		t.Fatal(err)
	}
	if len(c.started) != 0 {
		t.Fatalf("a succeeded release command was run again (%d starts)", len(c.started))
	}
	c.listed[0].ExitStatus = &one
	if err := d.runReleasePhase(log15.New()); err != nil {
		t.Fatal(err)
	}
	if len(c.started) != 1 || c.keys[0] != "deployment:dep-2" {
		t.Fatalf("after a failed run: starts=%d keys=%q, want one with the new deployment's key", len(c.started), c.keys)
	}
}

// The run request is retried for longer than the controller's start grace,
// so a claim whose request died can be taken over within one deploy.
func TestReleaseRunRetryBudgetOutlastsTheStartGrace(t *testing.T) {
	const controllerStartGrace = 2 * time.Minute // controller/job_run_key.go jobRunKeyStartGrace
	if releaseRunRetryBudget <= controllerStartGrace {
		t.Fatalf("releaseRunRetryBudget = %s, must be longer than %s", releaseRunRetryBudget, controllerStartGrace)
	}
}
