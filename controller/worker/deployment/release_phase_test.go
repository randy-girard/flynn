package deployment

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	worker "github.com/randy-girard/flynn/controller/worker/types"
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
	// EDGE-80 does: 404, it has no keyed run path. rejectFirst does so for
	// that many keyed requests only (old instances not yet replaced).
	rejectKey   bool
	rejectFirst int
	// appGone makes GetApp answer 404.
	appGone bool
	// noExit ends every job without an exit status; noExitPolls does so
	// for that many polls, then the job shows exit 0 (its host is followed
	// again). releaseGone makes GetRelease answer 404.
	noExit      bool
	noExitPolls int
	releaseGone bool
	// listed is what the job list shows besides the cluster's own jobs.
	listed []*ct.Job
	// neverDone keeps every job running. meta is the meta of the job that the deploy polls.
	neverDone bool
	meta      map[string]string
	// stopped is the jobs that the deploy stopped, noStop makes that fail.
	stopped []string
	noStop  bool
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
	if req.IdempotencyKey != "" && (r.rejectKey || r.rejectFirst > 0) {
		if r.rejectFirst > 0 {
			r.rejectFirst--
		}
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
		return &ct.Job{ID: jobID, State: ct.JobStateUp, Meta: r.meta}, nil
	}
	if r.noExit || r.noExitPolls > 0 {
		if r.noExitPolls > 0 {
			r.noExitPolls--
		}
		return &ct.Job{ID: jobID, State: ct.JobStateDown}, nil
	}
	zero := int32(0)
	return &ct.Job{ID: jobID, State: ct.JobStateDown, ExitStatus: &zero}, nil
}

func (r *releaseRunController) DeleteJob(appID, jobID string) error {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.stopped = append(r.stopped, jobID)
	if r.noStop {
		return errors.New("the host does not answer")
	}
	return nil
}

func (r *releaseRunController) GetApp(appID string) (*ct.App, error) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	if r.appGone {
		return nil, controller.ErrNotFound
	}
	return &ct.App{ID: appID}, nil
}

func (r *releaseRunController) GetRelease(id string) (*ct.Release, error) {
	r.rmu.Lock()
	gone := r.releaseGone
	r.rmu.Unlock()
	if gone {
		return nil, controller.ErrNotFound
	}
	return &ct.Release{ID: id}, nil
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

// A controller instance from before EDGE-80 has no keyed run path and
// answers 404. The deploy sends the request again until a current instance
// answers, and never sends a run without a key.
func TestReleasePhaseRetriesUntilACurrentControllerAnswers(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), rejectFirst: 3}
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatalf("release phase failed while old controller instances were still answering: %v", err)
	}
	if len(c.started) != 1 || len(c.keys) != 4 {
		t.Fatalf("started=%d requests=%d, want 1 and 4", len(c.started), len(c.keys))
	}
	for _, k := range c.keys {
		if k != "deployment:dep-1" {
			t.Fatalf("a run request was sent with key %q", k)
		}
	}
}

// When only old controllers answer, the deploy fails after its budget. It
// does not fall back to a run without a key, whatever happened before: a
// timed-out keyed request, or a worker it replaced, may have started the
// command on a current instance.
func TestReleasePhaseNeverRunsWithoutAKey(t *testing.T) {
	shortTransientBudgets(t)
	for _, failAfterStart := range []int{0, 1} {
		c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), failAfterStart: failAfterStart}
		d := releasePhaseJob(c)
		d.client = &flipToRejecting{releaseRunController: c, after: failAfterStart}
		err := d.runReleasePhase(log15.New())
		if err == nil {
			t.Fatal("want an error: no current controller answered")
		}
		if !strings.Contains(err.Error(), "keyed-jobs") {
			t.Fatalf("error does not name the cause: %v", err)
		}
		if len(c.started) != failAfterStart {
			t.Fatalf("release command started %d times, want %d", len(c.started), failAfterStart)
		}
		for _, k := range c.keys {
			if k == "" {
				t.Fatal("a run request without a key was sent")
			}
		}
	}
}

// flipToRejecting answers like a current controller for `after` requests,
// then like an old one.
type flipToRejecting struct {
	*releaseRunController
	after int
	calls int
}

func (f *flipToRejecting) RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error) {
	f.calls++
	if f.calls > f.after {
		f.releaseRunController.rmu.Lock()
		f.releaseRunController.rejectKey = true
		f.releaseRunController.rmu.Unlock()
	}
	return f.releaseRunController.RunJobDetached(appID, req)
}

// A 404 because the app is gone is an answer, not an old controller: the
// deploy fails at once.
func TestReleasePhaseFailsFastWhenTheAppIsGone(t *testing.T) {
	shortTransientBudgets(t)
	releaseRunRetryBudget = time.Minute
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), rejectKey: true, appGone: true}
	start := time.Now()
	err := releasePhaseJob(c).runReleasePhase(log15.New())
	if err == nil || !errors.Is(err, controller.ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
}

// A 404 because the release was deleted is an answer too.
func TestReleasePhaseFailsFastWhenTheReleaseIsGone(t *testing.T) {
	shortTransientBudgets(t)
	releaseRunRetryBudget = time.Minute
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), rejectKey: true, releaseGone: true}
	start := time.Now()
	err := releasePhaseJob(c).runReleasePhase(log15.New())
	if err == nil || !errors.Is(err, controller.ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
}

// The scheduler marks a job down without an exit status when it stops
// following the job's host, and corrects the row when the host is back. A
// deploy that waits for the job gives the row time and takes the exit
// status that then shows.
func TestReleasePhaseWaitsForAnExitStatusToShow(t *testing.T) {
	shortTransientBudgets(t)
	releaseNoExitGrace = 30 * time.Second
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), noExitPolls: 2}
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatalf("a job whose exit status showed after two polls failed the deploy: %v", err)
	}
	if len(c.started) != 1 {
		t.Fatalf("started %d", len(c.started))
	}
}

// A release job of an earlier attempt that went down without an exit
// status a moment ago may still be running on a host that is not followed:
// the deploy fails and does not start the command beside it. Once that is
// long ago the job is taken as lost and the command runs.
func TestReleasePhaseDoesNotRunBesideAnUnsettledJob(t *testing.T) {
	shortTransientBudgets(t)
	recent, old := time.Now().Add(-time.Minute), time.Now().Add(-time.Hour)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	c.listed = []*ct.Job{{ID: "h1-flap", ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateDown, UpdatedAt: &recent}}
	err := releasePhaseJob(c).runReleasePhase(log15.New())
	if err == nil || !strings.Contains(err.Error(), "h1-flap") {
		t.Fatalf("err = %v, want a refusal that names the job", err)
	}
	if len(c.started) != 0 {
		t.Fatalf("the command was started %d times beside a job whose outcome is unknown", len(c.started))
	}
	c.listed[0].UpdatedAt = &old
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatal(err)
	}
	if len(c.started) != 1 {
		t.Fatalf("started %d, want the command to run once the lost job is old", len(c.started))
	}
}

// A release job that ends without an exit status (its host was lost, or it
// never started) did not run the command to its end: the deploy fails, it
// does not move traffic to the new release.
func TestReleasePhaseJobWithoutExitStatusFailsTheDeploy(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), noExit: true}
	err := releasePhaseJob(c).runReleasePhase(log15.New())
	if err == nil || !strings.Contains(err.Error(), "without an exit status") {
		t.Fatalf("err = %v, want the missing exit status", err)
	}
	// and a later attempt does not take that job for a completed run
	c2 := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	c2.listed = []*ct.Job{{ID: "h1-lost", ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateDown}}
	if err := releasePhaseJob(c2).runReleasePhase(log15.New()); err != nil {
		t.Fatal(err)
	}
	if len(c2.started) != 1 {
		t.Fatalf("a release job with no exit status was taken for a completed run (%d starts)", len(c2.started))
	}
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

// Worker 1 started the keyed job and was replaced. Worker 2 takes the
// deployment over while only old controller instances answer the run path.
// It waits for the job the job list shows and starts nothing.
func TestReleasePhaseSecondWorkerWaitsForTheFirstWorkersJob(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	d1 := releasePhaseJob(c)
	first, err := d1.startReleaseJob(ct.ReleasePhaseNewJob(d1.newRelease), log15.New())
	if err != nil {
		t.Fatal(err)
	}
	c.rejectKey = true
	c.listed = []*ct.Job{{ID: first.ID, ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateUp}}
	if err := releasePhaseJob(c).runReleasePhase(log15.New()); err != nil {
		t.Fatal(err)
	}
	if len(c.started) != 1 || len(c.waited) == 0 || c.waited[0] != first.ID {
		t.Fatalf("started %d jobs, waited for %v; want one job and a wait for %s", len(c.started), c.waited, first.ID)
	}
}

// A running release job that never ends fails the deploy at its timeout,
// and the error says which job it waited for.
func TestReleasePhaseStuckEarlierJobErrorNamesTheJob(t *testing.T) {
	shortTransientBudgets(t)
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), neverDone: true}
	c.listed = []*ct.Job{{ID: "h1-stuck", ReleaseID: "new", Type: ct.ProcessTypeRelease, State: ct.JobStateUp}}
	d := releasePhaseJob(c)
	d.timeout = 300 * time.Millisecond
	err := d.runReleasePhase(log15.New())
	if err == nil || !strings.Contains(err.Error(), "h1-stuck") {
		t.Fatalf("err = %v, want the stuck job named", err)
	}
}

// A release command that runs in the room of its deployment, above the quota of the account, does not
// outlive it. Any other goes on: it can be a migration.
func TestReleaseCommandAboveTheQuotaEndsWithTheDeployment(t *testing.T) {
	shortTransientBudgets(t)
	for _, c := range []struct {
		name   string
		meta   map[string]string
		noStop bool
		stops  bool
		want   string
	}{
		{"above the quota", map[string]string{ct.JobMetaAboveQuota: "dep-1"}, false, true, "it was stopped, because the account has no room for it beside its processes"},
		{"it does not stop", map[string]string{ct.JobMetaAboveQuota: "dep-1"}, true, true, "the host does not answer"},
		{"within the quota", nil, false, false, "timed out"},
	} {
		run := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), neverDone: true, meta: c.meta, noStop: c.noStop}
		d := releasePhaseJob(run)
		d.timeout = 300 * time.Millisecond
		if err := d.runReleasePhase(log15.New()); err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if (len(run.stopped) > 0) != c.stops {
			t.Errorf("%s: stopped %v", c.name, run.stopped)
		}
	}
	// The next worker takes it over.
	run := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1"), neverDone: true, meta: map[string]string{ct.JobMetaAboveQuota: "dep-1"}}
	d := releasePhaseJob(run)
	d.timeout = time.Minute
	time.AfterFunc(200*time.Millisecond, func() { close(d.stop) })
	if err := d.runReleasePhase(log15.New()); !errors.Is(err, worker.ErrStopped) || len(run.stopped) != 0 {
		t.Errorf("the worker stops: %v, stopped %v", err, run.stopped)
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
// also for an app whose deploy timeout is shorter, so a claim whose request
// died can be taken over within one deploy.
func TestReleaseRunRetryBudgetOutlastsTheStartGrace(t *testing.T) {
	const controllerStartGrace = 2 * time.Minute // controller/job_run_key.go jobRunKeyStartGrace
	if releaseRunRetryBudget <= controllerStartGrace {
		t.Fatalf("releaseRunRetryBudget = %s, must be longer than %s", releaseRunRetryBudget, controllerStartGrace)
	}
	shortTransientBudgets(t)
	releaseRunRetryBudget = 3 * time.Second
	// 503 for 1.2 s (a claim in its grace), with a deploy timeout that is
	// shorter than that
	c := &releaseRunController{fakeFormationCluster: newFakeFormationCluster("h1")}
	d := releasePhaseJob(c)
	d.timeout = time.Second
	d.client = &busyUntil{releaseRunController: c, until: time.Now().Add(1200 * time.Millisecond)}
	if err := d.runReleasePhase(log15.New()); err != nil {
		t.Fatalf("the run retry was cut to the deploy timeout: %v", err)
	}
	if len(c.started) != 1 {
		t.Fatalf("started %d", len(c.started))
	}
}

// busyUntil answers 503 "still starting" until a time, like a claim in its
// start grace.
type busyUntil struct {
	*releaseRunController
	until time.Time
}

func (b *busyUntil) RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error) {
	if time.Now().Before(b.until) {
		return nil, err503
	}
	return b.releaseRunController.RunJobDetached(appID, req)
}
