package main

import (
	"net/http"
	"strings"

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

// suspendingHost suspends the account in the moment in which a job starts.
type suspendingHost struct {
	*tu.FakeHostClient
	suspend func()
	started string
}

func (h *suspendingHost) AddJob(job *host.Job) error {
	err := h.FakeHostClient.AddJob(job)
	h.started = job.ID
	h.suspend()
	return err
}

// Such a job is not in the list of the account yet when the others are stopped.
func (s *S) TestAOneOffThatStartsDuringASuspension(c *C) {
	account := "user:" + random.UUID()
	app := s.createTestApp(c, &ct.App{Name: "core45-" + random.String(8), OwnerAccount: account})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
	hc := &suspendingHost{FakeHostClient: tu.NewFakeHostClient(fakeHostID(), false), suspend: func() {
		code, body := s.keyStatus(c, http.MethodPost, "/accounts/"+account+"/suspend", `{}`)
		c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	}}
	s.cc.SetHosts(map[string]utils.HostClient{hc.ID(): hc})
	_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"sleep", "9999"}})
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "suspended"), Equals, true, Commentf("%v", err))
	c.Assert(hc.started, Not(Equals), "")
	c.Assert(hc.IsStopped(hc.started), Equals, true)
}
