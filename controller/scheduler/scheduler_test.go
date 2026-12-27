package main

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	"github.com/inconshreveable/log15"
	. "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/stream"
	"github.com/randy-girard/flynn/pkg/typeconv"
)

func Test(t *testing.T) { TestingT(t) }

type TestSuite struct{}

var _ = Suite(&TestSuite{})

const (
	testAppID      = "app-1"
	testHostID     = "host1"
	testArtifactId = "artifact-1"
	testReleaseID  = "release-1"
	testJobType    = "web"
	testJobCount   = 1
)

func newFakeDiscoverd(firstLeader bool) *fakeDiscoverd {
	return &fakeDiscoverd{
		firstLeader: firstLeader,
		leader:      make(chan bool, 1),
	}
}

type fakeDiscoverd struct {
	firstLeader bool
	leader      chan bool
}

func (d *fakeDiscoverd) Register() bool {
	return d.firstLeader
}

func (d *fakeDiscoverd) LeaderCh() chan bool {
	return d.leader
}

func (d *fakeDiscoverd) promote() {
	d.leader <- true
}

func (d *fakeDiscoverd) demote() {
	d.leader <- false
}

func createTestScheduler(cluster utils.ClusterClient, discoverd Discoverd, processes map[string]int, l log15.Logger) *Scheduler {
	app := &ct.App{ID: testAppID, Name: testAppID}
	artifact := &ct.Artifact{ID: testArtifactId}
	if processes == nil {
		processes = map[string]int{testJobType: testJobCount}
	}
	release := NewRelease(testReleaseID, artifact, processes)
	cc := NewFakeControllerClient()
	cc.CreateApp(app)
	cc.CreateArtifact(artifact)
	cc.CreateRelease(app.ID, release)
	cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: processes})
	return NewScheduler(cluster, cc, discoverd, l)
}

func newTestHosts() map[string]utils.HostClient {
	return map[string]utils.HostClient{
		testHostID: NewFakeHostClient(testHostID, false),
	}
}

func newTestCluster(hosts map[string]utils.HostClient) *FakeCluster {
	cluster := NewFakeCluster()
	if hosts == nil {
		hosts = newTestHosts()
	}
	cluster.SetHosts(hosts)
	return cluster
}

func newTestScheduler(c *C, cluster utils.ClusterClient, isLeader bool, processes map[string]int) *TestScheduler {
	if cluster == nil {
		cluster = newTestCluster(nil)
	}
	discoverd := newFakeDiscoverd(isLeader)

	events := make(chan *log15.Record, eventBufferSize)
	logger := log15.New()
	logger.SetHandler(log15.MultiHandler(
		log15.StdoutHandler,
		log15.ChannelHandler(events),
	))

	s := createTestScheduler(cluster, discoverd, processes, logger)
	s.hostAnswers = func(utils.HostClient) bool { return true }
	return &TestScheduler{s, c, events, discoverd}
}

func runTestScheduler(c *C, cluster utils.ClusterClient, isLeader bool) *TestScheduler {
	s := newTestScheduler(c, cluster, isLeader, nil)
	go s.Run()
	return s
}

type logEvent struct {
	log15.Record
}

func (l *logEvent) Get(key string) interface{} {
	for i := 0; i < len(l.Record.Ctx); i += 2 {
		if k, ok := l.Record.Ctx[i].(string); ok && k == key {
			return l.Record.Ctx[i+1]
		}
	}
	return nil
}

type TestScheduler struct {
	*Scheduler
	c         *C
	events    chan *log15.Record
	discoverd *fakeDiscoverd
}

func (s *TestScheduler) Stop() {
	s.Scheduler.Stop()
}

func (s *TestScheduler) waitRectify() utils.FormationKey {
	event, err := s.waitForEvent("rectified formation", nil)
	s.c.Assert(err, IsNil)
	return event.Get("key").(utils.FormationKey)
}

func (s *TestScheduler) waitFormationChange() {
	_, err := s.waitForEvent("formation change handled", nil)
	s.c.Assert(err, IsNil)
}

func (s *TestScheduler) waitFormationSync() {
	_, err := s.waitForEvent("formations synced", nil)
	s.c.Assert(err, IsNil)
}

func (s *TestScheduler) waitForHost() {
	_, err := s.waitForEvent("handled host event", nil)
	s.c.Assert(err, IsNil)
}

func (s *TestScheduler) waitJobStart() *Job {
	return s.waitJobEvent("start", nil)
}

func (s *TestScheduler) waitJobStartWithErr(expectedErr string) *Job {
	return s.waitJobEvent("start", &expectedErr)
}

func (s *TestScheduler) waitJobStop() *Job {
	return s.waitJobEvent("stop", nil)
}

func (s *TestScheduler) waitJobEvent(typ string, expectedErr *string) *Job {
	event, err := s.waitForEvent(fmt.Sprintf("handled job %s event", typ), expectedErr)
	s.c.Assert(err, IsNil)
	return event.Get("job").(*Job)
}

func (s *TestScheduler) waitDurationForEvent(msg string, duration time.Duration, expectedErr *string) (*logEvent, error) {
	for {
		select {
		case event, ok := <-s.events:
			if !ok {
				return nil, errors.New("unexpected close of scheduler event stream")
			}
			if event.Lvl <= log15.LvlError {
				if expectedErr == nil || event.Msg != *expectedErr {
					return nil, fmt.Errorf("unexpected event: %s: %s", event.Lvl, event.Msg)
				}
			}
			if event.Msg == msg {
				return &logEvent{*event}, nil
			}
		case <-time.After(duration):
			return nil, fmt.Errorf("timed out waiting for event: %q", msg)
		}
	}
}

func (s *TestScheduler) waitForError(msg string) {
	_, err := s.waitForEvent(msg, &msg)
	s.c.Assert(err, IsNil)
}

func (s *TestScheduler) waitForEvent(msg string, expectedErr *string) (*logEvent, error) {
	return s.waitDurationForEvent(msg, 2*time.Second, expectedErr)
}

func (TestSuite) TestSingleJobStart(c *C) {
	s := runTestScheduler(c, nil, true)
	defer s.Stop()

	// wait for a rectify jobs event
	job := s.waitJobStart()
	c.Assert(job.Type, Equals, testJobType)
	c.Assert(job.AppID, Equals, testAppID)
	c.Assert(job.ReleaseID, Equals, testReleaseID)

	// Query the scheduler for the same job
	c.Log("Verify that the scheduler has the same job")
	jobs := s.RunningJobs()
	c.Assert(jobs, HasLen, 1)
	for _, job := range jobs {
		c.Assert(job.Type, Equals, testJobType)
		c.Assert(job.HostID, Equals, testHostID)
		c.Assert(job.AppID, Equals, testAppID)
	}
}

func (TestSuite) TestFormationChange(c *C) {
	s := runTestScheduler(c, nil, true)
	defer s.Stop()

	s.waitJobStart()

	app, err := s.GetApp(testAppID)
	c.Assert(err, IsNil)
	release, err := s.GetRelease(testReleaseID)
	c.Assert(err, IsNil)

	// Test scaling up an existing formation
	c.Log("Test scaling up an existing formation. Wait for formation change and job start")
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 4}})
	for i := 0; i < 3; i++ {
		job := s.waitJobStart()
		c.Assert(job.Type, Equals, testJobType)
		c.Assert(job.AppID, Equals, app.ID)
		c.Assert(job.ReleaseID, Equals, testReleaseID)
	}
	c.Assert(s.RunningJobs(), HasLen, 4)

	// Test scaling down an existing formation
	c.Log("Test scaling down an existing formation. Wait for formation change and job stop")
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}})
	for i := 0; i < 3; i++ {
		s.waitJobStop()
	}
	c.Assert(s.RunningJobs(), HasLen, 1)

	// Test creating a new formation
	c.Log("Test creating a new formation. Wait for formation change and job start")
	artifact := &ct.Artifact{ID: random.UUID()}
	processes := map[string]int{testJobType: testJobCount}
	release = NewRelease(random.UUID(), artifact, processes)
	s.CreateArtifact(artifact)
	s.CreateRelease(app.ID, release)
	c.Assert(len(s.formations), Equals, 1)
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: processes})
	job := s.waitJobStart()
	c.Assert(len(s.formations), Equals, 2)
	c.Assert(job.Type, Equals, testJobType)
	c.Assert(job.AppID, Equals, app.ID)
	c.Assert(job.ReleaseID, Equals, release.ID)
}

func (TestSuite) TestRectify(c *C) {
	s := runTestScheduler(c, nil, true)
	defer s.Stop()

	// wait for the formation to cascade to the scheduler
	key := utils.FormationKey{AppID: testAppID, ReleaseID: testReleaseID}
	job := s.waitJobStart()
	jobs := make(map[string]*Job)
	jobs[job.JobID] = job
	c.Assert(jobs, HasLen, 1)
	c.Assert(job.Formation.key(), Equals, key)

	// Create an extra job on a host and wait for it to start
	c.Log("Test creating an extra job on the host. Wait for job start in scheduler")
	form := s.formations.Get(testAppID, testReleaseID)
	host, _ := s.Host(testHostID)
	newJob := &Job{Formation: form, AppID: testAppID, ReleaseID: testReleaseID, Type: testJobType}
	config := jobConfig(newJob, testHostID)
	host.AddJob(config)
	job = s.waitJobStart()
	jobs[job.JobID] = job
	c.Assert(jobs, HasLen, 2)

	// Verify that the scheduler stops the extra job
	c.Log("Verify that the scheduler stops the extra job")
	job = s.waitJobStop()
	c.Assert(job.JobID, Equals, config.ID)
	delete(jobs, job.JobID)
	c.Assert(jobs, HasLen, 1)

	// Create a new app, artifact, release, and associated formation
	c.Log("Create a new app, artifact, release, and associated formation")
	app := &ct.App{ID: "test-app-2", Name: "test-app-2"}
	artifact := &ct.Artifact{ID: "test-artifact-2"}
	processes := map[string]int{testJobType: testJobCount}
	release := NewRelease("test-release-2", artifact, processes)
	form = NewFormation(&ct.ExpandedFormation{App: app, Release: release, Artifacts: []*ct.Artifact{artifact}, Processes: processes})
	newJob = &Job{Formation: form, AppID: testAppID, ReleaseID: testReleaseID, Type: testJobType}
	config = jobConfig(newJob, testHostID)
	// Add the job to the host without adding the formation. Expected error.
	c.Log("Create a new job on the host without adding the formation to the controller. Wait for job start, expect job with nil formation.")
	host.AddJob(config)
	job = s.waitJobStartWithErr("error looking up formation for job")
	c.Assert(job.Formation, IsNil)

	c.Log("Add the formation to the controller. Wait for formation change. Check the job has a formation and no new job was created")
	s.CreateApp(app)
	s.CreateArtifact(artifact)
	s.CreateRelease(app.ID, release)
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: processes})
	s.waitFormationChange()
	_, err := s.waitDurationForEvent("handled job start event", 1*time.Second, nil)
	c.Assert(err, NotNil)
	c.Assert(job.Formation, NotNil)
	c.Assert(s.RunningJobs(), HasLen, 2)
}

func (TestSuite) TestMultipleHosts(c *C) {
	hosts := newTestHosts()
	host1 := hosts[testHostID]
	fakeCluster := newTestCluster(hosts)
	s := newTestScheduler(c, fakeCluster, true, nil)

	// use incremental job IDs so we can find them easily in s.jobs
	var jobID uint64
	s.generateJobUUID = func() string {
		return fmt.Sprintf("job%d", atomic.AddUint64(&jobID, 1))
	}
	s.hostAwayTimeout = 0

	go s.Run()
	defer s.Stop()

	// matchJobs checks that hosts have expected jobs based on their type
	// and current state. Stopped jobs leave the map after the down write,
	// so they are not part of this comparison.
	type hostJobs map[utils.HostClient][]*Job
	matchJobs := func(expected hostJobs) error {
		actual := make(map[string]sortJobs)
		for _, job := range s.InternalState().Jobs {
			if job.State == JobStateStopped {
				continue
			}
			actual[job.HostID] = append(actual[job.HostID], job)
		}
		for _, jobs := range actual {
			jobs.SortReverse()
		}

		for host, jobs := range expected {
			got := actual[host.ID()]
			if len(got) != len(jobs) {
				return fmt.Errorf("expected %s to have %d jobs, got %d", host.ID(), len(jobs), len(got))
			}
			for i, job := range jobs {
				j := got[i]
				if j.Type != job.Type || j.State != job.State {
					return fmt.Errorf("host %s job %d: got %s %s, want %s %s", host.ID(), i, j.Type, j.State, job.Type, job.State)
				}
				if job.State != JobStateStarting {
					continue
				}
				id := cluster.GenerateJobID(host.ID(), j.ID)
				hostJob, err := host.GetJob(id)
				if err != nil {
					return err
				}
				if hostJob.Job.ID != id {
					return fmt.Errorf("host job id %s, want %s", hostJob.Job.ID, id)
				}
			}
		}
		return nil
	}
	assertJobs := func(expected hostJobs) {
		c.Assert(matchJobs(expected), IsNil)
	}
	// Host checks and replacement starts run outside the scheduler loop,
	// so log lines are not a reliable order. Wait until the jobs match.
	waitJobs := func(expected hostJobs) {
		deadline := time.Now().Add(2 * time.Second)
		var err error
		for {
			err = matchJobs(expected)
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		c.Assert(err, IsNil)
	}

	c.Log("Initialize the cluster with 1 host and wait for a job to start on it.")
	s.waitJobStart()
	assertJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
		},
	})

	c.Log("Add a host to the cluster, then create a new app, artifact, release, and associated formation.")
	host2 := NewFakeHostClient("host2", true)
	fakeCluster.AddHost(host2)
	hosts[host2.ID()] = host2
	app := &ct.App{ID: "test-app-2", Name: "test-app-2"}
	artifact := &ct.Artifact{ID: "test-artifact-2"}
	processes := map[string]int{"omni": 1}
	release := NewReleaseOmni("test-release-2", artifact, processes, true)
	c.Log("Add the formation to the controller. Wait for formation change and job start on both hosts.")
	s.CreateApp(app)
	s.CreateArtifact(artifact)
	s.CreateRelease(app.ID, release)
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: processes})
	s.waitJobStart()
	s.waitJobStart()
	assertJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
			{Type: "omni", State: JobStateStarting},
		},
		host2: {
			{Type: "omni", State: JobStateStarting},
		},
	})

	host3 := NewFakeHostClient("host3", true)
	c.Log("Add a host, wait for omni job start on that host.")
	fakeCluster.AddHost(host3)
	s.waitJobStart()
	assertJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
			{Type: "omni", State: JobStateStarting},
		},
		host2: {
			{Type: "omni", State: JobStateStarting},
		},
		host3: {
			{Type: "omni", State: JobStateStarting},
		},
	})

	c.Log("Crash one of the omni jobs, and wait for it to restart")
	host3.CrashJob("job4")
	s.waitJobStop()
	s.waitJobStart()
	assertJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
			{Type: "omni", State: JobStateStarting},
		},
		host2: {
			{Type: "omni", State: JobStateStarting},
		},
		host3: {
			{Type: "omni", State: JobStateStarting},
		},
	})

	c.Log("Unbalance the omni jobs, wait for them to be re-balanced")

	// pause the scheduler so we can unbalance the jobs without it trying
	// to rectify the situation
	s.Pause()

	// move host2's job to host3
	var job *host.ActiveJob
	jobs, err := host2.ListJobs()
	c.Assert(err, IsNil)
	for _, j := range jobs {
		if j.Status == host.StatusStarting {
			job = &j
			break
		}
	}
	if job == nil {
		c.Fatal("could not find host2's omni job")
	}
	newJob := job.Job.Dup()
	newJob.ID = cluster.GenerateJobID(host3.ID(), s.generateJobUUID())
	host3.AddJob(newJob)
	err = host2.StopJob(job.Job.ID)
	c.Assert(err, IsNil)

	// resume the scheduler and check it moves the job back to host2
	s.Resume()
	waitJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
			{Type: "omni", State: JobStateStarting},
		},
		host2: {
			{Type: "omni", State: JobStateStarting},
		},
		host3: {
			{Type: "omni", State: JobStateStarting},
		},
	})

	c.Logf("Remove one of the hosts. Ensure the cluster recovers correctly (hosts=%v)", hosts)
	host3.Healthy = false
	fakeCluster.SetHosts(hosts)
	waitJobs(hostJobs{
		host1: {
			{Type: "web", State: JobStateStarting},
			{Type: "omni", State: JobStateStarting},
		},
		host2: {
			{Type: "omni", State: JobStateStarting},
		},
		host3: {},
	})

	c.Logf("Remove another host. Ensure the cluster recovers correctly (hosts=%v)", hosts)
	host1.(*FakeHostClient).Healthy = false
	fakeCluster.RemoveHost(host1.ID())
	waitJobs(hostJobs{
		host1: {},
		host2: {
			{Type: "omni", State: JobStateStarting},
			{Type: "web", State: JobStateStarting},
		},
		host3: {},
	})
}

func (TestSuite) TestMultipleSchedulers(c *C) {
	// Set up cluster and both schedulers
	cluster := newTestCluster(nil)
	s1 := runTestScheduler(c, cluster, false)
	defer s1.Stop()
	s2 := runTestScheduler(c, cluster, false)
	defer s2.Stop()

	_, err := s1.waitDurationForEvent("handled job start event", 1*time.Second, nil)
	c.Assert(err, NotNil)
	_, err = s2.waitDurationForEvent("handled job start event", 1*time.Second, nil)
	c.Assert(err, NotNil)

	// Make S1 the leader, wait for jobs to start
	s1.discoverd.promote()
	s1.waitJobStart()
	s2.waitJobStart()
	c.Assert(s1.RunningJobs(), HasLen, 1)
	c.Assert(s2.RunningJobs(), HasLen, 1)

	s1.discoverd.demote()

	app, err := s2.GetApp(testAppID)
	c.Assert(err, IsNil)
	release, err := s2.GetRelease(testReleaseID)
	c.Assert(err, IsNil)

	// Test scaling up an existing formation
	formation := &ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 2}}
	c.Log("Test scaling up an existing formation. Wait for formation change and job start")
	s1.PutFormation(formation)
	s2.PutFormation(formation)
	s1.waitFormationChange()
	s2.waitFormationChange()
	_, err = s2.waitDurationForEvent("handled job start event", 1*time.Second, nil)
	c.Assert(err, NotNil)
	_, err = s1.waitDurationForEvent("handled job start event", 1*time.Second, nil)
	c.Assert(err, NotNil)

	s2.discoverd.promote()
	s2.waitJobStart()
	s1.waitJobStart()
}

func (TestSuite) TestStopJob(c *C) {
	s := &Scheduler{controllerPersist: make(chan interface{})}
	defer close(s.controllerPersist)
	go func() {
		for range s.controllerPersist {
		}
	}()
	formation := NewFormation(&ct.ExpandedFormation{
		App:     &ct.App{ID: "app"},
		Release: &ct.Release{ID: "release"},
	})
	otherFormation := NewFormation(&ct.ExpandedFormation{
		App:     &ct.App{ID: "other_app"},
		Release: &ct.Release{ID: "other_release"},
	})
	recent := time.Now()

	type test struct {
		desc       string
		jobs       Jobs
		shouldStop string
		err        string
	}
	for _, t := range []*test{
		{
			desc: "no jobs running",
			jobs: nil,
			err:  "no web jobs running",
		},
		{
			desc: "no jobs from formation running",
			jobs: Jobs{"job1": &Job{ID: "job1", Formation: otherFormation}},
			err:  "no web jobs running",
		},
		{
			desc: "no jobs with type running",
			jobs: Jobs{"job1": &Job{ID: "job1", Formation: formation, Type: "worker"}},
			err:  "no web jobs running",
		},
		{
			desc:       "a running job",
			jobs:       Jobs{"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStateRunning}},
			shouldStop: "job1",
		},
		{
			desc: "multiple running jobs, stops most recent",
			jobs: Jobs{
				"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent.Add(-5 * time.Minute)},
				"job2": &Job{ID: "job2", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent},
				"job3": &Job{ID: "job3", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent.Add(-10 * time.Minute)},
			},
			shouldStop: "job2",
		},
		{
			desc: "one running and one stopped, stops running job",
			jobs: Jobs{
				"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent.Add(-5 * time.Minute)},
				"job2": &Job{ID: "job2", Formation: formation, Type: "web", State: JobStateStopped, StartedAt: recent},
			},
			shouldStop: "job1",
		},
		{
			desc: "one running and one scheduled, stops scheduled job",
			jobs: Jobs{
				"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStatePending, StartedAt: recent.Add(-5 * time.Minute), restartTimer: time.NewTimer(0)},
				"job2": &Job{ID: "job2", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent},
			},
			shouldStop: "job1",
		},
		{
			desc: "one running and one new, stops new job",
			jobs: Jobs{
				"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStatePending, StartedAt: recent.Add(-5 * time.Minute)},
				"job2": &Job{ID: "job2", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent},
			},
			shouldStop: "job1",
		},
		{
			desc: "one running and one blocked, stops blocked job",
			jobs: Jobs{
				"job1": &Job{ID: "job1", Formation: formation, Type: "web", State: JobStateBlocked, StartedAt: recent.Add(-5 * time.Minute)},
				"job2": &Job{ID: "job2", Formation: formation, Type: "web", State: JobStateRunning, StartedAt: recent},
			},
			shouldStop: "job1",
		},
	} {
		s.jobs = t.jobs
		job, err := s.findJobToStop(formation, "web")
		if t.err != "" {
			c.Assert(err, NotNil, Commentf(t.desc))
			c.Assert(err.Error(), Equals, t.err, Commentf(t.desc))
			continue
		}
		c.Assert(job.ID, Equals, t.shouldStop, Commentf(t.desc))
	}
}

// A blocked job was never placed on a host (HostID is empty), so stopping
// it must not look up a host.
func (TestSuite) TestStopBlockedJob(c *C) {
	s := &Scheduler{controllerPersist: make(chan interface{}), hosts: map[string]*Host{}, logger: log15.New()}
	defer close(s.controllerPersist)
	go func() {
		for range s.controllerPersist {
		}
	}()
	job := &Job{ID: "job1", Type: "app", State: JobStateBlocked}
	c.Assert(s.stopJobReason(job, host.JobReasonScaleDown), IsNil)
	c.Assert(job.State, Equals, JobStateStopped)
}

func (TestSuite) TestJobPlacementTags(c *C) {
	// create a scheduler with tagged hosts
	s := &Scheduler{
		isLeader: typeconv.BoolPtr(true),
		jobs:     make(Jobs),
		hosts: map[string]*Host{
			"host1": {ID: "host1", Healthy: true, Tags: map[string]string{"disk": "mag", "cpu": "fast"}},
			"host2": {ID: "host2", Healthy: true, Tags: map[string]string{"disk": "ssd", "cpu": "slow"}},
			"host3": {ID: "host3", Healthy: true, Tags: map[string]string{"disk": "ssd", "cpu": "fast"}},
		},
		logger: log15.New(),
	}

	// use a formation with tagged process types
	formation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: "app"},
		Release: &ct.Release{ID: "release", Processes: map[string]ct.ProcessType{
			"web":    {},
			"db":     {},
			"worker": {},
			"clock":  {},
		}},
		Artifacts: []*ct.Artifact{{}},
		Tags: map[string]map[string]string{
			"web":    nil,
			"db":     {"disk": "ssd"},
			"worker": {"cpu": "fast"},
			"clock":  {"disk": "ssd", "cpu": "slow"},
		},
	})

	// continually place jobs, and check they get placed in a round-robin
	// fashion on the hosts matching the type's tags
	type test struct {
		typ   string
		count int
		hosts map[string]int
	}
	for _, t := range []*test{
		// web go on all hosts
		{
			typ:   "web",
			count: 6,
			hosts: map[string]int{
				"host1": 2,
				"host2": 2,
				"host3": 2,
			},
		},

		// db go on hosts 2 and 3
		{
			typ:   "db",
			count: 4,
			hosts: map[string]int{
				"host2": 2,
				"host3": 2,
			},
		},

		// worker go on hosts 1 and 3
		{
			typ:   "worker",
			count: 4,
			hosts: map[string]int{
				"host1": 2,
				"host3": 2,
			},
		},

		// clock go on host 2
		{
			typ:   "clock",
			count: 4,
			hosts: map[string]int{
				"host2": 4,
			},
		},
	} {
		hosts := make(map[string]int, 3)
		for i := 0; i < t.count; i++ {
			job := s.jobs.Add(&Job{ID: fmt.Sprintf("job-%s-%d", t.typ, i), Formation: formation, Type: t.typ, State: JobStatePending})
			req := &PlacementRequest{Job: job, Err: make(chan error, 1)}
			s.HandlePlacementRequest(req)
			c.Assert(<-req.Err, IsNil, Commentf("placing %s job %d", t.typ, i))
			hosts[req.Host.ID]++
		}
		c.Assert(hosts, DeepEquals, t.hosts, Commentf("placing %s jobs", t.typ))
	}
}

// When a rebooted host reports its old discoverd job as stopped, the restart
// races the host's own resurrection. discoverd's /data volume pins the
// restart to that host, so the omni check must run before volume placement
// or the host ends up with two discoverd jobs.
func (TestSuite) TestOmniPlacementWithVolumeBlocksWhenEveryHostHasOne(c *C) {
	s := &Scheduler{
		isLeader:          typeconv.BoolPtr(true),
		jobs:              make(Jobs),
		volumes:           make(map[string]*Volume),
		hostVolumeIDs:     map[string]map[string]struct{}{"host3": {"vol3": {}}},
		controllerPersist: make(chan interface{}),
		hosts: map[string]*Host{
			"host1": {ID: "host1", Healthy: true},
			"host2": {ID: "host2", Healthy: true},
			"host3": {ID: "host3", Healthy: true},
		},
		logger: log15.New(),
	}
	defer close(s.controllerPersist)
	go func() {
		for range s.controllerPersist {
		}
	}()
	formation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: "discoverd"},
		Release: &ct.Release{ID: "release", Processes: map[string]ct.ProcessType{
			"app": {Omni: true, Volumes: []ct.VolumeReq{{Path: "/data"}}},
		}},
		Artifacts: []*ct.Artifact{{}},
		Processes: Processes{"app": 1},
	})
	formation.RectifyOmni(3)
	newJob := func(id, hostID string, state JobState) *Job {
		return s.jobs.Add(&Job{ID: id, AppID: "discoverd", ReleaseID: "release", HostID: hostID, Formation: formation, Type: "app", State: state})
	}
	for _, h := range []string{"host1", "host2", "host3"} {
		newJob("running-"+h, h, JobStateStarting)
	}
	s.volumes["vol3"] = &Volume{Volume: ct.Volume{
		ID:        "vol3",
		HostID:    "host3",
		AppID:     "discoverd",
		ReleaseID: "release",
		JobType:   "app",
		State:     ct.VolumeStateCreated,
		VolumeReq: ct.VolumeReq{Path: "/data"},
	}}

	job := newJob("restart", "", JobStatePending)
	req := &PlacementRequest{Job: job, Err: make(chan error, 1)}
	s.HandlePlacementRequest(req)
	c.Assert(<-req.Err, Equals, ErrOmniHostsFull)
	c.Assert(job.State, Equals, JobStateBlocked)
	c.Assert(job.Volumes, HasLen, 0)
	c.Assert(s.volumes["vol3"].JobID, IsNil)

	s.jobs["running-host3"].State = JobStateStopped
	job.State = JobStatePending
	req = &PlacementRequest{Job: job, Err: make(chan error, 1)}
	s.HandlePlacementRequest(req)
	c.Assert(<-req.Err, IsNil)
	c.Assert(req.Host.ID, Equals, "host3")
	c.Assert(job.Volumes, HasLen, 1)
	c.Assert(job.Volumes[0].ID, Equals, "vol3")
}

// A volume keeps its job in the controller through a restart. The placement
// had set the new job in memory only, so `flynn volume` showed no job (NEW-146).
func (TestSuite) TestPersistsTheJobThatTookOverAVolume(c *C) {
	s := &Scheduler{
		isLeader:          typeconv.BoolPtr(true),
		jobs:              make(Jobs),
		volumes:           make(map[string]*Volume),
		hostVolumeIDs:     map[string]map[string]struct{}{"host1": {"vol1": {}}},
		controllerPersist: make(chan interface{}, 100),
		hosts:             map[string]*Host{"host1": {ID: "host1", Healthy: true}},
		rectifyBatch:      make(map[utils.FormationKey]struct{}),
		logger:            log15.New(),
	}
	formation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: "db"},
		Release: &ct.Release{ID: "release", Processes: map[string]ct.ProcessType{
			"db": {Volumes: []ct.VolumeReq{{Path: "/data"}}},
		}},
		Artifacts: []*ct.Artifact{{}},
		Processes: Processes{"db": 1},
	})
	s.volumes["vol1"] = &Volume{Volume: ct.Volume{
		ID: "vol1", HostID: "host1", AppID: "db", ReleaseID: "release", JobType: "db",
		State: ct.VolumeStateCreated, VolumeReq: ct.VolumeReq{Path: "/data"},
	}}
	report := func(id string, status host.JobStatus) {
		s.handleActiveJob(&host.ActiveJob{HostID: "host1", Status: status, Job: &host.Job{
			ID: "host1-" + id,
			Metadata: map[string]string{
				host.MetaControllerApp: "db", host.MetaControllerType: "db", "flynn-controller.release": "release",
			},
			Config: host.ContainerConfig{Volumes: []host.VolumeBinding{{VolumeID: "vol1"}}},
		}})
	}
	// persisted is each job that the volume had in what went to the controller.
	persisted := func() (jobs []string) {
		for len(s.controllerPersist) > 0 {
			if vol, ok := (<-s.controllerPersist).(*ct.Volume); ok {
				jobs = append(jobs, "")
				if vol.JobID != nil {
					jobs[len(jobs)-1] = *vol.JobID
				}
			}
		}
		return jobs
	}
	for _, id := range []string{"first", "second"} {
		formation.Processes["db"] = 1
		job := s.jobs.Add(&Job{ID: id, AppID: "db", ReleaseID: "release", Formation: formation, Type: "db", State: JobStatePending})
		req := &PlacementRequest{Job: job, Err: make(chan error, 1)}
		s.HandlePlacementRequest(req)
		c.Assert(<-req.Err, IsNil)
		report(id, host.StatusStarting)
		report(id, host.StatusRunning)
		c.Assert(persisted(), DeepEquals, []string{id})
		formation.Processes["db"] = 0 // no restart
		report(id, host.StatusDone)
		c.Assert(persisted(), DeepEquals, []string{""})
	}
}

// The host reports a just-created job with no StartedAt. It must sort as the
// newest so a surplus stop does not take down the job that is already up.
func (TestSuite) TestWithFormationAndTypeSortsUnstartedJobNewest(c *C) {
	formation := NewFormation(&ct.ExpandedFormation{
		App:     &ct.App{ID: "app"},
		Release: &ct.Release{ID: "release"},
	})
	jobs := Jobs{
		"up":      {ID: "up", Formation: formation, Type: "app", State: JobStateStarting, StartedAt: time.Now()},
		"created": {ID: "created", Formation: formation, Type: "app", State: JobStateStarting},
		"older":   {ID: "older", Formation: formation, Type: "app", State: JobStateRunning, StartedAt: time.Now().Add(-time.Minute)},
	}
	sorted := jobs.WithFormationAndType(formation, "app")
	c.Assert(sorted, HasLen, 3)
	c.Assert(sorted[0].ID, Equals, "created")
	c.Assert(sorted[1].ID, Equals, "up")
	c.Assert(sorted[2].ID, Equals, "older")
}

func (TestSuite) TestScaleCriticalApp(c *C) {
	s := runTestScheduler(c, nil, true)
	defer s.Stop()
	s.waitJobStart()

	// scale a critical app up
	app := &ct.App{ID: "critical-app", Meta: map[string]string{"flynn-system-critical": "true"}}
	artifact := &ct.Artifact{ID: random.UUID()}
	processes := map[string]int{"critical": 1}
	release := NewRelease("critical-release-1", artifact, processes)
	s.CreateApp(app)
	s.CreateArtifact(artifact)
	s.CreateRelease(app.ID, release)
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: processes})
	s.waitJobStart()

	// check we can't scale it down
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: nil})
	_, err := s.waitForEvent("refusing to scale down critical app", nil)
	s.c.Assert(err, IsNil)
	s.waitFormationChange()

	// scale up another formation
	newRelease := NewRelease("critical-release-2", artifact, processes)
	s.CreateRelease(app.ID, newRelease)
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: newRelease.ID, Processes: processes})
	s.waitJobStart()

	// check we can now scale the original down
	s.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: nil})
	s.waitJobStop()
}

func (TestSuite) TestFindJobToStop(c *C) {
	s := &Scheduler{
		isLeader: typeconv.BoolPtr(true),
		jobs:     make(Jobs),
		logger:   log15.New(),
	}

	// populate s.jobs with jobs in various states, oldest first
	formation := &Formation{}
	typ := "web"
	start := time.Now()
	startedAt := func(i int) time.Time {
		return start.Add(time.Duration(int64(i)) * time.Second)
	}
	for i, state := range []JobState{
		JobStatePending,
		JobStateStarting,
		JobStateRunning,
		JobStatePending,
		JobStateStarting,
		JobStateRunning,
		JobStateStopping,
		JobStateStopped,
		JobStatePending,
		JobStateStarting,
		JobStateRunning,
	} {
		id := fmt.Sprintf("job%d", i)
		s.jobs[id] = &Job{
			ID:        id,
			Formation: formation,
			Type:      typ,
			StartedAt: startedAt(i),
			State:     state,
		}
	}

	nextJob := func() *Job {
		job, err := s.findJobToStop(formation, typ)
		c.Assert(err, IsNil)
		delete(s.jobs, job.ID)
		return job
	}

	// expect the three pending jobs first
	c.Assert(nextJob().State, Equals, JobStatePending)
	c.Assert(nextJob().State, Equals, JobStatePending)
	c.Assert(nextJob().State, Equals, JobStatePending)

	// then the starting jobs, newest first
	c.Assert(nextJob().ID, Equals, "job9")
	c.Assert(nextJob().ID, Equals, "job4")
	c.Assert(nextJob().ID, Equals, "job1")

	// then the running jobs, newest first
	c.Assert(nextJob().ID, Equals, "job10")
	c.Assert(nextJob().ID, Equals, "job5")
	c.Assert(nextJob().ID, Equals, "job2")
}

type failingHostClient struct {
	*FakeHostClient

	addJob chan struct{}
}

func newFailingHostClient() *failingHostClient {
	return &failingHostClient{
		FakeHostClient: NewFakeHostClient("failing_host", false),
		addJob:         make(chan struct{}),
	}
}

func (c *failingHostClient) AddJob(job *host.Job) error {
	go func() {
		<-c.addJob
		c.FakeHostClient.AddJob(job)
	}()
	return errors.New("fail")
}

func (TestSuite) TestFailingAddJob(c *C) {
	// create a cluster with a single host which fails when adding jobs
	failingHost := newFailingHostClient()
	cluster := NewFakeCluster()
	cluster.AddHost(failingHost)

	// start the scheduler
	s := newTestScheduler(c, cluster, true, map[string]int{"web": 0})
	go s.Run()
	defer s.Stop()
	s.waitForHost()

	// scale up the formation, wait for a job placement failure
	s.PutFormation(&ct.Formation{AppID: testAppID, ReleaseID: testReleaseID, Processes: map[string]int{"web": 1}})
	addJobErr := "error adding job to the cluster"
	s.waitForError(addJobErr)

	// add an ok host, wait for the job to be scheduled on it
	okHost := NewFakeHostClient("ok_host", false)
	events := make(chan *host.Event)
	stream, err := okHost.StreamEvents("", events)
	c.Assert(err, IsNil)
	defer stream.Close()
	cluster.AddHost(okHost)
	_, err = s.waitForEvent("handled host event", &addJobErr)
	s.c.Assert(err, IsNil)
	select {
	case <-events:
	case <-time.After(30 * time.Second):
		c.Fatal("timed out waiting for job to be scheduled on ok host")
	}

	// trigger the failing host to add its job, check it gets killed
	events = make(chan *host.Event)
	stream, err = failingHost.StreamEvents("", events)
	c.Assert(err, IsNil)
	defer stream.Close()
	close(failingHost.addJob)
loop:
	for {
		select {
		case event := <-events:
			if event.Event == host.JobEventStop {
				break loop
			}
		case <-time.After(30 * time.Second):
			c.Fatal("timed out waiting for job to be stopped on failing host")
		}
	}
}

func (TestSuite) TestActiveJobSync(c *C) {
	h := NewFakeHostClient("host1", false)
	testCluster := newTestCluster(map[string]utils.HostClient{h.ID(): h})
	s := newTestScheduler(c, testCluster, true, nil)
	s.hosts[h.ID()] = NewHost(h, s.logger)

	addJob := func(id string) *host.Job {
		job := &host.Job{
			ID: cluster.GenerateJobID(h.ID(), id),
			Metadata: map[string]string{
				"flynn-controller.app":     testAppID,
				"flynn-controller.release": testReleaseID,
			},
		}
		h.AddJob(job)
		return job
	}
	assertJob := func(id string, state JobState) {
		job, ok := s.jobs[id]
		if !ok {
			c.Fatalf("job not found: %q", id)
		}
		c.Assert(job.State, Equals, state, Commentf("checking %s = %s", id, state))
	}
	setStatus := func(id string, status host.JobStatus) {
		job := h.Jobs[id]
		job.Status = status
		h.Jobs[id] = job
	}

	// sync a job
	job1 := addJob("job1")
	c.Assert(s.SyncJobs(), IsNil)
	c.Assert(s.jobs, HasLen, 1)
	assertJob("job1", JobStateStarting)

	// sync another job
	job2 := addJob("job2")
	c.Assert(s.SyncJobs(), IsNil)
	c.Assert(s.jobs, HasLen, 2)
	assertJob("job1", JobStateStarting)
	assertJob("job2", JobStateStarting)

	// sync a running job
	setStatus(job1.ID, host.StatusRunning)
	c.Assert(s.SyncJobs(), IsNil)
	c.Assert(s.jobs, HasLen, 2)
	assertJob("job1", JobStateRunning)
	assertJob("job2", JobStateStarting)

	// sync a stopped job. isLeader is nil and the controller has no active
	// row, so the stopped object is not an in-flight down write. It leaves
	// the map. The running job stays, and the next start of the stopped
	// type is still a scale.
	setStatus(job2.ID, host.StatusDone)
	s.jobs["job2"].Type = "worker"
	c.Assert(s.SyncJobs(), IsNil)
	c.Assert(s.jobs, HasLen, 1)
	assertJob("job1", JobStateRunning)
	if _, ok := s.jobs["job2"]; ok {
		c.Fatal("stopped job remains in the scheduler map")
	}
	if got := startReasonForScheduler(s.Scheduler, testAppID, testReleaseID, "worker"); got != host.JobReasonScale {
		c.Fatalf("next worker start is %s, want scale", got)
	}
}

// TestSyncJobsMarksFinishedStoppingJobDown is the gorge leftover: the
// formation is already 0, the controller job is stopping, and the host has
// finished the container. Sync must mark it down. A job the host still lists
// as running stays stopping.
func (TestSuite) TestSyncJobsMarksFinishedStoppingJobDown(c *C) {
	h := NewFakeHostClient("host1", false)
	testCluster := newTestCluster(map[string]utils.HostClient{h.ID(): h})
	s := newTestScheduler(c, testCluster, true, nil)
	s.hosts[h.ID()] = NewHost(h, s.logger)

	addJob := func(id string) *host.Job {
		job := &host.Job{
			ID: cluster.GenerateJobID(h.ID(), id),
			Metadata: map[string]string{
				"flynn-controller.app":     testAppID,
				"flynn-controller.release": testReleaseID,
			},
		}
		h.AddJob(job)
		return job
	}
	assertJob := func(id string, state JobState) {
		job, ok := s.jobs[id]
		if !ok {
			c.Fatalf("job not found: %q", id)
		}
		c.Assert(job.State, Equals, state, Commentf("checking %s = %s", id, state))
	}

	finished := addJob("finished")
	missing := addJob("missing")
	live := addJob("live")
	c.Assert(s.SyncJobs(), IsNil)
	s.jobs["finished"].State = JobStateStopping
	s.jobs["missing"].State = JobStateStopping
	s.jobs["live"].State = JobStateStopping

	done := h.Jobs[finished.ID]
	done.Status = host.StatusDone
	h.Jobs[finished.ID] = done
	delete(h.Jobs, missing.ID)
	running := h.Jobs[live.ID]
	running.Status = host.StatusRunning
	h.Jobs[live.ID] = running

	c.Assert(s.SyncJobs(), IsNil)
	if _, ok := s.jobs["finished"]; ok {
		c.Fatal("finished stopping job remains after the host reports it done")
	}
	if _, ok := s.jobs["missing"]; ok {
		c.Fatal("stopping job the host no longer lists remains in the map")
	}
	assertJob("live", JobStateStopping)
}

// TestFindVolumePrefersMostRecentlyUsed ensures a replacement job adopts the
// dataset a job used last, not an arbitrary older one, so a rejoining
// sirenia peer resumes from its newest data instead of reseeding.
func (TestSuite) TestFindVolumePrefersMostRecentlyUsed(c *C) {
	const releaseID = "release-1"
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:     &ct.App{ID: testAppID},
		Release: &ct.Release{ID: releaseID, ArtifactIDs: []string{testArtifactId}},
	}))

	base := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time { t := base.Add(time.Duration(h) * time.Hour); return &t }
	addVolume := func(id string, created *time.Time) *Volume {
		vol := &Volume{Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{Path: "/data"},
			ID:        id,
			HostID:    "host-3",
			AppID:     testAppID,
			ReleaseID: releaseID,
			JobType:   "postgres",
			State:     ct.VolumeStateCreated,
			CreatedAt: created,
		}}
		s.volumes[id] = vol
		return vol
	}
	job := &Job{AppID: testAppID, ReleaseID: releaseID, Type: "postgres"}
	req := &ct.VolumeReq{Path: "/data"}
	assertPicks := func(id string) {
		for i := 0; i < 50; i++ {
			got := s.findVolume(job, req)
			c.Assert(got, NotNil)
			c.Assert(got.ID, Equals, id)
		}
	}

	// the oldest dataset was the last one a job used; the newest-created
	// dataset holds data last written hours earlier
	live := addVolume("vol-live", at(0))
	stale := addVolume("vol-stale", at(1))
	newest := addVolume("vol-newest", at(10))
	newest.noteUsed(*at(15))
	stale.noteUsed(*at(18))
	live.noteUsed(*at(19))
	live.noteUsed(*at(20))
	assertPicks("vol-live")

	// older or zero times never move lastUsedAt backwards
	live.noteUsed(*at(1))
	live.noteUsed(time.Time{})
	assertPicks("vol-live")

	// with no recorded use, the most recently created volume wins
	for _, v := range []*Volume{live, stale, newest} {
		v.lastUsedAt = time.Time{}
	}
	assertPicks("vol-newest")
}

// TestFindVolumeCrossRelease covers the singleton-sirenia volume-reuse
// path: the scheduler must adopt an existing /data volume belonging to
// the same app, including one whose release formation is already gone.
// A different app's volume is never adopted.
func (TestSuite) TestFindVolumeCrossRelease(c *C) {
	const (
		oldReleaseID = "release-old"
		newReleaseID = "release-new"
		otherAppID   = "app-other"
	)

	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}

	releaseFor := func(id string) *ct.Release {
		return &ct.Release{ID: id, ArtifactIDs: []string{testArtifactId}}
	}
	addFormation := func(appID, releaseID string) {
		ef := &ct.ExpandedFormation{
			App:     &ct.App{ID: appID},
			Release: releaseFor(releaseID),
		}
		s.formations.Add(NewFormation(ef))
	}
	addFormation(testAppID, oldReleaseID)
	addFormation(testAppID, newReleaseID)
	addFormation(otherAppID, "release-other")

	addVolume := func(id, appID, releaseID, jobType, path string) *Volume {
		vol := &Volume{
			Volume: ct.Volume{
				VolumeReq: ct.VolumeReq{Path: path},
				ID:        id,
				AppID:     appID,
				ReleaseID: releaseID,
				JobType:   jobType,
				State:     ct.VolumeStateCreated,
			},
		}
		s.volumes[id] = vol
		return vol
	}

	jobFor := func(appID, releaseID, jobType string) *Job {
		return &Job{AppID: appID, ReleaseID: releaseID, Type: jobType}
	}

	// baseline: same release matches
	addVolume("vol-same", testAppID, newReleaseID, "postgres", "/data")
	got := s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-same")
	delete(s.volumes, "vol-same")

	// a volume from a different release of the same app is adopted by default
	addVolume("vol-old", testAppID, oldReleaseID, "postgres", "/data")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-old")

	// the volume's release formation is gone. The dataset is still this
	// app's data; adopting it is required. A new empty volume would lose it.
	delete(s.formations, utils.FormationKey{AppID: testAppID, ReleaseID: oldReleaseID})
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-old")
	addFormation(testAppID, oldReleaseID) // restore for following assertions

	// app mismatch is rejected
	addVolume("vol-foreign", otherAppID, "release-other", "postgres", "/data")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-old") // still picks the same-app volume, never the foreign one

	// remove the same-app candidate; the foreign volume must not be adopted
	delete(s.volumes, "vol-old")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// path mismatch is still respected
	addVolume("vol-other-path", testAppID, oldReleaseID, "postgres", "/other")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// job type mismatch is still respected
	addVolume("vol-other-type", testAppID, oldReleaseID, "worker", "/data")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// volume held by a still-running job of a different release is not
	// adopted (no concurrent stop is in progress, so the holder still
	// owns the data)
	delete(s.volumes, "vol-other-path")
	delete(s.volumes, "vol-other-type")
	holdRunning := addVolume("vol-held-running", testAppID, oldReleaseID, "postgres", "/data")
	holderRunningID := "holder-running"
	s.jobs[holderRunningID] = &Job{ID: holderRunningID, State: JobStateRunning}
	holdRunning.JobID = &holderRunningID
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// volume held by a stopping job (singleton-sirenia swap) is
	// adopted: the holder will not be (re)started, so the new job can
	// take the volume even before the host has reported the exit
	holderStoppingID := "holder-stopping"
	s.jobs[holderStoppingID] = &Job{ID: holderStoppingID, State: JobStateStopping}
	holdRunning.JobID = &holderStoppingID
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-held-running")

	// volume held by a stopped job is also adopted
	holderStoppedID := "holder-stopped"
	s.jobs[holderStoppedID] = &Job{ID: holderStoppedID, State: JobStateStopped}
	holdRunning.JobID = &holderStoppedID
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-held-running")

	// holder missing from s.jobs (scale to zero dropped the job before
	// JobID was cleared) must be adopted, not skipped
	delete(s.jobs, holderStoppedID)
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-held-running")

	// ephemeral (DeleteOnStop) volumes are never adopted: the host
	// destroys the underlying dataset when the holder exits, so reusing
	// the scheduler's in-memory entry would cause AddJob to fail with
	// "required volume ... does not exist"
	delete(s.volumes, "vol-held-running")
	ephemeral := addVolume("vol-ephemeral", testAppID, newReleaseID, "postgres", "/data")
	ephemeral.DeleteOnStop = true
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// and a job that asks for a scratch volume does not get old data
	free := addVolume("vol-free", testAppID, newReleaseID, "postgres", "/data")
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data", DeleteOnStop: true})
	c.Assert(got, IsNil)
	delete(s.volumes, free.ID)

	// persistent volumes still on the scheduler but missing from a single
	// host listing (incomplete ListVolumes after restart) must be adopted
	// so HA sirenia does not allocate an empty replica dataset.
	stale := addVolume("vol-stale", testAppID, oldReleaseID, "postgres", "/data")
	stale.HostID = testHostID
	s.hostVolumeIDs = map[string]map[string]struct{}{
		testHostID: {},
	}
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-stale")

	// ephemeral volumes absent from the host must not be adopted
	delete(s.volumes, "vol-stale")
	ephemMissing := addVolume("vol-ephem-missing", testAppID, oldReleaseID, "postgres", "/data")
	ephemMissing.HostID = testHostID
	ephemMissing.DeleteOnStop = true
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, IsNil)

	// a volume created since the last SyncVolumes is missing from the
	// hostVolumeIDs cache but still present on the host; adopt it.
	delete(s.volumes, "vol-ephem-missing")
	stale = addVolume("vol-stale", testAppID, oldReleaseID, "postgres", "/data")
	stale.HostID = testHostID
	hc := NewFakeHostClient(testHostID, false)
	hc.PutVolume(&volume.Info{ID: "vol-stale"})
	s.hosts = map[string]*Host{testHostID: NewHost(hc, s.logger)}
	got = s.findVolume(jobFor(testAppID, newReleaseID, "postgres"), &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-stale")
}

// volumeCluster is a test cluster whose web jobs have a volume.
type volumeCluster struct {
	*TestScheduler
	hosts   map[string]utils.HostClient
	comment CommentInterface
	env     map[string]string
	done    chan struct{}
}

func newVolumeCluster(c *C, hosts int, env map[string]string, comment CommentInterface) *volumeCluster {
	s := &volumeCluster{hosts: map[string]utils.HostClient{}, comment: comment, env: env, done: make(chan struct{})}
	for i := 1; i <= hosts; i++ {
		id := fmt.Sprintf("host%d", i)
		s.hosts[id] = NewFakeHostClient(id, false)
	}
	s.TestScheduler = newTestScheduler(c, newTestCluster(s.hosts), true, map[string]int{"web": 1})
	go func() { // the scheduler stops when nobody takes its events
		for {
			select {
			case <-s.events:
			case <-s.done:
				return
			}
		}
	}()
	s.withVolume(testReleaseID)
	go s.Run()
	s.running(1)
	return s
}

func (s *volumeCluster) close() {
	s.Stop()
	close(s.done)
}

func (s *volumeCluster) withVolume(release string) {
	rel, err := s.GetRelease(release)
	s.c.Assert(err, IsNil)
	web := rel.Processes["web"]
	web.Volumes = []ct.VolumeReq{{Path: "/data"}}
	rel.Processes["web"] = web
	rel.Env = s.env
}

func (s *volumeCluster) release(id string) {
	art := &ct.Artifact{ID: "artifact-" + id}
	s.CreateArtifact(art)
	s.CreateRelease(testAppID, NewRelease(id, art, map[string]int{"web": 1}))
	s.withVolume(id)
}

func (s *volumeCluster) scale(release string, n int) {
	s.PutFormation(&ct.Formation{AppID: testAppID, ReleaseID: release, Processes: map[string]int{"web": n}})
}

// running waits until n jobs run, and returns the host of each volume they have.
func (s *volumeCluster) running(n int) map[string]string {
	for end := time.Now().Add(10 * time.Second); len(s.RunningJobs()) != n; time.Sleep(10 * time.Millisecond) {
		s.c.Assert(time.Now().Before(end), Equals, true, Commentf("%s: %d jobs run, want %d", s.comment.CheckCommentString(), len(s.RunningJobs()), n))
	}
	out := map[string]string{}
	for _, j := range s.RunningJobs() {
		out[j.Volumes[0].ID] = j.HostID
	}
	return out
}

// TestSharedHostKeepsVolumes: a sirenia replica copies its data from the primary,
// a Kafka broker does not. With more brokers than hosts, one that is replaced by a
// new release, or stopped and started again, must come back on its own volume.
func (TestSuite) TestSharedHostKeepsVolumes(c *C) {
	for _, size := range []struct{ jobs, hosts int }{{3, 3}, {2, 1}, {3, 1}, {5, 3}} {
		comment := Commentf("%d jobs on %d hosts", size.jobs, size.hosts)
		s := newVolumeCluster(c, size.hosts, nil, comment)
		for i := 2; i <= size.jobs; i++ {
			s.scale(testReleaseID, i)
			s.running(i)
		}
		before := s.running(size.jobs)
		c.Assert(before, HasLen, size.jobs, comment)

		// The newest one stops, the formation shrinks and grows again.
		var last *Job
		for _, j := range s.RunningJobs() {
			if last == nil || j.StartedAt.After(last.StartedAt) {
				last = j
			}
		}
		c.Assert(s.hosts[last.HostID].StopJob(last.JobID), IsNil)
		s.scale(testReleaseID, size.jobs-1)
		s.running(size.jobs - 1)
		s.scale(testReleaseID, size.jobs)
		c.Assert(s.running(size.jobs), DeepEquals, before, comment)

		// A new release takes them over one by one.
		s.release("release-2")
		for i := 1; i <= size.jobs; i++ {
			s.scale(testReleaseID, size.jobs-i)
			s.running(size.jobs - 1)
			s.scale("release-2", i)
			s.running(size.jobs)
		}
		c.Assert(s.running(size.jobs), DeepEquals, before, comment)
		s.close()
	}
}

// TestSireniaRollReusesVolumes: a rolling release of a database starts each new peer
// before it stops an old one. The peers spread over the hosts, and each roll after
// the first finds the volumes that the one before left, also when peers share a host.
func (TestSuite) TestSireniaRollReusesVolumes(c *C) {
	const peers = 3
	for _, hosts := range []int{1, 2, 3} {
		comment := Commentf("%d peers on %d hosts", peers, hosts)
		s := newVolumeCluster(c, hosts, map[string]string{"SIRENIA_PROCESS": "web"}, comment)
		for i := 2; i <= peers; i++ {
			s.scale(testReleaseID, i)
			s.running(i)
		}
		old, known := testReleaseID, 0
		for roll := 1; roll <= 4; roll++ {
			id := fmt.Sprintf("roll-%d", roll)
			s.release(id)
			s.onLoop(func() { // the last roll was long ago
				for _, vol := range s.volumes {
					vol.lastUsedAt = vol.lastUsedAt.Add(-30 * 24 * time.Hour)
				}
			})
			for i := 1; i <= peers; i++ {
				s.scale(id, i)
				s.running(peers + 1)
				s.scale(old, peers-i)
				s.running(peers)
			}
			old = id
			used := map[string]bool{}
			for _, host := range s.running(peers) {
				used[host] = true
			}
			c.Assert(used, HasLen, hosts, comment)
			volumes := len(s.InternalState().Volumes)
			if roll > 2 {
				c.Assert(volumes, Equals, known, Commentf("%s: roll %d made new volumes", comment.CheckCommentString(), roll))
			}
			known = volumes
		}
		s.close()
	}
}

// TestFindVolumeSkipsHostWithFormationPeer covers a sirenia rolling deploy:
// a free volume left by an earlier peer must not pin a second new-release
// peer onto a host that already runs one.
func (TestSuite) TestFindVolumeSkipsHostWithFormationPeer(c *C) {
	ef := &ct.ExpandedFormation{
		App:     &ct.App{ID: testAppID},
		Release: &ct.Release{ID: "release-new", Env: map[string]string{"SIRENIA_PROCESS": "postgres"}},
	}
	f := NewFormation(ef)
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	s.formations.Add(f)
	s.volumes["vol-h1"] = &Volume{Volume: ct.Volume{
		VolumeReq: ct.VolumeReq{Path: "/data"}, ID: "vol-h1", AppID: testAppID,
		ReleaseID: "release-new", JobType: "postgres", HostID: "h1", State: ct.VolumeStateCreated,
	}}
	s.jobs["peer-1"] = &Job{ID: "peer-1", AppID: testAppID, ReleaseID: "release-new", Type: "postgres", HostID: "h1", State: JobStateRunning, Formation: f}
	next := &Job{ID: "peer-2", AppID: testAppID, ReleaseID: "release-new", Type: "postgres", Formation: f}

	c.Assert(s.findVolume(next, &ct.VolumeReq{Path: "/data"}), IsNil)

	// the peer on h1 is gone (host reboot): its replacement adopts the volume
	s.jobs["peer-1"].State = JobStateStopped
	got := s.findVolume(next, &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "vol-h1")
}

// placementTest is a scheduler without a loop, for tests of one placement.
type placementTest struct{ *Scheduler }

// newSireniaPlacement has these healthy hosts and a peer on each host of peers. It
// returns the next replica to place.
func newSireniaPlacement(hosts, peers []string) (*placementTest, *Job) {
	f := NewFormation(&ct.ExpandedFormation{
		App:       &ct.App{ID: testAppID},
		Release:   &ct.Release{ID: "r", Env: map[string]string{"SIRENIA_PROCESS": "postgres"}},
		Processes: map[string]int{"postgres": len(peers) + 1},
	})
	s := &placementTest{&Scheduler{
		volumes: make(map[string]*Volume), formations: make(Formations), jobs: make(Jobs), logger: log15.New(), hosts: make(map[string]*Host),
	}}
	s.formations.Add(f)
	for _, id := range hosts {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}
	add := func(id, host string, state JobState) *Job {
		s.jobs[id] = &Job{ID: id, AppID: testAppID, ReleaseID: "r", Type: "postgres", HostID: host, State: state, Formation: f}
		return s.jobs[id]
	}
	for i, h := range peers {
		add(fmt.Sprintf("peer-%d", i), h, JobStateRunning)
	}
	return s, add("next", "", JobStatePending)
}

func (s *placementTest) addDataVolume(id, host string, used time.Time) {
	s.volumes[id] = &Volume{lastUsedAt: used, Volume: ct.Volume{
		VolumeReq: ct.VolumeReq{Path: "/data"}, ID: id, AppID: testAppID, ReleaseID: "r", JobType: "postgres", HostID: host, State: ct.VolumeStateCreated,
	}}
}

// TestFindVolumeSharesHostWithPeer: a sirenia replica takes a free volume next to
// another one only when it would get no better host without the volume.
func (TestSuite) TestFindVolumeSharesHostWithPeer(c *C) {
	refused := func(id string, n int) func(*placementTest, *Job) {
		return func(_ *placementTest, j *Job) { j.addJobFailedHost, j.addJobFailures = id, n }
	}
	used := func(ago time.Duration) func(*placementTest, *Job) {
		return func(s *placementTest, _ *Job) { s.volumes["vol"].lastUsedAt = time.Now().Add(-ago) }
	}
	on2 := func(change func(h *Host)) func(*placementTest, *Job) {
		return func(s *placementTest, _ *Job) { change(s.hosts["h2"]) }
	}
	on1 := func(change func(h *Host)) func(*placementTest, *Job) {
		return func(s *placementTest, _ *Job) { change(s.hosts["h1"]) }
	}
	drain := func(h *Host) { h.Shutdown = true }
	for _, t := range []struct {
		name  string
		peers []string // the host of each peer; the free volume is on h1
		hosts []string
		setup func(*placementTest, *Job)
		takes bool
	}{
		{"one host", []string{"h1"}, []string{"h1"}, nil, true},
		{"a host without a peer", []string{"h1"}, []string{"h1", "h2"}, nil, false},
		{"a peer on each host", []string{"h1", "h2"}, []string{"h1", "h2"}, nil, true},
		{"an old peer next to the volume", []string{"h1", "h2"}, []string{"h1", "h2"}, func(s *placementTest, _ *Job) {
			s.jobs["old"] = &Job{ID: "old", AppID: testAppID, ReleaseID: "old", Type: "postgres", HostID: "h1", State: JobStateRunning, Formation: NewFormation(&ct.ExpandedFormation{
				App: &ct.App{ID: testAppID}, Release: &ct.Release{ID: "old"},
			})}
		}, true},
		{"fewer peers on the other host", []string{"h1", "h1", "h2"}, []string{"h1", "h2"}, nil, false},
		{"more peers on the other host", []string{"h1", "h2", "h2"}, []string{"h1", "h2"}, nil, true},
		{"used this day", []string{"h1"}, []string{"h1"}, used(23 * time.Hour), true},
		{"used long ago", []string{"h1"}, []string{"h1"}, used(25 * time.Hour), false},
		{"the other host drains", []string{"h1"}, []string{"h1", "h2"}, on2(drain), true},
		{"the other host is down", []string{"h1"}, []string{"h1", "h2"}, on2(func(h *Host) { h.Healthy = false }), true},
		{"the other host has other tags", []string{"h1"}, []string{"h1", "h2"}, func(s *placementTest, j *Job) {
			j.Formation.Tags = map[string]map[string]string{"postgres": {"disk": "ssd"}}
			s.hosts["h1"].Tags = map[string]string{"disk": "ssd"}
		}, true},
		{"the other host is full", []string{"h1"}, []string{"h1", "h2"}, func(s *placementTest, j *Job) {
			s.hosts["h2"].Tags = map[string]string{ct.FormationMaxProcessesTag: "1"}
			s.jobs["web"] = &Job{ID: "web", Type: "web", HostID: "h2", State: JobStateRunning, Formation: NewFormation(&ct.ExpandedFormation{
				App: &ct.App{ID: "other"}, Release: &ct.Release{ID: "other"},
			})}
		}, true},
		{"the other host refused it once", []string{"h1"}, []string{"h1", "h2"}, refused("h2", 1), false},
		{"the other host refuses it", []string{"h1"}, []string{"h1", "h2"}, refused("h2", maxSpreadRetriesOnRefusingHost), true},
		{"the volume's host drains", []string{"h1", "h2"}, []string{"h1", "h2"}, on1(drain), false},
		{"the volume's host is gone", []string{"h1", "h2"}, []string{"h2"}, nil, false},
		{"the volume's host refused it once", []string{"h1", "h2"}, []string{"h1", "h2"}, refused("h1", 1), true},
		{"the volume's host refuses it", []string{"h1", "h2"}, []string{"h1", "h2"}, refused("h1", maxSpreadRetriesOnRefusingHost), false},
		{"the only host refuses it", []string{"h1"}, []string{"h1"}, refused("h1", maxSpreadRetriesOnRefusingHost), true},
	} {
		comment := Commentf(t.name)
		s, next := newSireniaPlacement(t.hosts, t.peers)
		s.addDataVolume("vol", "h1", time.Now())
		if t.setup != nil {
			t.setup(s, next)
		}
		for i := 0; i < 20; i++ { // hosts come shuffled
			c.Assert(s.findVolume(next, &ct.VolumeReq{Path: "/data"}) != nil, Equals, t.takes, comment)
		}

		// Nothing copies the data of another process type of the release.
		s.volumes["vol"].JobType = "worker"
		for _, j := range s.jobs {
			j.Type = "worker"
		}
		c.Assert(s.findVolume(next, &ct.VolumeReq{Path: "/data"}), NotNil, comment)
	}
}

// TestFindVolumeWaitsForHostThatIsAway: a stacked replica stays stacked, so a volume
// next to a peer does not win from a newer one whose host is only away.
func (TestSuite) TestFindVolumeWaitsForHostThatIsAway(c *C) {
	now := time.Now()
	for _, t := range []struct {
		name   string
		away   *Host
		shared time.Duration // the use of the volume next to a peer, after the other's
		want   string
	}{
		{"silent", &Host{ID: "h3"}, -45 * time.Second, "vol-h3"},
		{"drains", &Host{ID: "h3", Healthy: true, Shutdown: true}, -45 * time.Second, "vol-h3"},
		{"gone", nil, -45 * time.Second, "vol-h3"},
		{"freed together", nil, 20 * time.Second, "vol-h3"},
		{"away for long", nil, 5 * time.Minute, "vol-h1"},
	} {
		s, next := newSireniaPlacement([]string{"h1", "h2"}, []string{"h1", "h2"})
		if t.away != nil {
			s.hosts["h3"] = t.away
		}
		s.addDataVolume("vol-h3", "h3", now.Add(-time.Hour))
		s.addDataVolume("vol-h1", "h1", now.Add(-time.Hour+t.shared))
		for i := 0; i < 20; i++ {
			got := s.findVolume(next, &ct.VolumeReq{Path: "/data"})
			c.Assert(got, NotNil, Commentf(t.name))
			c.Assert(got.ID, Equals, t.want, Commentf(t.name))
		}
	}
}

// TestFindVolumePrefersHostWithoutPeer: volumes that were freed together, by a
// scale to 1 and back, are equally good, so the jobs spread. A volume that was used
// later has newer data (the broker that just stopped), also on a shared host. On
// a host that is gone a job only blocks, so its volume is the last of the equal ones.
func (TestSuite) TestFindVolumePrefersHostWithoutPeer(c *C) {
	now := time.Now()
	up := &Host{ID: "h2", Healthy: true}
	for _, t := range []struct {
		later time.Duration // how much later the one on the shared host was used
		host  *Host         // the host without a peer
		want  string
	}{
		{0, up, "vol-free"},
		{20 * time.Second, up, "vol-free"},
		{40 * time.Second, up, "vol-free"}, // a use is noted every 30 seconds
		{-20 * time.Second, up, "vol-free"},
		{5 * time.Minute, up, "vol-shared"},
		{-5 * time.Minute, up, "vol-free"},
		{-20 * time.Second, nil, "vol-shared"},
		{-20 * time.Second, &Host{ID: "h2", Healthy: true, Shutdown: true}, "vol-shared"},
		{-20 * time.Second, &Host{ID: "h2"}, "vol-shared"},
		{-5 * time.Minute, nil, "vol-free"}, // it waits for its data
	} {
		f := NewFormation(&ct.ExpandedFormation{
			App: &ct.App{ID: testAppID}, Release: &ct.Release{ID: "r"}, Processes: map[string]int{"kafka": 3},
		})
		s := &Scheduler{
			volumes: make(map[string]*Volume), formations: make(Formations), jobs: make(Jobs), logger: log15.New(),
			hosts: map[string]*Host{"h1": {ID: "h1", Healthy: true}},
		}
		if t.host != nil {
			s.hosts[t.host.ID] = t.host
		}
		s.formations.Add(f)
		for id, host := range map[string]string{"vol-shared": "h1", "vol-free": "h2"} {
			s.volumes[id] = &Volume{lastUsedAt: now, Volume: ct.Volume{
				VolumeReq: ct.VolumeReq{Path: "/data"}, ID: id, AppID: testAppID, ReleaseID: "r", JobType: "kafka", HostID: host, State: ct.VolumeStateCreated,
			}}
		}
		s.volumes["vol-shared"].lastUsedAt = now.Add(t.later)
		s.jobs["peer"] = &Job{ID: "peer", AppID: testAppID, ReleaseID: "r", Type: "kafka", HostID: "h1", State: JobStateRunning, Formation: f}
		next := &Job{ID: "next", AppID: testAppID, ReleaseID: "r", Type: "kafka", Formation: f}
		got := s.findVolume(next, &ct.VolumeReq{Path: "/data"})
		c.Assert(got, NotNil)
		c.Assert(got.ID, Equals, t.want, Commentf("used %s later, host without a peer: %+v", t.later, t.host))

		// Without a peer the last one used wins.
		delete(s.jobs, "peer")
		want := "vol-free"
		if t.later > 0 || t.later > -time.Minute && t.host != up {
			want = "vol-shared"
		}
		if t.later != 0 {
			c.Assert(s.findVolume(next, &ct.VolumeReq{Path: "/data"}).ID, Equals, want, Commentf("no peer, used %s later, host %+v", t.later, t.host))
		}
		// A single process has one set of data: the last one, also when it must
		// wait for its host.
		f.OriginalProcesses["kafka"] = 1
		if want = "vol-free"; t.later > 0 {
			want = "vol-shared"
		}
		if t.later != 0 {
			c.Assert(s.findVolume(next, &ct.VolumeReq{Path: "/data"}).ID, Equals, want, Commentf("single, used %s later, host %+v", t.later, t.host))
		}
	}
}

// TestFindVolumeRedisHeldByRunningJob is the redis all-at-once data-loss
// path: the replacement job is placed while the old redis still holds /data,
// so findVolume must not adopt it (a fresh empty volume would be allocated).
// one-down-one-up marks the holder Stopping/Stopped first so the same volume
// is reused.
func (TestSuite) TestFindVolumeRedisHeldByRunningJob(c *C) {
	const (
		oldReleaseID = "release-old"
		newReleaseID = "release-new"
	)
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	for _, rid := range []string{oldReleaseID, newReleaseID} {
		s.formations.Add(NewFormation(&ct.ExpandedFormation{
			App:     &ct.App{ID: testAppID},
			Release: &ct.Release{ID: rid, ArtifactIDs: []string{testArtifactId}},
		}))
	}

	holderID := "redis-old"
	vol := &Volume{
		Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{Path: "/data"},
			ID:        "redis-data",
			AppID:     testAppID,
			ReleaseID: oldReleaseID,
			JobType:   "redis",
			State:     ct.VolumeStateCreated,
			JobID:     &holderID,
		},
	}
	s.volumes[vol.ID] = vol
	newJob := &Job{AppID: testAppID, ReleaseID: newReleaseID, Type: "redis"}

	s.jobs[holderID] = &Job{ID: holderID, State: JobStateRunning}
	c.Assert(s.findVolume(newJob, &ct.VolumeReq{Path: "/data"}), IsNil)

	s.jobs[holderID].State = JobStateStarting
	c.Assert(s.findVolume(newJob, &ct.VolumeReq{Path: "/data"}), IsNil)

	s.jobs[holderID].State = JobStateStopping
	got := s.findVolume(newJob, &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "redis-data")

	s.jobs[holderID].State = JobStateStopped
	got = s.findVolume(newJob, &ct.VolumeReq{Path: "/data"})
	c.Assert(got, NotNil)
	c.Assert(got.ID, Equals, "redis-data")
}

func (TestSuite) TestShouldDeferVolumeAllocationSingletonSirenia(c *C) {
	const (
		oldReleaseID = "release-old"
		newReleaseID = "release-new"
	)
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	oldFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          oldReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
		},
		Processes: map[string]int{"postgres": 1},
	})
	newFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          newReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
		},
		Processes: map[string]int{"postgres": 1},
	})
	s.formations.Add(oldFormation)
	s.formations.Add(newFormation)

	holderID := "pg-old"
	vol := &Volume{
		Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{Path: "/data"},
			ID:        "pg-data",
			AppID:     testAppID,
			ReleaseID: oldReleaseID,
			JobType:   "postgres",
			State:     ct.VolumeStateCreated,
			JobID:     &holderID,
		},
	}
	s.volumes[vol.ID] = vol
	s.jobs[holderID] = &Job{ID: holderID, State: JobStateRunning}

	job := &Job{
		AppID:     testAppID,
		ReleaseID: newReleaseID,
		Type:      "postgres",
		Formation: newFormation,
	}
	req := &ct.VolumeReq{Path: "/data"}

	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, true)

	s.jobs[holderID].State = JobStateStopping
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, false)

	s.jobs[holderID].State = JobStateRunning
	newFormation.OriginalProcesses["postgres"] = 3
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, false)
	newFormation.OriginalProcesses["postgres"] = 1

	newFormation.Release.Env = map[string]string{}
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, false)
}

func (TestSuite) TestShouldDeferVolumeAllocationHARollingNewPeer(c *C) {
	const (
		oldReleaseID = "release-old"
		newReleaseID = "release-new"
	)
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	oldFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          oldReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"},
		},
		Processes: map[string]int{"postgres": 3},
	})
	newFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          newReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"},
		},
		// HA rolling startInstance increments the new release from 0 to 1
		// while the old peers still hold /data.
		Processes: map[string]int{"postgres": 1},
	})
	s.formations.Add(oldFormation)
	s.formations.Add(newFormation)

	holderID := "pg-old"
	vol := &Volume{
		Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{Path: "/data"},
			ID:        "pg-data",
			AppID:     testAppID,
			ReleaseID: oldReleaseID,
			JobType:   "postgres",
			State:     ct.VolumeStateCreated,
			JobID:     &holderID,
		},
	}
	s.volumes[vol.ID] = vol
	s.jobs[holderID] = &Job{ID: holderID, State: JobStateRunning}

	job := &Job{
		AppID:     testAppID,
		ReleaseID: newReleaseID,
		Type:      "postgres",
		Formation: newFormation,
	}
	req := &ct.VolumeReq{Path: "/data"}
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, false)
}

func (TestSuite) TestShouldDeferVolumeAllocationSingletonToHAEnvFlip(c *C) {
	const (
		oldReleaseID = "release-old"
		newReleaseID = "release-new"
	)
	s := &Scheduler{
		volumes:    make(map[string]*Volume),
		formations: make(Formations),
		jobs:       make(Jobs),
		logger:     log15.New(),
	}
	oldFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          oldReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
		},
		Processes: map[string]int{"postgres": 1},
	})
	newFormation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: testAppID},
		Release: &ct.Release{
			ID:          newReleaseID,
			ArtifactIDs: []string{testArtifactId},
			Env:         map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"},
		},
		Processes: map[string]int{"postgres": 1},
	})
	s.formations.Add(oldFormation)
	s.formations.Add(newFormation)

	holderID := "pg-old"
	vol := &Volume{
		Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{Path: "/data"},
			ID:        "pg-data",
			AppID:     testAppID,
			ReleaseID: oldReleaseID,
			JobType:   "postgres",
			State:     ct.VolumeStateCreated,
			JobID:     &holderID,
		},
	}
	s.volumes[vol.ID] = vol
	s.jobs[holderID] = &Job{ID: holderID, State: JobStateRunning, Formation: oldFormation}

	job := &Job{
		AppID:     testAppID,
		ReleaseID: newReleaseID,
		Type:      "postgres",
		Formation: newFormation,
	}
	req := &ct.VolumeReq{Path: "/data"}
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, true)

	s.jobs[holderID].State = JobStateStopping
	c.Assert(s.shouldDeferVolumeAllocation(job, req), Equals, false)
}

func (TestSuite) TestInternalStateCopiesJobs(c *C) {
	orig := &Job{ID: "job1", State: JobStateStarting}
	s := &Scheduler{
		logger:     log15.New(),
		hosts:      map[string]*Host{},
		jobs:       Jobs{"job1": orig},
		formations: Formations{},
		volumes:    map[string]*Volume{},
	}
	req := NewInternalStateRequest()
	s.HandleInternalStateRequest(req)
	<-req.Done
	got := req.State.Jobs["job1"]
	c.Assert(got, NotNil)
	if got == orig {
		c.Fatal("InternalState must copy jobs; &(*job) aliases the live scheduler job")
	}
	orig.State = JobStateStopped
	c.Assert(got.State, Equals, JobStateStarting)
}

func (TestSuite) TestNoteVolumeMissingFromHostRequiresTwoMisses(c *C) {
	s := &Scheduler{volumeMisses: make(map[string]int)}
	c.Assert(s.noteVolumeMissingFromHost("vol-1"), Equals, false)
	c.Assert(s.noteVolumeMissingFromHost("vol-1"), Equals, true)
	s.noteVolumePresentOnHost("vol-1")
	c.Assert(s.noteVolumeMissingFromHost("vol-1"), Equals, false)
}

func (TestSuite) TestVolumeHeldByLiveJob(c *C) {
	jobID := "job-1"
	s := &Scheduler{jobs: make(Jobs)}
	vol := &Volume{Volume: ct.Volume{JobID: &jobID}}
	c.Assert(s.volumeHeldByLiveJob(vol), Equals, false)
	s.jobs[jobID] = &Job{ID: jobID, State: JobStateRunning}
	c.Assert(s.volumeHeldByLiveJob(vol), Equals, true)
	s.jobs[jobID].State = JobStateStopping
	c.Assert(s.volumeHeldByLiveJob(vol), Equals, true)
	s.jobs[jobID].State = JobStateStopped
	c.Assert(s.volumeHeldByLiveJob(vol), Equals, false)
}

func (TestSuite) TestSyncVolumesDoesNotDestroyOnFirstMissOrLiveJob(c *C) {
	leader := false
	s := &Scheduler{
		ControllerClient: NewFakeControllerClient(),
		volumes:          make(map[string]*Volume),
		jobs:             make(Jobs),
		hostVolumeIDs:    make(map[string]map[string]struct{}),
		volumeMisses:     make(map[string]int),
		logger:           log15.New(),
		isLeader:         &leader,
	}
	hc := NewFakeHostClient(testHostID, false)
	s.hosts = map[string]*Host{testHostID: NewHost(hc, s.logger)}
	jobID := "pg-1"
	s.jobs[jobID] = &Job{ID: jobID, State: JobStateRunning}
	vol := &Volume{Volume: ct.Volume{
		ID:        "vol-pg",
		HostID:    testHostID,
		AppID:     testAppID,
		JobID:     &jobID,
		State:     ct.VolumeStateCreated,
		VolumeReq: ct.VolumeReq{Path: "/data"},
	}}
	s.volumes[vol.ID] = vol

	s.SyncVolumes()
	c.Assert(vol.GetState(), Equals, ct.VolumeStateCreated)
	s.SyncVolumes()
	c.Assert(vol.GetState(), Equals, ct.VolumeStateCreated)

	s.jobs[jobID].State = JobStateStopped
	s.SyncVolumes()
	c.Assert(vol.GetState(), Equals, ct.VolumeStateCreated)
	s.SyncVolumes()
	c.Assert(vol.GetState(), Equals, ct.VolumeStateDestroyed)
}

func TestShouldReplaceMissingVolumes(t *testing.T) {
	if !shouldReplaceMissingVolumes(nil) {
		t.Fatal("no volumes: nothing persistent to protect")
	}
	if !shouldReplaceMissingVolumes([]*Volume{
		{Volume: ct.Volume{VolumeReq: ct.VolumeReq{DeleteOnStop: true}}},
	}) {
		t.Fatal("ephemeral volumes may be replaced")
	}
	if shouldReplaceMissingVolumes([]*Volume{
		{Volume: ct.Volume{VolumeReq: ct.VolumeReq{Path: "/data"}}},
	}) {
		t.Fatal("persistent /data must not be replaced with an empty dataset")
	}
	if shouldReplaceMissingVolumes([]*Volume{
		{Volume: ct.Volume{VolumeReq: ct.VolumeReq{DeleteOnStop: true}}},
		{Volume: ct.Volume{VolumeReq: ct.VolumeReq{Path: "/data"}}},
	}) {
		t.Fatal("a mix that includes persistent data must not be replaced")
	}
}

// A builder is not a formation process. Its /tmp volume is ephemeral and
// already bound to a host that is not being placed onto. Placement clears
// HostID and must not keep that volume, and it must request a new /tmp.
func (TestSuite) TestBuildPlacementDropsForeignEphemeralTmp(c *C) {
	s := &Scheduler{
		isLeader:      typeconv.BoolPtr(true),
		jobs:          make(Jobs),
		volumes:       make(map[string]*Volume),
		hostVolumeIDs: make(map[string]map[string]struct{}),
		hosts: map[string]*Host{
			"hostB": {ID: "hostB", Healthy: true},
		},
		logger: log15.New(),
	}
	formation := NewFormation(&ct.ExpandedFormation{
		App: &ct.App{ID: "app", Name: "shop"},
		Release: &ct.Release{
			ID: "rel",
			Env: map[string]string{
				"CONTROLLER_KEY": "secret",
				"DATABASE_URL":   "postgres://db",
			},
			Processes: map[string]ct.ProcessType{"slugbuilder": {}},
		},
		Artifacts: []*ct.Artifact{{ID: "artifact"}},
		Processes: Processes{"slugbuilder": 0},
	})
	old := &Volume{Volume: ct.Volume{
		ID:        "vol-a",
		HostID:    "hostA",
		AppID:     "app",
		ReleaseID: "rel",
		JobType:   "slugbuilder",
		State:     ct.VolumeStateCreated,
		VolumeReq: ct.VolumeReq{Path: "/tmp", DeleteOnStop: true},
	}}
	s.volumes[old.ID] = old
	job := &Job{
		ID:        "job-1",
		Type:      "slugbuilder",
		State:     JobStatePending,
		AppID:     "app",
		ReleaseID: "rel",
		HostID:    "hostA",
		Formation: formation,
		Volumes:   []*Volume{old},
	}
	req := &PlacementRequest{Job: job, Err: make(chan error, 1)}
	s.HandlePlacementRequest(req)
	c.Assert(<-req.Err, IsNil)
	if req.Host == nil || req.Host.ID != "hostB" {
		c.Fatalf("host = %v, want hostB", req.Host)
	}
	for _, vol := range job.Volumes {
		if vol != nil && vol.ID == "vol-a" {
			c.Fatal("placement reused /tmp from hostA after HostID was cleared")
		}
	}
	if len(job.Volumes) != 1 || job.Volumes[0].Path != "/tmp" || !job.Volumes[0].DeleteOnStop {
		c.Fatalf("volumes = %+v, want one new DeleteOnStop /tmp", job.Volumes)
	}
	if job.Volumes[0].ID == "" || job.Volumes[0].ID == "vol-a" {
		c.Fatalf("new volume id = %q", job.Volumes[0].ID)
	}
}

// A pending compile is a controller job the scheduler did not create from a
// formation. Sync must adopt it. Marking it down cancels the git push.
func (TestSuite) TestApplyControllerJobListKeepsPendingBuilder(c *C) {
	s := NewScheduler(nil, NewFakeControllerClient(), nil, log15.New())
	pending := &ct.Job{
		UUID:      "build-1",
		Type:      "slugbuilder",
		State:     ct.JobStatePending,
		AppID:     "app",
		ReleaseID: "rel",
		Meta:      map[string]string{"owner_account": "user:a"},
	}
	s.applyControllerJobList([]*ct.Job{pending})
	if pending.State != ct.JobStatePending {
		c.Fatalf("pending builder state = %s, want pending", pending.State)
	}
	got := s.jobs["build-1"]
	if got == nil {
		c.Fatal("pending builder was not adopted")
	}
	if got.State != JobStatePending {
		c.Fatalf("adopted state = %s, want pending", got.State)
	}
	if got.Formation != nil {
		c.Fatal("a build is not a formation process")
	}
}

// An adopted compile has no formation. Placement must still pick a host,
// request a new ephemeral /tmp, and avoid a host that already runs a compile.
// Formation.key() on a nil formation panics; an empty host-count map piles
// every compile onto whichever host the shuffle returns first.
func (TestSuite) TestBuildPlacementWithoutFormation(c *C) {
	defer reseedMathRandomly()
	for seed := int64(1); seed <= 40; seed++ {
		random.Math.Seed(seed)
		s := &Scheduler{
			isLeader:      typeconv.BoolPtr(true),
			jobs:          make(Jobs),
			volumes:       make(map[string]*Volume),
			hostVolumeIDs: make(map[string]map[string]struct{}),
			hosts: map[string]*Host{
				"hostA": {ID: "hostA", Healthy: true},
				"hostB": {ID: "hostB", Healthy: true},
			},
			logger: log15.New(),
		}
		s.jobs["running"] = &Job{
			ID:     "running",
			Type:   "dockerbuilder",
			State:  JobStateRunning,
			HostID: "hostA",
			AppID:  "other",
		}
		job := &Job{
			ID:        "job-1",
			Type:      "slugbuilder",
			State:     JobStatePending,
			AppID:     "app",
			ReleaseID: "rel",
		}
		req := &PlacementRequest{Job: job, Err: make(chan error, 1)}
		s.HandlePlacementRequest(req)
		if err := <-req.Err; err != nil {
			c.Fatalf("seed %d: %v", seed, err)
		}
		if req.Host == nil || req.Host.ID != "hostB" {
			c.Fatalf("seed %d: host = %v, want hostB (hostA already has a compile)", seed, req.Host)
		}
		if req.Config != nil {
			c.Fatalf("seed %d: builder placement must not build a formation job config", seed)
		}
		if job.JobID == "" || job.JobID[:len("hostB-")] != "hostB-" {
			c.Fatalf("seed %d: job id = %q, want hostB prefix", seed, job.JobID)
		}
		if len(job.Volumes) != 1 || job.Volumes[0].Path != "/tmp" || !job.Volumes[0].DeleteOnStop || job.Volumes[0].HostID != "hostB" {
			c.Fatalf("seed %d: volumes = %+v, want one DeleteOnStop /tmp on hostB", seed, job.Volumes)
		}
	}
}

// reseedMathRandomly gives random.Math a fresh crypto/rand seed. A test that
// seeds the process-wide RNG for repeatable shuffles must call it when it
// finishes. Otherwise every later test in the package replays the same
// "random" host shuffles, and a test that relies on a retry eventually
// picking another host (TestFailingAddJob) can keep losing.
func reseedMathRandomly() {
	var seed int64
	for _, b := range random.Bytes(8) {
		seed = seed<<8 | int64(b)
	}
	random.Math.Seed(seed)
}

// A test that seeds random.Math must not leave it seeded. Two runs of the
// seeded placement test are followed by the same draws only if the RNG was
// left in a fixed state.
func (TestSuite) TestSeededPlacementTestLeavesRandomUnpredictable(c *C) {
	draws := func() []int64 {
		TestSuite{}.TestBuildPlacementWithoutFormation(c)
		out := make([]int64, 8)
		for i := range out {
			out[i] = random.Math.Int63()
		}
		return out
	}
	first, second := draws(), draws()
	c.Assert(second, Not(DeepEquals), first, Commentf("random.Math replays the same sequence after TestBuildPlacementWithoutFormation"))
}

func TestIsMissingHostVolumeError(t *testing.T) {
	err := errors.New("job abc required volume vol-1, but that volume does not exist")
	if !isMissingHostVolumeError(err) {
		t.Fatal("host missing-volume error must match")
	}
	if isMissingHostVolumeError(errors.New("connection refused")) {
		t.Fatal("unrelated errors must not look like missing volumes")
	}
}

type registerGate struct {
	*fakeDiscoverd
	done chan struct{}
}

func (d *registerGate) Register() bool {
	close(d.done)
	return d.fakeDiscoverd.Register()
}

type hangStream struct{}

func (hangStream) Close() error { return nil }
func (hangStream) Err() error   { return nil }

// blockFormations accepts the formation stream and never sends the current
// marker, matching a controller snapshot that does not finish.
type blockFormations struct {
	*FakeControllerClient
}

func (b *blockFormations) StreamFormations(*time.Time, chan<- *ct.ExpandedFormation) (stream.Stream, error) {
	return hangStream{}, nil
}

func TestRegisterDoesNotWaitForFormationSnapshot(t *testing.T) {
	disc := &registerGate{fakeDiscoverd: newFakeDiscoverd(false), done: make(chan struct{})}
	cc := NewFakeControllerClient()
	app := &ct.App{ID: testAppID, Name: testAppID}
	artifact := &ct.Artifact{ID: testArtifactId}
	release := NewRelease(testReleaseID, artifact, map[string]int{testJobType: testJobCount})
	if err := cc.CreateApp(app); err != nil {
		t.Fatal(err)
	}
	if err := cc.CreateArtifact(artifact); err != nil {
		t.Fatal(err)
	}
	if err := cc.CreateRelease(app.ID, release); err != nil {
		t.Fatal(err)
	}
	if err := cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{testJobType: testJobCount}}); err != nil {
		t.Fatal(err)
	}
	logger := log15.New()
	logger.SetHandler(log15.DiscardHandler())
	sched := NewScheduler(newTestCluster(nil), &blockFormations{FakeControllerClient: cc}, disc, logger)
	// The snapshot never arrives. Left running, this scheduler gives up
	// after five minutes and exits the test binary (go test -count=N).
	defer sched.Stop()
	go sched.Run()
	select {
	case <-disc.done:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not register while the formation snapshot was open")
	}
}

// TestSyncJobsResolvesPlacedPendingJobWithLostEvents covers a leader that
// placed a job on a host but never received its events (the host was
// rebooting and the event stream dropped). The job crashed and left the host,
// but the scheduler kept it pending, counted it toward the formation and never
// replaced it. The controller row stayed pending too.
func (TestSuite) TestSyncJobsResolvesPlacedPendingJobWithLostEvents(c *C) {
	h := NewFakeHostClient("host1", false)
	testCluster := newTestCluster(map[string]utils.HostClient{h.ID(): h})
	s := newTestScheduler(c, testCluster, true, nil)
	s.hosts[h.ID()] = NewHost(h, s.logger)

	place := func(id string, placed time.Time) {
		s.jobs[id] = &Job{
			ID:        id,
			Type:      "web",
			AppID:     testAppID,
			ReleaseID: testReleaseID,
			HostID:    h.ID(),
			JobID:     cluster.GenerateJobID(h.ID(), id),
			State:     JobStatePending,
			placedAt:  placed,
		}
	}
	place("lost", time.Now().Add(-10*time.Minute))
	place("inflight", time.Now())

	c.Assert(s.SyncJobs(), IsNil)

	if j, ok := s.jobs["lost"]; ok && j.State == JobStatePending {
		c.Fatal("placed job whose host no longer lists it stays pending forever")
	}
	if j, ok := s.jobs["inflight"]; !ok || j.State != JobStatePending {
		c.Fatal("a job placed moments ago (AddJob in flight) must stay pending")
	}
}

func (TestSuite) TestNeedsHostCheck(c *C) {
	now := time.Now()
	old := now.Add(-pendingPlacementGrace - time.Second)
	for _, t := range []struct {
		name string
		job  *Job
		want bool
	}{
		{"running", &Job{State: JobStateRunning}, true},
		{"starting", &Job{State: JobStateStarting}, true},
		{"stopping", &Job{State: JobStateStopping}, true},
		{"pending placed long ago", &Job{State: JobStatePending, HostID: "h", JobID: "h-j", placedAt: old}, true},
		{"pending placed just now", &Job{State: JobStatePending, HostID: "h", JobID: "h-j", placedAt: now}, false},
		{"pending never placed", &Job{State: JobStatePending, placedAt: old}, false},
		{"pending restart timer (no placement time)", &Job{State: JobStatePending, HostID: "h", JobID: "h-j"}, false},
		{"stopped", &Job{State: JobStateStopped, HostID: "h", JobID: "h-j", placedAt: old}, false},
		{"blocked", &Job{State: JobStateBlocked, HostID: "h", JobID: "h-j", placedAt: old}, false},
	} {
		c.Assert(needsHostCheck(t.job, now), Equals, t.want, Commentf("%s", t.name))
	}
}
