package types

import (
	"strings"
	"testing"
	"time"
)

func TestShouldProbeScaleStall(t *testing.T) {
	if ShouldProbeScaleStall(DefaultScaleTimeout) {
		t.Fatal("CLI DefaultScaleTimeout must not enable stall probes")
	}
	if ShouldProbeScaleStall(time.Duration(DefaultDeployTimeout) * time.Second) {
		t.Fatal("DefaultDeployTimeout must not enable stall probes")
	}
	if !ShouldProbeScaleStall(5 * time.Minute) {
		t.Fatal("plugin/bootstrap 5m waits must probe stuck starts")
	}
	if !ShouldProbeScaleStall(10 * time.Minute) {
		t.Fatal("system-app 10m ceiling must probe stuck starts")
	}
}

func TestScaleStartingStuckTimeoutIsNotADeployTimeout(t *testing.T) {
	ceiling := 10 * time.Minute
	if ScaleStartingStuckTimeout >= ceiling {
		t.Fatalf("ScaleStartingStuckTimeout=%s must be far below the 10m system deploy ceiling", ScaleStartingStuckTimeout)
	}
	if ScaleStartingStuckTimeout > time.Minute {
		t.Fatalf("ScaleStartingStuckTimeout=%s should fail in tens of seconds, not minutes", ScaleStartingStuckTimeout)
	}
	if ScaleJobListProbeTimeout >= ScaleStartingStuckTimeout {
		t.Fatalf("JobList probe %s must be shorter than stuck-starting %s", ScaleJobListProbeTimeout, ScaleStartingStuckTimeout)
	}
}

func TestErrJobsStuckStartingIgnoresPending(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{}
	pending := &Job{
		UUID:      "pending-uuid",
		ReleaseID: "rel-1",
		Type:      "web",
		State:     JobStatePending,
	}
	if err := ErrJobsStuckStarting([]*Job{pending}, "rel-1", now.Add(time.Hour), seen); err != nil {
		t.Fatalf("pending jobs must wait for placement, got %v", err)
	}
}

func TestErrJobsStuckStartingFailsAfterTimeout(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{}
	job := &Job{
		ID:        "node1-abc",
		UUID:      "abc",
		HostID:    "node1",
		ReleaseID: "rel-1",
		Type:      "app",
		State:     JobStateStarting,
	}
	if err := ErrJobsStuckStarting([]*Job{job}, "rel-1", now, seen); err != nil {
		t.Fatalf("first observation must start the clock, got %v", err)
	}
	if err := ErrJobsStuckStarting([]*Job{job}, "rel-1", now.Add(ScaleStartingStuckTimeout-time.Second), seen); err != nil {
		t.Fatalf("still inside the stuck window, got %v", err)
	}
	err := ErrJobsStuckStarting([]*Job{job}, "rel-1", now.Add(ScaleStartingStuckTimeout+time.Second), seen)
	if err == nil {
		t.Fatal("host-accepted starting job must fail fast")
	}
	if !strings.Contains(err.Error(), "jobs stuck in starting") {
		t.Fatalf("error %q must name stuck starting", err)
	}
	if !strings.Contains(err.Error(), "node1-abc") {
		t.Fatalf("error %q must list the stuck job", err)
	}
	if strings.Contains(err.Error(), "layers") {
		t.Fatalf("error %q: the host said nothing about layers", err)
	}
}

func TestErrJobsStuckStartingDoesNotUseCreatedAt(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{}
	created := now.Add(-20 * time.Minute)
	job := &Job{
		ID:        "node1-abc",
		UUID:      "abc",
		HostID:    "node1",
		ReleaseID: "rel-1",
		Type:      "app",
		State:     JobStateStarting,
		CreatedAt: &created,
	}
	if err := ErrJobsStuckStarting([]*Job{job}, "rel-1", now, seen); err != nil {
		t.Fatalf("CreatedAt includes pending time; first starting observation must not fail, got %v", err)
	}
}

func TestErrJobsStuckStartingIgnoresOtherReleasesAndUpJobs(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{
		"node1-old": now.Add(-time.Hour),
		"node1-up":  now.Add(-time.Hour),
	}
	jobs := []*Job{
		{ID: "node1-old", UUID: "old", HostID: "node1", ReleaseID: "rel-old", Type: "app", State: JobStateStarting},
		{ID: "node1-up", UUID: "up", HostID: "node1", ReleaseID: "rel-1", Type: "app", State: JobStateUp},
	}
	if err := ErrJobsStuckStarting(jobs, "rel-1", now, seen); err != nil {
		t.Fatalf("up jobs and other releases must not fail the scale, got %v", err)
	}
	if _, ok := seen["node1-old"]; ok {
		t.Fatal("seen entries for jobs not in the current starting set must be pruned")
	}
}

func TestErrJobsStuckStartingClearsClockWhenJobLeavesStarting(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{}
	job := &Job{
		ID:        "node1-abc",
		UUID:      "abc",
		HostID:    "node1",
		ReleaseID: "rel-1",
		Type:      "app",
		State:     JobStateStarting,
	}
	if err := ErrJobsStuckStarting([]*Job{job}, "rel-1", now, seen); err != nil {
		t.Fatal(err)
	}
	up := *job
	up.State = JobStateUp
	if err := ErrJobsStuckStarting([]*Job{&up}, "rel-1", now.Add(time.Minute), seen); err != nil {
		t.Fatal(err)
	}
	if _, ok := seen["node1-abc"]; ok {
		t.Fatal("clock must reset when the job leaves starting")
	}
}

func TestErrScaleJobListHung(t *testing.T) {
	err := ErrScaleJobListHung(ScaleJobListProbeTimeout)
	if err == nil || !strings.Contains(err.Error(), "JobList did not return") {
		t.Fatalf("got %v", err)
	}
}

func TestScaleSatisfied(t *testing.T) {
	jobs := []*Job{
		{ID: "a", ReleaseID: "old", Type: "web", State: JobStateUp},
		{ID: "b", ReleaseID: "old", Type: "web", State: JobStateDown},
		{ID: "c", ReleaseID: "new", Type: "web", State: JobStateUp},
	}
	if !ScaleSatisfied(jobs, "old", map[string]int{"web": 1}) {
		t.Fatal("one up old web job must satisfy web=1")
	}
	if ScaleSatisfied(jobs, "old", map[string]int{"web": 0}) {
		t.Fatal("an up job must not satisfy web=0")
	}
	if ScaleSatisfied(jobs, "old", map[string]int{"web": 1, "worker": 1}) {
		t.Fatal("missing worker job must not satisfy worker=1")
	}
	if ScaleSatisfied(jobs, "old", map[string]int{}) {
		t.Fatal("an up job of an omitted type must not satisfy")
	}
	for _, state := range []JobState{JobStateStarting, JobStatePending, JobStateBlocked} {
		waits := append(jobs, &Job{ID: "d", ReleaseID: "old", Type: "worker", State: state})
		if ScaleSatisfied(waits, "old", map[string]int{"web": 1}) {
			t.Fatalf("a %s job must not satisfy", state)
		}
	}
	if ScaleSatisfied(jobs, "old", nil) {
		t.Fatal("nil processes must not satisfy")
	}
}

// NEW-220: a job that waits for a host counts, like one that is about to start.
func TestJobIsRunning(t *testing.T) {
	for state, want := range map[JobState]bool{
		JobStatePending: true, JobStateBlocked: true, JobStateStarting: true, JobStateUp: true,
		JobStateStopping: false, JobStateDown: false,
	} {
		if got := JobIsRunning(&Job{State: state}); got != want {
			t.Errorf("%s: %v, want %v", state, got, want)
		}
	}
}

// The host still fetches or unpacks the layers of the image: one layer of a big image took
// 49 s and the update of the cluster ended (CORE-101). The clock starts when that is over.
func TestErrJobsStuckStartingDoesNotCountTheTimeOfImageLayers(t *testing.T) {
	now := time.Now()
	seen := map[string]time.Time{}
	job := &Job{ID: "node1-abc", UUID: "abc", HostID: "node1", ReleaseID: "rel-1", Type: "app", State: JobStateStarting}
	check := func() error { return ErrJobsStuckStarting([]*Job{job}, "rel-1", now, seen) }
	step := ScaleStartingStuckTimeout / 2
	// The clock of the host is not the one of the client.
	hostClock := now.Add(-time.Hour)
	for i := 0; i < 10; i++ {
		at := hostClock.Add(time.Duration(i) * step)
		job.LayersAt = &at
		if err := check(); err != nil {
			t.Fatalf("after %s of layers: %v", time.Duration(i)*step, err)
		}
		now = now.Add(step)
	}
	if err := check(); err != nil {
		t.Fatalf("%s after the last layer: %v", step, err)
	}
	now = now.Add(step)
	err := check()
	if err == nil {
		t.Fatal("a start that hangs after its layers must fail too")
	}
	if !strings.Contains(err.Error(), "node1-abc") || !strings.Contains(err.Error(), "after its image layers") {
		t.Fatalf("the error must name the job, and that the layers are not what hangs: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("one job has one clock: %v", seen)
	}
}

func TestJobsLoadingLayers(t *testing.T) {
	at := time.Now()
	jobs := []*Job{
		nil,
		{ID: "n1-a", HostID: "n1", ReleaseID: "rel-1", Type: "web", State: JobStateStarting, LayersAt: &at},
		{ID: "n1-b", HostID: "n1", ReleaseID: "rel-1", Type: "web", State: JobStateStarting},
		{ID: "n1-c", HostID: "n1", ReleaseID: "rel-1", Type: "web", State: JobStateUp, LayersAt: &at},
		{ID: "n1-d", HostID: "n1", ReleaseID: "rel-0", Type: "web", State: JobStateStarting, LayersAt: &at},
	}
	if got := JobsLoadingLayers(jobs, "rel-1"); got != "web n1-a host=n1" {
		t.Fatalf("got %q", got)
	}
}
