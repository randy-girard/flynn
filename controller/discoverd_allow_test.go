package main

import (
	"strings"
	"time"

	. "github.com/flynn/go-check"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/random"
)

// attachTestDatastore records a resource row for app with the env a
// datastore provider returns. Only the cluster key may PUT a resource.
func (s *S) attachTestDatastore(c *C, app *ct.App, name string) *ct.Resource {
	provider := s.createTestProvider(c, &ct.Provider{URL: "https://example.com/" + random.String(12), Name: "p-" + random.String(8)})
	res := &ct.Resource{
		ID:         random.UUID(),
		ProviderID: provider.ID,
		ExternalID: "/instances/" + name,
		Env: map[string]string{
			"FLYNN_REDIS": name,
			"REDIS_URL":   "redis://:pw@leader." + name + ".discoverd:6379",
		},
		Apps: []string{app.ID},
	}
	c.Assert(s.c.PutResource(res), IsNil)
	return res
}

// TestExpandedFormationDiscoverdAllowFromResources: the allowlist the
// scheduler stamps comes from resource rows attached to the app. A tenant
// release env naming another datastore does not add it.
func (s *S) TestExpandedFormationDiscoverdAllowFromResources(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "dns-allow-" + random.String(6)})
	s.attachTestDatastore(c, app, "redis-lagoon-59415")
	release := s.createTestRelease(c, app.ID, &ct.Release{
		Env:       map[string]string{"X": "leader.redis-victim-11111.discoverd"},
		Processes: map[string]ct.ProcessType{"web": {Args: []string{"run"}}},
	})
	// Active formations would leak into TestFormationListActive.
	defer s.deleteTestFormation(s.createTestFormation(c, &ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}}))

	ef, err := s.c.GetExpandedFormation(app.ID, release.ID)
	c.Assert(err, IsNil)
	c.Assert(ef.DiscoverdAllow, DeepEquals, []string{"redis-lagoon-59415"})

	var found bool
	list, err := s.api.formationRepo.ListActive()
	c.Assert(err, IsNil)
	for _, f := range list {
		if f.App.ID == app.ID {
			found = true
			c.Assert(f.DiscoverdAllow, DeepEquals, []string{"redis-lagoon-59415"})
		}
	}
	c.Assert(found, Equals, true)
	since, err := s.api.formationRepo.ListSince(time.Now().Add(-time.Hour))
	c.Assert(err, IsNil)
	for _, f := range since {
		if f.App.ID == app.ID {
			c.Assert(f.DiscoverdAllow, DeepEquals, []string{"redis-lagoon-59415"})
		}
	}

	// An app with nothing attached gets an empty (not nil) list, so jobs
	// are stamped and the host does not fall back to env.
	bare := s.createTestApp(c, &ct.App{Name: "dns-allow-bare-" + random.String(6)})
	bareRelease := s.createTestRelease(c, bare.ID, &ct.Release{
		Env:       map[string]string{"REDIS_URL": "redis://leader.redis-victim-22222.discoverd:6379"},
		Processes: map[string]ct.ProcessType{"web": {Args: []string{"run"}}},
	})
	defer s.deleteTestFormation(s.createTestFormation(c, &ct.Formation{AppID: bare.ID, ReleaseID: bareRelease.ID, Processes: map[string]int{"web": 1}}))
	ef, err = s.c.GetExpandedFormation(bare.ID, bareRelease.ID)
	c.Assert(err, IsNil)
	c.Assert(ef.DiscoverdAllow, NotNil)
	c.Assert(ef.DiscoverdAllow, HasLen, 0)
}

// TestRunJobStampsDiscoverdAllowFromResources: one-off env (flynn run -e)
// and release env are tenant input; the stamp lists only attached resources,
// and a tenant cannot pass its own value for the reserved key.
func (s *S) TestRunJobStampsDiscoverdAllowFromResources(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "dns-allow-run-" + random.String(6)})
	s.attachTestDatastore(c, app, "redis-lagoon-59415")
	artifact := s.createTestArtifact(c, &ct.Artifact{})
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Env:         map[string]string{"X": "leader.redis-victim-11111.discoverd"},
	})

	launching := time.Now()
	_, err := s.api.startDetachedJob(app, &ct.NewJob{
		ReleaseID:  release.ID,
		ReleaseEnv: true,
		Args:       []string{"true"},
		Env:        map[string]string{"Y": "leader.redis-victim-22222.discoverd"},
		Meta:       map[string]string{netpolicy.MetaJobDiscoverdAllow: "redis-victim-33333", ct.MetaJobLaunchedAt: "2099-01-01T00:00:00Z"},
	})
	c.Assert(err, IsNil)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		checkLaunchedAt(c, j.Job, launching)
		c.Assert(j.Job.Metadata[netpolicy.MetaJobDiscoverdAllow], Equals, "redis-lagoon-59415")
	}
}

// attachNamed attaches an add-on of a made-up engine (frobdb) to app. The
// plugin answers with the URL of service.
func (s *S) attachNamed(c *C, app *ct.App, provider *ct.Provider, service string) {
	c.Assert(s.c.PutResource(&ct.Resource{
		ID:         random.UUID(),
		ProviderID: provider.ID,
		ExternalID: "/instances/" + random.String(12),
		Env: map[string]string{
			"FLYNN_FROBDB": service,
			"FROBDB_URL":   "frob://u:p@leader." + service + ".discoverd:7654/db",
		},
		Apps: []string{app.ID},
	}), IsNil)
}

func (s *S) frobProvider(c *C) *ct.Provider {
	return s.createTestProvider(c, &ct.Provider{URL: "https://example.com/" + random.String(12), Name: "frobdb-" + random.String(8)})
}

// frobInstance is the app of an engine as its plugin creates it, with the
// cluster key.
func (s *S) frobInstance(c *C) *ct.App {
	return s.createTestApp(c, &ct.App{Name: "frobdb-harbor-" + random.String(6), Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}})
}

// NEW-161: the controller alone knows which app is an engine. It stamps the name
// of an attached instance of a plugin's engine, on formation jobs and on one-off
// jobs. Any other name that a plugin answers is left out: only the operator's
// credentials make an app an engine.
func (s *S) TestDiscoverdEnginesOfPlugins(c *C) {
	tag := random.String(6)
	engine, gone := s.frobInstance(c), s.frobInstance(c)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", gone.ID), IsNil)

	// A tenant asks for the marks of an engine when it creates and when it
	// updates an app.
	tenant := s.createLoginUser(c, "n161-"+tag+"@flynn.test", "n161-"+tag, "pw-n161-"+tag, false)
	tok := s.signUser(c, tenant.ID, nil)
	cs := s.newCountingServer(c, 5)
	defer cs.close()
	marks := `"meta":{"flynn-system-app":"true","flynn-datastore":"true","flynn-plugin":"true","flynn-controller.discoverd_engines":"` + engine.Name + `"}`
	claimed := "n161-claimed-" + tag
	code, body, _ := cs.do(c, "POST", "/apps", tok, `{"name":"`+claimed+`",`+marks+`}`)
	c.Assert(code, Equals, 200, Commentf(body))
	code, body, _ = cs.do(c, "POST", "/apps/"+claimed, tok, `{`+marks+`}`)
	c.Assert(code, Equals, 200, Commentf(body))

	tenantApp := s.createTestApp(c, &ct.App{Name: "n161-other-" + tag})
	api := s.createTestApp(c, &ct.App{Name: "n161-api-" + tag, Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}})
	half := s.createTestApp(c, &ct.App{Name: "n161-half-" + tag, Meta: map[string]string{"flynn-datastore": "true"}})

	app := s.createTestApp(c, &ct.App{Name: "n161-app-" + tag})
	provider := s.frobProvider(c)
	for _, service := range []string{
		engine.Name, gone.Name, claimed, tenantApp.Name, api.Name, half.Name, "n161-no-such-app-" + tag,
		"controller", "blobstore", "postgres", "postgres-api", "flynn-net-user", "discoverd",
	} {
		s.attachNamed(c, app, provider, service)
	}
	s.attachTestDatastore(c, app, "redis-lagoon-59415")
	want, wantEngines := []string{"redis-lagoon-59415"}, []string{engine.Name}

	artifact := s.createTestArtifact(c, &ct.Artifact{})
	release := s.createTestRelease(c, app.ID, &ct.Release{
		ArtifactIDs: []string{artifact.ID},
		Processes:   map[string]ct.ProcessType{"web": {Args: []string{"run"}}},
	})
	defer s.deleteTestFormation(s.createTestFormation(c, &ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}}))
	check := func(f *ct.ExpandedFormation) {
		c.Assert(f.DiscoverdAllow, DeepEquals, want)
		c.Assert(f.DiscoverdEngines, DeepEquals, wantEngines)
	}
	ef, err := s.c.GetExpandedFormation(app.ID, release.ID)
	c.Assert(err, IsNil)
	check(ef)
	active, err := s.api.formationRepo.ListActive()
	c.Assert(err, IsNil)
	since, err := s.api.formationRepo.ListSince(time.Now().Add(-time.Hour))
	c.Assert(err, IsNil)
	for _, list := range [][]*ct.ExpandedFormation{active, since} {
		found := false
		for _, f := range list {
			if f.App.ID == app.ID {
				found = true
				check(f)
			}
		}
		c.Assert(found, Equals, true)
	}

	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	_, err = s.api.startDetachedJob(app, &ct.NewJob{
		ReleaseID: release.ID,
		Args:      []string{"true"},
		Meta:      map[string]string{netpolicy.MetaJobDiscoverdEngines: "frobdb-victim-11111"},
	})
	c.Assert(err, IsNil)
	jobs, err := hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		c.Assert(j.Job.Metadata[netpolicy.MetaJobDiscoverdAllow], Equals, "redis-lagoon-59415")
		c.Assert(j.Job.Metadata[netpolicy.MetaJobDiscoverdEngines], Equals, engine.Name)
	}
}

// A cluster admin or a system app can start a job with the lists of another one.
// Both are kept as they are, and none is not the same as the list of the app.
func (s *S) TestTrustedCallerKeepsBothDiscoverdLists(c *C) {
	for _, meta := range []map[string]string{
		{netpolicy.MetaJobDiscoverdAllow: "redis-lagoon-59415", netpolicy.MetaJobDiscoverdEngines: "frobdb-harbor-48291"},
		{netpolicy.MetaJobDiscoverdAllow: "", netpolicy.MetaJobDiscoverdEngines: ""},
	} {
		got := map[string]string{}
		c.Assert((&controllerAPI{}).stampDiscoverdAllow(&ct.App{ID: "a"}, meta, got), IsNil)
		c.Assert(got, DeepEquals, meta)
	}
}

// The platform's database has the name of an engine that Flynn knows. Only its
// own provider may name it: an old add-on on it keeps its access.
func (s *S) TestDiscoverdAllowPlatformPostgres(c *C) {
	for _, t := range []struct {
		name, url string
		want      []string
	}{
		{"n161-" + random.String(8), "http://postgres-api.discoverd/databases?suite=" + random.String(8), []string{"postgres"}},
		{"postgres", "https://example.com/" + random.String(12), []string{"postgres"}}, // the row of an old cluster
		{"n161-" + random.String(8), "https://example.com/" + random.String(12), []string{}},
	} {
		app := s.createTestApp(c, &ct.App{Name: "n161-pg-" + random.String(6)})
		provider := s.createTestProvider(c, &ct.Provider{URL: t.url, Name: t.name})
		s.attachNamed(c, app, provider, "postgres")
		allow, engines, err := s.api.resourceRepo.DiscoverdServices(app.ID)
		c.Assert(err, IsNil)
		c.Assert(allow, DeepEquals, t.want)
		c.Assert(engines, HasLen, 0)
	}
}

// The scheduler lists every active formation, so the names are read with one
// query for all apps, and with none when no add-on has such an engine.
func (s *S) TestDiscoverdEnginesQueryCount(c *C) {
	cs := s.newCountingServer(c, 5)
	defer cs.close()
	provider := s.frobProvider(c)
	var ids []string
	count := func() int {
		cs.counter.reset()
		list, err := cs.api.formationRepo.ListActive()
		c.Assert(err, IsNil)
		for _, f := range list {
			if len(f.DiscoverdEngines) > 0 {
				ids = append(ids, f.App.ID)
			}
		}
		return cs.counter.count()
	}
	add := func(instance string) {
		app := s.createTestApp(c, &ct.App{Name: "n161-count-" + random.String(6)})
		s.attachNamed(c, app, provider, instance)
		release := s.createTestRelease(c, app.ID, &ct.Release{Processes: map[string]ct.ProcessType{"web": {Args: []string{"run"}}}})
		s.createTestFormation(c, &ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{"web": 1}})
	}
	defer func() {
		list, err := s.api.formationRepo.ListActive()
		c.Assert(err, IsNil)
		for _, f := range list {
			if strings.HasPrefix(f.App.Name, "n161-count-") {
				s.deleteTestFormation(&ct.Formation{AppID: f.App.ID, ReleaseID: f.Release.ID})
			}
		}
	}()
	add("redis-lagoon-59415")
	none := count()
	c.Assert(ids, HasLen, 0)
	add(s.frobInstance(c).Name)
	one := count()
	c.Assert(ids, HasLen, 1)
	add(s.frobInstance(c).Name)
	add(s.frobInstance(c).Name)
	ids = nil
	c.Assert(count(), Equals, one)
	c.Assert(ids, HasLen, 3)
	c.Assert(one, Equals, none+1)
}
