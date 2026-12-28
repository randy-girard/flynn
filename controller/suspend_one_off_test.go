package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/flynn/go-check"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/random"
)

// runningJob is a job of app that runs on hc.
func (s *S) runningJob(c *C, app *ct.App, release *ct.Release, hc *tu.FakeHostClient, typ string, meta map[string]string) string {
	uuid := random.UUID()
	id := cluster.GenerateJobID(hc.ID(), uuid)
	s.createTestJob(c, &ct.Job{ID: id, UUID: uuid, HostID: hc.ID(), AppID: app.ID, ReleaseID: release.ID, Type: typ, State: ct.JobStateUp, Meta: meta})
	hc.AddJob(&host.Job{ID: id})
	return id
}

var oneOff = map[string]string{ct.JobMetaOneOffMemoryMB: "256"}

// CORE-45-F1: a suspended account had no web process any more, but its `flynn run` ran on.
func (s *S) TestSuspendStopsOneOffJobs(c *C) {
	account := "user:" + random.UUID()
	app, release := s.suspendFixture(c, account)
	other, otherRelease := s.suspendFixture(c, "user:"+random.UUID())
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	run := s.runningJob(c, app, release, hc, "runner", oneOff)
	build := s.runningJob(c, app, release, hc, "slugbuilder", nil)
	web := s.runningJob(c, app, release, hc, "web", nil) // the scheduler stops it
	others := s.runningJob(c, other, otherRelease, hc, "runner", oneOff)
	queued := random.UUID()
	s.createTestJob(c, &ct.Job{ID: queued, UUID: queued, AppID: app.ID, ReleaseID: release.ID, Type: "slugbuilder", State: ct.JobStatePending})

	code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	for id, want := range map[string]bool{run: true, build: true, web: false, others: false} {
		c.Assert(hc.IsStopped(id), Equals, want, Commentf("job %s", id))
	}
	job, err := s.c.GetJob(app.ID, queued)
	c.Assert(err, IsNil)
	c.Assert(job.State, Equals, ct.JobStateDown)
}

// The caller, billing, must learn that something still runs, and the rest stops.
func (s *S) TestSuspendReportsAOneOffThatDoesNotStop(c *C) {
	account := "user:" + random.UUID()
	app, release := s.suspendFixture(c, account)
	gone := tu.NewFakeHostClient(fakeHostID(), false)
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	stuck := s.runningJob(c, app, release, gone, "runner", oneOff)
	run := s.runningJob(c, app, release, hc, "runner", oneOff)

	code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
	c.Assert(code, Equals, http.StatusInternalServerError, Commentf("body=%s", body))
	c.Assert(hc.IsStopped(run), Equals, true)
	f, err := s.c.GetFormation(app.ID, release.ID)
	c.Assert(err, IsNil)
	c.Assert(f.Processes["web"], Equals, 0)

	s.cc.AddHost(gone) // it is back
	code, body = s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	c.Assert(gone.IsStopped(stuck), Equals, true)
}

// startingHost calls onStart in the moment in which it has started a job.
type startingHost struct {
	*tu.FakeHostClient
	onStart func()
	stopErr error
	started []string
}

func (h *startingHost) AddJob(job *host.Job) error {
	err := h.FakeHostClient.AddJob(job)
	h.started = append(h.started, job.ID)
	if h.onStart != nil {
		h.onStart()
	}
	return err
}

func (h *startingHost) StopJob(id string) error {
	if h.stopErr != nil {
		return h.stopErr
	}
	return h.FakeHostClient.StopJob(id)
}

// oneOffStarts are the ways to start a one-off of app.
func (s *S) oneOffStarts(app *ct.App, release *ct.Release) map[string]func() error {
	job := func() *ct.NewJob { return &ct.NewJob{ReleaseID: release.ID, Args: []string{"sleep", "9999"}} }
	return map[string]func() error{
		"POST jobs": func() error {
			_, err := s.c.RunJobDetached(app.ID, job())
			return err
		},
		"startDetachedJob": func() error {
			_, err := s.api.startDetachedJob(app, job())
			return err
		},
	}
}

func (s *S) oneOffFixture(c *C, account string) (*ct.App, *ct.Release) {
	app := s.createTestApp(c, &ct.App{Name: "core45-" + random.String(8), OwnerAccount: account})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	return app, s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
}

// Such a job is not in the list of the account yet when the others are stopped.
func (s *S) TestAOneOffThatStartsDuringASuspension(c *C) {
	for _, stopErr := range []error{nil, errors.New("the host is busy")} {
		account := "user:" + random.UUID()
		app, release := s.oneOffFixture(c, account)
		for how, start := range s.oneOffStarts(app, release) {
			c.Assert(s.api.tenancy.SetAccountSuspended(account, false), IsNil)
			hc := &startingHost{FakeHostClient: tu.NewFakeHostClient(fakeHostID(), false), stopErr: stopErr, onStart: func() {
				code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
				c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
			}}
			s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
			err := start()
			c.Assert(err, NotNil, Commentf(how))
			c.Assert(hc.started, HasLen, 1)
			if stopErr == nil {
				c.Assert(err, ErrorMatches, ".*account is suspended.*", Commentf(how))
				c.Assert(hc.IsStopped(hc.started[0]), Equals, true, Commentf(how))
			} else {
				// It runs on, and somebody must learn that.
				c.Assert(err, ErrorMatches, ".*account is suspended.*"+hc.started[0]+".*did not stop.*busy.*", Commentf(how))
			}
		}
	}
}

// An account that is suspended already starts nothing.
func (s *S) TestNoOneOffForASuspendedAccount(c *C) {
	account := "org:" + random.UUID()
	app, release := s.oneOffFixture(c, account)
	c.Assert(s.api.tenancy.SetAccountSuspended(account, true), IsNil)
	hc := &startingHost{FakeHostClient: tu.NewFakeHostClient(fakeHostID(), false)}
	s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
	for how, start := range s.oneOffStarts(app, release) {
		c.Assert(start(), ErrorMatches, ".*account is suspended.*", Commentf(how))
		c.Assert(hc.started, HasLen, 0, Commentf(how))
	}
}

// Only a suspension stops a job: a database that does not answer says nothing
// about the account.
func (s *S) TestAOneOffRunsOnWhenTheAccountCannotBeChecked(c *C) {
	app, release := s.oneOffFixture(c, "org:"+random.UUID())
	rename := func(from, to string) {
		c.Assert(s.hc.db.Exec("ALTER TABLE "+from+" RENAME TO "+to), IsNil)
	}
	for how, start := range s.oneOffStarts(app, release) {
		var once sync.Once
		hc := &startingHost{FakeHostClient: tu.NewFakeHostClient(fakeHostID(), false), onStart: func() {
			once.Do(func() { rename("account_state", "account_state_away") })
		}}
		s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
		err := start()
		rename("account_state_away", "account_state")
		c.Assert(err, IsNil, Commentf(how))
		c.Assert(hc.started, HasLen, 1, Commentf(how))
		c.Assert(hc.IsStopped(hc.started[0]), Equals, false, Commentf(how))
	}
}

func (s *S) TestNoBuildForASuspendedAccount(c *C) {
	account := "org:" + random.UUID()
	app, release := s.suspendFixture(c, account)
	req := &ct.BuildRequest{Type: "slugbuilder", ReleaseID: release.ID, Artifact: s.createTestArtifact(c, &ct.Artifact{})}
	queued, err := s.c.CreateBuild(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(s.api.tenancy.SetAccountSuspended(account, true), IsNil)

	_, err = s.c.CreateBuild(app.ID, req)
	c.Assert(err, ErrorMatches, ".*account is suspended.*")
	// The scheduler asks for the token of a build just before it starts it, and
	// drops the build when it gets none.
	_, err = s.c.MintBuildToken(app.ID, queued.ID)
	c.Assert(err, ErrorMatches, ".*account is suspended.*")

	c.Assert(s.api.tenancy.SetAccountSuspended(account, false), IsNil)
	_, err = s.c.MintBuildToken(app.ID, queued.ID)
	c.Assert(err, IsNil)
}

// CORE-90: a log sink is work for the cluster too. What is there can be seen and removed.
func (s *S) TestNoLogSinkForASuspendedAccount(c *C) {
	account := "org:" + random.UUID()
	app, _ := s.suspendFixture(c, account)
	token, path := s.appBearer(c, app, "app:admin"), "/apps/"+app.ID+"/sinks"
	code, body := s.scopedStatus(c, "POST", token, path, appSinkBody)
	c.Assert(code, Equals, 200, Commentf("%s", body))
	old := decodeSink(c, body)
	c.Assert(s.api.tenancy.SetAccountSuspended(account, true), IsNil)

	for who, post := range map[string]func() (int, string){
		"a user":          func() (int, string) { return s.scopedStatus(c, "POST", token, path, appSinkBody) },
		"the cluster key": func() (int, string) { return s.keyStatus(c, "POST", path, appSinkBody) },
	} {
		code, body := post()
		c.Assert(code, Equals, 400, Commentf("%s: %s", who, body))
		c.Assert(strings.Contains(body, "account is suspended"), Equals, true, Commentf("%s: %s", who, body))
	}
	code, body = s.scopedStatus(c, "GET", token, path, "")
	c.Assert(code, Equals, 200)
	c.Assert(decodeSinks(c, body), HasLen, 1)
	code, _ = s.scopedStatus(c, "DELETE", token, path+"/"+old.ID, "")
	c.Assert(code, Equals, 200)

	c.Assert(s.api.tenancy.SetAccountSuspended(account, false), IsNil)
	code, body = s.scopedStatus(c, "POST", token, path, appSinkBody)
	c.Assert(code, Equals, 200, Commentf("%s", body))
}

func (s *S) TestNoGitHubDeployForASuspendedAccount(c *C) {
	store, taffy := newMemGitHubStore(), &hookTaffy{}
	c.Assert(store.PutConnection(&ct.GitHubRepoConnection{AppID: "app-1", InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main"}), IsNil)
	api := &controllerAPI{githubStore: store, githubAPI: &fakeGitHubAPI{sha: "abc"}, taffy: taffy, tenancy: s.api.tenancy}
	app := &ct.App{ID: "app-1", Name: "app-1", OwnerAccount: "org:" + random.UUID()}
	c.Assert(api.tenancy.SetAccountSuspended(app.OwnerAccount, true), IsNil)
	_, err := api.deployGitHub(app, "main", "abc", false)
	c.Assert(err, ErrorMatches, ".*account is suspended.*")
	c.Assert(taffy.done, HasLen, 0)
	c.Assert(api.tenancy.SetAccountSuspended(app.OwnerAccount, false), IsNil)
	_, err = api.deployGitHub(app, "main", "abc", false)
	c.Assert(err, IsNil)
	c.Assert(taffy.done, HasLen, 1)
}

// stubbornHost lets no job end before free is closed.
type stubbornHost struct {
	*tu.FakeHostClient
	free           chan struct{}
	running, stops atomic.Int32
}

func (h *stubbornHost) StopJobAndWait(id string) error {
	h.stops.Add(1)
	h.running.Add(1)
	defer h.running.Add(-1)
	<-h.free
	return h.FakeHostClient.StopJobAndWait(id)
}

// The jobs of all apps stop at the same time, but not more than a few. Billing
// waits only 8 seconds for the answer: it is told that jobs still run, and a
// repeat does not stop them a second time.
func (s *S) TestSuspendDoesNotWaitForStubbornJobs(c *C) {
	s.api.oneOffStopWait.Store(int64(300 * time.Millisecond))
	defer s.api.oneOffStopWait.Store(0)
	account := "org:" + random.UUID()
	hc := &stubbornHost{FakeHostClient: tu.NewFakeHostClient(fakeHostID(), false), free: make(chan struct{})}
	s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
	var jobs []string
	for i := 0; i < 4; i++ {
		app, release := s.suspendFixture(c, account)
		for j := 0; j < maxOneOffStops/4+1; j++ {
			jobs = append(jobs, s.runningJob(c, app, release, hc.FakeHostClient, "runner", oneOff))
		}
	}
	freed := false
	defer func() {
		if !freed {
			close(hc.free)
		}
	}()
	suspend := func() (int, string) {
		type answer struct {
			code int
			body string
		}
		ch := make(chan answer, 1)
		go func() {
			code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
			ch <- answer{code, body}
		}()
		select {
		case a := <-ch:
			return a.code, a.body
		case <-time.After(3 * time.Second):
			c.Fatal("no answer while a job does not stop")
		}
		return 0, ""
	}
	for i := 0; i < 2; i++ {
		code, body := suspend()
		c.Assert(code, Equals, http.StatusServiceUnavailable, Commentf("body=%s", body))
		c.Assert(strings.Contains(body, fmt.Sprintf("%d jobs", len(jobs))), Equals, true, Commentf("body=%s", body))
		c.Assert(strings.Contains(body, jobs[0]), Equals, true, Commentf("body=%s", body))
		c.Assert(hc.running.Load(), Equals, int32(maxOneOffStops), Commentf("call %d", i+1))
		c.Assert(hc.stops.Load(), Equals, int32(maxOneOffStops), Commentf("call %d", i+1))
	}
	close(hc.free)
	freed = true
	code, body := suspend()
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	for _, id := range jobs {
		c.Assert(hc.IsStopped(id), Equals, true)
	}
}

// A platform app can have an owner too. Nobody suspends the platform.
func (s *S) TestSuspendLeavesTheJobsOfSystemApps(c *C) {
	account := "org:" + random.UUID()
	app := s.createTestApp(c, &ct.App{Name: "core45-" + random.String(8), OwnerAccount: account, Meta: map[string]string{"flynn-system-app": "true"}})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{s.createTestArtifact(c, &ct.Artifact{}).ID}})
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
	job := s.runningJob(c, app, release, hc, "runner", oneOff)
	code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	c.Assert(hc.IsStopped(job), Equals, false)
	for how, start := range s.oneOffStarts(app, release) {
		c.Assert(start(), IsNil, Commentf(how))
	}
}
