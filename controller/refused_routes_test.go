package main

import (
	"encoding/json"
	"strings"

	. "github.com/flynn/go-check"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
)

// NEW-242: a route may lead to a service that nobody has yet. When an app of another
// account got its name, the route showed that app, and its owner did not know.
func (s *S) TestARouteShowsNoAppOfAnotherAccount(c *C) {
	a, ownerA, _ := s.tenantAndAdmin(c)
	b, ownerB, _ := s.tenantAndAdmin(c)
	tag := "n242-" + random.String(6)
	shop := &ct.App{Name: tag}
	c.Assert(a.CreateApp(shop), IsNil)
	add := func(app *ct.App, r *router.Route) *router.Route {
		c.Assert(s.c.CreateRoute(app.ID, r), IsNil)
		return r
	}
	service := func(app *ct.App, r *router.Route) string {
		got, err := s.c.GetRoute(app.ID, r.FormattedID())
		c.Assert(err, IsNil)
		c.Assert(got.Domain, Equals, r.Domain)
		return got.Service
	}
	refused := func(app *ct.App, r *router.Route, comment string) {
		c.Assert(service(app, r), Equals, "refused."+r.ID[:8]+"."+r.Service, Commentf(comment))
	}
	kept := func(app *ct.App, r *router.Route, comment string) {
		c.Assert(service(app, r), Equals, r.Service, Commentf(comment))
	}

	var waiting []*router.Route
	for _, suffix := range []string{"-admin-web", "-admin-web", "-admin"} {
		waiting = append(waiting, httpRoute(tag+suffix), tcpRoute(tag+suffix))
	}
	for _, r := range waiting {
		c.Assert(a.CreateRoute(shop.ID, r), IsNil)
	}
	other := httpRoute(tag + "-adm-web")
	c.Assert(a.CreateRoute(shop.ID, other), IsNil)
	long := httpRoute(tag + "-admin-" + strings.Repeat("é", 248-len(tag)))
	c.Assert(a.CreateRoute(shop.ID, long), IsNil)
	// A longer name of A's own app has this one.
	nested := httpRoute(tag + "-admin-x-web")
	c.Assert(a.CreateRoute(shop.ID, nested), IsNil)
	c.Assert(a.CreateApp(&ct.App{Name: tag + "-admin-x"}), IsNil)
	kept(shop, nested, "an app of the same account")
	system := s.createTestApp(c, engineApp(tag+"s"))
	ofSystem := add(system, httpRoute(tag+"-admin-web"))
	// From before CORE-27: nobody knows whose they are.
	orphans := map[string]*router.Route{}
	for _, ref := range []string{"", "controller/apps/x", ct.RouteParentRefPrefix + random.UUID()} {
		orphans[ref] = add(shop, httpRoute(tag+"-admin-web"))
		c.Assert(s.hc.db.Exec("UPDATE http_routes SET parent_ref = $2 WHERE id = $1", orphans[ref].ID, ref), IsNil)
	}

	admin := &ct.App{Name: tag + "-admin"}
	c.Assert(b.CreateApp(admin), IsNil)
	for _, r := range waiting {
		refused(shop, r, r.Type)
	}
	kept(shop, other, "another service")
	kept(shop, nested, "a longer name")
	kept(system, ofSystem, "a system app")
	c.Assert(strings.HasPrefix(service(shop, long), "refused."+long.ID[:8]+"."+tag+"-admin-ééé"), Equals, true)
	c.Assert([]rune(service(shop, long)), HasLen, 255)
	var left string
	for ref, orphan := range orphans {
		c.Assert(s.hc.db.QueryRow("SELECT service FROM http_routes WHERE id = $1", orphan.ID).Scan(&left), IsNil)
		c.Assert(left, Equals, "refused."+orphan.ID[:8]+"."+tag+"-admin-web", Commentf("%q", ref))
	}

	// The router hears it.
	var data []byte
	c.Assert(s.hc.db.QueryRow("SELECT data FROM events WHERE object_type = 'route' AND object_id = $1 ORDER BY event_id DESC LIMIT 1", waiting[0].ID).Scan(&data), IsNil)
	var event router.Route
	c.Assert(json.Unmarshal(data, &event), IsNil)
	c.Assert(event.Service, Equals, service(shop, waiting[0]))
	c.Assert(event.Domain, Equals, waiting[0].Domain)

	// Its owner can delete it or lead it to a service of its own, but not back.
	c.Assert(b.CreateRelease(admin.ID, serviceRelease(admin, tag+"-admin-web")), IsNil)
	r := *waiting[0]
	for _, to := range []string{r.Service, service(shop, &r)} {
		r.Service = to
		c.Assert(httphelper.IsForbidden(a.UpdateRoute(shop.ID, r.FormattedID(), &r)), Equals, true, Commentf(to))
	}
	r.Service = tag + "-web"
	c.Assert(a.UpdateRoute(shop.ID, r.FormattedID(), &r), IsNil)
	kept(shop, &r, "a new service")
	c.Assert(a.DeleteRoute(shop.ID, waiting[1].FormattedID()), IsNil)

	// A cluster admin can lead a route to an app that is there, and it stays.
	shared := add(shop, httpRoute(tag+"-admin-web"))
	c.Assert(b.CreateRelease(admin.ID, serviceRelease(admin, tag+"-admin-web")), IsNil)
	c.Assert(b.UpdateApp(&ct.App{ID: admin.ID, Strategy: "one-by-one"}), IsNil)
	kept(shop, shared, "made by an admin")

	// A rename takes a name too.
	c.Assert(b.UpdateApp(&ct.App{ID: admin.ID, Name: tag + "-adm"}), IsNil)
	refused(shop, other, "after a rename")
	kept(shop, shared, "the service has no app")
	c.Assert(b.UpdateApp(&ct.App{ID: admin.ID, Name: tag + "-admin"}), IsNil)
	refused(shop, shared, "the name is new again")

	// The exact name can be the one of a database, whoever gets it later (NEW-174).
	s.createInstance(c, "rabbit-"+random.String(8)+"-59415", tag+"-48292")
	exposed, web := add(shop, tcpRoute(tag+"-48292")), add(shop, httpRoute(tag+"-48292-web"))
	c.Assert(s.c.CreateApp(&ct.App{Name: tag + "-48292", OwnerAccount: ownerB}), IsNil)
	kept(shop, exposed, "a database")
	refused(shop, web, "not the database")

	// The routes of the same account stay, whoever makes the app.
	for i, tc := range []struct{ owner, of string }{{ownerA, ownerA}, {"org:n242", "org:n242"}, {"", ""}, {ownerA, ownerB}} {
		base := &ct.App{Name: tag + string(rune('k'+i)), OwnerAccount: tc.owner}
		c.Assert(s.c.CreateApp(base), IsNil)
		route := add(base, httpRoute(base.Name+"-admin-web"))
		c.Assert(s.c.CreateApp(&ct.App{Name: base.Name + "-admin", OwnerAccount: tc.of}), IsNil)
		if tc.owner == tc.of {
			kept(base, route, tc.owner)
		} else {
			refused(base, route, "another account")
		}
	}

	// So does one of an app that its account deleted and made again.
	again := &ct.App{Name: tag + "z", OwnerAccount: ownerB}
	c.Assert(s.c.CreateApp(again), IsNil)
	route := add(again, httpRoute(tag+"z-web"))
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", again.ID), IsNil)
	c.Assert(b.CreateApp(&ct.App{Name: tag + "z"}), IsNil)
	c.Assert(s.hc.db.QueryRow("SELECT service FROM http_routes WHERE id = $1", route.ID).Scan(&left), IsNil)
	c.Assert(left, Equals, tag+"z-web")
}

// A name that is refused leaves the routes alone.
func (s *S) TestARefusedNameRefusesNoRoute(c *C) {
	a, _, _ := s.tenantAndAdmin(c)
	b, _, _ := s.tenantAndAdmin(c)
	tag := "n242r-" + random.String(6)
	shop := &ct.App{Name: tag}
	c.Assert(a.CreateApp(shop), IsNil)
	route := httpRoute(tag + "-admin-web")
	c.Assert(a.CreateRoute(shop.ID, route), IsNil)
	c.Assert(a.CreateRelease(shop.ID, serviceRelease(shop, tag+"-admin-web")), IsNil)
	c.Assert(b.CreateApp(&ct.App{Name: tag + "-admin"}), ErrorMatches, ".*in use as a service name.*")
	got, err := a.GetRoute(shop.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.Service, Equals, route.Service)
}

// The route of an account that gave an app away led to it with its consent, and the
// new owner knows nothing of it.
func (s *S) TestATransferRefusesTheRoutesOfOthers(c *C) {
	a, ownerA, _ := s.tenantAndAdmin(c)
	_, ownerB, _ := s.tenantAndAdmin(c)
	tag := "n242t-" + random.String(6)
	shop, admin := &ct.App{Name: tag}, &ct.App{Name: tag + "-admin"}
	c.Assert(a.CreateApp(shop), IsNil)
	route := httpRoute(tag + "-admin-web")
	c.Assert(a.CreateRoute(shop.ID, route), IsNil)
	c.Assert(a.CreateApp(admin), IsNil)
	service := func() string {
		got, err := s.c.GetRoute(shop.ID, route.FormattedID())
		c.Assert(err, IsNil)
		return got.Service
	}
	c.Assert(s.transferApp(admin, ownerA), IsNil)
	c.Assert(service(), Equals, route.Service)
	c.Assert(s.transferApp(admin, ownerB), IsNil)
	c.Assert(service(), Equals, "refused."+route.ID[:8]+"."+route.Service)
}
