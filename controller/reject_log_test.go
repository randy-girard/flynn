package main

import (
	"net/http"
	"strings"
	"sync"

	. "github.com/flynn/go-check"
	log "github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/servicetoken"
	ct "github.com/randy-girard/flynn/controller/types"
)

// controllerLog collects the lines of the controller's logger with this
// message until restore is called.
func controllerLog(msg string) (lines func() []string, restore func()) {
	var mu sync.Mutex
	var got []string
	prev := logger.GetHandler()
	logger.SetHandler(log.MultiHandler(prev, log.FuncHandler(func(r *log.Record) error {
		if r.Msg == msg {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, string(log.LogfmtFormat().Format(r)))
		}
		return nil
	})))
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}, func() { logger.SetHandler(prev) }
}

// Every refused route call of a token is logged with its caller. The tokens of
// flynn login and of the dashboard carry no scopes, and were left out
// (CORE-74).
func (s *S) TestRejectedRouteCallsAreLogged(c *C) {
	u := s.createLoginUser(c, "core74@flynn.test", "core74", "pw", false)
	admin := s.createLoginUser(c, "core74-admin@flynn.test", "core74-admin", "pw", true)
	app := s.createTestApp(c, &ct.App{Name: "core74-app"})
	grant := &api.AppGrant{AppId: app.ID, Permissions: []string{"app:read"}}
	quota, err := servicetoken.Mint(s.tokenSigner, authz.ScopeAccountQuota, "billing", 0)
	c.Assert(err, IsNil)

	var noted []authz.ScopedRejection
	prev := authz.OnScopedReject
	authz.OnScopedReject = func(r authz.ScopedRejection) { noted = append(noted, r) }
	defer func() { authz.OnScopedReject = prev }()
	lines, restore := controllerLog("scoped token rejected")
	defer restore()

	appPath := "/apps/" + app.ID
	for _, tc := range []struct {
		name, tok, method, path, caller, scope string
	}{
		{"flynn login", s.signLogin(c, u.ID, nil), http.MethodGet, appPath + "/release", u.ID, ""},
		{"dashboard", s.signLogin(c, u.ID, nil, grant), http.MethodDelete, appPath, u.ID, ""},
		{"personal access token", s.storePAT(c, u.ID, ""), http.MethodGet, "/cluster/audit", u.ID, ""},
		{"grants and no user", s.signLogin(c, "", nil, grant), http.MethodDelete, appPath, "login@flynn.test", ""},
		{"admin", s.signLogin(c, admin.ID, []string{"cluster:admin"}), http.MethodPost, appPath + "/plugin-api/x", admin.ID, "cluster:admin"},
		{"service token", quota, http.MethodGet, "/cluster/audit", "billing", "account:quota"},
	} {
		what := Commentf(tc.name)
		noted = nil
		before := len(lines())
		code, _ := s.scopedStatus(c, tc.method, tc.tok, tc.path+"?secret=q", "")
		c.Assert(code, Equals, http.StatusForbidden, what)
		c.Assert(noted, DeepEquals, []authz.ScopedRejection{{Scope: tc.scope, Caller: tc.caller, Method: tc.method, Path: tc.path, Reason: "route"}}, what)
		got := lines()[before:]
		c.Assert(got, HasLen, 1, what)
		for _, want := range []string{"caller=" + tc.caller + " ", "path=" + tc.path + " ", "method=" + tc.method + " ", "reason=route"} {
			c.Assert(strings.Contains(got[0], want), Equals, true, Commentf("%s: no %q in %q", tc.name, want, got[0]))
		}
		c.Assert(strings.Contains(got[0], tc.tok) || strings.Contains(got[0], "secret"), Equals, false, what)
	}

	// Nothing is logged for a call that is let through, or of nobody.
	noted = nil
	before := len(lines())
	code, _ := s.scopedStatus(c, http.MethodGet, s.signLogin(c, u.ID, nil), "/apps", "")
	c.Assert(code, Equals, http.StatusOK)
	code, _ = s.scopedStatus(c, http.MethodGet, "nonsense", "/apps", "")
	c.Assert(code, Equals, http.StatusUnauthorized)
	c.Assert(noted, HasLen, 0)
	c.Assert(lines()[before:], HasLen, 0)
}
