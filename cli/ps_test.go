package main

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestPsListsJobsThatRunOrWait(t *testing.T) {
	for state, want := range map[ct.JobState]bool{
		ct.JobStateUp:       true,
		ct.JobStatePending:  true,
		ct.JobStateBlocked:  true,
		ct.JobStateStarting: false,
		ct.JobStateStopping: false,
		ct.JobStateDown:     false,
	} {
		if got := psListsJob(&ct.Job{State: state}, false); got != want {
			t.Errorf("%s: listed %v, want %v", state, got, want)
		}
		if !psListsJob(&ct.Job{State: state}, true) {
			t.Errorf("%s: not listed with --all", state)
		}
	}
}
