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
