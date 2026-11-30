package main

import (
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

// TestOneOffBuildQuotaUsesNetpolicy: the one-off memory quota counts a job
// as a 12 GiB build exactly when the host will give it the build cgroup
// (netpolicy.IsBuildJob). The step-1 characterisation differed in two rows:
// an app named builder without flynn-system-app (a tenant app, web or
// one-off, or a job on the system partition only) was counted as a build,
// although the host gives it its own memory limit.
func TestOneOffBuildQuotaUsesNetpolicy(t *testing.T) {
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		mb, err := oneOffMemoryMB(tc.Job, true)
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		want := netpolicy.IsBuildJob(tc.Job)
		if got := mb == 12*1024; got != want {
			t.Errorf("%s: build quota = %v (%d MB), want %v", tc.Name, got, mb, want)
		}
	}
}
