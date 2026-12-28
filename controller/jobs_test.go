package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/placement"
	"github.com/randy-girard/flynn/controller/tenancy"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"golang.org/x/net/context"
)

func (s *S) createTestJob(c *C, in *ct.Job) *ct.Job {
	c.Assert(s.c.PutJob(in), IsNil)
	return in
}

func (s *S) TestJobList(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-list"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})
	id := random.UUID()
	s.createTestJob(c, &ct.Job{UUID: id, AppID: app.ID, ReleaseID: release.ID, Type: "web", State: ct.JobStateStarting, Meta: map[string]string{"some": "info"}})

	list, err := s.c.JobList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(len(list), Equals, 1)
	job := list[0]
	c.Assert(job.UUID, Equals, id)
	c.Assert(job.AppID, Equals, app.ID)
	c.Assert(job.ReleaseID, Equals, release.ID)
	c.Assert(job.Meta, DeepEquals, map[string]string{"some": "info"})
}

func (s *S) TestJobListPage(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-list-page"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})
	created := make([]*ct.Job, 5)
	for i := range created {
		created[i] = s.createTestJob(c, &ct.Job{
			UUID:      random.UUID(),
			AppID:     app.ID,
			ReleaseID: release.ID,
			Type:      "web",
			State:     ct.JobStateDown,
		})
		time.Sleep(2 * time.Millisecond)
	}

	var page []*ct.Job
	s.getJSON(c, "/apps/"+app.ID+"/jobs?count=2", &page)
	c.Assert(page, HasLen, 2)
	c.Assert(page[0].UUID, Equals, created[4].UUID)
	c.Assert(page[1].UUID, Equals, created[3].UUID)

	c.Assert(page[1].CreatedAt, NotNil)
	q := "?count=2&before=" + page[1].CreatedAt.UTC().Format(time.RFC3339Nano) + "&before_id=" + page[1].UUID
	s.getJSON(c, "/apps/"+app.ID+"/jobs"+q, &page)
	c.Assert(page, HasLen, 2)
	c.Assert(page[0].UUID, Equals, created[2].UUID)
	c.Assert(page[1].UUID, Equals, created[1].UUID)

	s.createTestJob(c, &ct.Job{
		UUID: random.UUID(), AppID: app.ID, ReleaseID: release.ID, Type: "web", State: ct.JobStateUp,
	})
	var active []*ct.Job
	s.getJSON(c, "/apps/"+app.ID+"/jobs?state=active", &active)
	c.Assert(len(active) >= 1, Equals, true)
	for _, j := range active {
		switch j.State {
		case ct.JobStatePending, ct.JobStateStarting, ct.JobStateUp, ct.JobStateStopping:
		default:
			c.Fatalf("active list included state %s", j.State)
		}
	}
}

func (s *S) TestJobListPageExcludeInternal(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-list-exclude-internal"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})
	var created []*ct.Job
	for i := 0; i < 3; i++ {
		created = append(created, s.createTestJob(c, &ct.Job{
			UUID:      random.UUID(),
			AppID:     app.ID,
			ReleaseID: release.ID,
			Type:      "slugbuilder",
			State:     ct.JobStateDown,
		}))
		time.Sleep(2 * time.Millisecond)
		created = append(created, s.createTestJob(c, &ct.Job{
			UUID:      random.UUID(),
			AppID:     app.ID,
			ReleaseID: release.ID,
			Type:      "web",
			State:     ct.JobStateDown,
		}))
		time.Sleep(2 * time.Millisecond)
	}

	var page []*ct.Job
	s.getJSON(c, "/apps/"+app.ID+"/jobs?count=3", &page)
	c.Assert(page, HasLen, 3)
	c.Assert(page[0].Type, Equals, "web")
	c.Assert(page[1].Type, Equals, "slugbuilder")
	c.Assert(page[2].Type, Equals, "web")

	s.getJSON(c, "/apps/"+app.ID+"/jobs?count=3&exclude_internal=1", &page)
	c.Assert(page, HasLen, 3)
	for _, j := range page {
		c.Assert(j.Type, Equals, "web")
	}
	c.Assert(page[0].UUID, Equals, created[5].UUID)
	c.Assert(page[1].UUID, Equals, created[3].UUID)
	c.Assert(page[2].UUID, Equals, created[1].UUID)
}

func (s *S) TestJobListActive(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-list-active"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})

	// mark all existing jobs as down
	c.Assert(s.hc.db.Exec("UPDATE job_cache SET state = 'down'"), IsNil)

	createJob := func(state ct.JobState) *ct.Job {
		return s.createTestJob(c, &ct.Job{
			UUID:      random.UUID(),
			AppID:     app.ID,
			ReleaseID: release.ID,
			Type:      "web",
			State:     state,
			Meta:      map[string]string{"some": "info"},
		})
	}

	jobs := []*ct.Job{
		createJob(ct.JobStatePending),
		createJob(ct.JobStateStarting),
		createJob(ct.JobStateUp),
		createJob(ct.JobStateStopping),
		createJob(ct.JobStateDown),
		createJob(ct.JobStatePending),
		createJob(ct.JobStateStarting),
		createJob(ct.JobStateUp),
		createJob(ct.JobStateBlocked),
	}

	// every state but down, newest first. A blocked job waits for a host.
	expected := []*ct.Job{jobs[8], jobs[7], jobs[6], jobs[5], jobs[3], jobs[2], jobs[1], jobs[0]}
	repo := data.NewJobRepo(s.hc.db)
	lists := map[string]func() ([]*ct.Job, error){
		"client":    s.c.JobListActive,
		"unpaged":   repo.ListActive,
		"of an app": func() ([]*ct.Job, error) { return repo.ListActiveForApp(app.ID) },
	}
	for name, get := range lists {
		list, err := get()
		c.Assert(err, IsNil, Commentf(name))
		c.Assert(list, HasLen, len(expected), Commentf(name))
		for i, job := range expected {
			c.Assert(list[i].UUID, Equals, job.UUID, Commentf(name))
			c.Assert(list[i].State, Equals, job.State, Commentf(name))
		}
	}
}

// NEW-220: the controller refused a blocked job, so it stayed pending for as long as
// its host was away.
func (s *S) TestPendingJobBecomesBlocked(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-blocked"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	job := &ct.Job{UUID: random.UUID(), AppID: app.ID, ReleaseID: release.ID, Type: "web", State: ct.JobStatePending}
	c.Assert(s.c.PutJob(job), IsNil)
	job.State = ct.JobStateBlocked
	c.Assert(s.c.PutJob(job), IsNil)
	list, err := s.c.JobList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(list, HasLen, 1)
	c.Assert(list[0].State, Equals, ct.JobStateBlocked)
}

func (s *S) TestJobGet(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-get"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})
	uuid := random.UUID()
	hostID := "host0"
	jobID := cluster.GenerateJobID(hostID, uuid)
	s.createTestJob(c, &ct.Job{
		ID:        jobID,
		UUID:      uuid,
		HostID:    hostID,
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "web",
		Name:      "web.4821",
		State:     ct.JobStateStarting,
		Meta:      map[string]string{"some": "info"},
	})

	// test getting the job with the cluster ID, UUID, and short name
	for _, id := range []string{jobID, uuid, "web.4821"} {
		job, err := s.c.GetJob(app.ID, id)
		c.Assert(err, IsNil)
		c.Assert(job.ID, Equals, jobID)
		c.Assert(job.UUID, Equals, uuid)
		c.Assert(job.HostID, Equals, hostID)
		c.Assert(job.AppID, Equals, app.ID)
		c.Assert(job.ReleaseID, Equals, release.ID)
		c.Assert(job.Name, Equals, "web.4821")
		c.Assert(job.Meta["some"], Equals, "info")
		c.Assert(job.Meta["name"], Equals, "web.4821")
	}
}

func (s *S) TestJobStateChanges(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "job-state-changes"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})

	// add a new pending job
	uuid := random.UUID()
	job := &ct.Job{
		ID:        cluster.GenerateJobID("host0", uuid),
		UUID:      uuid,
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "web",
		State:     ct.JobStatePending,
	}
	c.Assert(s.c.PutJob(job), IsNil)
	gotJob, err := s.c.GetJob(app.ID, job.ID)
	c.Assert(err, IsNil)
	c.Assert(gotJob.State, Equals, ct.JobStatePending)

	// update the state to starting
	job.State = ct.JobStateStarting
	c.Assert(s.c.PutJob(job), IsNil)
	gotJob, err = s.c.GetJob(app.ID, job.ID)
	c.Assert(err, IsNil)
	c.Assert(gotJob.State, Equals, ct.JobStateStarting)

	// update the state to up
	job.State = ct.JobStateUp
	c.Assert(s.c.PutJob(job), IsNil)
	gotJob, err = s.c.GetJob(app.ID, job.ID)
	c.Assert(err, IsNil)
	c.Assert(gotJob.State, Equals, ct.JobStateUp)

	// delete the app and check we can still mark the job as down
	c.Assert(s.hc.db.Exec("app_delete", app.ID), IsNil)
	job.State = ct.JobStateDown
	c.Assert(s.c.PutJob(job), IsNil)
	gotJob, err = s.c.GetJob(app.ID, job.ID)
	c.Assert(err, IsNil)
	c.Assert(gotJob.State, Equals, ct.JobStateDown)
}

func (s *S) putJobRaw(c *C, appID string, job *ct.Job) *http.Response {
	body, err := json.Marshal(job)
	c.Assert(err, IsNil)
	req, err := http.NewRequest("PUT", s.srv.URL+"/apps/"+appID+"/jobs/"+job.UUID, bytes.NewReader(body))
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	return res
}

func (s *S) TestPutJobRejectsMismatchedAppID(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "putjob-app-bind"})
	other := s.createTestApp(c, &ct.App{Name: "putjob-app-bind-other"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	uuid := random.UUID()
	res := s.putJobRaw(c, app.ID, &ct.Job{
		UUID:      uuid,
		AppID:     other.ID,
		ReleaseID: release.ID,
		Type:      "web",
		State:     ct.JobStatePending,
	})
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 400)

	_, err := s.c.GetJob(app.ID, uuid)
	c.Assert(err, Equals, ct.ErrNotFound)
	_, err = s.c.GetJob(other.ID, uuid)
	c.Assert(err, Equals, ct.ErrNotFound)
}

func (s *S) TestPutJobFillsEmptyAppID(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "putjob-empty-app"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	uuid := random.UUID()
	res := s.putJobRaw(c, app.ID, &ct.Job{
		UUID:      uuid,
		ReleaseID: release.ID,
		Type:      "web",
		State:     ct.JobStatePending,
	})
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 200)

	got, err := s.c.GetJob(app.ID, uuid)
	c.Assert(err, IsNil)
	c.Assert(got.AppID, Equals, app.ID)
	c.Assert(got.UUID, Equals, uuid)
}

// A job's exit status is final: a later write of the row without one (the
// scheduler marking a job it no longer knows as stopped) does not erase it.
func (s *S) TestPutJobKeepsExitStatus(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "putjob-exit-status"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	uuid := random.UUID()
	zero := int32(0)
	for _, exit := range []*int32{&zero, nil} {
		res := s.putJobRaw(c, app.ID, &ct.Job{
			UUID: uuid, ReleaseID: release.ID, Type: "release", State: ct.JobStateDown, ExitStatus: exit,
		})
		res.Body.Close()
		c.Assert(res.StatusCode, Equals, 200)
	}
	got, err := s.c.GetJob(app.ID, uuid)
	c.Assert(err, IsNil)
	c.Assert(got.ExitStatus, NotNil)
	c.Assert(*got.ExitStatus, Equals, int32(0))
}

func (s *S) TestPutJobCannotOverwriteOtherAppsJob(c *C) {
	victim := s.createTestApp(c, &ct.App{Name: "putjob-victim"})
	attacker := s.createTestApp(c, &ct.App{Name: "putjob-attacker"})
	vRelease := s.createTestRelease(c, victim.ID, &ct.Release{})
	aRelease := s.createTestRelease(c, attacker.ID, &ct.Release{})
	uuid := random.UUID()
	res := s.putJobRaw(c, victim.ID, &ct.Job{
		UUID:      uuid,
		ReleaseID: vRelease.ID,
		Type:      "web",
		State:     ct.JobStateUp,
	})
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 200)

	res = s.putJobRaw(c, attacker.ID, &ct.Job{
		UUID:      uuid,
		AppID:     attacker.ID,
		ReleaseID: aRelease.ID,
		Type:      "web",
		State:     ct.JobStateDown,
	})
	res.Body.Close()
	c.Assert(res.StatusCode >= 400, Equals, true)

	got, err := s.c.GetJob(victim.ID, uuid)
	c.Assert(err, IsNil)
	c.Assert(got.State, Equals, ct.JobStateUp)
	c.Assert(got.AppID, Equals, victim.ID)
	_, err = s.c.GetJob(attacker.ID, uuid)
	c.Assert(err, Equals, ct.ErrNotFound)
}

func (s *S) TestPutJobRequiresUUIDMatchingURL(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "putjob-uuid-url"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	uuid := random.UUID()
	job := &ct.Job{UUID: uuid, ReleaseID: release.ID, Type: "web", State: ct.JobStatePending}
	body, err := json.Marshal(job)
	c.Assert(err, IsNil)
	req, err := http.NewRequest("PUT", s.srv.URL+"/apps/"+app.ID+"/jobs/"+random.UUID(), bytes.NewReader(body))
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 400)
	_, err = s.c.GetJob(app.ID, uuid)
	c.Assert(err, Equals, ct.ErrNotFound)
}

func fakeHostID() string {
	return random.Hex(16)
}

func (s *S) TestKillJob(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "killjob"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	hostID := fakeHostID()
	uuid := random.UUID()
	jobID := cluster.GenerateJobID(hostID, uuid)
	s.createTestJob(c, &ct.Job{
		ID:        jobID,
		UUID:      uuid,
		HostID:    hostID,
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "web",
		State:     ct.JobStateStarting,
		Meta:      map[string]string{"some": "info"},
	})
	hc := tu.NewFakeHostClient(hostID, false)
	hc.AddJob(&host.Job{ID: jobID})
	s.cc.AddHost(hc)

	err := s.c.DeleteJob(app.ID, jobID)
	c.Assert(err, IsNil)
	c.Assert(hc.IsStopped(jobID), Equals, true)
	c.Assert(hc.WaitedFor(jobID), Equals, true)
}

func (s *S) TestKillJobEmptyBody(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "killjob-empty-body"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	hostID := fakeHostID()
	uuid := random.UUID()
	jobID := cluster.GenerateJobID(hostID, uuid)
	s.createTestJob(c, &ct.Job{
		ID:        jobID,
		UUID:      uuid,
		HostID:    hostID,
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "web",
		State:     ct.JobStateStarting,
	})
	hc := tu.NewFakeHostClient(hostID, false)
	hc.AddJob(&host.Job{ID: jobID})
	s.cc.AddHost(hc)

	s.deleteExpectEmpty200(c, "/apps/"+app.ID+"/jobs/"+jobID)
	c.Assert(hc.IsStopped(jobID), Equals, true)
}

// checkLaunchedAt checks the time that the scheduler stores with a job. The
// receiver orders deploys by it, so a caller cannot set it.
func checkLaunchedAt(c *C, job *host.Job, since time.Time) {
	at, err := time.Parse(time.RFC3339Nano, utils.JobMetaFromMetadata(job.Metadata)[ct.MetaJobLaunchedAt])
	c.Assert(err, IsNil)
	c.Assert(at.Before(since) || at.After(time.Now()), Equals, false)
	delete(job.Metadata, ct.MetaJobLaunchedAt)
}

func (s *S) TestRunJobDetached(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-detached"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)

	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Env:         map[string]string{"RELEASE": "true", "FOO": "bar"},
	})

	args := []string{"foo", "bar"}
	req := &ct.NewJob{
		ReleaseID:  release.ID,
		ReleaseEnv: true,
		Args:       args,
		Env:        map[string]string{"JOB": "true", "FOO": "baz"},
		Meta:       map[string]string{"foo": "baz", ct.MetaJobLaunchedAt: "2099-01-01T00:00:00Z"},
	}
	launching := time.Now()
	res, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(res.ID, Not(Equals), "")
	c.Assert(res.ReleaseID, Equals, release.ID)
	c.Assert(res.Type, Equals, "runner")
	c.Assert(res.Args, DeepEquals, args)

	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	for _, j := range jobs {
		job := j.Job
		c.Assert(res.ID, Equals, job.ID)
		name := job.Metadata[host.MetaControllerName]
		c.Assert(ct.IsJobName(name), Equals, true)
		delete(job.Metadata, host.MetaControllerName)
		checkLaunchedAt(c, job, launching)
		c.Assert(job.Metadata, DeepEquals, map[string]string{
			"flynn-controller.app":               app.ID,
			"flynn-controller.app_name":          app.Name,
			"flynn-controller.release":           release.ID,
			"flynn-controller.type":              "runner",
			"flynn-controller.discoverd_allow":   "",
			"flynn-controller.discoverd_engines": "",
			"foo":                                "baz",
			"gc.max_inactive_slug_releases":      "10",
		})
		c.Assert(job.Config.Args, DeepEquals, []string{"foo", "bar"})
		c.Assert(job.Config.Env["FLYNN_JOB_NAME"], Equals, name)
		delete(job.Config.Env, "FLYNN_JOB_NAME")
		c.Assert(job.Config.Env, DeepEquals, map[string]string{
			"FLYNN_APP_ID":       app.ID,
			"FLYNN_RELEASE_ID":   release.ID,
			"FLYNN_PROCESS_TYPE": "runner",
			"FLYNN_JOB_ID":       job.ID,
			"FOO":                "baz",
			"JOB":                "true",
			"RELEASE":            "true",
		})
		c.Assert(job.Config.Stdin, Equals, false)
	}
}

func (s *S) TestRunJobSystemAppPartition(c *C) {
	app := s.createTestApp(c, &ct.App{
		Name: "blobstore",
		Meta: map[string]string{"flynn-system-app": "true"},
	})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	host := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(host)

	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
	})
	res, err := s.c.RunJobDetached(app.ID, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"wget", "-qO-", "http://blobstore.discoverd/.well-known/status"},
	})
	c.Assert(err, IsNil)
	jobs, err := host.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.ID, Equals, res.ID)
		c.Assert(job.Partition, Equals, "system")
		c.Assert(job.Metadata["flynn-system-app"], Equals, "true")
	}
}

func (s *S) TestRunJobAttached(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-attached"})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)

	input := make(chan string, 1)
	var jobID string
	hc.SetAttachFunc("*", func(req *host.AttachReq, wait bool) (cluster.AttachClient, error) {
		c.Assert(wait, Equals, true)
		c.Assert(req.JobID, Not(Equals), "")
		c.Assert(req, DeepEquals, &host.AttachReq{
			JobID:  req.JobID,
			Flags:  host.AttachFlagStdout | host.AttachFlagStderr | host.AttachFlagStdin | host.AttachFlagStream,
			Height: 20,
			Width:  10,
		})
		jobID = req.JobID
		// Avoid io.Pipe: a short Write/Read pair plus GC of the unused
		// pipe end can EOF one copy under -race/cover, and jobs.go then
		// tears the hijacked session down before stdin arrives.
		return &rawAttachClient{rwc: struct {
			io.Reader
			io.WriteCloser
		}{
			&prefixThenStall{rem: []byte("test out")},
			&attachStdinCapture{want: "test in", done: input},
		}}, nil
	})

	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Env:         map[string]string{"RELEASE": "true", "FOO": "bar"},
	})

	data := &ct.NewJob{
		ReleaseID:  release.ID,
		ReleaseEnv: true,
		Args:       []string{"foo", "bar"},
		Env:        map[string]string{"JOB": "true", "FOO": "baz"},
		Meta:       map[string]string{"foo": "baz"},
		TTY:        true,
		Columns:    10,
		Lines:      20,
	}
	rwc, err := s.c.RunJobAttached(app.ID, data)
	c.Assert(err, IsNil)
	defer rwc.Close()

	// Read and write on the hijacked conn at the same time. jobs.go copies
	// both directions; doing them sequentially can stall under -race/cover.
	stdout := make(chan string, 1)
	go func() {
		buf := make([]byte, len("test out"))
		// It can come in parts.
		if _, err := io.ReadFull(rwc, buf); err != nil {
			stdout <- err.Error()
			return
		}
		stdout <- string(buf)
	}()
	writeErr := make(chan error, 1)
	go func() {
		_, err := rwc.Write([]byte("test in"))
		writeErr <- err
	}()
	select {
	case got := <-input:
		c.Assert(got, Equals, "test in")
	case err := <-writeErr:
		c.Assert(err, IsNil)
		select {
		case got := <-input:
			c.Assert(got, Equals, "test in")
		case <-time.After(30 * time.Second):
			c.Fatal("timed out waiting for attach stdin")
		}
	case <-time.After(30 * time.Second):
		c.Fatal("timed out waiting for attach stdin")
	}
	select {
	case got := <-stdout:
		c.Assert(got, Equals, "test out")
	case <-time.After(30 * time.Second):
		c.Fatal("timed out waiting for attach stdout")
	}

	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.ID, Equals, jobID)
		name := job.Metadata[host.MetaControllerName]
		c.Assert(ct.IsJobName(name), Equals, true)
		delete(job.Metadata, host.MetaControllerName)
		delete(job.Metadata, ct.MetaJobLaunchedAt)
		c.Assert(job.Metadata, DeepEquals, map[string]string{
			"flynn-controller.app":               app.ID,
			"flynn-controller.app_name":          app.Name,
			"flynn-controller.release":           release.ID,
			"flynn-controller.type":              "console",
			"flynn-controller.discoverd_allow":   "",
			"flynn-controller.discoverd_engines": "",
			"foo":                                "baz",
			"gc.max_inactive_slug_releases":      "10",
		})
		c.Assert(job.Config.Args, DeepEquals, []string{"foo", "bar"})
		c.Assert(job.Config.Env["FLYNN_JOB_NAME"], Equals, name)
		delete(job.Config.Env, "FLYNN_JOB_NAME")
		c.Assert(job.Config.Env, DeepEquals, map[string]string{
			"FLYNN_APP_ID":       app.ID,
			"FLYNN_RELEASE_ID":   release.ID,
			"FLYNN_PROCESS_TYPE": "console",
			"FLYNN_JOB_ID":       job.ID,
			"FOO":                "baz",
			"JOB":                "true",
			"RELEASE":            "true",
		})
		c.Assert(job.Config.Stdin, Equals, true)
	}
}

// TestRunJobAttachedStdinBufferedWithRequest sends stdin in the same TCP
// segment as the upgrade request. net/http buffers those bytes (as it can
// for any client that writes right after the 101), and the handler must
// forward the hijack's buffered reader, not just the raw conn.
func (s *S) TestRunJobAttachedStdinBufferedWithRequest(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-attached-buffered"})
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)

	input := make(chan string, 1)
	hc.SetAttachFunc("*", func(req *host.AttachReq, wait bool) (cluster.AttachClient, error) {
		return &rawAttachClient{rwc: struct {
			io.Reader
			io.WriteCloser
		}{
			&prefixThenStall{rem: []byte("test out")},
			&attachStdinCapture{want: "test in", done: input},
		}}, nil
	})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	body, err := json.Marshal(&ct.NewJob{ReleaseID: release.ID, Args: []string{"foo"}, TTY: true, Columns: 10, Lines: 20})
	c.Assert(err, IsNil)
	u, err := url.Parse(s.srv.URL)
	c.Assert(err, IsNil)
	conn, err := net.Dial("tcp", u.Host)
	c.Assert(err, IsNil)
	defer conn.Close()
	reqHead := fmt.Sprintf("POST /apps/%s/jobs HTTP/1.1\r\nHost: %s\r\nAuthorization: Basic %s\r\nConnection: upgrade\r\nUpgrade: flynn-attach/0\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		app.ID, u.Host, base64.StdEncoding.EncodeToString([]byte(":"+authKey)), len(body))
	_, err = conn.Write(append(append([]byte(reqHead), body...), []byte("test in")...))
	c.Assert(err, IsNil)

	select {
	case got := <-input:
		c.Assert(got, Equals, "test in")
	case <-time.After(10 * time.Second):
		c.Fatal("stdin sent with the request never reached the attach client")
	}
}

// prefixThenStall returns rem once, then blocks so jobs.go does not see EOF
// and tear down the attach session.
type prefixThenStall struct {
	mu  sync.Mutex
	rem []byte
}

func (r *prefixThenStall) Read(p []byte) (int, error) {
	r.mu.Lock()
	if len(r.rem) > 0 {
		n := copy(p, r.rem)
		r.rem = r.rem[n:]
		r.mu.Unlock()
		return n, nil
	}
	r.mu.Unlock()
	select {}
}

// attachStdinCapture records hijacked stdin without blocking the copy goroutine.
type attachStdinCapture struct {
	mu   sync.Mutex
	got  []byte
	want string
	done chan string
}

func (w *attachStdinCapture) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, p...)
	if string(w.got) == w.want {
		select {
		case w.done <- w.want:
		default:
		}
	}
	return len(p), nil
}

func (w *attachStdinCapture) Close() error { return nil }

// rawAttachClient is a minimal AttachClient for tests that use jobs.go's raw
// Conn() copy path (not framed AttachClient.Write).
type rawAttachClient struct {
	rwc io.ReadWriteCloser
}

func (a *rawAttachClient) Conn() io.ReadWriteCloser { return a.rwc }
func (a *rawAttachClient) Wait() error              { return nil }
func (a *rawAttachClient) Receive(io.Writer, io.Writer) (int, error) {
	return -1, nil
}
func (a *rawAttachClient) Signal(int) error               { return nil }
func (a *rawAttachClient) ResizeTTY(uint16, uint16) error { return nil }
func (a *rawAttachClient) CloseWrite() error              { return nil }
func (a *rawAttachClient) Write(p []byte) (int, error)    { return a.rwc.Write(p) }
func (a *rawAttachClient) Close() error                   { return a.rwc.Close() }

func (s *S) runJobWithToken(c *C, app *ct.App, tok *authorizer.Token, newJob *ct.NewJob) *httptest.ResponseRecorder {
	body, err := json.Marshal(newJob)
	c.Assert(err, IsNil)
	req, err := http.NewRequest("POST", "/apps/"+app.ID+"/jobs", bytes.NewReader(body))
	c.Assert(err, IsNil)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ctx := context.WithValue(context.Background(), "app", app)
	ctx = context.WithValue(ctx, authz.TokenContextKey, tok)
	s.api.RunJob(ctx, rec, req)
	return rec
}

func (s *S) TestRunJobAppScopedCannotSetSystemTrust(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-untrusted"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	tok := &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: app.ID, Permissions: []string{"app:jobs:run"}}}}
	rec := s.runJobWithToken(c, app, tok, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"echo", "hi"},
		Partition: ct.PartitionTypeSystem,
		Meta: map[string]string{
			"keep":                      "yes",
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "builder",
			"flynn-datastore":           "true",
			"flynn-plugin":              "true",
		},
	})
	c.Assert(rec.Code, Equals, 200)

	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.Partition, Not(Equals), "system")
		c.Assert(job.Metadata["flynn-system-app"], Equals, "")
		c.Assert(job.Metadata["flynn-controller.app_name"], Equals, app.Name)
		c.Assert(job.Metadata["keep"], Equals, "yes")
		c.Assert(job.Metadata["flynn-datastore"], Equals, "")
		c.Assert(job.Metadata["flynn-plugin"], Equals, "")
		c.Assert(job.Profiles, IsNil)
	}

	rec = s.runJobWithToken(c, app, tok, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"echo", "hi"},
		Profiles:  []host.JobProfile{host.JobProfileZFS},
	})
	c.Assert(rec.Code, Equals, 400)
}

func (s *S) TestRunJobAppScopedRejectsBuilderType(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-builder-type"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	tok := &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: app.ID, Permissions: []string{"app:jobs:run"}}}}
	for _, typ := range []string{"slugbuilder", "dockerbuilder"} {
		rec := s.runJobWithToken(c, app, tok, &ct.NewJob{
			ReleaseID: release.ID,
			Type:      typ,
			Args:      []string{"echo", "hi"},
		})
		c.Assert(rec.Code, Equals, 400, Commentf("type %q", typ))
	}
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 0)
}

func (s *S) TestRunJobClusterAdminCanSetSystemTrust(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-admin-trust"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	res, err := s.c.RunJobDetached(app.ID, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"echo", "hi"},
		Partition: ct.PartitionTypeSystem,
		Profiles:  []host.JobProfile{host.JobProfileZFS},
		Meta:      map[string]string{"flynn-system-app": "true"},
	})
	c.Assert(err, IsNil)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.ID, Equals, res.ID)
		c.Assert(job.Partition, Equals, "system")
		c.Assert(job.Metadata["flynn-system-app"], Equals, "true")
		c.Assert(job.Profiles, DeepEquals, []host.JobProfile{host.JobProfileZFS})
	}
}

func (s *S) runJobWithHostAuth(c *C, app *ct.App, tok *authorizer.Token, newJob *ct.NewJob, hostKey string) *httptest.ResponseRecorder {
	body, err := json.Marshal(newJob)
	c.Assert(err, IsNil)
	req, err := http.NewRequest("POST", "/apps/"+app.ID+"/jobs", bytes.NewReader(body))
	c.Assert(err, IsNil)
	req.Header.Set("Content-Type", "application/json")
	if hostKey != "" {
		req.Header.Set(httphelper.HeaderFlynnHostAuth, hostKey)
	}
	rec := httptest.NewRecorder()
	ctx := context.WithValue(context.Background(), "app", app)
	ctx = context.WithValue(ctx, authz.TokenContextKey, tok)
	s.api.RunJob(ctx, rec, req)
	return rec
}

func (s *S) TestRunJobDatastoreRequiresHostAuth(c *C) {
	prev := os.Getenv("FLYNN_HOST_AUTH_KEY")
	c.Assert(os.Setenv("FLYNN_HOST_AUTH_KEY", "host-secret"), IsNil)
	defer os.Setenv("FLYNN_HOST_AUTH_KEY", prev)

	app := s.createTestApp(c, &ct.App{
		Name: "run-datastore",
		Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"},
	})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
	job := &ct.NewJob{ReleaseID: release.ID, Args: []string{"bash"}}
	admin := &authorizer.Token{ClusterKey: true}

	rec := s.runJobWithHostAuth(c, app, admin, job, "")
	c.Assert(rec.Code, Equals, 400)

	rec = s.runJobWithHostAuth(c, app, admin, job, "host-secret")
	c.Assert(rec.Code, Equals, 200)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
}

func (s *S) TestRunJobRejectsForeignRelease(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-own-release"})
	other := s.createTestApp(c, &ct.App{Name: "run-other-release"})
	foreign := s.createTestRelease(c, other.ID, &ct.Release{})
	_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{
		ReleaseID: foreign.ID,
		Args:      []string{"echo", "hi"},
	})
	c.Assert(err, NotNil)
}

func (s *S) TestStartDetachedJobAppScopedCannotSetSystemTrust(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "start-untrusted"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	_, err := s.api.startDetachedJob(app, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"echo", "hi"},
		Profiles:  []host.JobProfile{host.JobProfileKVM},
	})
	c.Assert(err, NotNil)

	res, err := s.api.startDetachedJob(app, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"echo", "hi"},
		Partition: ct.PartitionTypeSystem,
		Meta: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "builder",
			"keep":                      "yes",
		},
	})
	c.Assert(err, IsNil)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.ID, Equals, res.ID)
		c.Assert(job.Partition, Not(Equals), "system")
		c.Assert(job.Metadata["flynn-system-app"], Equals, "")
		c.Assert(job.Metadata["flynn-controller.app_name"], Equals, app.Name)
		c.Assert(job.Metadata["keep"], Equals, "yes")
		c.Assert(job.Profiles, IsNil)
	}
}

func (s *S) TestStartDetachedJobSystemAppKeepsTrust(c *C) {
	app := s.createTestApp(c, &ct.App{
		Name: "start-system-trust",
		Meta: map[string]string{"flynn-system-app": "true"},
	})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hostID := fakeHostID()
	hc := tu.NewFakeHostClient(hostID, false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	res, err := s.api.startDetachedJob(app, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"/bin/taffy"},
		Partition: ct.PartitionTypeSystem,
		Profiles:  []host.JobProfile{host.JobProfileZFS},
		Meta:      map[string]string{"github": "true", "flynn-system-app": "true"},
	})
	c.Assert(err, IsNil)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		job := j.Job
		c.Assert(job.ID, Equals, res.ID)
		c.Assert(job.Partition, Equals, "system")
		c.Assert(job.Metadata["flynn-system-app"], Equals, "true")
		c.Assert(job.Metadata["github"], Equals, "true")
		c.Assert(job.Profiles, DeepEquals, []host.JobProfile{host.JobProfileZFS})
	}
}

// CORE-28: one-off jobs count against the owner's process and memory quota,
// including one-offs already running and one-offs started a moment ago that
// the scheduler has not persisted yet.
func (s *S) TestRunJobCountsRunningOneOffsAgainstQuota(c *C) {
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	var cleanup []formationStop
	var started []*ct.Job
	defer func() {
		for _, j := range started {
			j.State = ct.JobStateDown
			s.api.jobRepo.Add(j)
		}
		s.zeroFormations(c, cleanup)
		c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil)
	}()

	app := s.createTestApp(c, &ct.App{Name: "core28-quota", OwnerAccount: "user:core28-quota"})
	procs := 2
	mem := 8192
	c.Assert(s.api.tenancy.SetQuota(&ct.AccountQuota{
		Account: app.OwnerAccount, MaxProcesses: &procs, MaxMemoryMB: &mem,
	}), IsNil)
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Processes:   map[string]ct.ProcessType{"web": oneMiBProcess()},
	})
	c.Assert(s.api.appRepo.SetRelease(app, release.ID), IsNil)
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)

	run := func() (*ct.Job, error) {
		return s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"sleep", "60"}})
	}
	persist := func(res *ct.Job, state ct.JobState) {
		job := &ct.Job{
			ID: res.ID, UUID: res.UUID, HostID: res.HostID, AppID: app.ID,
			ReleaseID: release.ID, Type: res.Type, State: state,
		}
		hj, ok := hc.Jobs[res.ID]
		c.Assert(ok, Equals, true)
		job.Meta = map[string]string{}
		for k, v := range hj.Job.Metadata {
			if !strings.HasPrefix(k, "flynn-controller.") {
				job.Meta[k] = v
			}
		}
		c.Assert(s.api.jobRepo.Add(job), IsNil)
		started = append(started, job)
	}

	// A one-off the host refused does not keep its reservation.
	hc.AddJobErr = fmt.Errorf("host refused")
	for i := 0; i < 3; i++ {
		_, err := run()
		c.Assert(err, NotNil)
		c.Assert(strings.Contains(err.Error(), "max_processes"), Equals, false, Commentf("%v", err))
	}
	hc.AddJobErr = nil

	// Two back-to-back one-offs fill max_processes=2 before the scheduler
	// has written either one to job_cache.
	first, err := run()
	c.Assert(err, IsNil)
	second, err := run()
	c.Assert(err, IsNil)
	_, err = run()
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_processes"), Equals, true, Commentf("%v", err))

	// Once persisted, a running one-off still counts and a stopped one does not.
	persist(first, ct.JobStateUp)
	persist(second, ct.JobStateDown)
	third, err := run()
	c.Assert(err, IsNil)
	persist(third, ct.JobStateUp)
	_, err = run()
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_processes"), Equals, true, Commentf("%v", err))

	// Running one-offs count against a formation scale too.
	cleanup = append(cleanup, formationStop{app.ID, release.ID, []string{"web"}})
	err = s.c.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}})
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "quota"), Equals, true, Commentf("%v", err))

	// Memory: two running 1 GiB one-offs plus a third 1 GiB one-off is
	// over 2500 MB even with processes to spare.
	wide := 10
	lowMem := 2500
	c.Assert(s.api.tenancy.SetQuota(&ct.AccountQuota{
		Account: app.OwnerAccount, MaxProcesses: &wide, MaxMemoryMB: &lowMem,
	}), IsNil)
	_, err = run()
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_memory_mb"), Equals, true, Commentf("%v", err))
	err = s.c.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}})
	c.Assert(err, IsNil)
	_, err = s.c.RunJobDetached(app.ID, &ct.NewJob{
		ReleaseID: release.ID, Args: []string{"true"},
		Resources: resource.Resources{resource.TypeMemory: {Limit: mibPtr(256)}},
	})
	c.Assert(err, IsNil)

	// A tenant cannot hide a one-off by setting the reserved marker itself.
	c.Assert(reservedAppMetaKey(ct.JobMetaOneOffMemoryMB), Equals, true)
}

// CORE-28: a one-off for a user app lands on a flynn-role=app host while
// split is on, a system app one-off on a core host, and a host that is
// shutting down is never picked.
func (s *S) TestRunJobHonoursSplitPlacement(c *C) {
	c.Assert(s.api.tenancy.SetWorkloadPlacement(placement.ModeSplit), IsNil)
	defer func() {
		c.Assert(s.api.tenancy.SetWorkloadPlacement(placement.ModeMixed), IsNil)
	}()

	core := tu.NewFakeHostClient("core28core", false)
	c.Assert(core.UpdateTags(map[string]string{placement.TagRole: placement.RoleCore}), IsNil)
	appHost := tu.NewFakeHostClient("core28app", false)
	c.Assert(appHost.UpdateTags(map[string]string{placement.TagRole: placement.RoleApp}), IsNil)
	draining := tu.NewFakeHostClient("core28drain", false)
	c.Assert(draining.UpdateTags(map[string]string{placement.TagRole: placement.RoleApp}), IsNil)
	draining.Shutdown = true
	untagged := tu.NewFakeHostClient("core28none", false)
	s.cc.AddHost(core)
	s.cc.AddHost(appHost)
	s.cc.AddHost(draining)
	s.cc.AddHost(untagged)

	artifact := s.createTestArtifact(c, &ct.Artifact{})
	app := s.createTestApp(c, &ct.App{Name: "core28-split"})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
	for i := 0; i < 12; i++ {
		res, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
		c.Assert(err, IsNil)
		c.Assert(res.HostID, Equals, appHost.ID())
	}
	for i := 0; i < 4; i++ {
		res, err := s.api.startDetachedJob(app, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
		c.Assert(err, IsNil)
		c.Assert(res.HostID, Equals, appHost.ID())
	}

	sys := s.createTestApp(c, &ct.App{Name: "core28-split-sys", Meta: map[string]string{"flynn-system-app": "true"}})
	sysRelease := s.createTestRelease(c, sys.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
	for i := 0; i < 8; i++ {
		res, err := s.c.RunJobDetached(sys.ID, &ct.NewJob{ReleaseID: sysRelease.ID, Args: []string{"true"}})
		c.Assert(err, IsNil)
		c.Assert(res.HostID, Equals, core.ID())
	}

	// With the only app host draining, a user one-off is refused, not sent
	// to a core host.
	appHost.Shutdown = true
	_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
	c.Assert(err, NotNil)
	c.Assert(core.Jobs, HasLen, 8)
	c.Assert(draining.Jobs, HasLen, 0)
	c.Assert(untagged.Jobs, HasLen, 0)

	// mixed ignores flynn-role but still skips shutting-down hosts.
	c.Assert(s.api.tenancy.SetWorkloadPlacement(placement.ModeMixed), IsNil)
	for i := 0; i < 12; i++ {
		res, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
		c.Assert(err, IsNil)
		c.Assert(res.HostID == core.ID() || res.HostID == untagged.ID(), Equals, true, Commentf("%s", res.HostID))
	}
}

// CORE-28-F2: another controller process has admitted a one-off that has no row yet.
func (s *S) TestRunJobCountsTheOneOffsOfOtherControllers(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core28-other", OwnerAccount: "user:core28-other"})
	procs, mem := 2, 1500
	c.Assert(s.api.tenancy.SetQuota(&ct.AccountQuota{Account: app.OwnerAccount, MaxProcesses: &procs, MaxMemoryMB: &mem}), IsNil)
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}, Processes: map[string]ct.ProcessType{"web": oneMiBProcess()}})
	c.Assert(s.api.appRepo.SetRelease(app, release.ID), IsNil)
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	run := func() string {
		_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"sleep", "60"}})
		if err != nil {
			return err.Error()
		}
		return ""
	}
	other := func(mb int64) string {
		id := random.UUID()
		c.Assert(s.api.tenancy.HoldOneOff(app.OwnerAccount, data.OneOffJob{UUID: id, MemoryMB: mb}, time.Minute, func([]data.OneOffJob) error { return nil }), IsNil)
		return id
	}
	big := other(1000)
	c.Assert(run(), Matches, ".*max_memory_mb.*")
	c.Assert(s.api.tenancy.DropOneOffHold(big), IsNil)
	first, second := other(1), other(1)
	c.Assert(run(), Matches, ".*max_processes.*")
	c.Assert(s.api.tenancy.DropOneOffHold(first), IsNil)
	// A job that the host refuses gives its place back.
	hc.AddJobErr = fmt.Errorf("host refused")
	c.Assert(run(), Matches, ".*host refused.*")
	hc.AddJobErr = nil
	c.Assert(run(), Equals, "")
	c.Assert(run(), Matches, ".*max_processes.*")
	c.Assert(s.api.tenancy.DropOneOffHold(second), IsNil)

	// A formation counts them too.
	n, mb, err := s.api.oneOffUsage(app.OwnerAccount)
	c.Assert(err, IsNil)
	c.Assert(n, Equals, 1)
	c.Assert(mb, Equals, int64(1024))
}
