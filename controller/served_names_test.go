package main

import (
	. "github.com/flynn/go-check"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
)

// tenantAndAdmin returns the client and the account of a tenant, and the client
// of a cluster admin.
func (s *S) tenantAndAdmin(c *C) (tenant controller.Client, account string, admin controller.Client) {
	client := func(kind string, operator bool) (controller.Client, string) {
		name := kind + "-" + random.String(6)
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw-new174-"+kind, operator)
		cl, err := controller.NewClientWithToken(s.srv.URL, s.signUser(c, u.ID, nil))
		c.Assert(err, IsNil)
		return cl, "user:" + u.ID
	}
	tenant, account = client("sn", false)
	admin, _ = client("sa", true)
	return tenant, account, admin
}

// createInstance is a database instance as a plugin makes it, whose job also
// answers on alias.
func (s *S) createInstance(c *C, name, alias string) *ct.App {
	app := s.createTestApp(c, &ct.App{Name: name, Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}})
	s.setInstanceAlias(c, app, alias)
	return app
}

func (s *S) setInstanceAlias(c *C, app *ct.App, alias string) {
	rel := &ct.Release{Env: map[string]string{"FLYNN_TESTDB": app.Name}, Processes: map[string]ct.ProcessType{"db": {Service: app.Name}}}
	if alias != "" {
		rel.Env["FLYNN_TESTDB_SERVICE_ALIAS"] = alias
	}
	rel = s.createTestRelease(c, app.ID, rel)
	c.Assert(s.c.SetAppRelease(app.ID, rel.ID), IsNil)
}

func serviceRelease(app *ct.App, service string) *ct.Release {
	rel := webRelease(service)
	rel.AppID = app.ID
	return rel
}

func httpAndTCP(service string) []*router.Route {
	return []*router.Route{
		(&router.HTTPRoute{Domain: random.String(8) + ".example.com", Service: service}).ToRoute(),
		(&router.TCPRoute{Service: service}).ToRoute(),
	}
}

// NEW-174: after a failover the new primary of a database answers on the name
// of the old one, whose app can be deleted later. No app has the name then, but
// it still is the database's.
func (s *S) TestTenantCannotTakeAServedName(c *C) {
	tenant, account, admin := s.tenantAndAdmin(c)
	for _, engine := range []string{
		"redis",  // Flynn knows the names of its instances.
		"rabbit", // It does not know these.
	} {
		comment := Commentf(engine)
		short := engine + "-" + random.String(8)
		served := short + "-48291"
		instance := s.createInstance(c, engine+"-"+random.String(8)+"-59415", served)

		err := tenant.CreateApp(&ct.App{Name: served})
		c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s: %v", engine, err))
		c.Assert(err, ErrorMatches, ".*database.*")
		c.Assert(err, Not(ErrorMatches), ".*"+instance.Name+".*") // another account's
		free := &ct.App{Name: "free-" + random.String(8)}
		c.Assert(tenant.CreateApp(free), IsNil)
		err = tenant.UpdateApp(&ct.App{ID: free.ID, Name: served})
		c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s: %v", engine, err))

		// The services of an app are "<app>-*", so this one could have the name.
		app := &ct.App{Name: short}
		c.Assert(tenant.CreateApp(app), IsNil, comment)
		for _, service := range []string{served, served + "-web"} {
			for who, client := range map[string]controller.Client{"tenant": tenant, "admin": admin} {
				err = client.CreateRelease(app.ID, serviceRelease(app, service))
				c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s, %s: %v", who, service, err))
			}
			for _, route := range httpAndTCP(service) {
				err = tenant.CreateRoute(app.ID, route)
				c.Assert(hh.IsForbidden(err), Equals, true, Commentf("%s %s: %v", route.Type, service, err))
			}
		}
		// The check of the repo is the one under the lock (NEW-190).
		c.Assert(s.api.releaseRepo.Add(serviceRelease(app, served)), ErrorMatches, ".*belongs to another app.*", comment)
		c.Assert(s.api.routeRepo.AddOwned(httpAndTCP(served)[0], app), Equals, data.ErrRouteServiceTaken, comment)
		// A release from before the check.
		old := serviceRelease(app, short+"-old")
		c.Assert(s.api.releaseRepo.Add(old), IsNil)
		c.Assert(s.hc.db.Exec("UPDATE releases SET processes = $2 WHERE release_id = $1", old.ID, serviceRelease(app, served).Processes), IsNil)
		err = tenant.SetAppRelease(app.ID, old.ID)
		c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s: %v", engine, err))
		// The rest of the app's names are its own.
		c.Assert(tenant.CreateRelease(app.ID, serviceRelease(app, short+"-web")), IsNil, comment)
		for _, route := range httpAndTCP(short + "-api") {
			c.Assert(tenant.CreateRoute(app.ID, route), IsNil, comment)
		}

		// The instance registers what it serves, release after release.
		s.setInstanceAlias(c, instance, served)
		c.Assert(admin.CreateRelease(instance.ID, serviceRelease(instance, served)), IsNil, comment)

		// A cluster admin may use the name, but not register the service: the
		// clients of the database would get the wrong job.
		c.Assert(admin.UpdateApp(&ct.App{ID: free.ID, Name: served}), IsNil, comment)
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", free.ID), IsNil)
		taken := &ct.App{Name: served, OwnerAccount: account}
		c.Assert(admin.CreateApp(taken), IsNil, comment)
		for who, client := range map[string]controller.Client{"tenant": tenant, "admin": admin} {
			err = client.CreateRelease(taken.ID, serviceRelease(taken, served))
			c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s: %v", who, err))
		}
		for _, route := range httpAndTCP(served) {
			err = tenant.CreateRoute(taken.ID, route)
			c.Assert(hh.IsForbidden(err), Equals, true, Commentf("%s: %v", engine, err))
		}
		// The app itself works, and its owner may update it.
		c.Assert(tenant.CreateRelease(taken.ID, serviceRelease(taken, served+"-web")), IsNil, comment)
		c.Assert(tenant.UpdateApp(&ct.App{ID: taken.ID, Name: served, Meta: map[string]string{"note": "mine"}}), IsNil, comment)
		for _, route := range httpAndTCP(served) {
			c.Assert(admin.CreateRoute(taken.ID, route), IsNil, comment)
		}
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", taken.ID), IsNil)

		// Only the current release counts, and only of an instance that exists.
		s.setInstanceAlias(c, instance, "")
		c.Assert(tenant.CreateApp(&ct.App{Name: served}), IsNil, comment)
		gone := served + "9"
		s.setInstanceAlias(c, instance, gone)
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", instance.ID), IsNil)
		c.Assert(tenant.CreateApp(&ct.App{Name: gone}), IsNil, comment)
	}

	// A tenant cannot reserve a name with a variable of the own app.
	mine := &ct.App{Name: "mine-" + random.String(8)}
	c.Assert(tenant.CreateApp(mine), IsNil)
	want := "want-" + random.String(8)
	rel := &ct.Release{AppID: mine.ID, Env: map[string]string{"X_SERVICE_ALIAS": want}}
	c.Assert(tenant.CreateRelease(mine.ID, rel), IsNil)
	c.Assert(tenant.SetAppRelease(mine.ID, rel.ID), IsNil)
	c.Assert(tenant.CreateApp(&ct.App{Name: want}), IsNil)
	other := &ct.App{Name: "other-" + random.String(8)}
	c.Assert(tenant.CreateApp(other), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE releases SET env = jsonb_build_object('X_SERVICE_ALIAS', $2::text) WHERE release_id = $1", rel.ID, other.Name+"-web"), IsNil)
	c.Assert(tenant.CreateRelease(other.ID, serviceRelease(other, other.Name+"-web")), IsNil)
	// Nor does another variable of an instance reserve its value.
	instance := s.createInstance(c, "rabbit-"+random.String(8)+"-59415", "")
	c.Assert(tenant.CreateApp(&ct.App{Name: instance.Name + "x"}), IsNil)
	plain := "plain-" + random.String(8)
	rel = s.createTestRelease(c, instance.ID, &ct.Release{Env: map[string]string{"FLYNN_TESTDB_LEADER": plain}, Processes: map[string]ct.ProcessType{"db": {Service: instance.Name}}})
	c.Assert(s.c.SetAppRelease(instance.ID, rel.ID), IsNil)
	c.Assert(tenant.CreateApp(&ct.App{Name: plain}), IsNil)
}

// An instance registers more than its own name: a Redis primary that came back
// as a follower is "<app>-follower" in discoverd. The plugin sends the password
// of the instance there.
func (s *S) TestTenantCannotTakeANameOfAnInstance(c *C) {
	tenant, _, admin := s.tenantAndAdmin(c)
	instance := s.createInstance(c, "redis-"+random.String(8)+"-59415", "")
	follower := instance.Name + "-follower"
	err := tenant.CreateApp(&ct.App{Name: follower})
	c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%v", err))
	free := &ct.App{Name: "free-" + random.String(8)}
	c.Assert(tenant.CreateApp(free), IsNil)
	err = tenant.UpdateApp(&ct.App{ID: free.ID, Name: follower})
	c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%v", err))
	c.Assert(admin.CreateApp(&ct.App{Name: follower}), IsNil)
	// The name of the instance is taken as before.
	c.Assert(hh.IsObjectExistsError(tenant.CreateApp(&ct.App{Name: instance.Name})), Equals, true)

	// A database that all apps share, a plugin and an app of the user are no
	// instances.
	for name, meta := range map[string]map[string]string{
		"mongodb":                            {"flynn-system-app": "true", "flynn-datastore": "true"},
		"pl-" + random.String(8) + "-plugin": {"flynn-system-app": "true", "flynn-datastore": "true", "flynn-plugin": "true"},
		"us-" + random.String(8):             nil,
	} {
		if _, err := s.c.GetApp(name); err != nil {
			s.createTestApp(c, &ct.App{Name: name, Meta: meta})
		}
		c.Assert(tenant.CreateApp(&ct.App{Name: name + "-" + random.String(8)}), IsNil, Commentf(name))
	}
}

// No release of a user app may declare a platform service (CORE-17), so a route
// to one never leads to the app itself. An instance whose app is gone, or that
// a tenant's app is a prefix of, needs no owner for that.
func (s *S) TestTenantRouteToAPlatformServiceName(c *C) {
	tenant, _, admin := s.tenantAndAdmin(c)
	engine := &ct.App{Name: "redis-" + random.String(8)}
	other := &ct.App{Name: "cache" + random.String(8)}
	for app, service := range map[*ct.App]string{engine: engine.Name + "-48291", other: other.Name + "-" + random.UUID()} {
		c.Assert(tenant.CreateApp(app), IsNil)
		for _, route := range httpAndTCP(service) {
			err := tenant.CreateRoute(app.ID, route)
			c.Assert(hh.IsForbidden(err), Equals, true, Commentf("%s %s: %v", route.Type, service, err))
			c.Assert(admin.CreateRoute(app.ID, route), IsNil)
		}
	}
}

// A route that a cluster admin made to a database (flynn addons:expose) stays there when
// the app that has it gets another name, also when the database serves the name for a
// deleted instance.
func (s *S) TestRenameKeepsARouteToADatabase(c *C) {
	tenant, _, admin := s.tenantAndAdmin(c)
	app := &ct.App{Name: "rk-" + random.String(8)}
	c.Assert(tenant.CreateApp(app), IsNil)
	s.createInstance(c, app.Name+"-48291", "")
	s.createInstance(c, "rabbit-"+random.String(8)+"-59415", app.Name+"-48292")
	want := map[string]string{app.Name + "-48291": app.Name + "-48291", app.Name + "-48292": app.Name + "-48292", app.Name + "-web": app.Name + "x-web"}
	routes := map[string]*router.Route{}
	for service := range want {
		routes[service] = httpAndTCP(service)[0]
		c.Assert(admin.CreateRoute(app.ID, routes[service]), IsNil)
	}
	c.Assert(tenant.UpdateApp(&ct.App{ID: app.ID, Name: app.Name + "x"}), IsNil)
	for service, to := range want {
		got, err := s.c.GetRoute(app.ID, routes[service].FormattedID())
		c.Assert(err, IsNil)
		c.Assert(got.Service, Equals, to)
	}
}

// The new name can be the start of a service that the app has already. That service is still
// its own, and moves too.
func (s *S) TestRenameToTheNameOfAnOwnService(c *C) {
	tenant, _, _ := s.tenantAndAdmin(c)
	app := &ct.App{Name: "ro-" + random.String(8)}
	c.Assert(tenant.CreateApp(app), IsNil)
	route := httpAndTCP(app.Name + "-db-web")[0]
	c.Assert(tenant.CreateRoute(app.ID, route), IsNil)
	c.Assert(tenant.UpdateApp(&ct.App{ID: app.ID, Name: app.Name + "-db"}), IsNil)
	got, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.Service, Equals, app.Name+"-db-db-web")
}

// The app that a service belongs to by its name can go away again, and the job that was
// left on the service then answers for the next owner of that name (NEW-246).
func (s *S) TestRenameLeavesNoJobOnTheNameOfAnotherApp(c *C) {
	tenant, _, _ := s.tenantAndAdmin(c)
	app := &ct.App{Name: "rj-" + random.String(8)}
	c.Assert(tenant.CreateApp(app), IsNil)
	r := s.createTestRelease(c, app.ID, serviceRelease(app, app.Name+"-api-web"))
	c.Assert(tenant.SetAppRelease(app.ID, r.ID), IsNil)
	for _, name := range []string{app.Name + "-api", app.Name + "-api-web"} {
		c.Assert(tenant.CreateApp(&ct.App{Name: name}), IsNil)
		err := tenant.UpdateApp(&ct.App{ID: app.ID, Name: app.Name + "x"})
		c.Assert(err, ErrorMatches, `.*cannot change from .* its release declares the services ".*-api-web".*`)
	}
}

// The routes of an app move to its new name, and may not end at a service of
// somebody else.
func (s *S) TestRenameDoesNotMoveARouteToAForeignService(c *C) {
	tenant, _, _ := s.tenantAndAdmin(c)
	owner := "rr-" + random.String(8)
	s.createTestApp(c, &ct.App{Name: owner + "-admin"})
	s.createInstance(c, "rabbit-"+random.String(8)+"-59415", owner+"-served")
	plugin := s.createTestApp(c, &ct.App{Name: owner + "x-plugin", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}})
	rel := s.createTestRelease(c, plugin.ID, webRelease(owner+"-pluginsvc"))
	c.Assert(s.c.SetAppRelease(plugin.ID, rel.ID), IsNil)
	// An app with a shorter name has no claim to the services of a longer one.
	short := s.createTestApp(c, &ct.App{Name: "rs-" + random.String(8)})
	longer := &ct.App{Name: "rl-" + random.String(8)}
	c.Assert(tenant.CreateApp(longer), IsNil)
	c.Assert(tenant.CreateRoute(longer.ID, httpAndTCP(longer.Name + "-web")[0]), IsNil)
	c.Assert(tenant.UpdateApp(&ct.App{ID: longer.ID, Name: short.Name + "-more"}), IsNil)
	for suffix, to := range map[string]string{
		"admin-web": owner, "served": owner, "pluginsvc": owner,
		"48291": "redis-" + random.String(8), // the shape of an instance
	} {
		for _, kind := range []int{0, 1} {
			app := &ct.App{Name: "rf-" + random.String(8)}
			c.Assert(tenant.CreateApp(app), IsNil)
			route := httpAndTCP(app.Name + "-" + suffix)[kind]
			c.Assert(tenant.CreateRoute(app.ID, route), IsNil)
			err := tenant.UpdateApp(&ct.App{ID: app.ID, Name: to})
			c.Assert(hh.IsValidationError(err), Equals, true, Commentf("%s: %v", suffix, err))
			c.Assert(err, ErrorMatches, ".*"+to+"-"+suffix+".*")
			got, err := s.c.GetRoute(app.ID, route.FormattedID())
			c.Assert(err, IsNil)
			c.Assert(got.Service, Equals, app.Name+"-"+suffix)
			// Without the route nothing is in the way.
			c.Assert(tenant.DeleteRoute(app.ID, route.FormattedID()), IsNil)
			c.Assert(tenant.UpdateApp(&ct.App{ID: app.ID, Name: to}), IsNil, Commentf(suffix))
			c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
		}
	}
}
