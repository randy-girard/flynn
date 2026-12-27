package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/api"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/context"
)

func engineApp(name string) *ct.App {
	return &ct.App{Name: name, Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}}
}

// NEW-190: the app frobdb-harbor may use every service name that starts with
// frobdb-harbor-, also that of an engine instance that does not exist yet. The
// name of an app of the system and a service of a tenant are never the same,
// whichever comes first.
func (s *S) TestSystemAppCannotGetATenantsServiceName(c *C) {
	tag := "n190-" + random.String(6)
	tenant := s.createTestApp(c, &ct.App{Name: tag})
	name := func(n string) string { return tag + "-" + n }
	release := func(app *ct.App, proc ct.ProcessType) (*ct.Release, error) {
		r := &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{"web": {}, "db": proc}}
		return r, s.c.CreateRelease(app.ID, r)
	}
	port := func(service string) ct.ProcessType {
		return ct.ProcessType{Ports: []ct.Port{{Port: 7654, Proto: "tcp", Service: &host.Service{Name: service}}}}
	}

	// The service first. It counts in every release that can still run, not only
	// in the current one.
	first, err := release(tenant, port(name("48291")))
	c.Assert(err, IsNil)
	_, err = release(tenant, ct.ProcessType{Service: name("48292-api")})
	c.Assert(err, IsNil)
	last, err := release(tenant, ct.ProcessType{Service: name("web")})
	c.Assert(err, IsNil)
	c.Assert(s.c.SetAppRelease(tenant.ID, last.ID), IsNil)
	// The message is for the tenant that asked for the add-on too.
	refused := func(name string) string {
		return fmt.Sprintf(`.*name "%s" is in use as a service name of another app`, name)
	}
	c.Assert(s.c.CreateApp(engineApp(name("48291"))), ErrorMatches, refused(name("48291")))
	c.Assert(s.c.CreateApp(engineApp(name("48292"))), ErrorMatches, refused(name("48292")))
	_, err = s.c.GetApp(name("48291"))
	c.Assert(err, NotNil)

	// Another name is free, also one that only starts the same.
	free := engineApp(name("4829"))
	c.Assert(s.c.CreateApp(free), IsNil)
	c.Assert(s.c.UpdateApp(&ct.App{ID: free.ID, Name: name("48291")}), ErrorMatches, refused(name("48291")))
	c.Assert(s.c.UpdateApp(&ct.App{ID: free.ID, Name: name("48293")}), IsNil)

	// An app gets the marks of the system later.
	late := s.createTestApp(c, &ct.App{Name: name("48292")})
	c.Assert(s.c.UpdateApp(&ct.App{ID: late.ID, Meta: map[string]string{"note": "x"}}), IsNil)
	c.Assert(s.c.UpdateAppMeta(&ct.App{ID: late.ID, Meta: map[string]string{"flynn-system-app": "true"}}), ErrorMatches, refused(name("48292")))

	// The app first.
	_, err = release(tenant, port(name("48293")))
	c.Assert(err, ErrorMatches, ".*belongs to another app.*")

	// The release or the app of the tenant is gone.
	c.Assert(s.hc.db.Exec("UPDATE releases SET deleted_at = now() WHERE release_id = $1", first.ID), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48291"))), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id IN ($1, $2)", tenant.ID, late.ID), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48292"))), IsNil)

	// A system app may declare what it wants.
	system := s.createTestApp(c, engineApp(tag+"s"))
	_, err = release(system, port(tag+"s-48291"))
	c.Assert(err, IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"s-48291")), IsNil)
	// So does an instance that serves the name of the one it replaced.
	_, err = release(system, port(tag+"s-48291"))
	c.Assert(err, IsNil)
}

// A route leads to a service just as well. Without the check a tenant could have a
// route from the internet to the next instance of an engine.
func (s *S) TestSystemAppCannotGetATenantsRoute(c *C) {
	tag := "n190t-" + random.String(6)
	tenant := s.createTestApp(c, &ct.App{Name: tag})
	scoped := s.scopedClient(c, tenant)
	name := func(n string) string { return tag + "-" + n }

	first := httpRoute(name("48291"))
	c.Assert(scoped.CreateRoute(tenant.ID, first), IsNil)
	c.Assert(scoped.CreateRoute(tenant.ID, tcpRoute(name("48292-api"))), IsNil)
	moved := httpRoute(name("web"))
	c.Assert(scoped.CreateRoute(tenant.ID, moved), IsNil)
	moved.Service = name("48293")
	c.Assert(scoped.UpdateRoute(tenant.ID, moved.FormattedID(), moved), IsNil)

	refused := func(name string) string {
		return fmt.Sprintf(`.*name "%s" is in use by a route of another app`, name)
	}
	for _, n := range []string{"48291", "48292", "48293"} {
		c.Assert(s.c.CreateApp(engineApp(name(n))), ErrorMatches, refused(name(n)))
	}
	free := engineApp(name("4829"))
	c.Assert(s.c.CreateApp(free), IsNil)
	c.Assert(s.c.UpdateApp(&ct.App{ID: free.ID, Name: name("48291")}), ErrorMatches, refused(name("48291")))
	late := s.createTestApp(c, &ct.App{Name: name("48292")})
	c.Assert(s.c.UpdateAppMeta(&ct.App{ID: late.ID, Meta: map[string]string{"flynn-system-app": "true"}}), ErrorMatches, refused(name("48292")))

	// Its own route does not count.
	own := s.createTestApp(c, &ct.App{Name: name("own")})
	c.Assert(s.scopedClient(c, own).CreateRoute(own.ID, httpRoute(name("own-web"))), IsNil)
	c.Assert(s.c.UpdateAppMeta(&ct.App{ID: own.ID, Meta: map[string]string{"flynn-system-app": "true"}}), IsNil)

	// The route is gone, or leads to something else.
	c.Assert(scoped.DeleteRoute(tenant.ID, first.FormattedID()), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48291"))), IsNil)
	moved.Service = name("web")
	c.Assert(scoped.UpdateRoute(tenant.ID, moved.FormattedID(), moved), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48293"))), IsNil)

	// The app first.
	c.Assert(httphelper.IsForbidden(scoped.CreateRoute(tenant.ID, httpRoute(name("48291")))), Equals, true)
	moved.Service = name("48293")
	c.Assert(httphelper.IsForbidden(scoped.UpdateRoute(tenant.ID, moved.FormattedID(), moved)), Equals, true)

	// A cluster admin may lead a route of the tenant to an instance: that is
	// flynn addons:expose. A route of a system app may lead anywhere.
	exposed := tcpRoute(name("48291"))
	c.Assert(s.c.CreateRoute(tenant.ID, exposed), IsNil)
	exposed.Leader = true
	c.Assert(s.c.UpdateRoute(tenant.ID, exposed.FormattedID(), exposed), IsNil)
	system := s.createTestApp(c, engineApp(tag+"s"))
	c.Assert(s.c.CreateRoute(system.ID, tcpRoute(tag+"s-48291")), IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"s-48291")), IsNil)
}

// noJobs is the controller without a scheduler: nothing has to stop.
type noJobs struct{ controller.Client }

func (noJobs) ScaleAppRelease(string, string, ct.ScaleOptions) error { return nil }
func (noJobs) JobList(string) ([]*ct.Job, error)                     { return nil, nil }

// After flynn addons:expose a route of the tenant's app leads to the engine. An
// upgrade and a switchover give the name of the engine to another one, and their undo
// gives it back (NEW-199). In between nobody has the name, and no tenant gets it.
func (s *S) TestAnExposedEngineKeepsItsNameInASwitch(c *C) {
	broken := errors.New("broken")
	tenantClient, account, _ := s.tenantAndAdmin(c)
	for _, tc := range []struct {
		what            string
		prepare, verify error
	}{
		{"switch", nil, nil},
		{"undo between the renames", broken, nil},
		{"undo after the last step", nil, broken},
	} {
		comment := Commentf(tc.what)
		tag := "n199-" + random.String(6)
		// With this name its services can be called like the engines.
		tenant := s.createTestApp(c, &ct.App{Name: tag + "-harbor"})
		scoped := s.scopedClient(c, tenant)
		shop := s.createTestApp(c, &ct.App{Name: tag + "shop"})
		engine := func(n string) *ct.App {
			app := s.createTestApp(c, engineApp(tenant.Name+"-"+n))
			r := &ct.Release{ArtifactIDs: []string{s.createTestArtifact(c, &ct.Artifact{}).ID}, Env: map[string]string{"NAME": app.Name}, Processes: map[string]ct.ProcessType{"redis": {Service: app.Name}}}
			c.Assert(s.c.CreateRelease(app.ID, r), IsNil)
			c.Assert(s.c.SetAppRelease(app.ID, r.ID), IsNil)
			return app
		}
		current, next := engine("48291"), engine("59302")
		name, temp := current.Name, next.Name
		for _, app := range []*ct.App{tenant, shop} {
			c.Assert(s.c.CreateRoute(app.ID, tcpRoute(name)), IsNil)
			c.Assert(s.c.CreateRoute(app.ID, httpRoute(name)), IsNil)
		}
		tenantGetsNothing := func() {
			for _, service := range []string{name, name + "-web"} {
				c.Check(httphelper.IsForbidden(scoped.CreateRoute(tenant.ID, httpRoute(service))), Equals, true, comment)
				c.Check(httphelper.IsForbidden(scoped.CreateRoute(tenant.ID, tcpRoute(service))), Equals, true, comment)
				c.Check(s.c.CreateRelease(tenant.ID, serviceRelease(tenant, service)), ErrorMatches, ".*belongs to another app.*", comment)
				c.Check(s.api.releaseRepo.Add(serviceRelease(tenant, service)), ErrorMatches, ".*belongs to another app.*", comment)
			}
		}
		named := func(app *ct.App, want string) {
			got, err := s.c.GetApp(app.ID)
			c.Assert(err, IsNil)
			c.Assert(got.Name, Equals, want, comment)
		}
		adoption := pluginkit.Adoption{ProcessName: "redis", DefaultScale: ct.ScaleOptions{Processes: map[string]int{"redis": 1}}}
		adoption.Prepare = func(*ct.Release, pluginkit.Identity) error {
			_, err := s.c.GetApp(name)
			c.Check(err, Equals, controller.ErrNotFound)
			tenantGetsNothing()
			// An app with this name would stop the switch and its undo.
			c.Check(tenantClient.CreateApp(&ct.App{Name: name}), ErrorMatches, ".*name.*database.*", comment)
			free := &ct.App{Name: "free-" + random.String(8), OwnerAccount: account}
			c.Check(tenantClient.CreateApp(free), IsNil)
			c.Check(tenantClient.UpdateApp(&ct.App{ID: free.ID, Name: name}), ErrorMatches, ".*name.*database.*", comment)
			return tc.prepare
		}
		adoption.Verify = func(pluginkit.Identity) error { return tc.verify }
		adopt := func() (string, error) {
			retired, _, err := adoption.Adopt(noJobs{s.c}, pluginkit.Identity{App: name}, pluginkit.Identity{App: temp})
			return retired, err
		}

		if tc.prepare != nil || tc.verify != nil {
			_, err := adopt()
			c.Assert(errors.Is(err, broken), Equals, true, Commentf("%s: %v", tc.what, err))
			c.Assert(err, Not(ErrorMatches), "(?s).*undo failed.*", comment)
			named(current, name)
			named(next, temp)
			tenantGetsNothing()
			tc.prepare, tc.verify = nil, nil
		}
		// The next one works, and so does the one after it.
		var all []*ct.App
		for range 2 {
			retired, err := adopt()
			c.Assert(err, IsNil, comment)
			named(current, retired)
			named(next, name)
			tenantGetsNothing()
			all = append(all, current)
			current, next = next, engine("6"+random.String(4))
			temp = next.Name
		}

		// A new instance does not get the name while a route leads there: it can be
		// another tenant's. That does not depend on the old ones that are still there.
		remove := func(app *ct.App) {
			c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
		}
		remove(current)
		c.Assert(s.c.CreateApp(engineApp(name)), ErrorMatches, ".*in use by a route of another app.*", comment)
		tenantGetsNothing()
		// When all of them are gone, the name is free.
		for _, app := range all {
			remove(app)
		}
		c.Assert(s.c.CreateApp(engineApp(name)), ErrorMatches, ".*in use by a route of another app.*", comment)
		c.Assert(s.c.UpdateApp(&ct.App{ID: next.ID, Name: name}), ErrorMatches, ".*in use by a route of another app.*", comment)
		c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(name)), IsNil, comment)
	}
}

// Only the names that an app had as one of the system are kept for it.
func (s *S) TestOnlySystemAppsKeepTheNamesTheyHad(c *C) {
	tag := "n199k-" + random.String(6)
	tenant := s.createTestApp(c, &ct.App{Name: tag})
	scoped := s.scopedClient(c, tenant)
	name := func(n string) string { return tag + "-" + n }
	rename := func(app *ct.App, n string) error { return s.c.UpdateApp(&ct.App{ID: app.ID, Name: name(n)}) }
	mark := func(app *ct.App, system bool) {
		meta := map[string]string{"note": "x"}
		if system {
			meta["flynn-system-app"] = "true"
		}
		c.Assert(s.c.UpdateAppMeta(&ct.App{ID: app.ID, Meta: meta}), IsNil)
	}
	const refused = ".*in use by a route of another app.*"

	// An app that was no longer of the system for a while.
	engine := s.createTestApp(c, engineApp(name("1")))
	c.Assert(rename(engine, "2"), IsNil)
	c.Assert(httphelper.IsForbidden(scoped.CreateRoute(tenant.ID, httpRoute(name("1")))), Equals, true)
	mark(engine, false)
	c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(name("1"))), IsNil)
	mark(engine, true)
	c.Assert(rename(engine, "1"), ErrorMatches, refused)

	// An app that had the name before it was of the system.
	late := s.createTestApp(c, &ct.App{Name: name("3")})
	c.Assert(rename(late, "4"), IsNil)
	c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(name("3"))), IsNil)
	mark(late, true)
	c.Assert(rename(late, "3"), ErrorMatches, refused)

	// An app of a tenant that got the name meanwhile, and then the mark.
	other := s.createTestApp(c, engineApp(name("7")))
	c.Assert(rename(other, "8"), IsNil)
	c.Assert(s.c.CreateRoute(tenant.ID, httpRoute(name("7"))), IsNil)
	marked := s.createTestApp(c, &ct.App{Name: name("7")})
	c.Assert(s.c.UpdateAppMeta(&ct.App{ID: marked.ID, Meta: map[string]string{"flynn-system-app": "true"}}), ErrorMatches, refused)

	// Both at once.
	both := s.createTestApp(c, &ct.App{Name: name("5")})
	c.Assert(s.c.UpdateApp(&ct.App{ID: both.ID, Name: name("6"), Meta: map[string]string{"flynn-system-app": "true"}}), IsNil)
	c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(name("5"))), IsNil)
	c.Assert(rename(both, "5"), ErrorMatches, refused)
}

// Of the routes and of the apps that own a service only those count that exist.
func (s *S) TestOnlyRoutesAndAppsThatExistCount(c *C) {
	tag := "n190e-" + random.String(6)
	tenant := s.createTestApp(c, &ct.App{Name: tag})
	scoped := s.scopedClient(c, tenant)
	const refused = ".*in use by a route of another app.*"

	gone := tcpRoute(tag + "-1")
	c.Assert(scoped.CreateRoute(tenant.ID, gone), IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"-1")), ErrorMatches, refused)
	c.Assert(scoped.DeleteRoute(tenant.ID, gone.FormattedID()), IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"-1")), IsNil)

	// An app with a longer name owns the service as long as it exists.
	c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(tag+"-2-web")), IsNil)
	longer := s.createTestApp(c, &ct.App{Name: tag + "-2-web"})
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", longer.ID), IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"-2")), ErrorMatches, refused)

	// The name of this one only starts the same.
	c.Assert(scoped.CreateRoute(tenant.ID, httpRoute(tag+"-3-webhook")), IsNil)
	s.createTestApp(c, &ct.App{Name: tag + "-3-web"})
	c.Assert(s.c.CreateApp(engineApp(tag+"-3")), ErrorMatches, refused)
}

// The routes of a tenant to its own services work as before, also when its app has
// the name of an instance and instances have names that are almost the same.
func (s *S) TestTenantKeepsRoutesToItsOwnServices(c *C) {
	tag := "n190o-" + random.String(6)
	for _, tenantName := range []string{tag + "-harbor-48291", tag} {
		app := s.createTestApp(c, &ct.App{Name: tenantName})
		scoped := s.scopedClient(c, app)
		web, db := httpRoute(app.Name+"-web"), tcpRoute(app.Name+"-db")
		check := func() {
			for _, r := range []*router.Route{web, db} {
				if r.ID == "" {
					c.Assert(scoped.CreateRoute(app.ID, r), IsNil)
				}
				r.Leader = !r.Leader
				c.Assert(scoped.UpdateRoute(app.ID, r.FormattedID(), r), IsNil)
			}
			c.Assert(scoped.CreateRoute(app.ID, httpRoute(app.Name+"-admin-web")), IsNil)
		}
		check()
		if tenantName != tag {
			for _, n := range []string{"-harbor-48292", "-harbor-4829", "-harbor"} {
				c.Assert(s.c.CreateApp(engineApp(tag+n)), IsNil, Commentf("%s", n))
			}
		}
		check()
	}
}

// The app with the longest name owns a service. An app with a shorter one that could
// have it too changes nothing.
func (s *S) TestTheLongestAppNameOwnsAService(c *C) {
	shop := s.createTestApp(c, &ct.App{Name: "n190s-" + random.String(6)})
	service := shop.Name + "-admin-web"
	release := func(app *ct.App) *ct.Release {
		return &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{"web": {Service: service}}}
	}
	// A release from before the more specific app.
	old := release(shop)
	c.Assert(s.c.CreateRelease(shop.ID, old), IsNil)
	c.Assert(s.c.SetAppRelease(shop.ID, old.ID), IsNil)
	admin := s.createTestApp(c, &ct.App{Name: shop.Name + "-admin"})
	c.Assert(s.c.SetAppRelease(shop.ID, old.ID), ErrorMatches, ".*belongs to another app.*")
	own := release(admin)
	c.Assert(s.c.CreateRelease(admin.ID, own), IsNil)
	c.Assert(s.c.SetAppRelease(admin.ID, own.ID), IsNil)
	c.Assert(s.api.releaseRepo.Add(release(admin)), IsNil)
	c.Assert(s.scopedClient(c, admin).CreateRoute(admin.ID, httpRoute(service)), IsNil)

	c.Assert(s.c.CreateRelease(shop.ID, release(shop)), ErrorMatches, ".*belongs to another app.*")
	c.Assert(s.api.releaseRepo.Add(release(shop)), ErrorMatches, ".*belongs to another app.*")
	c.Assert(httphelper.IsForbidden(s.scopedClient(c, shop).CreateRoute(shop.ID, httpRoute(service))), Equals, true)
}

// A rename moves the routes to the new name, where an instance may be.
func (s *S) TestRenameLeadsNoRouteToAnotherApp(c *C) {
	tag := "n190m-" + random.String(6)
	app := s.createTestApp(c, &ct.App{Name: tag + "a"})
	scoped := s.scopedClient(c, app)
	route := httpRoute(tag + "a-48291")
	c.Assert(scoped.CreateRoute(app.ID, route), IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"b-48291")), IsNil)

	c.Assert(s.c.UpdateApp(&ct.App{ID: app.ID, Name: tag + "b"}), ErrorMatches, `.*"`+tag+`b-48291" belongs to another app.*`)
	got, err := s.c.GetApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(got.Name, Equals, tag+"a")
	route.Service = tag + "a-web"
	c.Assert(scoped.UpdateRoute(app.ID, route.FormattedID(), route), IsNil)
	c.Assert(s.c.UpdateApp(&ct.App{ID: app.ID, Name: tag + "b"}), IsNil)
	got2, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got2.Service, Equals, tag+"b-web")
}

// The route that a new app gets by itself leads to <app>-web.
func (s *S) TestIncludedRouteLeadsToNoOtherApp(c *C) {
	client, done := s.includedRouteClient(c, "n190.localflynn.com")
	defer done()
	tag := "n190i-" + random.String(6)
	c.Assert(s.c.CreateApp(engineApp(tag+"-web")), IsNil)
	app := &ct.App{Name: tag}
	c.Assert(client.CreateApp(app), IsNil)
	routes, err := client.AppRouteList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(routes, HasLen, 0)

	other := &ct.App{Name: tag + "o"}
	c.Assert(client.CreateApp(other), IsNil)
	routes, err = client.AppRouteList(other.ID)
	c.Assert(err, IsNil)
	c.Assert(routes, HasLen, 1)
	c.Assert(s.c.CreateApp(engineApp(tag+"o-web")), ErrorMatches, ".*in use by a route of another app")
}

// What a release of a tenant declares is looked at while all others wait, so it has
// limits (NEW-190). A release that exists goes on working, whatever it declares.
func (s *S) TestServiceNameLimits(c *C) {
	// The longest name an app can have.
	app := s.createTestApp(c, &ct.App{Name: "n190x-" + random.String(6) + strings.Repeat("-a", 44)})
	c.Assert(app.Name, HasLen, 100)
	release := func(app *ct.App, services ...string) *ct.Release {
		r := &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{}}
		for i, service := range services {
			r.Processes[fmt.Sprintf("p%d", i)] = ct.ProcessType{Service: service}
		}
		return r
	}
	names := func(app *ct.App, n int) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("%s-%d", app.Name, i))
		}
		return out
	}
	tooLong, longest := app.Name+"-"+strings.Repeat("b", 64), app.Name+"-"+strings.Repeat("b", 63)
	const wantLong, wantMany = `.*may have at most 63 characters after ".*-", and .*`, ".*a release can declare at most 500 services, this one has 501.*"

	for _, ok := range []*ct.Release{release(app, app.Name+"-web"), release(app, longest), release(app, names(app, 500)...)} {
		c.Assert(s.c.CreateRelease(app.ID, ok), IsNil)
		c.Assert(s.c.SetAppRelease(app.ID, ok.ID), IsNil)
	}
	for want, services := range map[string][]string{wantLong: {app.Name + "-web", tooLong}, wantMany: names(app, 501)} {
		err := s.c.CreateRelease(app.ID, release(app, services...))
		c.Assert(err, ErrorMatches, want)
		c.Assert(httphelper.IsValidationError(err), Equals, true)
		c.Assert(len(err.Error()) < 400, Equals, true, Commentf("%s", err))
		// Every other way to a new release has them too.
		c.Assert(s.api.releaseRepo.Add(release(app, services...)), ErrorMatches, want)
		_, err = (&grpcAPI{controllerAPI: s.api}).CreateRelease(context.Background(), &api.CreateReleaseRequest{
			Parent: "apps/" + app.ID, Release: api.NewRelease(release(app, services...)),
		})
		c.Assert(err, ErrorMatches, "(?s)"+want)
	}

	// A release from before: go back to it, scale it, deploy it.
	old := release(app, append(names(app, 600), tooLong, app.Name+strings.Repeat("-a", 1000))...)
	old.ID = random.UUID()
	c.Assert(s.hc.db.Exec("INSERT INTO releases (release_id, app_id, processes) VALUES ($1, $2, $3)", old.ID, app.ID, old.Processes), IsNil)
	c.Assert(s.hc.db.Exec("INSERT INTO release_artifacts (release_id, artifact_id, index) VALUES ($1, $2, 0)", old.ID, s.createTestArtifact(c, &ct.Artifact{}).ID), IsNil)
	c.Assert(s.c.SetAppRelease(app.ID, old.ID), IsNil)
	c.Assert(s.c.PutFormation(&ct.Formation{AppID: app.ID, ReleaseID: old.ID, Processes: map[string]int{"p0": 1}}), IsNil)
	_, err := s.c.CreateDeployment(app.ID, old.ID)
	c.Assert(err, IsNil)

	// An app of the system declares what it wants.
	system := s.createTestApp(c, engineApp("n190x-"+random.String(6)))
	c.Assert(s.c.CreateRelease(system.ID, release(system, append(names(system, 501), system.Name+"-"+strings.Repeat("b", 64))...)), IsNil)
}

// The body of a new release has a limit, far above what a process can start with.
func (s *S) TestReleaseBodyLimit(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "n190y-" + random.String(6)})
	release := func(size int) *ct.Release {
		return &ct.Release{AppID: app.ID, Env: map[string]string{"A": strings.Repeat("a", size)}}
	}
	c.Assert(s.c.CreateRelease(app.ID, release(4<<20)), IsNil)
	err := s.c.CreateRelease(app.ID, release(16<<20))
	c.Assert(err, ErrorMatches, ".*a release can have at most 16 MiB.*")
	c.Assert(httphelper.IsValidationError(err), Equals, true)
}

func httpRoute(service string) *router.Route {
	return (&router.HTTPRoute{Domain: random.String(10) + ".example.com", Service: service}).ToRoute()
}

func tcpRoute(service string) *router.Route {
	return (&router.TCPRoute{Service: service}).ToRoute()
}

// Both requests are in the database before one of them commits. The second one
// must wait for the first and see it. Whichever has the lock of the names first is
// allowed: a route that overtakes the app refuses the app (NEW-242). So the second one
// starts when the first one is in its commit, and only its own lock says that.
func (s *S) TestAppAndTenantsServiceAtTheSameTime(c *C) {
	// Each of them wrote an event. It waits in its commit, after all it did, while the
	// test holds the lock.
	const gateLock = 190190
	c.Assert(s.hc.db.Exec(fmt.Sprintf(`CREATE FUNCTION n190_gate() RETURNS TRIGGER AS $$ BEGIN PERFORM pg_advisory_xact_lock_shared(%d); RETURN NULL; END $$ LANGUAGE plpgsql`, gateLock)), IsNil)
	defer s.hc.db.Exec("DROP FUNCTION n190_gate() CASCADE")
	c.Assert(s.hc.db.Exec(`CREATE CONSTRAINT TRIGGER n190_gate AFTER INSERT ON events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.object_type IN ('app', 'release', 'route')) EXECUTE PROCEDURE n190_gate()`), IsNil)
	// The gate is no connection of the pool, which the requests need.
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest")
	c.Assert(err, IsNil)
	conn, err := pgx.Connect(cfg)
	c.Assert(err, IsNil)
	defer conn.Close()
	type request struct {
		do func(tenant *ct.App, service string) error
		// first is what a new instance hears when this request was first, and
		// last what this request hears when it was not.
		first, last string
		tenants     bool // the new app is of another tenant, not of the system (NEW-246)
	}
	const isRoute, notOwned = ".*in use by a route.*", ".*route service must belong to this app.*"
	requests := map[string]request{
		"release": {func(tenant *ct.App, service string) error {
			return s.c.CreateRelease(tenant.ID, &ct.Release{AppID: tenant.ID, Processes: map[string]ct.ProcessType{"db": {Service: service}}})
		}, ".*in use as a service name.*", ".*belongs to another app.*", false},
		"release and an app of a tenant": {func(tenant *ct.App, service string) error {
			return s.c.CreateRelease(tenant.ID, serviceRelease(tenant, service))
		}, ".*in use as a service name.*", ".*belongs to another app.*", true},
		"two new apps": {func(tenant *ct.App, service string) error {
			return s.c.CreateApp(&ct.App{Name: strings.TrimSuffix(service, "-web")})
		}, ".*in use as a service name.*", "", true},
		"http route and an app of a tenant": {func(tenant *ct.App, service string) error {
			return s.scopedClient(c, tenant).CreateRoute(tenant.ID, httpRoute(service))
		}, "", notOwned, true},
		"tcp route and an app of a tenant": {func(tenant *ct.App, service string) error {
			return s.scopedClient(c, tenant).CreateRoute(tenant.ID, tcpRoute(service))
		}, "", notOwned, true},
		"http route": {func(tenant *ct.App, service string) error {
			return s.scopedClient(c, tenant).CreateRoute(tenant.ID, httpRoute(service))
		}, isRoute, notOwned, false},
		"tcp route": {func(tenant *ct.App, service string) error {
			return s.scopedClient(c, tenant).CreateRoute(tenant.ID, tcpRoute(service))
		}, isRoute, notOwned, false},
		"changed route": {func(tenant *ct.App, service string) error {
			routes, err := s.c.AppRouteList(tenant.ID)
			c.Check(err, IsNil)
			routes[0].Service = service
			return s.scopedClient(c, tenant).UpdateRoute(tenant.ID, routes[0].FormattedID(), routes[0])
		}, isRoute, notOwned, false},
		"renamed app": {func(tenant *ct.App, service string) error {
			return s.c.UpdateApp(&ct.App{ID: tenant.ID, Name: tenant.Name + "x"})
		}, isRoute, ".*belongs to another app.*", false},
	}
	for what, req := range requests {
		for _, appFirst := range []bool{true, false} {
			comment := Commentf("%s, app first: %v", what, appFirst)
			tag := "n190r-" + random.String(6)
			tenant := s.createTestApp(c, &ct.App{Name: tag})
			service := tag + "-48291"
			switch what {
			case "changed route":
				c.Assert(s.c.CreateRoute(tenant.ID, httpRoute(tag+"-web")), IsNil)
			case "renamed app":
				c.Assert(s.c.CreateRoute(tenant.ID, httpRoute(service)), IsNil)
				service = tag + "x-48291"
			case "two new apps":
				service = tag + "x-web"
			}
			app := func() error { return s.c.CreateApp(engineApp(service)) }
			if req.tenants {
				app = func() error { return s.c.CreateApp(&ct.App{Name: service, OwnerAccount: "org:n246"}) }
			}
			tenants := func() error { return req.do(tenant, service) }
			order, want := []func() error{tenants, app}, req.first
			if appFirst {
				order, want = []func() error{app, tenants}, req.last
			}

			_, err := conn.Exec("SELECT pg_advisory_lock($1)", int64(gateLock))
			c.Assert(err, IsNil)
			var results []chan error
			for i, do := range order {
				done := make(chan error, 1)
				go func() { done <- do() }()
				results = append(results, done)
				for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
					var waiting int
					c.Assert(conn.QueryRow(pgtestutils.LockWaiters).Scan(&waiting), IsNil)
					var inCommit bool
					c.Assert(conn.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objid = $1::bigint AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))", gateLock).Scan(&inCommit), IsNil)
					if inCommit && waiting == i+1 {
						break
					}
					select {
					case err := <-done:
						c.Fatalf("%s: request %d did not wait: %v", comment.CheckCommentString(), i+1, err)
					default:
					}
					c.Assert(time.Since(start) < 20*time.Second, Equals, true, Commentf("%d requests wait", waiting))
				}
			}
			_, err = conn.Exec("SELECT pg_advisory_unlock($1)", int64(gateLock))
			c.Assert(err, IsNil)
			c.Assert(<-results[0], IsNil, comment)
			if err := <-results[1]; want == "" {
				c.Assert(err, IsNil, comment)
			} else {
				c.Assert(err, ErrorMatches, want, comment)
			}
			if req.tenants { // NEW-242
				routes, err := s.c.AppRouteList(tenant.ID)
				c.Assert(err, IsNil)
				for _, r := range routes {
					c.Assert(strings.HasPrefix(r.Service, "refused."), Equals, true, comment)
				}
			}
		}
	}
}

// NEW-227: a tenant asks for a name in the moment in which a plugin makes the instance
// that has it. The first look at the names does not see the instance yet.
func (s *S) TestTenantTakesTheNameOfAnInstanceAtTheSameTime(c *C) {
	tenant, _, admin := s.tenantAndAdmin(c)
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest")
	c.Assert(err, IsNil)
	conn, err := pgx.Connect(cfg)
	c.Assert(err, IsNil)
	defer conn.Close()
	const refused = ".*belongs to a database.*"
	for what, tc := range map[string]struct {
		client  controller.Client
		renamed bool
		want    string
	}{
		"a new app": {tenant, false, refused}, "a renamed app": {tenant, true, refused},
		"a new app of an admin": {admin, false, ""}, "a renamed app of an admin": {admin, true, ""},
	} {
		comment := Commentf(what)
		tag := "n227-" + random.String(6)
		app := &ct.App{Name: tag}
		if tc.renamed {
			c.Assert(tc.client.CreateApp(app), IsNil)
		}
		tx, err := conn.Begin()
		c.Assert(err, IsNil)
		// What the controller does for the app of the plugin.
		_, err = tx.Exec("INSERT INTO apps (app_id, name, meta) VALUES ($1, $2, $3)", random.UUID(), tag+"-48291", engineApp("").Meta)
		c.Assert(err, IsNil)
		_, err = tx.Exec("SELECT pg_advisory_xact_lock($1)", int64(83420190))
		c.Assert(err, IsNil)
		done := make(chan error, 1)
		go func() {
			if tc.renamed {
				done <- tc.client.UpdateApp(&ct.App{ID: app.ID, Name: tag + "-48291-x"})
			} else {
				done <- tc.client.CreateApp(&ct.App{Name: tag + "-48291-x"})
			}
		}()
		time.Sleep(300 * time.Millisecond)
		c.Assert(tx.Commit(), IsNil)
		if err := <-done; tc.want == "" {
			c.Check(err, IsNil, comment)
		} else {
			c.Check(err, ErrorMatches, tc.want, comment)
		}
	}
}

// An older controller that still runs during an update writes no former name.
func (s *S) TestTheDatabaseRecordsAFormerName(c *C) {
	tag := "n227f-" + random.String(6)
	tenant, _, _ := s.tenantAndAdmin(c)
	instance := s.createTestApp(c, engineApp(tag+"-1"))
	c.Assert(s.hc.db.Exec("UPDATE apps SET name = $2, updated_at = now() WHERE app_id = $1", instance.ID, tag+"-1-retired1"), IsNil)
	c.Assert(tenant.CreateApp(&ct.App{Name: tag + "-1"}), ErrorMatches, ".*belongs to a database.*")
	c.Assert(s.hc.db.Exec("UPDATE apps SET meta = '{}' WHERE app_id = $1", instance.ID), IsNil)
	c.Assert(tenant.CreateApp(&ct.App{Name: tag + "-1"}), IsNil)
}
