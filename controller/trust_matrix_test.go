package main

import (
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

// TestOneOffBuildQuotaCharacterisation pins which shared job shapes the
// one-off memory quota counts as a build job (12 GiB). Written before
// CORE-13's refactor.
func TestOneOffBuildQuotaCharacterisation(t *testing.T) {
	want := map[string]bool{
		// OLD: the app name alone makes a tenant one-off a 12 GiB build job.
		"tenant app named builder, web":                              true,
		"tenant app named builder, one-off":                          true,
		"tenant slugbuilder":                                         true,
		"tenant dockerbuilder":                                       true,
		"image builder (builder/build.go)":                           true,
		"app named builder on the system partition, no system meta":  true,
		"slugbuilder carrying the system marker (no producer today)": true,
	}
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		mb, err := oneOffMemoryMB(tc.Job.Metadata["flynn-controller.app_name"], tc.Job.Metadata["flynn-controller.type"], nil, true)
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		if got := mb == 12*1024; got != want[tc.Name] {
			t.Errorf("%s: build quota = %v (%d MB), want %v", tc.Name, got, mb, want[tc.Name])
		}
	}
}
