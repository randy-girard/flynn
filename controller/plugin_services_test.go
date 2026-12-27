package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/context"
)

func webRelease(service string) *ct.Release {
	return &ct.Release{Processes: map[string]ct.ProcessType{
		"web": {Ports: []ct.Port{{Port: 80, Proto: "tcp", Service: &host.Service{Name: service}}}},
	}}
}

// NEW-92: the controller sends a user's identity to http://<service>.discoverd,
// where <service> is what the plugin's current release declares. No tenant may
// have that name: discoverd would send some of the calls to their app.
func (s *S) TestTenantCannotTakeAPluginsService(c *C) {
	suffix := random.String(6)
	service, worker := "ps-"+suffix, "pw-"+suffix
	owner := s.createLoginUser(c, "ps-"+suffix+"@flynn.test", "ps-"+suffix, "pw-new92-ps", false)
	admin := s.createLoginUser(c, "pr-"+suffix+"@flynn.test", "pr-"+suffix, "pw-new92-pr", true)
	client := func(id string) controller.Client {
		cl, err := controller.NewClientWithToken(s.srv.URL, s.signUser(c, id, nil))
		c.Assert(err, IsNil)
		return cl
	}
	user, operator := client(owner.ID), client(admin.ID)
	mine := "user:" + owner.ID

	// An app that had the name before the plugin came.
	old := s.createTestApp(c, &ct.App{Name: service, OwnerAccount: mine})
	oldRel := webRelease(service)
	oldRel.AppID = old.ID
	c.Assert(user.CreateRelease(old.ID, oldRel), IsNil)
	c.Assert(user.SetAppRelease(old.ID, oldRel.ID), IsNil)

	plugin := s.createTestApp(c, &ct.App{Name: "ps-" + suffix + "-plugin", Meta: map[string]string{
		"flynn-system-app": "true", "flynn-plugin": "true", "flynn-plugin-cli": `{"command":"ps","account_api":true}`,
	}})
	rel := webRelease(service)
	rel.Processes["worker"] = ct.ProcessType{Service: worker}
	rel = s.createTestRelease(c, plugin.ID, rel)
	c.Assert(s.c.SetAppRelease(plugin.ID, rel.ID), IsNil)

	const refused = ".*service of the plugin.*"
	c.Assert(user.CreateApp(&ct.App{Name: worker}), ErrorMatches, refused)
	free := &ct.App{Name: "pf-" + suffix}
	c.Assert(user.CreateApp(free), IsNil)
	c.Assert(user.UpdateApp(&ct.App{ID: free.ID, Name: worker}), ErrorMatches, refused)
	// The services of the user's own apps stay theirs, deploy after deploy.
	for i := 0; i < 2; i++ {
		freeRel := webRelease(free.Name + "-web")
		freeRel.AppID = free.ID
		c.Assert(user.CreateRelease(free.ID, freeRel), IsNil)
		c.Assert(user.SetAppRelease(free.ID, freeRel.ID), IsNil)
	}

	again := webRelease(service)
	again.AppID = old.ID
	c.Assert(user.CreateRelease(old.ID, again), ErrorMatches, refused)
	c.Assert(user.SetAppRelease(old.ID, oldRel.ID), ErrorMatches, refused)
	route := func() *router.Route {
		return (&router.HTTPRoute{Domain: random.String(8) + ".example.com", Service: service}).ToRoute()
	}
	c.Assert(user.CreateRoute(old.ID, route()), ErrorMatches, refused)
	// The rest of that app keeps working.
	c.Assert(user.UpdateApp(&ct.App{ID: old.ID, Name: service, Meta: map[string]string{"note": "mine"}}), IsNil)
	other := webRelease(service + "-web")
	other.AppID = old.ID
	c.Assert(user.CreateRelease(old.ID, other), IsNil)

	// A cluster admin decides for themselves.
	named := &ct.App{Name: worker}
	c.Assert(operator.CreateApp(named), IsNil)
	again.ID = ""
	c.Assert(operator.CreateRelease(old.ID, again), IsNil)
	c.Assert(operator.CreateRoute(old.ID, route()), IsNil)

	// While a tenant's app has the name, no identity goes there.
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		io.WriteString(w, `{"output":"ok"}`)
	}))
	defer srv.Close()
	s.api.pluginAPIBaseFn = func(*ct.App, bool) string { return srv.URL }
	defer func() { s.api.pluginAPIBaseFn = nil }()
	command := func() (int, string) {
		return s.pluginProxyReq(c, "POST", "/plugin-api/"+plugin.Name+"/cli", s.signUser(c, owner.ID, nil), strings.NewReader(`{"args":["list"]}`))
	}
	code, body := command()
	c.Assert(code, Equals, 409, Commentf("%s", body))
	c.Assert(body, Matches, `(?s).*cluster admin.*`)
	c.Assert(strings.Contains(body, old.ID) || strings.Contains(body, mine), Equals, false)
	c.Assert(asked.Load(), Equals, int32(0))
	// The deletion of an app takes its routes first.
	c.Assert(s.hc.db.Exec("UPDATE http_routes SET deleted_at = now() WHERE parent_ref = $1", ct.RouteParentRefPrefix+old.ID), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", old.ID), IsNil)
	code, body = command()
	c.Assert(code, Equals, 200, Commentf("%s", body))
	c.Assert(asked.Load(), Equals, int32(1))

	// An app of that name that never served it does not stop the plugin, and
	// neither does a system app that does.
	for name, t := range map[string]struct {
		meta    map[string]string
		service string
	}{
		"idle":   {nil, service + "-web"},
		"system": {map[string]string{"flynn-system-app": "true"}, service},
	} {
		app := &ct.App{Name: service, Meta: t.meta}
		c.Assert(operator.CreateApp(app), IsNil)
		appRel := webRelease(t.service)
		appRel.AppID = app.ID
		c.Assert(operator.CreateRelease(app.ID, appRel), IsNil)
		c.Assert(operator.SetAppRelease(app.ID, appRel.ID), IsNil)
		code, body = command()
		c.Assert(code, Equals, 200, Commentf("%s: %s", name, body))
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
	}

	// Only the current release counts.
	next := s.createTestRelease(c, plugin.ID, webRelease("px-"+suffix))
	c.Assert(s.c.SetAppRelease(plugin.ID, next.ID), IsNil)
	c.Assert(user.CreateApp(&ct.App{Name: service}), IsNil)
}

// gRPC takes only cluster admins, and they may use a plugin's service name.
func (s *GRPCSuite) TestCreateReleaseWithAPluginsService(c *C) {
	name := "pg-" + random.String(6)
	plugin := &ct.App{Name: name + "-plugin", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}}
	c.Assert(s.api.appRepo.Add(plugin), IsNil)
	rel := webRelease(name)
	rel.AppID = plugin.ID
	c.Assert(s.api.releaseRepo.Add(rel), IsNil)
	c.Assert(s.api.appRepo.SetRelease(plugin, rel.ID), IsNil)
	app := &ct.App{Name: name}
	c.Assert(s.api.appRepo.Add(app), IsNil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now()
	in := &ct.Release{AppID: app.ID, CreatedAt: &now, Processes: map[string]ct.ProcessType{"web": {Service: name}}}
	_, err := s.grpc.CreateRelease(ctx, &api.CreateReleaseRequest{Parent: "apps/" + app.ID, Release: api.NewRelease(in)})
	c.Assert(err, IsNil)
}
