package main

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	"github.com/inconshreveable/log15"
	. "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
)

// EDGE-113: each look at a host that was powered off took up to 10 s, and its jobs were
// replaced after 75 to 90 s.
func (TestSuite) TestJobsOfAPoweredOffHostAreReplacedSoon(c *C) {
	a := NewFakeHostClient("hosta", false)
	b := NewFakeHostClient("hostb", false)
	fake := newTestCluster(map[string]utils.HostClient{a.ID(): a, b.ID(): b})
	s := newTestScheduler(c, fake, true, map[string]int{testJobType: 2})
	s.hostSilentTimeout = 3 * time.Second
	_, release, hang := blockUntilRelease()
	defer release()
	s.hostAnswers = func(h utils.HostClient) bool { return h.ID() != b.ID() }
	b.OnGetStatus = hang
	go s.Run()
	defer s.Stop()
	s.waitJobStart()
	s.waitJobStart()

	b.Healthy = false
	fake.RemoveHost(b.ID())
	jobs := map[string]int{}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		jobs = map[string]int{}
		for _, j := range s.InternalState().Jobs {
			if j.State == JobStateStarting || j.State == JobStateRunning {
				jobs[j.HostID]++
			}
		}
		if jobs["hosta"] == 2 && jobs["hostb"] == 0 {
			return
		}
	}
	c.Fatalf("jobs per host: %v", jobs)
}

// silentHostRig is a host with one job of each kind that differs when it is lost.
func silentHostRig() (*Scheduler, *Host) {
	leader := true
	s := &Scheduler{
		isLeader:          &leader,
		logger:            log15.New(),
		jobs:              Jobs{},
		formations:        Formations{},
		volumes:           map[string]*Volume{},
		controllerPersist: make(chan interface{}, 1000),
		rectifyBatch:      map[utils.FormationKey]struct{}{},
		rectify:           make(chan struct{}, 1),
		syncJobs:          make(chan struct{}, 1),
		syncFormations:    make(chan struct{}, 1),
		hostChecks:        make(chan struct{}, 1),
		stop:              make(chan struct{}),
		generateJobUUID:   func() string { return "new-" + time.Now().Format("150405.000000000") },
		hostSilentTimeout: defaultHostSilentTimeout,
		hostAwayTimeout:   defaultHostAwayTimeout,
	}
	s.logger.SetHandler(log15.DiscardHandler())
	h := NewHost(NewFakeHostClient("h2", false), s.logger)
	close(h.jobsDone)
	close(h.volsDone)
	s.hosts = map[string]*Host{"h2": h, "h1": {ID: "h1", Healthy: true}}
	for typ, proc := range map[string]ct.ProcessType{
		"web":     {},
		"scratch": {Volumes: []ct.VolumeReq{{Path: "/tmp", DeleteOnStop: true}}},
		"data":    {Volumes: []ct.VolumeReq{{Path: "/data"}}},
		"omni":    {Omni: true},
		"run":     {},
	} {
		f := &Formation{
			OriginalProcesses: Processes{typ: 1},
			ExpandedFormation: &ct.ExpandedFormation{
				App:       &ct.App{ID: typ, Name: typ},
				Release:   &ct.Release{ID: "rel", Processes: map[string]ct.ProcessType{typ: proc}},
				Processes: map[string]int{typ: 1},
			},
		}
		job := &Job{ID: typ, JobID: "h2-" + typ, AppID: typ, ReleaseID: "rel", Type: typ, HostID: "h2", State: JobStateRunning}
		if typ != "run" { // a one-off job
			job.Formation = f
			s.formations.Add(f)
		}
		s.jobs.Add(job)
	}
	return s, h
}

func (s *Scheduler) runsOn(host string) (types map[string]bool) {
	types = map[string]bool{}
	for _, j := range s.jobs {
		if j.HostID == host && j.IsRunning() {
			types[j.Type] = true
		}
	}
	return
}

func TestWhatALostHostLoses(t *testing.T) {
	down := errors.New("no status")
	const silent, away = true, false
	type look struct {
		after  time.Duration
		silent bool
	}
	every := func(from, to time.Duration, silent bool) (out []look) {
		for d := from; d <= to; d += 3 * time.Second {
			out = append(out, look{d, silent})
		}
		return
	}
	for name, tc := range map[string]struct {
		looks    []look
		gone     []string
		followed bool
	}{
		"flynn-host restarts for 30 s": {every(0, 30*time.Second, away), nil, true},
		"flynn-host is away for 57 s":  {every(0, 57*time.Second, away), nil, true},
		"flynn-host does not return":   {every(0, 60*time.Second, away), []string{"web", "scratch", "data", "omni", "run"}, false},
		"silent for 18 s":              {every(0, 18*time.Second, silent), nil, true},
		// A database and what nobody replaces keep their time: the network can be away.
		"silent for 21 s": {every(0, 21*time.Second, silent), []string{"web", "scratch"}, true},
		"silent for 57 s": {every(0, 57*time.Second, silent), []string{"web", "scratch"}, true},
		"silent for 60 s": {every(0, 60*time.Second, silent), []string{"web", "scratch", "data", "omni", "run"}, false},
		"it answered in between": {append(append(every(0, 15*time.Second, silent), look{18 * time.Second, away}),
			every(21*time.Second, 36*time.Second, silent)...), nil, true},
		"the scheduler itself was stopped": {[]look{{0, silent}, {59 * time.Second, silent}}, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, h := silentHostRig()
			h.Healthy = false
			start := time.Now()
			for _, l := range tc.looks {
				if s.hosts["h2"] != nil {
					s.checkHost(h, hostCheckResult{id: "h2", err: down, silent: l.silent}, start.Add(l.after))
				}
			}
			runs := s.runsOn("h2")
			for _, typ := range tc.gone {
				if runs[typ] {
					t.Errorf("%s still counts as running", typ)
				}
				delete(runs, typ)
			}
			if want := 5 - len(tc.gone); len(runs) != want {
				t.Errorf("%v run, want %d others than %v", runs, want, tc.gone)
			}
			if _, ok := s.hosts["h2"]; ok != tc.followed {
				t.Errorf("followed: %v", ok)
			}
		})
	}
}

// The network was away for half a minute: the host still has the job that was replaced.
func TestASilentHostThatComesBack(t *testing.T) {
	s, h := silentHostRig()
	h.Healthy = false
	start := time.Now()
	for d := time.Duration(0); d <= 24*time.Second; d += 3 * time.Second {
		s.checkHost(h, hostCheckResult{id: "h2", err: errors.New("no status"), silent: true}, start.Add(d))
	}
	if s.runsOn("h2")["web"] {
		t.Fatal("web still counts as running")
	}
	select {
	case <-s.syncJobs:
		t.Fatal("synced early")
	default:
	}
	s.checkHost(h, hostCheckResult{id: "h2"}, start.Add(27*time.Second))
	if !h.Healthy {
		t.Fatal("not healthy")
	}
	select {
	case <-s.syncJobs: // finds the job that runs on, so that one of the two is stopped
	default:
		t.Fatal("the jobs of the host are not listed")
	}
	s.handleActiveJob(&host.ActiveJob{HostID: "h2", Status: host.StatusRunning, Job: &host.Job{
		ID:       cluster.GenerateJobID("h2", "web"),
		Metadata: map[string]string{"flynn-controller.app": "web", "flynn-controller.release": "rel", "flynn-controller.type": "web", "flynn-controller.formation": "true"},
	}})
	if !s.runsOn("h2")["web"] {
		t.Fatal("the job that runs on is not known")
	}
	f := s.formations.Get("web", "rel")
	if diff := s.formationDiff(f); diff["web"] != -1 {
		t.Fatalf("diff %v, want one to stop", diff)
	}
	// It is lost again: the time starts anew.
	s.markHostAsUnhealthy(h)
	s.checkHost(h, hostCheckResult{id: "h2", err: errors.New("no status"), silent: true}, start.Add(80*time.Second))
	if s.hosts["h2"] == nil || !s.runsOn("h2")["web"] {
		t.Fatal("the earlier outage counts")
	}
}

func TestHostAnswers(t *testing.T) {
	// Nothing listens there, and the machine says so.
	if !hostAnswers(NewFakeHostClient("h1", false)) {
		t.Error("a refused connection is an answer")
	}
	for err, want := range map[error]bool{
		nil: true,
		&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}:                              false,
		&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}: false,
		&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}: true,
		&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNRESET)}:   true,
	} {
		if got := answered(err); got != want {
			t.Errorf("%v: %v", err, got)
		}
	}
}
