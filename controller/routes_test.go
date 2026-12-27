package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/tlscert"
	"github.com/randy-girard/flynn/router/testutils"
	router "github.com/randy-girard/flynn/router/types"
)

type fakeStream struct{}

func (s *fakeStream) Close() error { return nil }
func (s *fakeStream) Err() error   { return nil }

func (s *S) createTestRoute(c *C, appID string, in *router.Route) *router.Route {
	c.Assert(s.c.CreateRoute(appID, in), IsNil)
	return in
}

func (s *S) TestCreateTCPRoute(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-tcp-route"})
	route := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())
	c.Assert(route.ID, Not(Equals), "")

	tcpRoute := route.TCPRoute()
	c.Assert(tcpRoute.ID, Not(Equals), "")
	c.Assert(tcpRoute.CreatedAt, Not(IsNil))
	c.Assert(tcpRoute.UpdatedAt, Not(IsNil))
	c.Assert(tcpRoute.Service, Equals, "foo")
	c.Assert(tcpRoute.Port, Not(Equals), 0)
	c.Assert(tcpRoute.Leader, Equals, false)

	gotRoute, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(gotRoute, DeepEquals, route)
}

func (s *S) TestCreateTCPRouteWithTLS(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-tcp-route-tls"})
	tlsCert := testutils.TLSConfigForDomain("postgres.example.com")
	domain := "postgres.example.com"
	route := s.createTestRoute(c, app.ID, (&router.TCPRoute{
		Service: "postgres",
		Leader:  true,
		Domain:  domain,
		TLSMode: router.TLSModeTerminate,
		Certificate: &router.Certificate{
			Cert: tlsCert.Cert,
			Key:  tlsCert.PrivateKey,
		},
	}).ToRoute())
	tcp := route.TCPRoute()
	c.Assert(tcp.Domain, Equals, domain)
	c.Assert(tcp.TLSMode, Equals, router.TLSModeTerminate)
	c.Assert(tcp.Certificate, Not(IsNil))
	c.Assert(tcp.Certificate.Cert, Equals, tlsCert.Cert)

	got, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.TLSMode, Equals, router.TLSModeTerminate)
	c.Assert(got.Domain, Equals, domain)
	c.Assert(got.Certificate, Not(IsNil))
}

func (s *S) TestCreateHTTPRoute(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-http-route"})
	route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: "create.example.com", Service: "foo"}).ToRoute())
	c.Assert(route.ID, Not(Equals), "")

	httpRoute := route.HTTPRoute()
	c.Assert(httpRoute.ID, Not(Equals), "")
	c.Assert(httpRoute.CreatedAt, Not(IsNil))
	c.Assert(httpRoute.UpdatedAt, Not(IsNil))
	c.Assert(httpRoute.Service, Equals, "foo")
	c.Assert(httpRoute.Domain, Equals, "create.example.com")
	c.Assert(httpRoute.Path, Equals, "/")
	c.Assert(httpRoute.Sticky, Equals, false)
	c.Assert(httpRoute.Leader, Equals, false)

	gotRoute, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(gotRoute, DeepEquals, route)
}

func (s *S) TestCreateHTTPRouteWithCertificate(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-http-route-with-certificate"})
	tlsCert := testutils.TLSConfigForDomain("tls.example.com")
	route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{
		Domain:  "tls.example.com",
		Service: "foo",
		Certificate: &router.Certificate{
			Cert: tlsCert.Cert,
			Key:  tlsCert.PrivateKey,
		},
	}).ToRoute())
	c.Assert(route.ID, Not(Equals), "")
	c.Assert(route.Domain, Equals, "tls.example.com")
	c.Assert(route.Certificate, Not(IsNil))
	c.Assert(route.Certificate.ID, Not(Equals), "")
	c.Assert(route.Certificate.Cert, Equals, tlsCert.Cert)
	c.Assert(route.Certificate.Key, Equals, tlsCert.PrivateKey)
	c.Assert(route.Certificate.CreatedAt, Not(IsNil))
	c.Assert(route.Certificate.UpdatedAt, Not(IsNil))

	gotRoute, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(gotRoute.Certificate, Not(IsNil))
	c.Assert(gotRoute.Certificate, DeepEquals, route.Certificate)
}

func (s *S) TestCreateHTTPRouteWithInvalidCertificate(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-http-route-with-invalid-certificate"})
	c1, _ := tlscert.Generate([]string{"1.example.com"})
	c2, _ := tlscert.Generate([]string{"2.example.com"})
	err := s.c.CreateRoute(app.ID, router.HTTPRoute{
		Domain:  "tls-invalid.example.com",
		Service: "foo",
		Certificate: &router.Certificate{
			Cert: c1.Cert,
			Key:  c2.PrivateKey,
		},
	}.ToRoute())
	c.Assert(err, Not(IsNil))
}

func (s *S) TestCreateHTTPRouteWithPath(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-http-route-with-invalid-path"})

	// create a default route
	route1 := router.HTTPRoute{
		Domain:  "foo.bar",
		Service: "foo",
	}.ToRoute()
	c.Assert(s.c.CreateRoute(app.ID, route1), IsNil)

	// Test that adding a route with a path below the default route succeeds
	route2 := router.HTTPRoute{
		Domain:  "foo.bar",
		Service: "bar",
		Path:    "/bar/",
	}.ToRoute()
	c.Assert(s.c.CreateRoute(app.ID, route2), IsNil)

	// Test that a path with no trailing slash will autocorrect
	route3 := router.HTTPRoute{
		Domain:  "foo.bar",
		Service: "baz",
		Path:    "/baz",
	}.ToRoute()
	c.Assert(s.c.CreateRoute(app.ID, route3), IsNil)
	c.Assert(route3.Path, Equals, "/baz/")

	// Test that adding a route with an invalid path errors
	err := s.c.CreateRoute(app.ID, router.HTTPRoute{
		Domain:  "foo.bar",
		Service: "foo",
		Path:    "noleadingslash/",
	}.ToRoute())
	c.Assert(err, Not(IsNil))

	// Test that adding a Path route without a default route fails
	err = s.c.CreateRoute(app.ID, router.HTTPRoute{
		Domain:  "foo.bar.baz",
		Service: "foo",
		Path:    "/valid/",
	}.ToRoute())
	c.Assert(err, Not(IsNil))

	// Test that removing the default route while there are still dependent routes fails
	err = s.c.DeleteRoute(app.ID, route1.FormattedID())
	c.Assert(err, Not(IsNil))

	// However removing them in the appropriate order should succeed
	c.Assert(s.c.DeleteRoute(app.ID, route2.FormattedID()), IsNil)
	c.Assert(s.c.DeleteRoute(app.ID, route3.FormattedID()), IsNil)
	c.Assert(s.c.DeleteRoute(app.ID, route1.FormattedID()), IsNil)
}

func (s *S) TestCreateDuplicateRoute(c *C) {
	// first create route
	app := s.createTestApp(c, &ct.App{Name: "create-duplicate-route"})
	route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: "dup.example.com", Service: "foo"}).ToRoute())

	// ensure we got back what we expect
	httpRoute := route.HTTPRoute()
	c.Assert(httpRoute.ID, Not(Equals), "")
	c.Assert(httpRoute.CreatedAt, Not(IsNil))
	c.Assert(httpRoute.UpdatedAt, Not(IsNil))
	c.Assert(httpRoute.Service, Equals, "foo")
	c.Assert(httpRoute.Domain, Equals, "dup.example.com")
	c.Assert(httpRoute.Sticky, Equals, false)
	c.Assert(httpRoute.Leader, Equals, false)

	// attempt to create the same route again, ensure fails with conflict
	err := s.c.CreateRoute(app.ID, route)
	c.Assert(err, Not(IsNil))
	c.Assert(err.Error(), Equals, "conflict: Duplicate route")
}

func (s *S) TestCreateTCPRouteReservedPort(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-tcp-route-reserved-port"})

	reservedPorts := []int{80, 443}

	for _, port := range reservedPorts {
		err := s.c.CreateRoute(app.ID, router.TCPRoute{
			Port: port,
		}.ToRoute())
		c.Assert(err, NotNil)
		c.Assert(err.Error(), Equals, "validation_error: tcp route port must be in 10000-29999")
	}
}

func (s *S) TestCreateTCPRoutePortWindow(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "create-tcp-route-port-window"})
	for _, port := range []int{22, 53, 80, 443, 1111, 1113, 3000, 3500, 5000, 5002, 9999, 30000, 32768} {
		err := s.c.CreateRoute(app.ID, (&router.TCPRoute{Service: "foo", Port: port}).ToRoute())
		c.Assert(err, NotNil, Commentf("port %d", port))
		c.Assert(err.Error(), Matches, ".*10000-29999.*", Commentf("port %d: %v", port, err))
	}
	route := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())
	c.Assert(route.Port >= 10000 && route.Port <= 29999, Equals, true, Commentf("assigned %d", route.Port))
	c.Assert(s.c.DeleteRoute(app.ID, route.FormattedID()), IsNil)
	again := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())
	c.Assert(again.Port, Equals, route.Port)
}

func (s *S) TestDeleteRoute(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "delete-route"})
	route := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())

	c.Assert(s.c.DeleteRoute(app.ID, route.FormattedID()), IsNil)

	_, err := s.c.GetRoute(app.ID, route.FormattedID())
	c.Assert(err, Equals, controller.ErrNotFound)
}

func (s *S) TestDeleteRouteEmptyBody(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "delete-route-empty-body"})
	route := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())
	s.deleteExpectEmpty200(c, "/apps/"+app.ID+"/routes/"+route.FormattedID())
}

func (s *S) TestUpdateRoute(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "update-route"})
	route0 := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "foo"}).ToRoute())
	route1 := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Service: "bar", Domain: "update.example.com"}).ToRoute())

	route0.Service = "foo-1"
	route1.Service = "bar-1"
	route1.Sticky = true

	c.Assert(s.c.UpdateRoute(app.ID, route0.FormattedID(), route0), IsNil)
	c.Assert(s.c.UpdateRoute(app.ID, route1.FormattedID(), route1), IsNil)

	routes, err := s.c.AppRouteList(app.ID)
	c.Assert(err, IsNil)

	c.Assert(routes, HasLen, 2)
	c.Assert(routes[1].ID, Equals, route0.ID)
	c.Assert(routes[1].Service, Equals, route0.Service)
	c.Assert(routes[0].ID, Equals, route1.ID)
	c.Assert(routes[0].Service, Equals, route1.Service)
	c.Assert(routes[0].Sticky, Equals, route1.Sticky)
}

func (s *S) TestListRoutes(c *C) {
	app0 := s.createTestApp(c, &ct.App{Name: "list-route1"})
	app1 := s.createTestApp(c, &ct.App{Name: "list-route2"})

	r0 := s.createTestRoute(c, app0.ID, (&router.HTTPRoute{Domain: "list.example.com", Service: "test"}).ToRoute())
	r1 := s.createTestRoute(c, app0.ID, (&router.HTTPRoute{Domain: "list.example.net", Service: "test"}).ToRoute())
	r2 := s.createTestRoute(c, app0.ID, (&router.TCPRoute{Service: "test"}).ToRoute())
	r3 := s.createTestRoute(c, app0.ID, (&router.TCPRoute{Service: "test"}).ToRoute())

	tlsCert := testutils.TLSConfigForDomain("*.bar.example.org")
	r4 := s.createTestRoute(c, app0.ID, (&router.HTTPRoute{
		Domain:  "1.bar.example.org",
		Service: "test",
		Certificate: &router.Certificate{
			Cert: tlsCert.Cert,
			Key:  tlsCert.PrivateKey,
		},
	}).ToRoute())

	r5 := s.createTestRoute(c, app1.ID, (&router.TCPRoute{Service: "bar"}).ToRoute())
	r6 := s.createTestRoute(c, app1.ID, (&router.HTTPRoute{Service: "buzz", Domain: "list.example.org"}).ToRoute())

	routes, err := s.c.AppRouteList(app0.ID)
	c.Assert(err, IsNil)

	c.Assert(routes, HasLen, 5)
	c.Assert(routes[4].ID, Equals, r0.ID)
	c.Assert(routes[3].ID, Equals, r1.ID)
	c.Assert(routes[2].ID, Equals, r2.ID)
	c.Assert(routes[1].ID, Equals, r3.ID)
	c.Assert(routes[0].ID, Equals, r4.ID)

	c.Assert(routes[0].Certificate, Not(IsNil))
	c.Assert(routes[0].Certificate.Cert, Equals, strings.TrimSuffix(tlsCert.Cert, "\n"))
	c.Assert(routes[0].Certificate.Key, Equals, strings.TrimSuffix(tlsCert.PrivateKey, "\n"))

	routes, err = s.c.AppRouteList(app1.ID)
	c.Assert(err, IsNil)

	c.Assert(routes, HasLen, 2)
	c.Assert(routes[1].ID, Equals, r5.ID)
	c.Assert(routes[0].ID, Equals, r6.ID)
}

func (s *S) TestStreamRouteEvents(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "stream-route-events"})

	events := make(chan *ct.Event)
	stream, err := s.c.StreamEvents(ct.StreamEventsOptions{
		AppID: app.ID,
		ObjectTypes: []ct.EventType{
			ct.EventTypeRoute,
			ct.EventTypeRouteDeletion,
		},
	}, events)
	c.Assert(err, IsNil)
	defer stream.Close()

	route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: "stream.example.com", Service: "foo"}).ToRoute())
	select {
	case e, ok := <-events:
		if !ok {
			c.Fatal("unexpected close of event stream")
		}
		c.Assert(e.ObjectType, Equals, ct.EventTypeRoute)
		var r router.Route
		c.Assert(json.Unmarshal(e.Data, &r), IsNil)
		c.Assert(r.ID, Equals, route.ID)
		c.Assert(r.Type, Equals, "http")
		c.Assert(r.Domain, Equals, route.Domain)
		c.Assert(r.Service, Equals, route.Service)
	case <-time.After(10 * time.Second):
		c.Fatal("Timed out waiting for create event")
	}

	c.Assert(s.c.DeleteRoute(app.ID, route.FormattedID()), IsNil)
	select {
	case e, ok := <-events:
		if !ok {
			c.Fatal("unexpected close of event stream")
		}
		c.Assert(e.ObjectType, Equals, ct.EventTypeRouteDeletion)
		var r router.Route
		c.Assert(json.Unmarshal(e.Data, &r), IsNil)
		c.Assert(r.ID, Equals, route.ID)
		c.Assert(r.Type, Equals, "http")
		c.Assert(r.Domain, Equals, route.Domain)
		c.Assert(r.Service, Equals, route.Service)
	case <-time.After(10 * time.Second):
		c.Fatal("Timed out waiting for remove event")
	}

	route = s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "bar"}).ToRoute())
	select {
	case e, ok := <-events:
		if !ok {
			c.Fatal("unexpected close of event stream")
		}
		c.Assert(e.ObjectType, Equals, ct.EventTypeRoute)
		var r router.Route
		c.Assert(json.Unmarshal(e.Data, &r), IsNil)
		c.Assert(r.ID, Equals, route.ID)
		c.Assert(r.Type, Equals, "tcp")
		c.Assert(r.Service, Equals, route.Service)
	case <-time.After(10 * time.Second):
		c.Fatal("Timed out waiting for create event")
	}

	c.Assert(s.c.DeleteRoute(app.ID, route.FormattedID()), IsNil)
	select {
	case e, ok := <-events:
		if !ok {
			c.Fatal("unexpected close of event stream")
		}
		c.Assert(e.ObjectType, Equals, ct.EventTypeRouteDeletion)
		var r router.Route
		c.Assert(json.Unmarshal(e.Data, &r), IsNil)
		c.Assert(r.ID, Equals, route.ID)
		c.Assert(r.Type, Equals, "tcp")
		c.Assert(r.Service, Equals, route.Service)
	case <-time.After(10 * time.Second):
		c.Fatal("Timed out waiting for remove event")
	}
}

func (s *S) TestCreateRouteServiceOwnership(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "sec007-shop"})
	scoped := s.scopedClient(c, app)

	route := (&router.HTTPRoute{Domain: "sec007-shop.example.com", Service: app.Name + "-web"}).ToRoute()
	c.Assert(scoped.CreateRoute(app.ID, route), IsNil)
	c.Assert(route.Service, Equals, app.Name+"-web")

	tcp := (&router.TCPRoute{Service: app.Name + "-web"}).ToRoute()
	c.Assert(scoped.CreateRoute(app.ID, tcp), IsNil)

	// CORE-17: a release may no longer declare a service outside the app's
	// own names, so routes cannot borrow one through the release either.
	art := s.createTestArtifact(c, &ct.Artifact{})
	err := s.c.CreateRelease(app.ID, &ct.Release{
		ArtifactIDs: []string{art.ID},
		Processes: map[string]ct.ProcessType{
			"web": {Service: "sec007-declared"},
			"api": {Ports: []ct.Port{{Service: &host.Service{Name: "sec007-from-port"}}}},
		},
	})
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
	err = scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-declared.example.com", Service: "sec007-declared"}).ToRoute())
	c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("%v", err))

	rel := s.createTestRelease(c, app.ID, &ct.Release{
		Processes: map[string]ct.ProcessType{
			"web": {Service: "sec007-shop-declared"},
			"api": {Ports: []ct.Port{{Service: &host.Service{Name: "sec007-shop-from-port"}}}},
		},
	})
	c.Assert(s.c.SetAppRelease(app.ID, rel.ID), IsNil)
	app, err = s.c.GetApp(app.ID)
	c.Assert(err, IsNil)

	c.Assert(scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-declared.example.com", Service: "sec007-shop-declared"}).ToRoute()), IsNil)
	c.Assert(scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-port.example.com", Service: "sec007-shop-from-port"}).ToRoute()), IsNil)

	for _, svc := range []string{"controller", "blobstore", "postgres-api", "dashboard-web", "controller-web"} {
		err := scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-" + svc + ".example.com", Service: svc}).ToRoute())
		c.Assert(err, NotNil)
		c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("service %s: %v", svc, err))
	}

	err = scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-other.example.com", Service: "other-web"}).ToRoute())
	c.Assert(err, NotNil)
	c.Assert(httphelper.IsForbidden(err), Equals, true)

	// A release stored before CORE-17 may still declare a system service;
	// the route check must keep refusing it.
	sys := s.createTestApp(c, &ct.App{Name: "sec007-www", Meta: map[string]string{"flynn-system-app": "true"}})
	for _, svc := range []string{sys.Name, "controller"} {
		stored := &ct.Release{
			AppID:       app.ID,
			ArtifactIDs: []string{art.ID},
			Processes:   map[string]ct.ProcessType{"web": {}},
		}
		c.Assert(s.api.releaseRepo.Add(stored), IsNil)
		// The repo refuses such a service too (NEW-190).
		c.Assert(s.hc.db.Exec("UPDATE releases SET processes = $2 WHERE release_id = $1", stored.ID, map[string]ct.ProcessType{"web": {Service: svc}}), IsNil)
		c.Assert(s.api.appRepo.SetRelease(app, stored.ID), IsNil)
		err = scoped.CreateRoute(app.ID, (&router.HTTPRoute{Domain: "sec007-hijack-" + svc + ".example.com", Service: svc}).ToRoute())
		c.Assert(err, NotNil)
		c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("%s: %v", svc, err))
		if svc == sys.Name {
			c.Assert(err.Error(), Matches, ".*system app service.*")
		}
	}
}

func (s *S) TestCreateRouteSystemAppsStillWorkForAdmin(c *C) {
	for _, spec := range []struct {
		name    string
		service string
		domain  string
	}{
		{name: "sec007-dashboard", service: "dashboard", domain: "sec007-dashboard.example.com"},
		{name: "sec007-discovery", service: "discovery", domain: "sec007-discovery.example.com"},
		{name: "sec007-controller-app", service: "controller-web", domain: "sec007-controller-web.example.com"},
	} {
		app := s.createTestApp(c, &ct.App{Name: spec.name, Meta: map[string]string{"flynn-system-app": "true"}})
		route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: spec.domain, Service: spec.service}).ToRoute())
		c.Assert(route.Service, Equals, spec.service)
	}

	www := s.createTestApp(c, &ct.App{Name: "www", Meta: map[string]string{"flynn-system-app": "true"}})
	route := s.createTestRoute(c, www.ID, (&router.HTTPRoute{Domain: "sec007-www.example.com", Service: "www"}).ToRoute())
	c.Assert(route.Service, Equals, "www")
}

func (s *S) TestUpdateRouteServiceOwnership(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "sec007-update"})
	route := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: "sec007-update.example.com", Service: app.Name + "-web"}).ToRoute())
	scoped := s.scopedClient(c, app)

	route.Service = app.Name + "-admin-web"
	c.Assert(scoped.UpdateRoute(app.ID, route.FormattedID(), route), IsNil)

	route.Service = "controller"
	err := scoped.UpdateRoute(app.ID, route.FormattedID(), route)
	c.Assert(err, NotNil)
	c.Assert(httphelper.IsForbidden(err), Equals, true)
}

func (s *S) includedRouteClient(c *C, domain string) (controller.Client, func()) {
	c.Assert(os.Setenv("DEFAULT_ROUTE_DOMAIN", domain), IsNil)
	handler, _, _ := appHandler(s.hc)
	srv := httptest.NewServer(handler)
	client, err := controller.NewClient(srv.URL, authKey)
	c.Assert(err, IsNil)
	return client, func() {
		srv.Close()
		os.Unsetenv("DEFAULT_ROUTE_DOMAIN")
	}
}

func (s *S) TestIncludedHTTPRouteIsEnforced(c *C) {
	client, cleanup := s.includedRouteClient(c, "lock.example")
	defer cleanup()

	app := &ct.App{Name: "included-lock"}
	c.Assert(client.CreateApp(app), IsNil)

	routes, err := client.AppRouteList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(routes, HasLen, 1)
	c.Assert(routes[0].Domain, Equals, "included-lock.lock.example")
	c.Assert(routes[0].Included, Equals, true)
	one, err := client.GetRoute(app.ID, routes[0].FormattedID())
	c.Assert(err, IsNil)
	c.Assert(one.Included, Equals, true)
	one.Included, one.Sticky = false, true
	c.Assert(client.UpdateRoute(app.ID, one.FormattedID(), one), IsNil)
	c.Assert(one.Sticky, Equals, true)
	c.Assert(one.Included, Equals, true)

	err = client.DeleteRoute(app.ID, routes[0].FormattedID())
	c.Assert(err, NotNil)
	c.Assert(httphelper.IsForbidden(err), Equals, true)

	change := *routes[0]
	change.Domain = "other.example.com"
	err = client.UpdateRoute(app.ID, routes[0].FormattedID(), &change)
	c.Assert(err, NotNil)
	c.Assert(httphelper.IsValidationError(err), Equals, true)

	deleter, ok := client.(interface {
		DeleteRouteForAppDeletion(string, string) error
	})
	c.Assert(ok, Equals, true)
	c.Assert(deleter.DeleteRouteForAppDeletion(app.ID, routes[0].FormattedID()), IsNil)

	again, err := client.AppRouteList(app.ID)
	c.Assert(err, IsNil)
	found := false
	for _, route := range again {
		if route.Included && route.Domain == "included-lock.lock.example" {
			found = true
		}
	}
	c.Assert(found, Equals, true)
}

func (s *S) TestHTTPRouteConcurrencyShared(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "http-concurrency"})
	first := s.createTestRoute(c, app.ID, (&router.HTTPRoute{
		Domain:  "cap-a.example.com",
		Service: "http-concurrency-web",
	}).ToRoute())
	c.Assert(first.MaxConcurrentRequests, Equals, router.DefaultMaxConcurrentRequests)

	second := s.createTestRoute(c, app.ID, (&router.HTTPRoute{
		Domain:  "cap-b.example.com",
		Service: "http-concurrency-admin-web",
	}).ToRoute())
	c.Assert(second.MaxConcurrentRequests, Equals, router.DefaultMaxConcurrentRequests)

	err := s.c.CreateRoute(app.ID, (&router.HTTPRoute{
		Domain:                "cap-c.example.com",
		Service:               "http-concurrency-web",
		MaxConcurrentRequests: 10,
	}).ToRoute())
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_concurrent_requests"), Equals, true)

	err = s.c.CreateRoute(app.ID, (&router.HTTPRoute{
		Domain:                "cap-d.example.com",
		Service:               "http-concurrency-web",
		MaxConcurrentRequests: router.MaxMaxConcurrentRequests + 1,
	}).ToRoute())
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_concurrent_requests"), Equals, true)

	events := make(chan *ct.Event, 8)
	stream, err := s.c.StreamEvents(ct.StreamEventsOptions{
		AppID:       app.ID,
		ObjectTypes: []ct.EventType{ct.EventTypeRoute},
	}, events)
	c.Assert(err, IsNil)
	defer stream.Close()

	first.MaxConcurrentRequests = 40
	c.Assert(s.c.UpdateRoute(app.ID, first.FormattedID(), first), IsNil)
	c.Assert(first.MaxConcurrentRequests, Equals, 40)

	got, err := s.c.GetRoute(app.ID, second.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.MaxConcurrentRequests, Equals, 40)

	seen := map[string]int{}
	deadline := time.After(10 * time.Second)
	for len(seen) < 2 {
		select {
		case e := <-events:
			var route router.Route
			c.Assert(json.Unmarshal(e.Data, &route), IsNil)
			if route.Type != "http" {
				continue
			}
			seen[route.ID] = route.MaxConcurrentRequests
		case <-deadline:
			c.Fatalf("timed out waiting for cap events, saw %v", seen)
		}
	}
	c.Assert(seen[first.ID], Equals, 40)
	c.Assert(seen[second.ID], Equals, 40)

	// An update that omits the field must not reset the app cap.
	first.MaxConcurrentRequests = 0
	c.Assert(s.c.UpdateRoute(app.ID, first.FormattedID(), first), IsNil)
	c.Assert(first.MaxConcurrentRequests, Equals, 40)
	got, err = s.c.GetRoute(app.ID, second.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.MaxConcurrentRequests, Equals, 40)

	other := s.createTestApp(c, &ct.App{Name: "http-concurrency-other"})
	otherRoute := s.createTestRoute(c, other.ID, (&router.HTTPRoute{
		Domain:  "cap-other.example.com",
		Service: "http-concurrency-other-web",
	}).ToRoute())
	c.Assert(otherRoute.MaxConcurrentRequests, Equals, router.DefaultMaxConcurrentRequests)

	tcp := s.createTestRoute(c, app.ID, (&router.TCPRoute{Service: "http-concurrency-tcp"}).ToRoute())
	c.Assert(tcp.MaxConcurrentRequests, Equals, 0)
}

// TestUpdateRouteCannotChangeParentOrPath: CORE-27. PUT used to take
// parent_ref from the body and skip the admin-only path rule, so an app
// grant could move a route to another app (or to no app, hiding it from app
// deletion) and turn a root route into a path route.
func (s *S) TestUpdateRouteCannotChangeParentOrPath(c *C) {
	suffix := core20Suffix()
	app := s.createTestApp(c, &ct.App{Name: "core27-own-" + suffix})
	other := s.createTestApp(c, &ct.App{Name: "core27-other-" + suffix})
	scoped := s.scopedClient(c, app)
	domain := "core27-" + suffix + ".example.com"

	root := (&router.HTTPRoute{Domain: domain, Service: app.Name + "-web"}).ToRoute()
	c.Assert(scoped.CreateRoute(app.ID, root), IsNil)
	tcp := (&router.TCPRoute{Service: app.Name + "-web"}).ToRoute()
	c.Assert(scoped.CreateRoute(app.ID, tcp), IsNil)

	for _, route := range []*router.Route{root, tcp} {
		for _, parent := range []string{routeParentRef(other.ID), ""} {
			route.ParentRef = parent
			c.Assert(scoped.UpdateRoute(app.ID, route.FormattedID(), route), IsNil)
			c.Assert(route.ParentRef, Equals, routeParentRef(app.ID))
			got, err := s.c.GetRoute(app.ID, route.FormattedID())
			c.Assert(err, IsNil)
			c.Assert(got.ParentRef, Equals, routeParentRef(app.ID))
		}
	}
	otherRoutes, err := s.c.AppRouteList(other.ID)
	c.Assert(err, IsNil)
	for _, r := range otherRoutes {
		c.Assert(r.ID, Not(Equals), root.ID)
		c.Assert(r.ID, Not(Equals), tcp.ID)
	}

	// A root route may not become a path route without cluster admin.
	root.ParentRef = ""
	root.Path = "/admin/"
	err = scoped.UpdateRoute(app.ID, root.FormattedID(), root)
	c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("%v", err))
	got, err := s.c.GetRoute(app.ID, root.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(data.HTTPRoutePath(got.Path), Equals, "/")

	// A path route an admin made stays editable for the app grant as long
	// as the path is unchanged; changing the path still needs admin.
	sub := s.createTestRoute(c, app.ID, (&router.HTTPRoute{Domain: domain, Service: app.Name + "-web", Path: "/api/"}).ToRoute())
	sub.Service = app.Name + "-api-web"
	c.Assert(scoped.UpdateRoute(app.ID, sub.FormattedID(), sub), IsNil)
	c.Assert(sub.Path, Equals, "/api/")
	sub.Path = "/other/"
	err = scoped.UpdateRoute(app.ID, sub.FormattedID(), sub)
	c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("%v", err))
	sub.Path = "/other/"
	c.Assert(s.c.UpdateRoute(app.ID, sub.FormattedID(), sub), IsNil)
	c.Assert(sub.Path, Equals, "/other/")

	// The body is validated against the route schema, as on create.
	tcp.TLSMode = "bogus"
	err = scoped.UpdateRoute(app.ID, tcp.FormattedID(), tcp)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
}

// TestUpdateTCPRouteDomainNeedsVerifiedHostname: CORE-27. In hosted mode a
// TCP route created with no domain could be given any domain on update.
func (s *S) TestUpdateTCPRouteDomainNeedsVerifiedHostname(c *C) {
	defer s.restoreTenancyDefaults(c)
	suffix := core20Suffix()
	owner := "user:core27-" + suffix
	verified := "core27-" + suffix + ".com"
	c.Assert(s.hc.db.Exec(`INSERT INTO verified_domains (hostname, owner_account, token, verified_at) VALUES ($1, $2, 'x', now())`, verified, owner), IsNil)
	defer s.hc.db.Exec(`DELETE FROM verified_domains WHERE hostname = $1`, verified)
	app := s.createTestApp(c, &ct.App{Name: "core27-tcp-" + suffix, OwnerAccount: owner})
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	scoped := s.scopedClient(c, app)

	tcp := (&router.TCPRoute{Service: app.Name + "-web"}).ToRoute()
	c.Assert(scoped.CreateRoute(app.ID, tcp), IsNil)

	tcp.Domain = "victim-core27-" + suffix + ".com"
	err := scoped.UpdateRoute(app.ID, tcp.FormattedID(), tcp)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
	c.Assert(err, ErrorMatches, ".*requires a verified domain.*")
	got, err := s.c.GetRoute(app.ID, tcp.FormattedID())
	c.Assert(err, IsNil)
	c.Assert(got.Domain, Equals, "")

	tcp.Domain = "db." + verified
	c.Assert(scoped.UpdateRoute(app.ID, tcp.FormattedID(), tcp), IsNil)
	c.Assert(tcp.Domain, Equals, "db."+verified)

	// managed_certificate_domain follows the same hostname rule.
	victim := "victim-core27-" + suffix + ".com"
	tcp.ManagedCertificateDomain = &victim
	err = scoped.UpdateRoute(app.ID, tcp.FormattedID(), tcp)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
	c.Assert(err, ErrorMatches, ".*requires a verified domain.*")
}

// TestCreateRouteManagedCertificateDomainNeedsHostname: CORE-27. The
// certificate domain was never checked against the hostname rule on create.
func (s *S) TestCreateRouteManagedCertificateDomainNeedsHostname(c *C) {
	defer s.restoreTenancyDefaults(c)
	suffix := core20Suffix()
	owner := "user:core27-" + suffix
	verified := "core27-" + suffix + ".com"
	c.Assert(s.hc.db.Exec(`INSERT INTO verified_domains (hostname, owner_account, token, verified_at) VALUES ($1, $2, 'x', now())`, verified, owner), IsNil)
	defer s.hc.db.Exec(`DELETE FROM verified_domains WHERE hostname = $1`, verified)
	app := s.createTestApp(c, &ct.App{Name: "core27-mcd-" + suffix, OwnerAccount: owner})
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	scoped := s.scopedClient(c, app)

	victim := "victim-core27-" + suffix + ".com"
	route := (&router.HTTPRoute{Domain: "www." + verified, Service: app.Name + "-web", ManagedCertificateDomain: &victim}).ToRoute()
	err := scoped.CreateRoute(app.ID, route)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
	c.Assert(err, ErrorMatches, ".*requires a verified domain.*")

	// The flows that enable HTTPS (flynn route:https, acme:enable, the
	// letsencrypt plugin) set the certificate domain to the route's own
	// domain, which the domain check already covers. A value already
	// stored on the route is kept on update.
	ctx := context.Background()
	own := route.Domain
	for _, tc := range []struct {
		mcd      string
		existing *string
		ok       bool
	}{
		{mcd: own, ok: true},
		{mcd: strings.ToUpper(own) + ".", ok: true},
		{mcd: "api." + verified, ok: true},
		{mcd: victim, ok: false},
		{mcd: victim, existing: &victim, ok: true},
		{mcd: "", ok: true},
	} {
		mcd := tc.mcd
		in := &router.Route{Type: "http", Domain: own, ManagedCertificateDomain: &mcd}
		var existing *router.Route
		if tc.existing != nil {
			existing = &router.Route{Type: "http", Domain: own, ManagedCertificateDomain: tc.existing}
		}
		err := s.api.checkManagedCertificateDomain(ctx, app, in, existing)
		if tc.ok {
			c.Assert(err, IsNil, Commentf("%s", tc.mcd))
		} else {
			c.Assert(err, ErrorMatches, ".*requires a verified domain.*", Commentf("%s", tc.mcd))
		}
	}
}
