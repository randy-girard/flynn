package main

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestCompileAboutToStart(t *testing.T) {
	for state, want := range map[ct.JobState]bool{
		ct.JobStatePending: true,
		// The scheduler does not write the row again before it places a blocked job.
		ct.JobStateBlocked:  true,
		ct.JobStateStarting: true,
		ct.JobStateUp:       false,
		ct.JobStateStopping: false,
		ct.JobStateDown:     false,
	} {
		if got := compileAboutToStart(&ct.Job{Type: "slugbuilder", State: state}); got != want {
			t.Errorf("%s: %v, want %v", state, got, want)
		}
		if compileAboutToStart(&ct.Job{Type: "web", State: state}) {
			t.Errorf("a %s web job is no compile", state)
		}
	}
}
