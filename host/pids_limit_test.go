package main

import (
	"syscall"
	"testing"

	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/typeconv"
)

func TestJobPidsLimitDefault(t *testing.T) {
	if got := jobPidsLimit(nil); got != resource.DefaultPidsLimit {
		t.Fatalf("nil job = %d, want %d", got, resource.DefaultPidsLimit)
	}
	if got := jobPidsLimit(&host.Job{}); got != resource.DefaultPidsLimit {
		t.Fatalf("empty job = %d, want %d", got, resource.DefaultPidsLimit)
	}
	if got := jobPidsLimit(&host.Job{Resources: resource.Resources{}}); got != resource.DefaultPidsLimit {
		t.Fatalf("empty resources = %d, want %d", got, resource.DefaultPidsLimit)
	}
}

func TestJobPidsLimitOverride(t *testing.T) {
	job := &host.Job{Resources: resource.Resources{
		resource.TypeMaxProcs: resource.Spec{Limit: typeconv.Int64Ptr(128)},
	}}
	if got := jobPidsLimit(job); got != 128 {
		t.Fatalf("override = %d, want 128", got)
	}
}

func TestJobPidsLimitNonPositiveUsesDefault(t *testing.T) {
	for _, n := range []int64{0, -1} {
		job := &host.Job{Resources: resource.Resources{
			resource.TypeMaxProcs: resource.Spec{Limit: typeconv.Int64Ptr(n)},
		}}
		if got := jobPidsLimit(job); got != resource.DefaultPidsLimit {
			t.Fatalf("max_procs=%d => %d, want default %d", n, got, resource.DefaultPidsLimit)
		}
	}
}

func TestJobPidsLimitAppliesToSystemAndBuild(t *testing.T) {
	system := &host.Job{Partition: "system"}
	if got := jobPidsLimit(system); got != resource.DefaultPidsLimit {
		t.Fatalf("system job = %d, want default", got)
	}
	build := &host.Job{Metadata: map[string]string{"flynn-controller.type": "dockerbuilder"}}
	if got := jobPidsLimit(build); got != resource.DefaultPidsLimit {
		t.Fatalf("build job = %d, want default", got)
	}
}

// The kernel counts RLIMIT_NPROC per user, over all jobs of the host. Databases run as the same
// uid there, so the limit of one job would count the threads of all others: with enough of them a
// Postgres cannot fork, or a Kafka cannot start. The cgroup limits each job on its own.
func TestJobsDoNotShareALimitOfProcesses(t *testing.T) {
	job := &host.Job{Resources: resource.Resources{
		resource.TypeMaxFD:    {Request: typeconv.Int64Ptr(100), Limit: typeconv.Int64Ptr(200)},
		resource.TypeMaxProcs: {Request: typeconv.Int64Ptr(128), Limit: typeconv.Int64Ptr(128)},
	}}
	for name, job := range map[string]*host.Job{"with max_procs": job, "without": {}} {
		var nproc, nofile []uint64
		for _, l := range jobRlimits(job) {
			switch l.Type {
			case RLIMIT_NPROC:
				nproc = append(nproc, l.Soft, l.Hard)
			case syscall.RLIMIT_NOFILE:
				nofile = append(nofile, l.Soft, l.Hard)
			}
		}
		if len(nproc) != 2 || nproc[0] != unlimited || nproc[1] != unlimited {
			t.Errorf("%s: RLIMIT_NPROC is %v, not without a limit", name, nproc)
		}
		if want := job.Resources != nil; (len(nofile) == 2) != want || want && (nofile[0] != 100 || nofile[1] != 200) {
			t.Errorf("%s: RLIMIT_NOFILE is %v", name, nofile)
		}
	}
	if got := jobPidsLimit(job); got != 128 {
		t.Errorf("pids.max is %d, not 128", got)
	}
}
