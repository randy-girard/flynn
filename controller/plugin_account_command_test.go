package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/flynn/go-check"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/buildtoken"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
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
	nonces := &plugincaller.Nonces{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := plugincaller.FromRequestOnce(r, authKey, maxPluginCommand, nonces.Use)
		raw, _ := io.ReadAll(r.Body)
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
		"user that is locked": s.signUser(c, ub.ID, nil),
	} {
		code, body, caller := call(token)
		c.Assert(code, Equals, 403, Commentf("%s: %s", name, body))
		c.Assert(caller, IsNil, Commentf("%s reached the plugin", name))
	}
	for name, token := range map[string]string{
		"user that is gone": s.signUser(c, random.UUID(), []*api.AppGrant{{AppId: appA.ID, Permissions: []string{authz.PermAppAdmin}}}),
		"token of no one":   "flynn_pat_" + random.Hex(32),
	} {
		code, _, caller = call(token)
		c.Assert(code, Equals, 401, Commentf(name))
		c.Assert(caller, IsNil, Commentf(name))
	}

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

// NEW-92: a command that may have run is not run again, the user learns that,
// and the audit log says which command it was and how it ended.
func (s *S) TestPluginAccountCommandThatFails(c *C) {
	f := s.newPluginJobFixture(c)
	f.plugin.Meta["flynn-plugin-cli"] = `{"command":"pj","account_api":true,"subcommands":["list"],"actions":[{"name":"create","scope":"account"}]}`
	c.Assert(s.c.UpdateAppMeta(f.plugin), IsNil)
	suffix := random.String(6)
	u := s.createLoginUser(c, "new92-f-"+suffix+"@flynn.test", "new92-f-"+suffix, "pw-new92-f", false)

	var runs atomic.Int32
	var answer atomic.Pointer[http.HandlerFunc]
	set := func(h http.HandlerFunc) {
		answer.Store(&h)
		runs.Store(0)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		(*answer.Load())(w, r)
	}))
	defer srv.Close()
	base := srv.URL
	s.api.pluginAPIBaseFn = func(*ct.App, bool) string { return base }
	defer func() { s.api.pluginAPIBaseFn = nil }()
	send := func(body string) (int, httphelper.JSONError, string) {
		code, raw := s.pluginProxyReq(c, "POST", "/plugin-api/"+f.plugin.Name+"/cli", s.signUser(c, u.ID, nil), strings.NewReader(body))
		var e httphelper.JSONError
		json.Unmarshal([]byte(raw), &e)
		return code, e, raw
	}
	audit := func(start int64) (out []string) {
		for _, e := range s.auditActionsSince(c, start, "plugin.command") {
			c.Assert(e.Actor, Equals, "user:"+u.ID)
			var d map[string]interface{}
			c.Assert(json.Unmarshal(e.Data, &d), IsNil)
			c.Assert(d["plugin"], Equals, f.plugin.Name)
			c.Assert(strings.Contains(string(e.Data), "s3cret"), Equals, false, Commentf("%s", e.Data))
			out = append(out, fmt.Sprintf("%v %v", d["command"], d["result"]))
		}
		return out
	}

	ok := func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"output":"done\n"}`) }
	for _, tc := range []struct {
		name   string
		body   string
		answer http.HandlerFunc
		code   int
		audit  []string
	}{
		{"it works", `{"args":["create","s3cret"]}`, ok, 200, []string{"create ok"}},
		{"it fails", `{"args":["create","s3cret"]}`, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"output":"half\n","error":"s3cret is taken"}`)
		}, 200, []string{"create failed"}},
		{"no arguments", `{"args":[]}`, ok, 200, []string{" ok"}},
		{"not a command of the plugin", `{"args":["s3cret"]}`, ok, 200, []string{"(unknown) ok"}},
		{"the connection drops", `{"args":["list"]}`, func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			c.Check(err, IsNil)
			conn.Close()
		}, 503, []string{"list no answer"}},
		{"the connection is reset", `{"args":["list"]}`, func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			c.Check(err, IsNil)
			c.Check(conn.(*net.TCPConn).SetLinger(0), IsNil)
			conn.Close()
		}, 503, []string{"list no answer"}},
		{"the answer stops halfway", `{"args":["list"]}`, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, `{"output":"ha`)
		}, 503, []string{"list no answer"}},
		{"the plugin refuses", `{"args":["list"]}`, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized s3cret", 401)
		}, 503, []string{"list refused"}},
		{"it is no command", `{"args":`, ok, 400, nil},
	} {
		what := Commentf("%s", tc.name)
		start := s.maxAuditID(c)
		set(tc.answer)
		code, e, raw := send(tc.body)
		c.Assert(code, Equals, tc.code, Commentf("%s: %s", tc.name, raw))
		c.Assert(audit(start), DeepEquals, tc.audit, what)
		c.Assert(e.Retry, Equals, false, what)
		if tc.code == 503 {
			c.Assert(runs.Load(), Equals, int32(1), what)
			c.Assert(strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, "http:") || strings.Contains(raw, "s3cret"), Equals, false, Commentf("%s: %s", tc.name, raw))
		}
	}

	// The CLI's client repeats what it is told to: nothing here.
	client, err := controller.NewClientWithToken(s.srv.URL, s.signUser(c, u.ID, nil))
	c.Assert(err, IsNil)
	set(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		c.Check(err, IsNil)
		conn.Close()
	})
	_, err = client.(interface {
		RunPluginCommand(string, *ct.PluginCommand) (*ct.PluginCommandResult, error)
	}).RunPluginCommand(f.plugin.Name, &ct.PluginCommand{Args: []string{"create", "s3cret"}})
	c.Assert(err, ErrorMatches, ".*may have run.*")
	c.Assert(runs.Load(), Equals, int32(1))

	// Nothing was sent to a plugin that does not listen, so a retry is safe.
	start := s.maxAuditID(c)
	gone := httptest.NewServer(http.NotFoundHandler())
	base = gone.URL
	gone.Close()
	code, e, raw := send(`{"args":["list"]}`)
	c.Assert(code, Equals, 503)
	c.Assert(e.Retry, Equals, true, Commentf("%s", raw))
	c.Assert(strings.Contains(raw, "127.0.0.1"), Equals, false, Commentf("%s", raw))
	c.Assert(audit(start), HasLen, 0)

	// A plugin that takes too long.
	base = srv.URL
	defer func(d time.Duration) { pluginCommandTimeout = d }(pluginCommandTimeout)
	pluginCommandTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	set(func(w http.ResponseWriter, r *http.Request) { <-release })
	start = s.maxAuditID(c)
	code, e, raw = send(`{"args":["list"]}`)
	close(release)
	c.Assert(code, Equals, 503, Commentf("%s", raw))
	c.Assert(e.Message, Matches, ".*still.*")
	c.Assert(e.Retry, Equals, false)
	c.Assert(audit(start), DeepEquals, []string{"list no answer"})
}

// A user with more apps than fit in the caller header is told so.
func (s *S) TestPluginAccountCommandWithTooManyApps(c *C) {
	f := s.newPluginJobFixture(c)
	grants := make([]plugincaller.AppGrant, 20000)
	for i := range grants {
		grants[i] = plugincaller.AppGrant{AppID: random.UUID(), Permissions: []string{authz.PermAppRead}}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/plugin-api/x/cli", nil)
	s.api.runPluginCommand(rec, req, f.plugin, nil, &authorizer.Token{UserID: "u"}, plugincaller.Caller{UserID: "u", AppGrants: grants}, []byte(`{"args":["list"]}`))
	c.Assert(rec.Code, Equals, 412)
	c.Assert(rec.Body.String(), Matches, `(?s).*too many apps.*`)
}

// When the controller cannot tell whether the user still exists, the command
// does not run.
func (s *S) TestPluginAccountCommandWithoutTheDatabase(c *C) {
	f := s.newPluginJobFixture(c)
	f.plugin.Meta["flynn-plugin-cli"] = `{"command":"pj","account_api":true}`
	c.Assert(s.c.UpdateAppMeta(f.plugin), IsNil)
	var asked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Store(true) }))
	defer srv.Close()
	s.api.pluginAPIBaseFn = func(*ct.App, bool) string { return srv.URL }
	defer func() { s.api.pluginAPIBaseFn = nil }()

	// Postgres takes no NUL byte, so GetUser fails with something else than
	// ErrNotFound.
	tok := &authorizer.Token{UserID: "u\x00"}
	_, err := s.api.tenancy.GetUser(tok.UserID)
	c.Assert(err, NotNil)
	c.Assert(err, Not(Equals), data.ErrNotFound)
	ctx := context.WithValue(context.Background(), authz.TokenContextKey, tok)
	ctx = ctxhelper.NewContextParams(ctx, httprouter.Params{{Key: "plugins_id", Value: f.plugin.Name}})
	rec := httptest.NewRecorder()
	s.api.RunPluginAccountCommand(ctx, rec, httptest.NewRequest("POST", "/plugin-api/x/cli", strings.NewReader(`{"args":["list"]}`)))
	c.Assert(rec.Code, Equals, 500, Commentf("%s", rec.Body.String()))
	c.Assert(asked.Load(), Equals, false)
}

// A plugin CLI job may repeat a read whose answer was lost, but nothing else.
func (s *S) TestPluginAPIProxyRetry(c *C) {
	f := s.newPluginJobFixture(c)
	var reset atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		c.Check(err, IsNil)
		if reset.Load() { // the client gets "connection reset by peer", not EOF
			c.Check(conn.(*net.TCPConn).SetLinger(0), IsNil)
		}
		conn.Close()
	}))
	defer srv.Close()
	base := srv.URL
	s.api.pluginAPIBaseFn = func(*ct.App, bool) string { return base }
	defer func() { s.api.pluginAPIBaseFn = nil }()
	token, _, err := pluginjobtoken.MintFor(s.tokenSigner, f.tenant, f.plugin, cluster.GenerateJobID("host1", random.UUID()), pluginjobtoken.Starter{}, time.Minute)
	c.Assert(err, IsNil)
	for _, tc := range []struct {
		method string
		end    string
		retry  bool
	}{
		{"GET", "closed", true}, {"POST", "closed", false}, {"DELETE", "closed", false},
		{"GET", "reset", true}, {"POST", "reset", false}, {"DELETE", "reset", false},
		{"POST", "down", true},
	} {
		if reset.Store(tc.end == "reset"); tc.end == "down" {
			srv.Close()
		}
		code, raw := s.pluginProxyReq(c, tc.method, "/apps/"+f.tenant.ID+"/plugin-api/clusters?q=x", token, nil)
		var e httphelper.JSONError
		c.Assert(json.Unmarshal([]byte(raw), &e), IsNil)
		c.Assert(code, Equals, 503, Commentf("%s %s", tc.method, raw))
		c.Assert(e.Retry, Equals, tc.retry, Commentf("%s %s", tc.method, raw))
		c.Assert(strings.Contains(raw, "127.0.0.1"), Equals, false, Commentf("%s", raw))
	}
}
