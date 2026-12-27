package main

import (
	. "github.com/flynn/go-check"
	"github.com/inconshreveable/log15"
	. "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
)

func (TestSuite) TestMaybePromoteSireniaHA(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{ID: "postgres", Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}}
	release := &ct.Release{
		ID:  "pg-single",
		Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"postgres": 1, "web": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}

	s.maybePromoteSireniaHA()

	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.Env["SINGLETON"], Equals, "false")
	c.Assert(active[0].Release.ID, Not(Equals), release.ID)
	c.Assert(active[0].Processes["postgres"], Equals, 1)
	c.Assert(active[0].Processes["web"], Equals, 1)

	oldForm, err := cc.GetFormation(app.ID, release.ID)
	c.Assert(err, IsNil)
	c.Assert(oldForm.Processes["postgres"], Equals, 0)

	// scale-up waits until the env-flipped primary is running
	s.maybePromoteSireniaHA()
	active, err = cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active[0].Processes["postgres"], Equals, 1)

	s.jobs["pg-new"] = &Job{
		AppID:     app.ID,
		ReleaseID: active[0].Release.ID,
		Type:      "postgres",
		State:     JobStateRunning,
	}
	s.maybePromoteSireniaHA()
	active, err = cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active[0].Processes["postgres"], Equals, 3)
	c.Assert(active[0].Processes["web"], Equals, 2)
}

// Plugin resource instances (isolated mysql-<word>-<digits> apps) set
// SIRENIA_PROCESS but not SINGLETON and are not plugin apps. Scaling them to 3
// started empty singleton peers that took over with no data on primary loss.
func (TestSuite) TestMaybePromoteSireniaHASkipsResourceInstances(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{
		ID:   "mysql-chaparral-39761",
		Name: "mysql-chaparral-39761",
		Meta: map[string]string{"flynn-datastore": "true", "flynn-system-app": "true"},
	}
	release := &ct.Release{
		ID:  "mysql-inst",
		Env: map[string]string{"SIRENIA_PROCESS": "mysql", "FLYNN_MYSQL_ROLE": "primary"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"mysql": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}
	s.jobs["mysql-1"] = &Job{
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "mysql",
		State:     JobStateRunning,
	}

	s.maybePromoteSireniaHA()
	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.ID, Equals, release.ID)
	c.Assert(active[0].Processes["mysql"], Equals, 1)
}

func (TestSuite) TestMaybePromoteSireniaHASkipsRollingDeploy(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{ID: "postgres", Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}}
	oldRel := &ct.Release{
		ID:  "pg-old",
		Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"},
	}
	newRel := &ct.Release{
		ID:  "pg-new",
		Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, oldRel), IsNil)
	c.Assert(cc.CreateRelease(app.ID, newRel), IsNil)
	oldProcs := map[string]int{"postgres": 3, "web": 2}
	newProcs := map[string]int{"postgres": 1, "web": 0}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: oldRel.ID, Processes: oldProcs}), IsNil)
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: newRel.ID, Processes: newProcs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{App: app, Release: oldRel, Processes: oldProcs}))
	s.formations.Add(NewFormation(&ct.ExpandedFormation{App: app, Release: newRel, Processes: newProcs}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}
	s.jobs["pg-new"] = &Job{
		AppID:     app.ID,
		ReleaseID: newRel.ID,
		Type:      "postgres",
		State:     JobStateRunning,
	}

	s.maybePromoteSireniaHA()

	newForm, err := cc.GetFormation(app.ID, newRel.ID)
	c.Assert(err, IsNil)
	c.Assert(newForm.Processes["postgres"], Equals, 1)
	oldForm, err := cc.GetFormation(app.ID, oldRel.ID)
	c.Assert(err, IsNil)
	c.Assert(oldForm.Processes["postgres"], Equals, 3)
}

func (TestSuite) TestMaybePromoteSireniaHARequiresThreeHosts(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{ID: "postgres", Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}}
	release := &ct.Release{
		ID:  "pg-single",
		Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"postgres": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	s.hosts["h1"] = &Host{ID: "h1", Healthy: true}
	s.hosts["h2"] = &Host{ID: "h2", Healthy: true}

	s.maybePromoteSireniaHA()
	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.Env["SINGLETON"], Equals, "true")
}

func (TestSuite) TestMaybePromoteSireniaHARequiresLeader(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{ID: "postgres", Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}}
	release := &ct.Release{
		ID:  "pg-single",
		Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"postgres": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(false), log15.New())
	leader := false
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}

	s.maybePromoteSireniaHA()
	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.Env["SINGLETON"], Equals, "true")
}

// Tenant MongoDB sets SINGLETON=true and is not a plugin app. Promoting it
// on a 3-host cluster flips the env and scales straight to 3, which races
// provision. Growth belongs to the plugin availability lease.
func (TestSuite) TestMaybePromoteSireniaHASkipsMongoResource(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{
		ID:   "mongodb-grove-48291",
		Name: "mongodb-grove-48291",
		Meta: map[string]string{"flynn-datastore": "true", "flynn-system-app": "true"},
	}
	release := &ct.Release{
		ID:  "mongo-inst",
		Env: map[string]string{"SIRENIA_PROCESS": "mongodb", "SINGLETON": "true"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"mongodb": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}
	s.jobs["mongo-1"] = &Job{
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "mongodb",
		State:     JobStateRunning,
	}

	s.maybePromoteSireniaHA()
	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.ID, Equals, release.ID)
	c.Assert(active[0].Release.Env["SINGLETON"], Equals, "true")
	c.Assert(active[0].Processes["mongodb"], Equals, 1)
}

func (TestSuite) TestMaybePromoteSireniaHASkipsPluginApps(c *C) {
	cc := NewFakeControllerClient()
	app := &ct.App{
		ID:   "mongodb",
		Name: "mongodb",
		Meta: map[string]string{"flynn-plugin": "true"},
	}
	release := &ct.Release{
		ID:  "mongo-single",
		Env: map[string]string{"SIRENIA_PROCESS": "mongodb", "SINGLETON": "true"},
	}
	c.Assert(cc.CreateApp(app), IsNil)
	c.Assert(cc.CreateRelease(app.ID, release), IsNil)
	procs := map[string]int{"mongodb": 1, "web": 1}
	c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: release.ID, Processes: procs}), IsNil)

	s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
	leader := true
	s.isLeader = &leader
	s.formations.Add(NewFormation(&ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Processes: procs,
	}))
	for _, id := range []string{"h1", "h2", "h3"} {
		s.hosts[id] = &Host{ID: id, Healthy: true}
	}
	s.jobs["mongo-1"] = &Job{
		AppID:     app.ID,
		ReleaseID: release.ID,
		Type:      "mongodb",
		State:     JobStateRunning,
	}

	s.maybePromoteSireniaHA()
	active, err := cc.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(active, HasLen, 1)
	c.Assert(active[0].Release.ID, Equals, release.ID)
	c.Assert(active[0].Release.Env["SINGLETON"], Equals, "true")
	c.Assert(active[0].Processes["mongodb"], Equals, 1)
}

// NEW-230: only the platform's own database is scaled. The instance of an engine
// that Flynn does not know, and a user's app with the same variables, are not.
func (TestSuite) TestMaybePromoteSireniaHASkipsOtherApps(c *C) {
	for name, meta := range map[string]map[string]string{
		"rabbitmq-grove-48291": {"flynn-datastore": "true", "flynn-system-app": "true"},
		"shop":                 nil,
	} {
		app := &ct.App{ID: name, Name: name, Meta: meta}
		release := &ct.Release{ID: "one", Env: map[string]string{"SIRENIA_PROCESS": "db", "SINGLETON": "true"}}
		ready := &ct.Release{ID: "ready", Env: map[string]string{"SIRENIA_PROCESS": "db", "SINGLETON": "false"}}
		procs := map[string]int{"db": 1}
		for _, rel := range []*ct.Release{release, ready} {
			cc := NewFakeControllerClient()
			c.Assert(cc.CreateApp(app), IsNil)
			c.Assert(cc.CreateRelease(app.ID, rel), IsNil)
			c.Assert(cc.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: rel.ID, Processes: procs}), IsNil)
			s := NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), log15.New())
			leader := true
			s.isLeader = &leader
			for _, id := range []string{"h1", "h2", "h3"} {
				s.hosts[id] = &Host{ID: id, Healthy: true}
			}
			f := NewFormation(&ct.ExpandedFormation{App: app, Release: rel, Processes: procs})
			s.formations.Add(f)
			s.jobs["db-1"] = &Job{ID: "db-1", AppID: app.ID, ReleaseID: rel.ID, Type: "db", State: JobStateRunning, Formation: f}

			s.maybePromoteSireniaHA()
			active, err := cc.FormationListActive()
			c.Assert(err, IsNil)
			c.Assert(active, HasLen, 1)
			c.Check(active[0].Release.ID, Equals, rel.ID, Commentf("%s: another release", name))
			c.Check(active[0].Processes["db"], Equals, 1, Commentf("%s, %s", name, rel.ID))
		}
	}
}
