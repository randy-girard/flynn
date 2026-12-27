package main

import (
	"net/http/httptest"

	. "github.com/flynn/go-check"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
	router "github.com/randy-girard/flynn/router/types"
)

// NEW-242: the controller leads a refused route to a service that discoverd takes from
// nobody. A router of any version answers 503 then and goes on with the other routes.
func (s *S) TestARefusedRouteAnswers503(c *C) {
	srv := httptest.NewServer(httpTestHandler("b"))
	defer srv.Close()
	l := s.newHTTPListener(c)
	defer l.Close()

	const refused = "refused.1468a1d5.shop-admin-web"
	of := func(domain string) *router.Route {
		return s.addRoute(c, l, router.HTTPRoute{Domain: domain, Service: "shop-admin-web"}.ToRoute())
	}
	a, b := of("a.example.com"), of("b.example.com")
	defer discoverdRegisterHTTPService(c, l, "shop-admin-web", srv.Listener.Addr().String())()
	assertGet(c, "http://"+l.Addrs[0], "a.example.com", "b")

	changed := *a
	changed.Service = refused
	s.addRoute(c, l, &changed)
	res, err := newHTTPClient("a.example.com").Do(newReq("http://"+l.Addrs[0], "a.example.com"))
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 503)
	assertGet(c, "http://"+l.Addrs[0], b.Domain, "b")

	// Not with AddService, which tries again for a minute.
	client := l.discoverd.(*discoverdWrapper).discoverdClient.(*discoverd.Client)
	err = client.Put("/services/"+refused, &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeOldest}, nil)
	c.Assert(httphelper.IsValidationError(err), Equals, true, Commentf("%v", err))
}
