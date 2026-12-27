package main

import (
	"encoding/json"

	. "github.com/flynn/go-check"
	controller "github.com/randy-girard/flynn/controller/client"
	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/router/testutils"
	router "github.com/randy-girard/flynn/router/types"
)

// CORE-27-F1: an update of a route could leave out its app, or name any other, before
// CORE-27. The router serves such a route, and nobody could remove it.
func (s *S) TestAdminCanRemoveDetachedRoute(c *C) {
	tenant, _, _ := s.tenantAndAdmin(c)
	admin := s.c.(*v1controller.Client)
	tag := "c27f1-" + random.String(6)
	app, gone := s.createTestApp(c, &ct.App{Name: tag}), s.createTestApp(c, &ct.App{Name: tag + "-gone"})
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", gone.ID), IsNil)

	orphans := map[string]*router.Route{}
	for _, ref := range []string{"", "other", "controller/apps/x", ct.RouteParentRefPrefix + random.UUID(), ct.RouteParentRefPrefix + gone.ID} {
		for _, r := range []*router.Route{httpRoute(tag + "-web"), tcpRoute(tag + "-web")} {
			if r.Type == "http" {
				cert := testutils.TLSConfigForDomain(r.Domain)
				r.Certificate = &router.Certificate{Cert: cert.Cert, Key: cert.PrivateKey}
			}
			c.Assert(s.c.CreateRoute(app.ID, r), IsNil)
			c.Assert(s.hc.db.Exec("UPDATE "+r.Type+"_routes SET parent_ref = $2 WHERE id = $1", r.ID, ref), IsNil)
			r.ParentRef = ref
			orphans[r.FormattedID()] = r
		}
	}
	own := httpRoute(tag + "-web")
	c.Assert(s.c.CreateRoute(app.ID, own), IsNil)
	list := func() map[string]*router.Route {
		var routes []*router.Route
		c.Assert(admin.Get("/cluster/orphan-routes", &routes), IsNil)
		found := map[string]*router.Route{}
		for _, r := range routes {
			c.Assert(r.ID, Not(Equals), own.ID)
			if orphans[r.FormattedID()] != nil {
				found[r.FormattedID()] = r
			}
		}
		return found
	}
	found := list()
	c.Assert(found, HasLen, len(orphans))
	for id, r := range orphans {
		c.Assert(found[id].Service, Equals, r.Service)
		c.Assert(found[id].ParentRef, Equals, r.ParentRef)
		c.Assert(found[id].Domain, Equals, r.Domain)
		c.Assert(found[id].Port, Equals, r.Port)
		if r.Type == "http" {
			c.Assert(found[id].Certificate.Cert, Not(Equals), "")
			c.Assert(found[id].Certificate.Key, Equals, "")
		}
	}

	for id := range orphans {
		// Not for a tenant.
		c.Assert(httphelper.IsForbidden(tenant.(*v1controller.Client).Delete("/routes/"+id, nil)), Equals, true)
	}
	c.Assert(httphelper.IsForbidden(tenant.(*v1controller.Client).Get("/cluster/orphan-routes", nil)), Equals, true)
	c.Assert(list(), HasLen, len(orphans))

	for id, r := range orphans {
		c.Assert(admin.Delete("/routes/"+id, nil), IsNil, Commentf("%q", r.ParentRef))
		// The router hears it.
		var data []byte
		c.Assert(s.hc.db.QueryRow("SELECT data FROM events WHERE object_type = 'route_deletion' AND object_id = $1", r.ID).Scan(&data), IsNil)
		var event router.Route
		c.Assert(json.Unmarshal(data, &event), IsNil)
		c.Assert(event.FormattedID(), Equals, id)
		c.Assert(admin.Delete("/routes/"+id, nil), Equals, controller.ErrNotFound)
		var audited int
		c.Assert(s.hc.db.QueryRow("SELECT count(*)::int FROM core_audit WHERE action = 'route.delete' AND data->>'path' = $1", "/routes/"+id).Scan(&audited), IsNil)
		c.Assert(audited, Equals, 1)
	}
	c.Assert(list(), HasLen, 0)

	// The route of an app is removed with the app's own command.
	err := admin.Delete("/routes/"+own.FormattedID(), nil)
	c.Assert(err, ErrorMatches, ".*the app "+tag+" has this route.*")
	_, err = s.c.GetRoute(app.ID, own.FormattedID())
	c.Assert(err, IsNil)
	for _, id := range []string{"http/" + random.UUID(), "tcp/" + own.ID, "udp/" + own.ID, "http/x"} {
		c.Assert(admin.Delete("/routes/"+id, nil), Equals, controller.ErrNotFound, Commentf(id))
	}
}
