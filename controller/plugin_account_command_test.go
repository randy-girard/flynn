package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/buildtoken"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"github.com/randy-girard/flynn/pkg/random"
)

// NEW-92: an account command of a plugin (pipeline:create) runs in the
// plugin's API for the user who calls. The plugin learns who that is from the
// controller only, and never as more than their token may do.
func (s *S) TestPluginAccountCommand(c *C) {
	f := s.newPluginJobFixture(c)
	setCLI := func(app *ct.App, cli string) {
		app.Meta["flynn-plugin-cli"] = cli
		c.Assert(s.c.UpdateAppMeta(app), IsNil)
	}
	setCLI(f.plugin, `{"command":"pj","account_api":true}`)

	type seen struct {
		method, uri, auth, body string
		caller                  *plugincaller.Caller
		err                     error
	}
	got := make(chan seen, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		caller, err := plugincaller.FromRequest(r, authKey)
		got <- seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(raw), caller, err}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"output":"created shop\n"}`)
	}))
	defer srv.Close()
	s.api.pluginAPIBaseFn = func(app *ct.App, leader bool) string {
		c.Assert(app.ID, Equals, f.plugin.ID)
		c.Assert(leader, Equals, false)
		return srv.URL
	}
	defer func() { s.api.pluginAPIBaseFn = nil }()

	suffix := random.String(6)
	ua := s.createLoginUser(c, "new92-a-"+suffix+"@flynn.test", "new92-a-"+suffix, "pw-new92-a", false)
	ub := s.createLoginUser(c, "new92-b-"+suffix+"@flynn.test", "new92-b-"+suffix, "pw-new92-b", false)
	admin := s.createLoginUser(c, "new92-r-"+suffix+"@flynn.test", "new92-r-"+suffix, "pw-new92-r", true)
	appA := s.createTestApp(c, &ct.App{Name: "new92-a-" + suffix, OwnerAccount: "user:" + ua.ID})
	appB := s.createTestApp(c, &ct.App{Name: "new92-b-" + suffix, OwnerAccount: "user:" + ub.ID})

	path := "/plugin-api/" + f.plugin.Name + "/cli"
	const cmd = `{"args":["create","shop"]}`
	call := func(token string) (int, string, *plugincaller.Caller) {
		req, err := http.NewRequest("POST", s.srv.URL+path+"?as=admin", strings.NewReader(cmd))
		c.Assert(err, IsNil)
		req.Header.Set("Authorization", "Bearer "+token)
		// What a client says about itself does not reach the plugin.
		forged, err := plugincaller.Sign("some-key", plugincaller.Caller{Admin: true}, "POST", "/cli", time.Now())
		c.Assert(err, IsNil)
		req.Header.Set(plugincaller.Header, forged)
		req.Header.Set("X-Flynn-Access-Token", "forged")
		res, err := http.DefaultClient.Do(req)
		c.Assert(err, IsNil)
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		select {
		case r := <-got:
			c.Assert(r.err, IsNil)
			c.Assert(r.method+" "+r.uri, Equals, "POST /cli")
			c.Assert(r.auth, Equals, "")
			c.Assert(r.body, Equals, cmd)
			return res.StatusCode, string(raw), r.caller
		default:
			return res.StatusCode, string(raw), nil
		}
	}

	// A user, by login token and by personal access token.
	pat := "flynn_pat_" + random.Hex(32)
	sum := sha256.Sum256([]byte(pat))
	_, err := s.api.tenancy.CreatePAT(ua.ID, random.UUID(), "new92", "", hex.EncodeToString(sum[:]), nil)
	c.Assert(err, IsNil)
	for _, token := range []string{s.signUser(c, ua.ID, nil), pat} {
		code, body, caller := call(token)
		c.Assert(code, Equals, 200, Commentf("%s", body))
		c.Assert(body, Equals, `{"output":"created shop\n"}`)
		c.Assert(caller, NotNil)
		c.Assert(caller.Admin, Equals, false)
		c.Assert(caller.UserID, Equals, ua.ID)
		c.Assert(caller.Account, Equals, "user:"+ua.ID)
		c.Assert(caller.PluginJob, IsNil)
		c.Assert(caller.Can(appA.ID, authz.PermAppDeploy), Equals, true)
		c.Assert(caller.Can(appB.ID, authz.PermAppRead), Equals, false)
		c.Assert(caller.Can(f.tenant.ID, authz.PermAppRead), Equals, false)
	}

	code, _, caller := call(s.signUser(c, admin.ID, nil))
	c.Assert(code, Equals, 200)
	c.Assert(caller.Admin, Equals, true)
	c.Assert(caller.UserID, Equals, admin.ID)

	// Tokens that are not a user's login.
	receive, err := buildtoken.MintReceive(s.tokenSigner, appA, time.Minute)
	c.Assert(err, IsNil)
	job, _, err := pluginjobtoken.MintFor(s.tokenSigner, appA, f.plugin, cluster.GenerateJobID("host1", random.UUID()), pluginjobtoken.Starter{UserID: ua.ID, Admin: true}, time.Minute)
	c.Assert(err, IsNil)
	c.Assert(s.api.tenancy.SetAccountSuspended("user:"+ub.ID, true), IsNil)
	for name, token := range map[string]string{
		"receive token":       receive,
		"plugin job token":    job,
		"app grant, no user":  s.signUser(c, "", []*api.AppGrant{{AppId: appA.ID, Permissions: []string{authz.PermAppAdmin}}}),
		"user that is gone":   s.signUser(c, random.UUID(), []*api.AppGrant{{AppId: appA.ID, Permissions: []string{authz.PermAppAdmin}}}),
		"user that is locked": s.signUser(c, ub.ID, nil),
	} {
		code, body, caller := call(token)
		c.Assert(code, Equals, 403, Commentf("%s: %s", name, body))
		c.Assert(caller, IsNil, Commentf("%s reached the plugin", name))
	}
	code, _, caller = call("flynn_pat_" + random.Hex(32))
	c.Assert(code, Equals, 401)
	c.Assert(caller, IsNil)

	// Only this path of a plugin that asks for it. A user may put a manifest in
	// the meta of their own app, but that makes it no plugin.
	appA.Meta = map[string]string{}
	setCLI(appA, `{"command":"pj","account_api":true}`)
	user := s.signUser(c, ua.ID, nil)
	big := `{"args":["` + strings.Repeat("x", maxPluginCommand) + `"]}`
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/plugin-api/" + f.plugin.Name + "/pipelines", cmd, 403},
		{"GET", path, "", 403},
		{"POST", path, big, 400},
		{"POST", "/plugin-api/" + appA.Name + "/cli", cmd, 404},
		{"POST", "/plugin-api/no-such-plugin/cli", cmd, 404},
	} {
		code, body := s.pluginProxyReq(c, tc.method, tc.path, user, strings.NewReader(tc.body))
		c.Assert(code, Equals, tc.want, Commentf("%s %s: %s", tc.method, tc.path, body))
	}
	setCLI(f.plugin, `{"command":"pj","job_token":true}`)
	code, _, caller = call(user)
	c.Assert(code, Equals, 404)
	c.Assert(caller, IsNil)
	c.Assert(got, HasLen, 0)
}
