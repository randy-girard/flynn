package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// EDGE-80: a detached run request with an idempotency key.

func (s *S) runKeyFixture(c *C, name string) (*ct.App, *ct.Release, *tu.FakeHostClient) {
	app := s.createTestApp(c, &ct.App{Name: name})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	return app, release, hc
}

func shortRunKeyWaits(grace, abandon time.Duration) func() {
	oldGrace, oldAbandon, oldAttempts := jobRunKeyStartGrace, jobRunKeyAbandonAfter, runJobAttempts
	jobRunKeyStartGrace, jobRunKeyAbandonAfter = grace, abandon
	runJobAttempts.Total = 200 * time.Millisecond
	return func() {
		jobRunKeyStartGrace, jobRunKeyAbandonAfter, runJobAttempts = oldGrace, oldAbandon, oldAttempts
	}
}

// runOnce sends one run request without the client's own retry of a 503.
func (s *S) runOnce(c *C, appID string, req *ct.NewJob) (int, httphelper.JSONError) {
	body, err := json.Marshal(req)
	c.Assert(err, IsNil)
	hreq, err := http.NewRequest("POST", s.srv.URL+"/apps/"+appID+"/keyed-jobs", bytes.NewReader(body))
	c.Assert(err, IsNil)
	hreq.SetBasicAuth("", authKey)
	hreq.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(hreq)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	var je httphelper.JSONError
	if res.StatusCode != 200 {
		c.Assert(json.NewDecoder(res.Body).Decode(&je), IsNil)
	}
	return res.StatusCode, je
}

func runKeyHash(c *C, req *ct.NewJob) string {
	h, err := jobRunRequestHash(*req)
	c.Assert(err, IsNil)
	return h
}

func hostJobCount(hc *tu.FakeHostClient) int {
	jobs, _ := hc.ListJobs()
	return len(jobs)
}

// The same key twice: one job, and the second answer is the first job.
func (s *S) TestRunJobIdempotencyKeyStartsOneJob(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-once")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"migrate"}, IdempotencyKey: "migrate-1"}

	first, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	second, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(second, DeepEquals, first)
	c.Assert(hostJobCount(hc), Equals, 1)

	// another key runs another job, and so does a request without a key
	other, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"migrate"}, IdempotencyKey: "migrate-2"})
	c.Assert(err, IsNil)
	c.Assert(other.ID, Not(Equals), first.ID)
	_, err = s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"migrate"}})
	c.Assert(err, IsNil)
	c.Assert(hostJobCount(hc), Equals, 3)
}

// A key is the app's: the same key on another app runs that app's own job.
func (s *S) TestRunJobIdempotencyKeyIsPerApp(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-app-a")
	app2 := s.createTestApp(c, &ct.App{Name: "run-key-app-b"})
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release2 := s.createTestRelease(c, app2.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}})

	a, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"})
	c.Assert(err, IsNil)
	b, err := s.c.RunJobDetached(app2.ID, &ct.NewJob{ReleaseID: release2.ID, Args: []string{"x"}, IdempotencyKey: "k"})
	c.Assert(err, IsNil)
	c.Assert(b.ID, Not(Equals), a.ID)
	c.Assert(hostJobCount(hc), Equals, 2)
}

// Requests with one key that race each other start one job.
func (s *S) TestRunJobIdempotencyKeyConcurrentRequests(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-race")
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt < 50; attempt++ {
				job, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "race"})
				if err == nil {
					ids <- job.ID
					return
				}
				// a repeat that arrives while the first is between its
				// claim and the host's answer is told to retry
				time.Sleep(10 * time.Millisecond)
			}
			ids <- "gave up"
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	c.Assert(seen, HasLen, 1)
	c.Assert(seen["gave up"], Equals, false)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// The host answered and refused the job: nothing was started, the key is
// free again, so the repeat starts the job.
func (s *S) TestRunJobIdempotencyKeyFreedWhenTheHostRefused(c *C) {
	defer shortRunKeyWaits(time.Hour, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-refused")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}

	// the host's own answer, as its AddJob handler sends it
	hc.AddJobErr = httphelper.JSONError{Code: httphelper.ValidationErrorCode, Message: "compile job id is not for this host"}
	_, err := s.c.RunJobDetached(app.ID, req)
	// a refusal that no retry changes: the deployer ends the deploy at once (EDGE-129)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
	c.Assert(err, ErrorMatches, ".*schedule failed.*not for this host.*")
	c.Assert(hostJobCount(hc), Equals, 0)

	hc.AddJobErr = nil
	job, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), "")
	c.Assert(hostJobCount(hc), Equals, 1)
}

// The host accepted the job but its answer was lost, so the first request
// failed. The repeat must find the job on the host and start nothing.
func (s *S) TestRunJobIdempotencyKeyAddJobAnswerLost(c *C) {
	defer shortRunKeyWaits(time.Hour, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-lost-answer")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}

	var startedID string
	hc.OnAddJob = func(job *host.Job) {
		if _, ok := hc.Jobs[job.ID]; !ok {
			startedID = job.ID
			hc.Jobs[job.ID] = host.ActiveJob{Job: job, HostID: hc.ID(), Status: host.StatusStarting}
		}
	}
	hc.AddJobErr = errors.New("read tcp: i/o timeout")
	_, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, NotNil)
	c.Assert(hostJobCount(hc), Equals, 1)

	hc.OnAddJob, hc.AddJobErr = nil, nil
	job, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(job.ID, Equals, startedID)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// A claim whose request died before it reached the host (a controller that
// was killed): a repeat is told to retry while the first request could still
// be on its way, and takes the key over once it cannot.
func (s *S) TestRunJobIdempotencyKeyTakesOverADeadClaim(c *C) {
	defer shortRunKeyWaits(2*time.Second, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-dead-claim")
	dead := &ct.Job{ID: hc.ID() + "-00000000-0000-0000-0000-00000000dead", HostID: hc.ID(), ReleaseID: release.ID}
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}
	_, claimed, err := s.api.jobRunKeyRepo.Claim(app.ID, "k", runKeyHash(c, req), dead)
	c.Assert(err, IsNil)
	c.Assert(claimed, Equals, true)
	status, je := s.runOnce(c, app.ID, req)
	c.Assert(status, Equals, 503)
	c.Assert(je.Code, Equals, httphelper.ServiceUnavailableErrorCode)
	c.Assert(je.Retry, Equals, true)
	c.Assert(hostJobCount(hc), Equals, 0)

	time.Sleep(2100 * time.Millisecond)
	job, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), dead.ID)
	c.Assert(hostJobCount(hc), Equals, 1)

	again, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(again.ID, Equals, job.ID)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// A claim whose host cannot be asked is not taken over after the start
// grace: the job may be running there. Only after the abandon time.
func (s *S) TestRunJobIdempotencyKeyUnreachableHost(c *C) {
	defer shortRunKeyWaits(50*time.Millisecond, 3*time.Second)()
	app, release, hc := s.runKeyFixture(c, "run-key-host-down")
	dead := &ct.Job{ID: hc.ID() + "-00000000-0000-0000-0000-00000000beef", HostID: hc.ID(), ReleaseID: release.ID}
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}
	_, _, err := s.api.jobRunKeyRepo.Claim(app.ID, "k", runKeyHash(c, req), dead)
	c.Assert(err, IsNil)
	hc.GetJobErr = errors.New("dial tcp: connection refused")
	time.Sleep(150 * time.Millisecond)
	status, je := s.runOnce(c, app.ID, req)
	c.Assert(status, Equals, 503)
	c.Assert(je.Retry, Equals, true)
	c.Assert(hostJobCount(hc), Equals, 0)

	time.Sleep(3 * time.Second)
	_, err = s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// A first request that stalls past the grace and is taken over stops its own
// job when the host answers, so one job is left.
func (s *S) TestRunJobIdempotencyKeyStalledFirstRequestStopsItsJob(c *C) {
	defer shortRunKeyWaits(300*time.Millisecond, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-stalled")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}

	stall := make(chan struct{})
	var once sync.Once
	entered := make(chan struct{})
	hc.OnAddJob = func(*host.Job) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(entered)
			<-stall
		}
	}
	firstErr := make(chan error, 1)
	go func() {
		_, err := s.c.RunJobDetached(app.ID, req)
		firstErr <- err
	}()
	<-entered
	time.Sleep(500 * time.Millisecond)
	second, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	close(stall)
	err = <-firstErr
	c.Assert(err, NotNil)
	je, ok := err.(httphelper.JSONError)
	c.Assert(ok, Equals, true, Commentf("%T %v", err, err))
	c.Assert(je.Code, Equals, httphelper.ConflictErrorCode)

	jobs, _ := hc.ListJobs()
	running := 0
	for id := range jobs {
		if !hc.IsStopped(id) {
			running++
			c.Assert(id, Equals, second.ID)
		}
	}
	c.Assert(running, Equals, 1)
}

// A request refused before it reached a host leaves no claim behind.
func (s *S) TestRunJobIdempotencyKeyRefusedRequestLeavesNoClaim(c *C) {
	app, release, _ := s.runKeyFixture(c, "run-key-no-claim")
	s.cc.SetHosts(nil)
	_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"})
	c.Assert(err, NotNil)
	_, err = s.api.jobRunKeyRepo.Get(app.ID, "k")
	c.Assert(err, NotNil)
}

// An attached job cannot be replayed, so a key on one is refused.
func (s *S) TestRunJobIdempotencyKeyRefusedOnAttach(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-attach")
	_, err := s.c.RunJobAttached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"})
	c.Assert(err, NotNil)
	c.Assert(hostJobCount(hc), Equals, 0)
}

// A key is only honoured on /keyed-jobs. On /jobs, where a controller from
// before EDGE-80 would ignore it, it is refused, and /keyed-jobs needs one.
func (s *S) TestRunJobIdempotencyKeyOnlyOnKeyedPath(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-path")
	post := func(path string, req *ct.NewJob) int {
		body, err := json.Marshal(req)
		c.Assert(err, IsNil)
		hreq, err := http.NewRequest("POST", s.srv.URL+"/apps/"+app.ID+path, bytes.NewReader(body))
		c.Assert(err, IsNil)
		hreq.SetBasicAuth("", authKey)
		hreq.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(hreq)
		c.Assert(err, IsNil)
		res.Body.Close()
		return res.StatusCode
	}
	c.Assert(post("/jobs", &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}), Equals, 400)
	c.Assert(post("/keyed-jobs", &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}}), Equals, 400)
	c.Assert(post("/keyed-jobs", &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: strings.Repeat("k", 201)}), Equals, 400)
	c.Assert(hostJobCount(hc), Equals, 0)
	c.Assert(post("/keyed-jobs", &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}), Equals, 200)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// The host call timed out and the host does not know the job yet, but it
// accepts it after the controller gave up (a host that stalled with the
// request in its socket buffer). The claim must stand, so a repeat starts
// nothing and finds the job once the host has it.
func (s *S) TestRunJobIdempotencyKeyHostAcceptsAfterTimeout(c *C) {
	defer shortRunKeyWaits(time.Hour, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-late-accept")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}

	var late *host.Job
	hc.OnAddJob = func(job *host.Job) { late = job }
	hc.AddJobErr = errors.New("net/http: timeout awaiting response headers")
	status, _ := s.runOnce(c, app.ID, req)
	c.Assert(status, Not(Equals), 200)
	c.Assert(hostJobCount(hc), Equals, 0)
	c.Assert(late, NotNil)
	hc.OnAddJob, hc.AddJobErr = nil, nil

	// a repeat before the host has the job: told to retry, nothing started
	status, je := s.runOnce(c, app.ID, req)
	c.Assert(status, Equals, 503)
	c.Assert(je.Retry, Equals, true)
	c.Assert(hostJobCount(hc), Equals, 0)

	// the host resumes and registers the first job
	c.Assert(hc.AddJob(late), IsNil)
	job, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(job.ID, Equals, late.ID)
	c.Assert(hostJobCount(hc), Equals, 1)
}

// A key used again for another request is refused, not answered with the
// first request's job.
func (s *S) TestRunJobIdempotencyKeyDifferentRequest(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-mismatch")
	_, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}, IdempotencyKey: "k"})
	c.Assert(err, IsNil)
	for _, other := range []*ct.NewJob{
		{ReleaseID: release.ID, Args: []string{"migrate"}, IdempotencyKey: "k"},
		{ReleaseID: release.ID, Args: []string{"true"}, Env: map[string]string{"A": "b"}, IdempotencyKey: "k"},
		{ReleaseID: release.ID, Args: []string{"true"}, Type: "release", IdempotencyKey: "k"},
	} {
		status, je := s.runOnce(c, app.ID, other)
		c.Assert(status, Equals, 409)
		c.Assert(je.Code, Equals, httphelper.ConflictErrorCode)
	}
	c.Assert(hostJobCount(hc), Equals, 1)
}

// A repeat is answered with the first job even when no host could run a
// job any more.
func (s *S) TestRunJobIdempotencyKeyRepeatNeedsNoHost(c *C) {
	app, release, _ := s.runKeyFixture(c, "run-key-no-host")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}
	first, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	s.cc.SetHosts(nil)
	again, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(again.ID, Equals, first.ID)
}

// A key older than the retention is forgotten and can be claimed again.
func (s *S) TestRunJobIdempotencyKeyExpires(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-expiry")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}
	first, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(s.api.jobRunKeyRepo.Prune(), IsNil)
	_, err = s.api.jobRunKeyRepo.Get(app.ID, "k")
	c.Assert(err, IsNil)
	c.Assert(s.hc.db.Exec("UPDATE job_run_keys SET created_at = now() - interval '31 days' WHERE app_id = $1", app.ID), IsNil)
	second, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(second.ID, Not(Equals), first.ID)
	c.Assert(hostJobCount(hc), Equals, 2)
}

// A request whose claim was taken over is told so when it renews, before it
// sends anything to a host; a started claim cannot be released or taken
// over.
func (s *S) TestJobRunKeyRepoFencing(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "run-key-repo"})
	repo := s.api.jobRunKeyRepo
	a := &ct.Job{ID: "h1-00000000-0000-0000-0000-00000000000a", HostID: "h1"}
	b := &ct.Job{ID: "h1-00000000-0000-0000-0000-00000000000b", HostID: "h1"}
	_, claimed, err := repo.Claim(app.ID, "k", "hash", a)
	c.Assert(err, IsNil)
	c.Assert(claimed, Equals, true)
	prior, claimed, err := repo.Claim(app.ID, "k", "hash", b)
	c.Assert(err, IsNil)
	c.Assert(claimed, Equals, false)
	c.Assert(prior.Job.ID, Equals, a.ID)
	c.Assert(prior.RequestHash, Equals, "hash")
	c.Assert(prior.Started, Equals, false)

	// a's request renews after another request read the claim: it is alive
	// and about to send its job, so a takeover of the claim as it was read
	// must lose
	ok, err := repo.Renew(app.ID, "k", a.ID)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	ok, err = repo.TakeOver(prior, b)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	// a takeover of the claim as it is now wins
	prior, err = repo.Get(app.ID, "k")
	c.Assert(err, IsNil)
	ok, err = repo.TakeOver(prior, b)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	// and only once
	ok, err = repo.TakeOver(prior, a)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	// a lost its claim: it may neither renew, start, nor release b's
	ok, err = repo.Renew(app.ID, "k", a.ID)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	ok, err = repo.MarkStarted(app.ID, "k", a.ID)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	c.Assert(repo.Release(app.ID, "k", a.ID), IsNil)
	got, err := repo.Get(app.ID, "k")
	c.Assert(err, IsNil)
	c.Assert(got.Job.ID, Equals, b.ID)

	ok, err = repo.MarkStarted(app.ID, "k", b.ID)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	// started: no renew, no takeover, no release
	ok, err = repo.Renew(app.ID, "k", b.ID)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	cur, err := repo.Get(app.ID, "k")
	c.Assert(err, IsNil)
	ok, err = repo.TakeOver(cur, a)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false)
	c.Assert(repo.Release(app.ID, "k", b.ID), IsNil)
	got, err = repo.Get(app.ID, "k")
	c.Assert(err, IsNil)
	c.Assert(got.Started, Equals, true)
}

// The deployer's key space is closed to app tokens.
func (s *S) TestJobRunKeyDeploymentPrefixIsReserved(c *C) {
	app := &ct.App{ID: "a", Name: "a"}
	sys := &ct.App{ID: "s", Name: "s", Meta: map[string]string{"flynn-system-app": "true"}}
	appTok := &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "a", Permissions: []string{"app:jobs:run"}}}}
	c.Assert(jobRunKeyAllowed(app, "deployment:d1", appTok), NotNil)
	c.Assert(jobRunKeyAllowed(app, "deployment:d1", nil), NotNil)
	c.Assert(jobRunKeyAllowed(app, "mine", appTok), IsNil)
	c.Assert(jobRunKeyAllowed(sys, "deployment:d1", appTok), IsNil)
	c.Assert(oneOffJobTrusted(app, appTok), Equals, false)
}

func (s *S) TestJobNotStarted(c *C) {
	refusedDial := &url.Error{Op: "Put", URL: "http://10.0.0.1:1113/host/jobs/x",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	resetMidRequest := &url.Error{Op: "Put", URL: "http://10.0.0.1:1113/host/jobs/x",
		Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}
	// nothing was started: the key is freed
	c.Assert(jobNotStarted(httphelper.JSONError{Code: httphelper.RatelimitedErrorCode}), Equals, true)
	c.Assert(jobNotStarted(httphelper.JSONError{Code: httphelper.ValidationErrorCode}), Equals, true)
	c.Assert(jobNotStarted(errors.New("httpclient: raw req: unexpected status 500")), Equals, true)
	c.Assert(jobNotStarted(refusedDial), Equals, true)
	// the host may have, or has, the job: the claim stays
	c.Assert(jobNotStarted(errors.New("net/http: timeout awaiting response headers")), Equals, false)
	c.Assert(jobNotStarted(resetMidRequest), Equals, false)
	c.Assert(jobNotStarted(httphelper.JSONError{Code: httphelper.ObjectExistsErrorCode}), Equals, false)
	c.Assert(jobNotStarted(httphelper.JSONError{Code: httphelper.ConflictErrorCode}), Equals, false)
	c.Assert(jobNotStarted(errors.New("httpclient: raw req: unexpected status 409")), Equals, false)
	c.Assert(jobNotStarted(nil), Equals, false)
}

// The host the controller picked cannot be reached at all: nothing was sent,
// so the key is free and the repeat runs the job on another host at once.
func (s *S) TestRunJobIdempotencyKeyFreedWhenTheHostCannotBeDialled(c *C) {
	defer shortRunKeyWaits(time.Hour, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-dial")
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"x"}, IdempotencyKey: "k"}
	hc.AddJobErr = &url.Error{Op: "Put", URL: "http://host/host/jobs/x",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	hc.GetJobErr = hc.AddJobErr
	status, _ := s.runOnce(c, app.ID, req)
	c.Assert(status, Not(Equals), 200)

	healthy := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.SetHosts(map[string]utils.HostClient{healthy.ID(): healthy})
	job, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(job.HostID, Equals, healthy.ID())
	c.Assert(hostJobCount(healthy), Equals, 1)
}

// The hash that ties a key to its request is of the body as it was sent.
func (s *S) TestJobRunRequestHash(c *C) {
	a, err := jobRunRequestHash(ct.NewJob{ReleaseID: "r", Args: []string{"x"}, Env: map[string]string{"A": "1", "B": "2"}, IdempotencyKey: "k1"})
	c.Assert(err, IsNil)
	b, err := jobRunRequestHash(ct.NewJob{ReleaseID: "r", Args: []string{"x"}, Env: map[string]string{"B": "2", "A": "1"}, IdempotencyKey: "k2"})
	c.Assert(err, IsNil)
	c.Assert(a, Equals, b)
	d, err := jobRunRequestHash(ct.NewJob{ReleaseID: "r", Args: []string{"y"}})
	c.Assert(err, IsNil)
	c.Assert(d, Not(Equals), a)
}

// EDGE-129: the run request of a deployment got no answer, and the job list shows
// nothing. The next deployment of the release has another key. It must not start the
// command beside the first one.
func (s *S) TestReleaseRunWaitsForAnEarlierDeployments(c *C) {
	defer shortRunKeyWaits(2*time.Second, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-next-deployment")
	req := func(deployment string) *ct.NewJob {
		return &ct.NewJob{ReleaseID: release.ID, Type: "release", Args: []string{"migrate"}, IdempotencyKey: "deployment:" + deployment}
	}
	claim := func(deployment, id string) *ct.Job {
		job := &ct.Job{ID: hc.ID() + "-00000000-0000-0000-0000-00000000" + id, HostID: hc.ID(), ReleaseID: release.ID, Type: "release"}
		_, claimed, err := s.api.jobRunKeyRepo.Claim(app.ID, "deployment:"+deployment, runKeyHash(c, req(deployment)), job)
		c.Assert(err, IsNil)
		c.Assert(claimed, Equals, true)
		return job
	}

	// the first request can still reach the host
	claim("d1", "0001")
	status, je := s.runOnce(c, app.ID, req("d2"))
	c.Assert(status, Equals, 503)
	c.Assert(je.Retry, Equals, true)
	c.Assert(je.Message, Matches, ".*deployment:d1.*")
	c.Assert(hostJobCount(hc), Equals, 0)

	// it did not
	time.Sleep(2100 * time.Millisecond)
	second, err := s.c.RunJobDetached(app.ID, req("d2"))
	c.Assert(err, IsNil)
	c.Assert(hostJobCount(hc), Equals, 1)

	exit := func(code int32) *int32 { return &code }
	down := func(job *ct.Job, status *int32) {
		job.UUID, job.AppID, job.State, job.ExitStatus = job.ID[len(hc.ID())+1:], app.ID, ct.JobStateDown, status
		c.Assert(s.c.PutJob(job), IsNil)
	}
	onHost := func(job *ct.Job) {
		hc.Jobs[job.ID] = host.ActiveJob{Job: &host.Job{ID: job.ID}, HostID: hc.ID(), Status: host.StatusRunning}
	}
	// gets asserts that the deployment is answered with job and starts nothing.
	gets := func(deployment string, job *ct.Job) {
		n := hostJobCount(hc)
		got, err := s.c.RunJobDetached(app.ID, req(deployment))
		c.Assert(err, IsNil)
		c.Assert(got.ID, Equals, job.ID)
		c.Assert(hostJobCount(hc), Equals, n)
	}
	waits := func(deployment string) {
		n := hostJobCount(hc)
		status, je := s.runOnce(c, app.ID, req(deployment))
		c.Assert(status, Equals, 503)
		c.Assert(je.Retry, Equals, true)
		c.Assert(hostJobCount(hc), Equals, n)
	}

	// that run was answered, and the controller has no row of it yet
	gets("d2b", second)
	down(second, exit(1))

	// it did: the host has the job, the controller does not know it yet
	running := claim("d3", "0003")
	onHost(running)
	gets("d4", running)
	own, err := s.api.jobRunKeyRepo.Get(app.ID, "deployment:d4")
	c.Assert(err, IsNil)
	c.Assert(own.Started, Equals, true)
	gets("d4", running)

	// a request found the job on the host and died before it had a claim of its own
	_, err = s.api.jobRunKeyRepo.MarkStarted(app.ID, "deployment:d3", running.ID)
	c.Assert(err, IsNil)
	c.Assert(s.api.jobRunKeyRepo.Release(app.ID, "deployment:d4", running.ID), IsNil)
	gets("d4b", running)

	// of two, the newest counts
	newer := claim("d4c", "0004")
	onHost(newer)
	gets("d4d", newer)

	// a command that ran and failed is run again
	down(running, exit(1))
	down(newer, exit(1))
	failed := claim("d5", "0005")
	down(failed, exit(1))
	n := hostJobCount(hc)
	job, err := s.c.RunJobDetached(app.ID, req("d6"))
	c.Assert(err, IsNil)
	c.Assert(hostJobCount(hc), Equals, n+1)
	down(job, exit(1))

	// a job without an exit status can still run on a host that nobody follows
	lost := claim("e1", "00e1")
	down(lost, nil)
	waits("e2")
	jobRunKeyAbandonAfter = 0
	job, err = s.c.RunJobDetached(app.ID, req("e2"))
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), lost.ID)
	c.Assert(hostJobCount(hc), Equals, n+2)
	jobRunKeyAbandonAfter = time.Hour
	down(job, exit(1))
	down(lost, exit(1))

	// one that its host could not start did not run
	broken := claim("e3", "00e3")
	msg := "no such image"
	broken.HostError = &msg
	down(broken, nil)
	job, err = s.c.RunJobDetached(app.ID, req("e4"))
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), broken.ID)
	down(job, exit(1))

	// an answered run that neither the controller nor its host knows
	gone := claim("e5", "00e5")
	_, err = s.api.jobRunKeyRepo.MarkStarted(app.ID, "deployment:e5", gone.ID)
	c.Assert(err, IsNil)
	waits("e6")
	jobRunKeyStartGrace = 0
	job, err = s.c.RunJobDetached(app.ID, req("e6"))
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), gone.ID)
	jobRunKeyStartGrace = 2 * time.Second
	down(job, exit(1))

	// a failure does not hide an earlier success
	done := claim("e7", "00e7")
	down(done, exit(0))
	down(claim("e8", "00e8"), exit(1))
	gets("e9", done)
}

// A deployment waits only for deployments, and only for the same command.
func (s *S) TestReleaseRunWaitsForNothingElse(c *C) {
	defer shortRunKeyWaits(time.Hour, time.Hour)()
	app, release, hc := s.runKeyFixture(c, "run-key-other-keys")
	unsettled := func(key, arg string) {
		req := &ct.NewJob{ReleaseID: release.ID, Type: "release", Args: []string{arg}, IdempotencyKey: key}
		job := &ct.Job{ID: hc.ID() + "-00000000-0000-0000-0001-0000000000" + key[len(key)-2:], HostID: hc.ID(), ReleaseID: release.ID, Type: "release"}
		_, claimed, err := s.api.jobRunKeyRepo.Claim(app.ID, key, runKeyHash(c, req), job)
		c.Assert(err, IsNil)
		c.Assert(claimed, Equals, true)
	}
	starts := func(key, arg string) {
		n := hostJobCount(hc)
		status, je := s.runOnce(c, app.ID, &ct.NewJob{ReleaseID: release.ID, Type: "release", Args: []string{arg}, IdempotencyKey: key})
		c.Assert(status, Equals, 200, Commentf("%s: %s", key, je.Message))
		c.Assert(hostJobCount(hc), Equals, n+1)
	}
	unsettled("deployment:01", "migrate")
	starts("deployment:02", "something else")
	starts("mine", "migrate")
	unsettled("mine-03", "seed")
	starts("deployment:04", "seed")
}

// A job can end while no scheduler leads. The controller then never gets a row of it, and
// its host answers for it for good. Only a job that runs, or that ended well, is the next
// deployment's.
func (s *S) TestReleaseRunThatOnlyItsHostKnows(c *C) {
	app, release, hc := s.runKeyFixture(c, "run-key-host-only")
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	zero, one, msg := 0, 1, "no such image"
	const gets, runs, waits = "gets the job", "runs again", "waits"
	n := 0
	for _, t := range []struct {
		name string
		job  *host.ActiveJob // nil: the host does not have it
		gone bool            // the cluster does not list the host
		age  time.Duration   // of the claim
		want string
	}{
		{"starting", &host.ActiveJob{Status: host.StatusStarting}, false, 20 * time.Hour, gets},
		{"running", &host.ActiveJob{Status: host.StatusRunning}, false, 20 * time.Hour, gets},
		{"ended well", &host.ActiveJob{Status: host.StatusDone, ExitStatus: &zero, EndedAt: ago(time.Second)}, false, 20 * time.Hour, gets},
		{"failed", &host.ActiveJob{Status: host.StatusCrashed, ExitStatus: &one, EndedAt: ago(time.Second)}, false, time.Minute, runs},
		{"did not start", &host.ActiveJob{Status: host.StatusFailed, Error: &msg, EndedAt: ago(time.Second)}, false, time.Minute, runs},
		{"ended without a status now", &host.ActiveJob{Status: host.StatusFailed, EndedAt: ago(9 * time.Minute)}, false, 20 * time.Hour, waits},
		{"ended without a status long ago", &host.ActiveJob{Status: host.StatusFailed, EndedAt: ago(11 * time.Minute)}, false, 20 * time.Hour, runs},
		{"not on its host now", nil, false, time.Minute, waits},
		{"not on its host", nil, false, 3 * time.Minute, runs},
		{"host not listed now", nil, true, 9 * time.Minute, waits},
		{"host not listed", nil, true, 11 * time.Minute, runs},
	} {
		for _, started := range []bool{true, false} {
			n++
			what := Commentf("%s, claim started: %v", t.name, started)
			req := func(deployment string) *ct.NewJob {
				return &ct.NewJob{ReleaseID: release.ID, Type: "release", Args: []string{t.name, fmt.Sprint(started)}, IdempotencyKey: fmt.Sprintf("deployment:%s-%d", deployment, n)}
			}
			hostID := hc.ID()
			if t.gone {
				hostID = "gone"
			}
			uuid := fmt.Sprintf("00000000-0000-0000-0002-%012d", n)
			job := &ct.Job{ID: hostID + "-" + uuid, UUID: uuid, HostID: hostID, ReleaseID: release.ID, Type: "release", Args: req("a").Args}
			key := req("a").IdempotencyKey
			_, claimed, err := s.api.jobRunKeyRepo.Claim(app.ID, key, runKeyHash(c, req("a")), job)
			c.Assert(err, IsNil, what)
			c.Assert(claimed, Equals, true, what)
			if started {
				_, err := s.api.jobRunKeyRepo.MarkStarted(app.ID, key, job.ID)
				c.Assert(err, IsNil, what)
			}
			c.Assert(s.hc.db.Exec("UPDATE job_run_keys SET created_at = now() - $1::text::interval WHERE run_key = $2", fmt.Sprintf("%d seconds", int(t.age.Seconds())), key), IsNil)
			if t.job != nil {
				active := *t.job
				active.Job, active.HostID = &host.Job{ID: job.ID}, hostID
				hc.Jobs[job.ID] = active
			}

			before := hostJobCount(hc)
			status, je := s.runOnce(c, app.ID, req("b"))
			got := fmt.Sprintf("%d, %d started", status, hostJobCount(hc)-before)
			want := map[string]string{gets: "200, 0 started", runs: "200, 1 started", waits: "503, 0 started"}[t.want]
			c.Assert(got, Equals, want, Commentf("%s: %s %s", what.CheckCommentString(), t.want, je.Message))

			// the deployer waits for the row of the job that it gets
			row, err := s.c.GetJob(app.ID, job.ID)
			if t.job == nil || t.job.Status != host.StatusDone {
				c.Assert(err, Equals, ct.ErrNotFound, what)
				continue
			}
			c.Assert(err, IsNil, what)
			c.Assert(row.State, Equals, ct.JobStateDown, what)
			c.Assert(ct.ReleasePhaseCompleted([]*ct.Job{row}, release.ID), Equals, true, what)
			c.Assert(row.Args, DeepEquals, job.Args, what)
		}
	}
}
