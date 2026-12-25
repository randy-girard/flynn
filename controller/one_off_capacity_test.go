package main

import (
	"errors"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

func TestOneOffCountsTowardProcessCap(t *testing.T) {
	meta := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for _, c := range []struct {
		name string
		app  *ct.App
		want bool
	}{
		{"tenant app", &ct.App{Name: "shop"}, true},
		{"tenant datastore instance", &ct.App{Name: "redis-6b1f0f0e-1c1c-4d9e-9d43-0a4c5a1b2c3d", Meta: meta("flynn-system-app", "true", "flynn-datastore", "true")}, true},
		{"controller", &ct.App{Name: "controller", Meta: meta("flynn-system-app", "true")}, false},
		// cluster backups and flynn-host pg jobs run as these
		{"platform postgres", &ct.App{Name: "postgres", Meta: meta("flynn-system-app", "true", "flynn-datastore", "true")}, false},
		{"database plugin app", &ct.App{Name: "redis", Meta: meta("flynn-system-app", "true", "flynn-plugin", "true", "flynn-datastore", "true")}, false},
		{"no app", nil, false},
	} {
		if got := oneOffCountsTowardProcessCap(c.app); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHostsBelowProcessCap(t *testing.T) {
	host := func(id, max string) utils.HostClient {
		h := tu.NewFakeHostClient(id, false)
		if max != "" {
			if err := h.UpdateTags(map[string]string{ct.FormationMaxProcessesTag: max}); err != nil {
				t.Fatal(err)
			}
		}
		return h
	}
	hosts := []utils.HostClient{host("full", "2"), host("over", "2"), host("one-left", "2"), host("no-cap", ""), host("unlimited", "unlimited"), host("empty", "1")}
	ok, atCap := hostsBelowProcessCap(hosts, map[string]int{"full": 2, "over": 5, "one-left": 1, "no-cap": 50, "unlimited": 50})
	var ids []string
	for _, h := range ok {
		ids = append(ids, h.ID())
	}
	if got := len(ids); got != 4 || ids[0] != "one-left" || ids[1] != "no-cap" || ids[2] != "unlimited" || ids[3] != "empty" || atCap != 2 {
		t.Fatalf("hosts %v, at cap %d", ids, atCap)
	}
}

func resetOneOffPicks() {
	oneOffPicks.mu.Lock()
	oneOffPicks.byID = map[string]oneOffPick{}
	oneOffPicks.mu.Unlock()
}

func TestOneOffPicks(t *testing.T) {
	resetOneOffPicks()
	defer resetOneOffPicks()
	if oneOffPickTTL != 2*time.Minute {
		t.Fatalf("pick TTL is %s", oneOffPickTTL)
	}
	now := time.Now()
	oneOffPicks.byID["expired"] = oneOffPick{host: "h1", expires: now}
	oneOffPicks.byID["has-row"] = oneOffPick{host: "h1", expires: now.Add(time.Minute)}
	oneOffPicks.byID["waiting"] = oneOffPick{host: "h1", expires: now.Add(time.Minute)}
	oneOffPicks.byID["given-back"] = oneOffPick{host: "h2", expires: now.Add(time.Minute)}
	if got := pendingOneOffPicks(now); len(got) != 3 {
		t.Fatalf("pending picks %v, want the three that have not expired", got)
	}
	releaseOneOffPick("given-back")
	counts := map[string]int{"h1": 4}
	oneOffPicks.mu.Lock()
	addOneOffPicks(counts, map[string]bool{"has-row": true})
	left := len(oneOffPicks.byID)
	oneOffPicks.mu.Unlock()
	if counts["h1"] != 5 || counts["h2"] != 0 || left != 1 {
		t.Fatalf("counts %v with %d picks left, want h1:5 and the waiting pick only", counts, left)
	}
}

// CORE-28-F1: a one-off of a tenant app never lands on a host at its
// flynn-max-processes, and is refused with a retryable 503 when every host
// is at its cap. A platform app's one-off is not held back.
func (s *S) TestRunJobSkipsHostAtProcessCap(c *C) {
	resetOneOffPicks()
	defer resetOneOffPicks()
	full := tu.NewFakeHostClient("core28f1full", false)
	c.Assert(full.UpdateTags(map[string]string{ct.FormationMaxProcessesTag: "4"}), IsNil)
	free := tu.NewFakeHostClient("core28f1free", false)
	c.Assert(free.UpdateTags(map[string]string{ct.FormationMaxProcessesTag: "40"}), IsNil)
	s.cc.AddHost(full)
	s.cc.AddHost(free)

	artifact := s.createTestArtifact(c, &ct.Artifact{})
	app := s.createTestApp(c, &ct.App{Name: "core28f1-cap"})
	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Processes:   map[string]ct.ProcessType{"web": {}, "agent": {Omni: true}},
	})
	sys := s.createTestApp(c, &ct.App{Name: "core28f1-cap-sys", Meta: map[string]string{"flynn-system-app": "true"}})
	sysRelease := s.createTestRelease(c, sys.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}, Processes: map[string]ct.ProcessType{"web": {}}})
	// a tenant's database: a system app in name, counted like a tenant app
	db := s.createTestApp(c, &ct.App{Name: "redis-" + random.UUID(), Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}})
	dbRelease := s.createTestRelease(c, db.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}, Processes: map[string]ct.ProcessType{"redis": {}}})
	var rows []*ct.Job
	defer func() {
		for _, j := range rows {
			j.State = ct.JobStateDown
			s.api.jobRepo.Add(j)
		}
	}()
	place := func(hostID, uuid string, a *ct.App, r *ct.Release, typ string, state ct.JobState) {
		j := &ct.Job{ID: hostID + "-" + uuid, UUID: uuid, HostID: hostID, AppID: a.ID, ReleaseID: r.ID, Type: typ, State: state}
		c.Assert(s.api.jobRepo.Add(j), IsNil)
		rows = append(rows, j)
	}
	count := func(hostID string) int {
		counts, err := s.api.jobRepo.TenantJobsByHost()
		c.Assert(err, IsNil)
		return counts[hostID]
	}
	run := func(a *ct.App, r *ct.Release) (*ct.Job, error) {
		return s.api.startDetachedJob(a, &ct.NewJob{ReleaseID: r.ID, Args: []string{"true"}})
	}
	refused := func(err error) {
		c.Assert(err, NotNil)
		c.Assert(err, ErrorMatches, ".*no host has room for this job: every host it may run on is at its process limit.*")
		c.Assert(httphelper.IsRetryableError(err), Equals, true)
	}

	// what does not count: a system app's job, an omni type, a job that is
	// down
	place(full.ID(), random.UUID(), sys, sysRelease, "web", ct.JobStateUp)
	place(full.ID(), random.UUID(), app, release, "agent", ct.JobStateUp)
	place(full.ID(), random.UUID(), app, release, "web", ct.JobStateDown)
	c.Assert(count(full.ID()), Equals, 0)
	// what counts, one of each: a formation job that is up, pending and
	// stopping, a tenant datastore's job, a one-off that is starting
	place(full.ID(), random.UUID(), app, release, "web", ct.JobStateUp)
	c.Assert(count(full.ID()), Equals, 1)
	place(full.ID(), random.UUID(), app, release, "web", ct.JobStatePending)
	c.Assert(count(full.ID()), Equals, 2)
	place(full.ID(), random.UUID(), db, dbRelease, "redis", ct.JobStateStopping)
	c.Assert(count(full.ID()), Equals, 3)
	place(full.ID(), random.UUID(), app, release, "run", ct.JobStateStarting)
	c.Assert(count(full.ID()), Equals, 4)

	// full is at its cap of 4: every one-off goes to free, through both
	// entry points
	for i := 0; i < 8; i++ {
		res, err := s.c.RunJobDetached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
		c.Assert(err, IsNil)
		c.Assert(res.HostID, Equals, free.ID())
	}
	for i := 0; i < 8; i++ {
		res, err := run(app, release)
		c.Assert(err, IsNil)
		c.Assert(res.HostID, Equals, free.ID())
	}
	c.Assert(full.Jobs, HasLen, 0)

	// A burst: free has 40 slots and no job_cache row for the 16 one-offs
	// above, which the scheduler writes later. The picks are remembered,
	// so 24 more fit and the 25th does not.
	for i := 0; i < 24; i++ {
		_, err := run(app, release)
		c.Assert(err, IsNil, Commentf("one-off %d of the burst", i+17))
	}
	_, err := run(app, release)
	refused(err)
	_, err = run(db, dbRelease)
	refused(err)
	c.Assert(free.Jobs, HasLen, 40)

	// a platform app's one-off still runs
	_, err = run(sys, sysRelease)
	c.Assert(err, IsNil)
}

// A request that fails after the host was picked holds no slot, and a
// one-off that has finished frees its slot: neither may close a host to
// the next one-off.
func (s *S) TestOneOffPickIsGivenBack(c *C) {
	resetOneOffPicks()
	defer resetOneOffPicks()
	h := tu.NewFakeHostClient("core28f1only", false)
	c.Assert(h.UpdateTags(map[string]string{ct.FormationMaxProcessesTag: "3"}), IsNil)
	s.cc.AddHost(h)
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	app := s.createTestApp(c, &ct.App{Name: "core28f1-back"})
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{artifact.ID}, Processes: map[string]ct.ProcessType{"web": {}}})
	run := func() (*ct.Job, error) {
		return s.api.startDetachedJob(app, &ct.NewJob{ReleaseID: release.ID, Args: []string{"true"}})
	}

	// ten requests the host refuses, then the host works again
	h.AddJobErr = errors.New("core28f1: host refused the job")
	for i := 0; i < 10; i++ {
		_, err := run()
		c.Assert(err, ErrorMatches, "schedule failed: .*host refused the job")
	}
	h.AddJobErr = nil
	c.Assert(pendingOneOffPicks(time.Now()), HasLen, 0)

	// ten one-offs in a row, each finished (its row written, down) before
	// the next
	for i := 0; i < 10; i++ {
		res, err := run()
		c.Assert(err, IsNil, Commentf("one-off %d", i+1))
		c.Assert(s.api.jobRepo.Add(&ct.Job{ID: res.ID, UUID: res.UUID, HostID: res.HostID, AppID: app.ID, ReleaseID: release.ID, Type: "run", State: ct.JobStateDown}), IsNil)
	}

	// three that have no row yet fill the host
	for i := 0; i < 3; i++ {
		_, err := run()
		c.Assert(err, IsNil)
	}
	_, err := run()
	c.Assert(err, ErrorMatches, ".*no host has room for this job.*")
	c.Assert(pendingOneOffPicks(time.Now()), HasLen, 3)
}
