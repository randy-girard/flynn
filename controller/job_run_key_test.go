package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
	req := &ct.NewJob{ReleaseID: release.ID, Args: []string{"migrate"}, IdempotencyKey: "deployment:d1"}

	first, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	second, err := s.c.RunJobDetached(app.ID, req)
	c.Assert(err, IsNil)
	c.Assert(second, DeepEquals, first)
	c.Assert(hostJobCount(hc), Equals, 1)

	// another key runs another job, and so does a request without a key
	other, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"migrate"}, IdempotencyKey: "deployment:d2"})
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

	// it did: the host has the job, the controller does not know it yet
	running := claim("d3", "0003")
	hc.Jobs[running.ID] = host.ActiveJob{Job: &host.Job{ID: running.ID}, HostID: hc.ID(), Status: host.StatusRunning}
	for i := 0; i < 2; i++ {
		job, err := s.c.RunJobDetached(app.ID, req("d4"))
		c.Assert(err, IsNil)
		c.Assert(job.ID, Equals, running.ID)
		c.Assert(job.ID, Not(Equals), second.ID)
		c.Assert(hostJobCount(hc), Equals, 2)
	}

	// a command that ran and failed is run again
	failed := claim("d5", "0005")
	exit := int32(1)
	failed.UUID, failed.AppID, failed.State, failed.ExitStatus = failed.ID[len(hc.ID())+1:], app.ID, ct.JobStateDown, &exit
	c.Assert(s.c.PutJob(failed), IsNil)
	job, err := s.c.RunJobDetached(app.ID, req("d6"))
	c.Assert(err, IsNil)
	c.Assert(job.ID, Not(Equals), failed.ID)
	c.Assert(hostJobCount(hc), Equals, 3)

	// another release, or a key of the user's, is not held back
	claim("d7", "0007")
	other := req("d8")
	other.Args = []string{"something", "else"}
	_, err = s.c.RunJobDetached(app.ID, other)
	c.Assert(err, IsNil)
	own := req("d9")
	own.IdempotencyKey = "mine"
	_, err = s.c.RunJobDetached(app.ID, own)
	c.Assert(err, IsNil)
	c.Assert(hostJobCount(hc), Equals, 5)
}
