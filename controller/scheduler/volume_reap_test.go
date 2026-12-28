package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/random"
)

type reapFixture struct {
	s         *Scheduler
	client    *testutils.FakeHostClient
	persisted chan *ct.Volume
}

func newReapFixture(t *testing.T) *reapFixture {
	t.Helper()
	log := log15.New()
	c := testutils.NewFakeHostClient("h1", false)
	leader := true
	fx := &reapFixture{client: c, persisted: make(chan *ct.Volume, 16)}
	fx.s = &Scheduler{
		isLeader:          &leader,
		logger:            log,
		jobs:              Jobs{},
		volumes:           map[string]*Volume{},
		hosts:             map[string]*Host{"h1": NewHost(c, log)},
		controllerPersist: make(chan interface{}, 16),
	}
	go func() {
		for v := range fx.s.controllerPersist {
			if vol, ok := v.(*ct.Volume); ok {
				fx.persisted <- vol
			}
		}
	}()
	return fx
}

// addDecommissioned adds a data volume on h1 (and on the fake host) that
// was decommissioned age ago.
func (fx *reapFixture) addDecommissioned(age time.Duration) *Volume {
	id := random.UUID()
	info := &volume.Info{ID: id, Type: volume.VolumeTypeData, Meta: map[string]string{"flynn-controller.app": "app1"}}
	fx.client.PutVolume(info)
	vol := NewVolume(info, ct.VolumeStateCreated, "h1")
	at := time.Now().Add(-age)
	vol.DecommissionedAt = &at
	fx.s.volumes[id] = vol
	return vol
}

func (fx *reapFixture) reap(t *testing.T) {
	t.Helper()
	fx.s.reapDecommissionedVolumes(time.Now())
	done := make(chan struct{})
	go func() { fx.s.volumeReaps.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("volume reap did not finish")
	}
}

func (fx *reapFixture) persistedState(t *testing.T, id string) ct.VolumeState {
	t.Helper()
	for {
		select {
		case v := <-fx.persisted:
			if v.ID == id {
				return v.State
			}
		case <-time.After(2 * time.Second):
			return ""
		}
	}
}

// TestReapDestroysDecommissionedVolume is NEW-35: a decommissioned volume
// (an app deletion, a failover, a review app) was only marked; nothing
// destroyed it on its host. The scheduler now destroys it once the grace
// period has passed and no job holds it, and records it destroyed.
func TestReapDestroysDecommissionedVolume(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 1 || got[0] != vol.ID {
		t.Fatalf("destroyed %v, want [%s]", got, vol.ID)
	}
	if vol.GetState() != ct.VolumeStateDestroyed {
		t.Fatalf("state %s, want destroyed", vol.GetState())
	}
	if st := fx.persistedState(t, vol.ID); st != ct.VolumeStateDestroyed {
		t.Fatalf("persisted state %q, want destroyed", st)
	}
}

func TestReapWaitsForTheGracePeriod(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(time.Second)
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 0 {
		t.Fatalf("destroyed %v inside the grace period", got)
	}
	if vol.GetState() == ct.VolumeStateDestroyed {
		t.Fatal("marked destroyed inside the grace period")
	}
}

func TestReapSkipsAVolumeALiveJobHolds(t *testing.T) {
	for _, held := range []string{"job id", "job volumes"} {
		t.Run(held, func(t *testing.T) {
			fx := newReapFixture(t)
			vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
			job := &Job{ID: "j1", State: JobStateRunning, HostID: "h1"}
			if held == "job id" {
				id := job.ID
				vol.JobID = &id
			} else {
				job.Volumes = []*Volume{vol}
			}
			fx.s.jobs = Jobs{job.ID: job}
			fx.reap(t)
			if got := fx.client.DestroyedVolumes(); len(got) != 0 {
				t.Fatalf("destroyed %v while a running job holds it", got)
			}
			// once the job stops, the next pass destroys it
			job.State = JobStateStopped
			fx.reap(t)
			if got := fx.client.DestroyedVolumes(); len(got) != 1 {
				t.Fatalf("destroyed %v after the job stopped, want 1", got)
			}
		})
	}
}

// The host destroy is idempotent from the scheduler's view: a volume already
// gone from the host (a manual volume:delete, an earlier attempt whose
// answer was lost) is recorded destroyed.
func TestReapTreatsAMissingHostVolumeAsDestroyed(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	fx.client.RemoveVolume(vol.ID)
	fx.reap(t)
	if vol.GetState() != ct.VolumeStateDestroyed {
		t.Fatalf("state %s, want destroyed", vol.GetState())
	}
}

func TestReapKeepsAVolumeWhoseDestroyFailedForTheNextPass(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	fx.client.OnDestroyVolume = func(string) error { return errors.New("dataset is busy") }
	fx.reap(t)
	if vol.GetState() == ct.VolumeStateDestroyed {
		t.Fatal("marked destroyed although the host destroy failed")
	}
	fx.client.OnDestroyVolume = nil
	fx.reap(t)
	if vol.GetState() != ct.VolumeStateDestroyed {
		t.Fatal("not destroyed on the next pass")
	}
}

func TestReapSkipsUnknownOrUnhealthyHostsAndFollowers(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	fx.s.hosts["h1"].Healthy = false
	fx.reap(t)
	if len(fx.client.DestroyedVolumes()) != 0 {
		t.Fatal("destroyed a volume on an unhealthy host")
	}
	fx.s.hosts["h1"].Healthy = true
	notLeader := false
	fx.s.isLeader = &notLeader
	fx.reap(t)
	if len(fx.client.DestroyedVolumes()) != 0 {
		t.Fatal("a scheduler that is not the leader destroyed a volume")
	}
	if vol.GetState() == ct.VolumeStateDestroyed {
		t.Fatal("marked destroyed")
	}
}

// A volume that is not decommissioned is never touched, however old.
func TestReapIgnoresLiveVolumes(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	vol.DecommissionedAt = nil
	fx.reap(t)
	if len(fx.client.DestroyedVolumes()) != 0 {
		t.Fatal("destroyed a volume that is not decommissioned")
	}
}

// Each volume sync runs the reap, so decommissioned volumes go without any
// other trigger.
func TestVolumeSyncReapsDecommissionedVolumes(t *testing.T) {
	fx := newReapFixture(t)
	vol := fx.addDecommissioned(2 * decommissionedVolumeGrace)
	infos, _ := fx.client.ListVolumes()
	fx.s.applyVolumeFetch(volumeFetch{snaps: []hostVolSnap{{
		hostID: "h1",
		epoch:  fx.s.hosts["h1"].volEpoch,
		ids:    map[string]struct{}{vol.ID: {}},
		infos:  infos,
	}}})
	fx.s.volumeReaps.Wait()
	if got := fx.client.DestroyedVolumes(); len(got) != 1 || got[0] != vol.ID {
		t.Fatalf("volume sync destroyed %v, want [%s]", got, vol.ID)
	}
}

// addScratch adds the scratch volume of a job that was last seen age ago.
func (fx *reapFixture) addScratch(jobID string, age time.Duration) *Volume {
	vol := fx.addDecommissioned(age)
	vol.CreatedAt, vol.DecommissionedAt = vol.DecommissionedAt, nil
	vol.seenAt = *vol.CreatedAt
	vol.DeleteOnStop = true
	vol.JobID = &jobID
	return vol
}

// The host destroys a scratch volume when its job stops. One whose job never
// started there has nobody else to do it (DATA-82).
func TestReapDestroysAScratchVolumeNoJobUses(t *testing.T) {
	fx := newReapFixture(t)
	// j1 runs with the volume of its second attempt; first is left over.
	first := fx.addScratch("j1", 2*decommissionedVolumeGrace)
	second := fx.addScratch("j1", 2*decommissionedVolumeGrace)
	fresh := fx.addScratch("gone", time.Second)
	pending := fx.addScratch("gone", 2*decommissionedVolumeGrace)
	pending.SetState(ct.VolumeStatePending)
	fx.s.jobs = Jobs{"j1": {ID: "j1", State: JobStateRunning, HostID: "h1", Volumes: []*Volume{second}}}
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 1 || got[0] != first.ID {
		t.Fatalf("destroyed %v, want [%s]", got, first.ID)
	}
	if st := fx.persistedState(t, first.ID); st != ct.VolumeStateDestroyed {
		t.Fatalf("persisted state %q, want destroyed", st)
	}
	// a host that failed to destroy it when the job stopped
	fx.s.jobs["j1"].State = JobStateStopped
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 2 || got[1] != second.ID {
		t.Fatalf("destroyed %v, want also %s", got, second.ID)
	}
	if fresh.GetState() != ct.VolumeStateCreated {
		t.Fatal("destroyed a scratch volume that was made just now")
	}
}

// The scheduler can miss which volumes a job has (it hears of the job before
// the volume), so the host is asked too.
func TestReapKeepsAVolumeAJobOnTheHostUses(t *testing.T) {
	fx := newReapFixture(t)
	scratch, data := fx.addScratch("j1", 2*decommissionedVolumeGrace), fx.addDecommissioned(2*decommissionedVolumeGrace)
	job := &host.Job{ID: "h1-j1"}
	for _, vol := range []*Volume{scratch, data} {
		job.Config.Volumes = append(job.Config.Volumes, host.VolumeBinding{VolumeID: vol.ID})
	}
	if err := fx.client.AddJob(job); err != nil {
		t.Fatal(err)
	}
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 0 {
		t.Fatalf("destroyed %v under a job", got)
	}
	if err := fx.client.StopJob(job.ID); err != nil {
		t.Fatal(err)
	}
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 2 {
		t.Fatalf("destroyed %v after the job stopped, want 2", got)
	}
}

func TestReapWaitsForAHostThatCannotListItsJobs(t *testing.T) {
	fx := newReapFixture(t)
	fx.addDecommissioned(2 * decommissionedVolumeGrace)
	for _, err := range []error{errors.New("timeout"), cluster.ErrNotFound} {
		fx.client.ListActiveJobsErr = err
		fx.reap(t)
		if got := fx.client.DestroyedVolumes(); len(got) != 0 {
			t.Fatalf("destroyed %v without knowing the jobs", got)
		}
	}
	fx.client.ListActiveJobsErr = nil
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 1 {
		t.Fatalf("destroyed %v on the next pass, want 1", got)
	}
}

// The clock of the host can be behind, and a job can have had the volume a
// moment ago.
func TestReapCountsFromTheLastUse(t *testing.T) {
	fx := newReapFixture(t)
	seen := fx.addScratch("j1", 2*decommissionedVolumeGrace)
	seen.seenAt = time.Now()
	used := fx.addScratch("j2", 2*decommissionedVolumeGrace)
	used.noteUsed(time.Now())
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 0 {
		t.Fatalf("destroyed %v at once", got)
	}
	if NewVolume(&volume.Info{}, ct.VolumeStateCreated, "h1").seenAt.IsZero() {
		t.Fatal("a new volume was never seen")
	}
}

// With a running loop the destroys run beside it, one batch for each host, and
// only the loop changes the volumes.
func TestReapBesideTheLoop(t *testing.T) {
	fx := newReapFixture(t)
	fx.s.loopActive, fx.s.loopApply, fx.s.stop = true, make(chan func()), make(chan struct{})
	h2 := testutils.NewFakeHostClient("h2", false)
	fx.s.hosts["h2"] = NewHost(h2, fx.s.logger)
	first := fx.addScratch("j1", 2*decommissionedVolumeGrace)
	second := fx.addScratch("j2", 2*decommissionedVolumeGrace)
	fx.client.RemoveVolume(second.ID)
	h2.PutVolume(second.Info())
	second.HostID = "h2"

	fx.s.reapDecommissionedVolumes(time.Now())
	fx.s.reapDecommissionedVolumes(time.Now()) // the next sync, while it runs
	for i := 0; i < 2; i++ {
		select {
		case apply := <-fx.s.loopApply:
			apply()
		case <-time.After(5 * time.Second):
			t.Fatal("no result for the loop")
		}
	}
	done := make(chan struct{})
	go func() { fx.s.volumeReaps.Wait(); close(done) }()
	select {
	case <-done:
	case <-fx.s.loopApply:
		t.Fatal("destroyed twice")
	case <-time.After(5 * time.Second):
		t.Fatal("the reap did not end")
	}
	if got := fx.client.DestroyedVolumes(); len(got) != 1 || got[0] != first.ID {
		t.Fatalf("h1 destroyed %v, want [%s]", got, first.ID)
	}
	if got := h2.DestroyedVolumes(); len(got) != 1 || got[0] != second.ID {
		t.Fatalf("h2 destroyed %v, want [%s]", got, second.ID)
	}
	if len(fx.s.volumeReaping) != 0 || first.GetState() != ct.VolumeStateDestroyed || second.GetState() != ct.VolumeStateDestroyed {
		t.Fatalf("still reaping %v", fx.s.volumeReaping)
	}
}

// A host that is gone costs one timeout, not one for each volume.
func TestReapStopsAtAHostThatDoesNotAnswer(t *testing.T) {
	fx := newReapFixture(t)
	for i := 0; i < 3; i++ {
		fx.addDecommissioned(2 * decommissionedVolumeGrace)
	}
	calls := 0
	fx.client.OnDestroyVolume = func(string) error { calls++; return &net.OpError{Op: "dial", Err: errors.New("timeout")} }
	fx.reap(t)
	if calls != 1 {
		t.Fatalf("asked %d times", calls)
	}
	fx.client.OnDestroyVolume = nil
	fx.reap(t)
	if got := fx.client.DestroyedVolumes(); len(got) != 3 {
		t.Fatalf("destroyed %v on the next pass, want 3", got)
	}
}

// A job that is placed again gets new scratch volumes. Those that a host has
// made already are still there.
func TestScratchVolumesOfAJobPlacedAgainAreReaped(t *testing.T) {
	drop := map[string]func(s *Scheduler, job *Job){
		"build": func(s *Scheduler, job *Job) { s.dropForeignBuildVolumes(job) },
		"volume missing on the host": func(s *Scheduler, job *Job) {
			job.JobID = "h1-j1"
			req := &PlacementRequest{Job: job, Config: &host.Job{ID: job.JobID}}
			if !s.handleMissingHostVolume(req, errors.New("missing volume")) {
				t.Fatal("not placed again")
			}
		},
	}
	for name, drop := range drop {
		t.Run(name, func(t *testing.T) {
			fx := newReapFixture(t)
			made := fx.addScratch("j1", 2*decommissionedVolumeGrace)
			planned := fx.addScratch("j1", 2*decommissionedVolumeGrace)
			fx.client.RemoveVolume(planned.ID)
			planned.SetState(ct.VolumeStatePending)
			job := &Job{ID: "j1", State: JobStatePending, Volumes: []*Volume{made, planned}}
			fx.s.jobs = Jobs{"j1": job}
			drop(fx.s, job)
			if len(job.Volumes) != 0 || planned.GetState() != ct.VolumeStateDestroyed {
				t.Fatalf("job has %v, planned volume %s", job.Volumes, planned.GetState())
			}
			fx.reap(t)
			if got := fx.client.DestroyedVolumes(); len(got) != 1 || got[0] != made.ID || made.GetState() != ct.VolumeStateDestroyed {
				t.Fatalf("destroyed %v, want [%s]", got, made.ID)
			}
		})
	}
}

// CORE-106: the garbage collection releases the volume that a deploy left, and at the same time the
// next deploy starts a peer on it.
func TestLeftOverVolumeStaysWithTheJobThatTookIt(t *testing.T) {
	old := "old-peer"
	for what, tc := range map[string]struct {
		state JobState // of the job that has the volume now
		meta  map[string]string
		keeps bool
	}{
		"placed":                    {JobStatePending, map[string]string{ct.VolumeMetaLeftOver: "true"}, true},
		"runs":                      {JobStateRunning, map[string]string{ct.VolumeMetaLeftOver: "true"}, true},
		"has stopped again":         {JobStateStopped, map[string]string{ct.VolumeMetaLeftOver: "true"}, false},
		"decommissioned on purpose": {JobStateRunning, nil, false},
	} {
		t.Run(what, func(t *testing.T) {
			fx := newReapFixture(t)
			s := fx.s
			vol := fx.addDecommissioned(0)
			vol.DecommissionedAt = nil
			vol.JobType, vol.Path, vol.JobID = "postgres", "/data", &old
			job := &Job{ID: "new-peer", AppID: "app1", Type: "postgres", State: JobStatePending}
			s.jobs[job.ID] = job
			req := ct.VolumeReq{Path: "/data"}
			if got := s.findVolume(job, &req); got != vol {
				t.Fatalf("the peer of the next deploy gets %v", got)
			}
			vol.JobID = &job.ID // as HandlePlacementRequest does
			job.Volumes = []*Volume{vol}
			job.State = tc.state

			at := time.Now()
			controller := ct.Volume{ID: vol.ID, JobID: &old, DecommissionedAt: &at, Meta: tc.meta}
			s.HandleVolumeEvent(&VolumeEvent{Type: VolumeEventTypeController, Volume: &Volume{Volume: controller}})
			if tc.keeps {
				select {
				case v := <-fx.persisted:
					if v.ID != vol.ID || v.JobID == nil || *v.JobID != job.ID {
						t.Errorf("tells the controller %+v", v)
					}
				case <-time.After(5 * time.Second):
					t.Error("the controller does not hear that a job has the volume")
				}
			}

			// A day later the peer restarts on its host.
			job.State = JobStateStopped
			next := &Job{ID: "next", AppID: "app1", Type: "postgres", State: JobStatePending}
			s.jobs[next.ID] = next
			if got := s.findVolume(next, &req) != nil; got != tc.keeps {
				t.Errorf("the restarted peer gets its data back: %v, want %v", got, tc.keeps)
			}
		})
	}
}

// Another scheduler that did not know of the job yet took the volume as decommissioned.
func TestLeftOverVolumeComesBack(t *testing.T) {
	for _, mark := range []string{"true", ""} {
		s := newReapFixture(t).s
		at := time.Now()
		s.handleControllerVolume(&ct.Volume{ID: "v", DecommissionedAt: &at, Meta: map[string]string{ct.VolumeMetaLeftOver: mark}})
		s.handleControllerVolume(&ct.Volume{ID: "v"})
		if back := s.volumes["v"].DecommissionedAt == nil; back != (mark == "true") {
			t.Errorf("mark %q: back in use: %v", mark, back)
		}
	}
}
