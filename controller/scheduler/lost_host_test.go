package main

import (
	"testing"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
)

// lostHostRig is a single database, with its volume on the lost host h2, and the job
// that takes the place of the one that ran there.
func lostHostRig() (*Scheduler, *Job) {
	leader := true
	next := persistSingletonTestJob("mysql")
	markPlaceable(next)
	next.ID = "next"
	next.State = JobStatePending
	next.Formation.Processes = map[string]int{"mysql": 1}
	s := &Scheduler{
		isLeader:          &leader,
		logger:            log15.New(),
		jobs:              Jobs{"next": next},
		hosts:             map[string]*Host{"h1": {ID: "h1", Healthy: true}},
		volumes:           map[string]*Volume{},
		hostVolumeIDs:     map[string]map[string]struct{}{},
		controllerPersist: make(chan interface{}, 100),
	}
	s.volumes["vol"] = &Volume{Volume: ct.Volume{
		ID:        "vol",
		HostID:    "h2",
		AppID:     next.AppID,
		ReleaseID: next.ReleaseID,
		JobType:   next.Type,
		State:     ct.VolumeStateCreated,
		VolumeReq: ct.VolumeReq{Path: "/data"},
	}}
	return s, next
}

// stored is the last state of the job id that s wrote to the controller.
func stored(s *Scheduler, id string) (state ct.JobState) {
	for {
		select {
		case v := <-s.controllerPersist:
			if j, ok := v.(*ct.Job); ok && j.UUID == id {
				state = j.State
			}
		default:
			return state
		}
	}
}

// NEW-220: the failover watches take a pending job for a primary that is about to start.
func TestJobForALostHostIsStoredAsBlocked(t *testing.T) {
	s, next := lostHostRig()
	req := &PlacementRequest{Job: next, Err: make(chan error, 1)}
	s.HandlePlacementRequest(req)
	if err := <-req.Err; err != ErrHostIsDown {
		t.Fatalf("placement says %v, want %v", err, ErrHostIsDown)
	}
	if got := stored(s, "next"); got != ct.JobStateBlocked {
		t.Fatalf("stored as %q, want blocked", got)
	}
	// The scheduler tries again whenever it hears of another host.
	s.placementRequests = make(chan *PlacementRequest)
	s.maybeStartBlockedJobs(s.hosts["h1"])
	s.applyControllerJobList([]*ct.Job{{UUID: "next", State: ct.JobStateBlocked}})
	s.HandlePlacementRequest(<-s.placementRequests)
	if got := stored(s, "next"); got != ct.JobStateBlocked {
		t.Fatalf("after another try stored as %q, want blocked", got)
	}
}

// NEW-221: flynn-host was away for some minutes while the database ran on. The job that
// was made in the meantime started on another host with a second, empty volume.
func TestSurplusJobGetsNoVolumeOfItsOwn(t *testing.T) {
	place := func(change func(s *Scheduler, next, old *Job)) (*Scheduler, *Job, error) {
		s, next := lostHostRig()
		s.hosts["h2"] = &Host{ID: "h2", Healthy: true}
		s.hostVolumeIDs["h2"] = map[string]struct{}{"vol": {}}
		old := &Job{ID: "old", AppID: next.AppID, ReleaseID: next.ReleaseID, Type: next.Type, Formation: next.Formation, HostID: "h2", State: JobStateRunning}
		s.jobs.Add(old)
		s.volumes["vol"].JobID = &old.ID
		if change != nil {
			change(s, next, old)
		}
		req := &PlacementRequest{Job: next, Err: make(chan error, 1)}
		s.HandlePlacementRequest(req)
		return s, next, <-req.Err
	}

	s, next, err := place(nil)
	if err != ErrVolumeInUse || next.HostID != "" || len(next.Volumes) != 0 || len(s.volumes) != 1 {
		t.Errorf("a second job of one: %v, on host %q with %d volumes, %d known", err, next.HostID, len(next.Volumes), len(s.volumes))
	}
	if job, err := s.findJobToStop(next.Formation, next.Type); err != nil || job != next {
		t.Errorf("the job to stop is %v (%v), want the one that waits", job, err)
	}
	_, next, err = place(func(s *Scheduler, _, _ *Job) {
		left := &Volume{Volume: s.volumes["vol"].Volume}
		left.ID, left.HostID, left.JobID = "leftover", "h1", nil
		s.volumes["leftover"] = left
		s.hostVolumeIDs["h1"] = map[string]struct{}{"leftover": {}}
	})
	if err != ErrVolumeInUse || next.HostID != "" {
		t.Errorf("with a leftover volume: %v, on host %q", err, next.HostID)
	}

	for why, change := range map[string]func(s *Scheduler, next, old *Job){
		"the formation wants two": func(_ *Scheduler, next, _ *Job) {
			next.Formation.OriginalProcesses[next.Type] = 2
			next.Formation.Processes[next.Type] = 2
		},
		"a deploy starts the new release first": func(_ *Scheduler, _, old *Job) {
			f := persistSingletonTestJob("mysql")
			markPlaceable(f)
			f.Formation.Release.ID, old.ReleaseID, old.Formation = "older", "older", f.Formation
		},
		"the volume is scratch space": func(_ *Scheduler, next, _ *Job) {
			next.Formation.Release.Processes["mysql"].Volumes[0].DeleteOnStop = true
		},
		"another process of the app": func(_ *Scheduler, _, old *Job) { old.Type = "other" },
	} {
		s, next, err := place(change)
		if err != nil || next.HostID == "" || len(s.volumes) != 2 {
			t.Errorf("%s: %v, on host %q, %d volumes known", why, err, next.HostID, len(s.volumes))
		}
	}

	// Two jobs that wait do not wait for each other.
	for _, state := range []JobState{JobStatePending, JobStateBlocked} {
		_, next, err = place(func(s *Scheduler, _, old *Job) { old.State, old.HostID, s.volumes["vol"].JobID = state, "", nil })
		if err != nil || next.HostID != "h2" {
			t.Errorf("the other one is %s: %v, on host %q", state, err, next.HostID)
		}
	}

	_, next, err = place(func(_ *Scheduler, _, old *Job) { old.State = JobStateStopping })
	if err != nil || next.HostID != "h2" || next.Volumes[0].ID != "vol" {
		t.Errorf("the other one stops: %v, on host %q with %v", err, next.HostID, next.Volumes)
	}
}

// NEW-220: a change of state that could not be stored, because the controller was away
// for too long, is stored at the next look at its list. A row that says blocked while
// the job runs would hide the running primary from the failover watches.
func TestAStoredStateIsRepaired(t *testing.T) {
	for _, tc := range []struct {
		row  ct.JobState // none: the row is not in the list of the active jobs
		job  JobState
		want ct.JobState // none: nothing to store
	}{
		{ct.JobStatePending, JobStateRunning, ct.JobStateUp},
		{ct.JobStateBlocked, JobStateRunning, ct.JobStateUp},
		{ct.JobStateBlocked, JobStateStarting, ct.JobStateStarting},
		{ct.JobStateBlocked, JobStatePending, ct.JobStatePending},
		{ct.JobStatePending, JobStateBlocked, ct.JobStateBlocked},
		{"", JobStateBlocked, ct.JobStateBlocked},
		{ct.JobStateBlocked, JobStateBlocked, ""},
	} {
		s, next := lostHostRig()
		next.State = tc.job
		if tc.job == JobStateRunning || tc.job == JobStateStarting {
			next.HostID = "h1"
		}
		var rows []*ct.Job
		if tc.row != "" {
			rows = []*ct.Job{{UUID: "next", State: tc.row}}
		}
		s.applyControllerJobList(rows)
		if got := stored(s, "next"); got != tc.want {
			t.Errorf("row %q of a job that is %s: stored %q, want %q", tc.row, tc.job, got, tc.want)
		}
	}
}
