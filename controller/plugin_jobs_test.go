package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"github.com/randy-girard/flynn/pkg/random"
)

// pluginJobFixture is an installed plugin (a system app with flynn-plugin
// and a current release whose env holds the plugin's secrets), one of its
// resource apps attached to a tenant app, and that tenant app.
type pluginJobFixture struct {
	plugin, resource, tenant *ct.App
	pluginRel, resourceRel   *ct.Release
	tok                      *authorizer.Token
	hc                       *tu.FakeHostClient
}

func (s *S) newPluginJobFixture(c *C) *pluginJobFixture {
	f := &pluginJobFixture{}
	suffix := random.String(6)
	f.plugin = s.createTestApp(c, &ct.App{Name: "pj-" + suffix + "-plugin", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true", "flynn-datastore": "true"}})
	f.pluginRel = s.createTestRelease(c, f.plugin.ID, &ct.Release{Env: map[string]string{"CONTROLLER_KEY": "plugin-secret"}})
	c.Assert(s.c.SetAppRelease(f.plugin.ID, f.pluginRel.ID), IsNil)
	f.resource = s.createTestApp(c, &ct.App{Name: "pj-" + suffix + "-r1", Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}})
	f.resourceRel = s.createTestRelease(c, f.resource.ID, &ct.Release{Env: map[string]string{"APPLIANCE_KEY": "resource-secret"}})
	c.Assert(s.c.SetAppRelease(f.resource.ID, f.resourceRel.ID), IsNil)
	f.tenant = s.createTestApp(c, &ct.App{Name: "pj-" + suffix + "-shop"})
	provider := s.createTestProvider(c, &ct.Provider{URL: "http://" + f.plugin.Name + ".discoverd/clusters", Name: "pj-" + suffix})
	c.Assert(s.c.PutResource(&ct.Resource{
		ID:         random.UUID(),
		ProviderID: provider.ID,
		ExternalID: "/clusters/" + f.resourceRel.ID,
		Env:        map[string]string{"FLYNN_REDIS": f.resource.Name, "REDIS_URL": "redis://:pw@leader." + f.resource.Name + ".discoverd:6379"},
		Apps:       []string{f.tenant.ID},
	}), IsNil)
	f.tok = &authorizer.Token{UserID: "", AppGrants: []authorizer.AppGrant{{AppID: f.tenant.ID, Permissions: []string{"app:jobs:run"}}}}
	f.hc = tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(f.hc)
	return f
}

func (f *pluginJobFixture) onlyHostJob(c *C) (env, meta map[string]string, partition string) {
	jobs, err := f.hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 1)
	for _, j := range jobs {
		return j.Job.Config.Env, j.Job.Metadata, j.Job.Partition
	}
	return nil, nil, ""
}

// NEW-44: a tenant's plugin API task (redis:info, pg:wait) names the plugin
// instead of reading the plugin app's release. The controller runs it in the
// plugin's current release on the tenant's app, without the plugin's env,
// and gives it a token for that one job and the proxy URL.
func (s *S) TestRunJobPluginAPITaskMintsAJobToken(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, f.tok, &ct.NewJob{
		Plugin:     &ct.PluginJobRequest{Plugin: f.plugin.Name, API: true},
		Args:       []string{"/bin/flynn-redis-api", "task", "info", f.resource.Name},
		ReleaseEnv: true,
		Partition:  ct.PartitionTypeSystem,
		Env:        map[string]string{ct.PluginJobTokenEnv: "forged", ct.PluginJobURLEnv: "http://evil", ct.PluginJobLeaderURLEnv: "http://evil"},
	})
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	env, meta, partition := f.onlyHostJob(c)
	c.Assert(meta["flynn-controller.release"], Equals, f.pluginRel.ID)
	c.Assert(meta[netpolicy.MetaJobPluginAPI], Equals, f.plugin.ID)
	c.Assert(partition, Not(Equals), "system")
	c.Assert(env["CONTROLLER_KEY"], Equals, "")
	c.Assert(env[ct.PluginJobURLEnv], Equals, "http://controller.discoverd/apps/"+f.tenant.ID+"/plugin-api")
	// NEW-88: the leader target (maintenance, scale) for plugins whose API
	// only acts on the discoverd leader.
	c.Assert(env[ct.PluginJobLeaderURLEnv], Equals, "http://controller.discoverd/apps/"+f.tenant.ID+"/plugin-api-leader")

	tok, err := s.api.authorizer.AuthorizeToken(env[ct.PluginJobTokenEnv])
	c.Assert(err, IsNil)
	claims, ok := pluginjobtoken.Parse(tok)
	c.Assert(ok, Equals, true)
	c.Assert(claims.AppID, Equals, f.tenant.ID)
	c.Assert(claims.PluginAppID, Equals, f.plugin.ID)
	c.Assert(claims.JobID, Equals, env["FLYNN_JOB_ID"])
	c.Assert(tok.HasClusterAdmin(), Equals, false)
	// NEW-89: the token names the starter's own permissions on this app,
	// so the plugin can apply them; app:jobs:run does not imply scale.
	c.Assert(claims.Starter.Admin, Equals, false)
	c.Assert(claims.Starter.Permissions, DeepEquals, authz.ExpandedAppPermissions([]string{"app:jobs:run"}))
}

// NEW-89: a plugin API task runs in the plugin's release, whose env holds the
// plugin's CONTROLLER_KEY. It never gets that env, not even for a cluster
// admin: the job runs on a user's app.
func (s *S) TestRunJobPluginAPITaskNeverGetsThePluginEnv(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, &authorizer.Token{ClusterKey: true}, &ct.NewJob{
		Plugin:     &ct.PluginJobRequest{Plugin: f.plugin.Name, API: true},
		Args:       []string{"/bin/scheduler-cli", "--app", f.tenant.Name, "list"},
		ReleaseEnv: true,
	})
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	env, _, _ := f.onlyHostJob(c)
	c.Assert(env["CONTROLLER_KEY"], Equals, "")
	tok, err := s.api.authorizer.AuthorizeToken(env[ct.PluginJobTokenEnv])
	c.Assert(err, IsNil)
	claims, ok := pluginjobtoken.Parse(tok)
	c.Assert(ok, Equals, true)
	c.Assert(claims.Starter.Admin, Equals, true)
	c.Assert(claims.Starter.Permissions, DeepEquals, authz.ExpandedAppPermissions([]string{authz.PermAppAdmin}))
}

// A resource-image job (redis:cli, a dump) runs in the attached resource's
// current release without its env and with no token.
func (s *S) TestRunJobPluginResourceJobUsesTheResourceRelease(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, f.tok, &ct.NewJob{
		Plugin:     &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name},
		Args:       []string{"redis-cli", "-h", "leader." + f.resource.Name + ".discoverd"},
		ReleaseEnv: true,
	})
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	env, meta, _ := f.onlyHostJob(c)
	c.Assert(meta["flynn-controller.release"], Equals, f.resourceRel.ID)
	c.Assert(env["APPLIANCE_KEY"], Equals, "")
	c.Assert(env[ct.PluginJobTokenEnv], Equals, "")
	_, marked := meta[netpolicy.MetaJobPluginAPI]
	c.Assert(marked, Equals, false)
	// The name has no form of a built-in engine, so it is a checked one.
	c.Assert(meta[netpolicy.MetaJobDiscoverdEngines], Equals, f.resource.Name)
}

// A cluster admin keeps release_env (flynn-host style maintenance and the
// old dump behaviour).
func (s *S) TestRunJobPluginJobKeepsReleaseEnvForAdmins(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, &authorizer.Token{ClusterKey: true}, &ct.NewJob{
		Plugin:     &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name},
		Args:       []string{"true"},
		ReleaseEnv: true,
	})
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	env, _, _ := f.onlyHostJob(c)
	c.Assert(env["APPLIANCE_KEY"], Equals, "resource-secret")
}

func (s *S) TestRunJobPluginJobRefusals(c *C) {
	f := s.newPluginJobFixture(c)
	other := s.createTestApp(c, &ct.App{Name: "pj-other-" + random.String(6), Meta: map[string]string{"flynn-system-app": "true"}})
	otherRel := s.createTestRelease(c, other.ID, &ct.Release{})
	c.Assert(s.c.SetAppRelease(other.ID, otherRel.ID), IsNil)
	notPlugin := s.createTestApp(c, &ct.App{Name: "pj-notplugin-" + random.String(6)})
	for name, nj := range map[string]*ct.NewJob{
		"no plugin name":        {Plugin: &ct.PluginJobRequest{}},
		"not a plugin":          {Plugin: &ct.PluginJobRequest{Plugin: notPlugin.Name}},
		"missing plugin":        {Plugin: &ct.PluginJobRequest{Plugin: "no-such-plugin"}},
		"release and plugin":    {Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name}, ReleaseID: f.pluginRel.ID},
		"resource not attached": {Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: other.Name}},
		"plugin as resource":    {Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.plugin.Name}},
	} {
		nj.Args = []string{"true"}
		rec := s.runJobWithToken(c, f.tenant, f.tok, nj)
		c.Assert(rec.Code, Equals, 400, Commentf("%s: %s", name, rec.Body.String()))
	}
	jobs, err := f.hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 0)
}

// pluginProxyReq calls the controller's plugin API proxy with a bearer token.
func (s *S) pluginProxyReq(c *C, method, path, token string, body io.Reader) (int, string) {
	req, err := http.NewRequest(method, s.srv.URL+path, body)
	c.Assert(err, IsNil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// The proxy forwards a plugin-job token's request to the plugin with a
// signed caller identity and no controller key. It refuses the token on
// another app, after its job is down, and every other credential.
func (s *S) TestPluginAPIProxy(c *C) {
	f := s.newPluginJobFixture(c)
	type seen struct {
		method, uri, auth, body string
		caller                  *plugincaller.Caller
		err                     error
	}
	got := make(chan seen, 4)
	plugin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		caller, err := plugincaller.FromRequest(r, authKey)
		got <- seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(raw), caller, err}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer plugin.Close()
	s.api.pluginAPIBaseFn = func(app *ct.App, leader bool) string {
		c.Assert(app.ID, Equals, f.plugin.ID)
		c.Assert(leader, Equals, false)
		return plugin.URL
	}
	defer func() { s.api.pluginAPIBaseFn = nil }()

	uuid := random.UUID()
	jobID := cluster.GenerateJobID("host1", uuid)
	starter := pluginjobtoken.Starter{UserID: "user-1", Permissions: []string{"app:jobs:run", "app:scale:write"}}
	token, _, err := pluginjobtoken.MintFor(s.tokenSigner, f.tenant, f.plugin, jobID, starter, time.Minute)
	c.Assert(err, IsNil)

	code, body := s.pluginProxyReq(c, "POST", "/apps/"+f.tenant.ID+"/plugin-api/instances/"+f.resource.Name+"/follow?x=1", token, strings.NewReader(`{"app":"shop"}`))
	c.Assert(code, Equals, 201, Commentf("%s", body))
	c.Assert(body, Equals, `{"ok":true}`)
	r := <-got
	c.Assert(r.err, IsNil)
	c.Assert(r.method, Equals, "POST")
	c.Assert(r.uri, Equals, "/instances/"+f.resource.Name+"/follow?x=1")
	c.Assert(r.auth, Equals, "")
	c.Assert(r.body, Equals, `{"app":"shop"}`)
	c.Assert(r.caller.Admin, Equals, false)
	c.Assert(r.caller.PluginJob, NotNil)
	c.Assert(*r.caller.PluginJob, DeepEquals, plugincaller.PluginJob{AppID: f.tenant.ID, AppName: f.tenant.Name, JobID: jobID, Plugin: f.plugin.ID, UserID: "user-1"})
	// NEW-89: the starter's permissions on this one app, next to plugin:job.
	c.Assert(r.caller.AppGrants, DeepEquals, []plugincaller.AppGrant{{AppID: f.tenant.ID, Permissions: []string{"plugin:job", "app:jobs:run", "app:scale:write"}}})
	c.Assert(r.caller.Can(f.tenant.ID, "app:scale:write"), Equals, true)
	c.Assert(r.caller.Can(f.tenant.ID, "app:github:write"), Equals, false)
	c.Assert(r.caller.UserID, Equals, "")

	// NEW-89: scheduler:enable/disable send PATCH.
	code, _ = s.pluginProxyReq(c, "PATCH", "/apps/"+f.tenant.ID+"/plugin-api/apps/shop/jobs/1", token, strings.NewReader(`{"enabled":false}`))
	c.Assert(code, Equals, 201)
	r = <-got
	c.Assert(r.method, Equals, "PATCH")
	c.Assert(r.body, Equals, `{"enabled":false}`)

	// The app name resolves to the same app.
	code, _ = s.pluginProxyReq(c, "GET", "/apps/"+f.tenant.Name+"/plugin-api/instances/x", token, nil)
	c.Assert(code, Equals, 201)
	<-got

	// Another app's proxy, the controller's own routes and a forged token.
	other := s.createTestApp(c, &ct.App{Name: "pj-proxy-other-" + random.String(6)})
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/apps/" + other.ID + "/plugin-api/instances/x", token, 403},
		{"GET", "/apps/" + f.tenant.ID, token, 403},
		{"GET", "/apps/" + f.tenant.ID + "/release", token, 403},
		{"GET", "/apps/" + f.tenant.ID + "/resources", token, 403},
		{"POST", "/apps/" + f.tenant.ID + "/jobs", token, 403},
		{"GET", "/apps", token, 403},
		{"GET", "/apps/" + f.tenant.ID + "/plugin-api/instances/x", token + "x", 401},
		{"GET", "/apps/" + f.tenant.ID + "/plugin-api/instances/x", "", 401},
	} {
		code, body := s.pluginProxyReq(c, tc.method, tc.path, tc.token, nil)
		c.Assert(code, Equals, tc.want, Commentf("%s %s: %s", tc.method, tc.path, body))
	}
	// The cluster key and a user who administers the app are not plugin jobs.
	req, _ := http.NewRequest("GET", s.srv.URL+"/apps/"+f.tenant.ID+"/plugin-api/instances/x", nil)
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 403)

	// Once the job is down the token is refused, before it expires.
	release := s.createTestRelease(c, f.tenant.ID, &ct.Release{})
	job := &ct.Job{ID: jobID, UUID: uuid, HostID: "host1", AppID: f.tenant.ID, ReleaseID: release.ID, Type: "runner", State: ct.JobStateUp}
	c.Assert(s.c.PutJob(job), IsNil)
	code, _ = s.pluginProxyReq(c, "GET", "/apps/"+f.tenant.ID+"/plugin-api/instances/x", token, nil)
	c.Assert(code, Equals, 201)
	<-got
	job.State = ct.JobStateDown
	c.Assert(s.c.PutJob(job), IsNil)
	code, body = s.pluginProxyReq(c, "GET", "/apps/"+f.tenant.ID+"/plugin-api/instances/x", token, nil)
	c.Assert(code, Equals, 401, Commentf("%s", body))
	c.Assert(body, Matches, ".*job has stopped.*")

	// An expired token is refused by the authorizer.
	expired, _, err := pluginjobtoken.Mint(s.tokenSigner, f.tenant, f.plugin, cluster.GenerateJobID("host1", random.UUID()), time.Nanosecond)
	c.Assert(err, IsNil)
	time.Sleep(10 * time.Millisecond)
	code, _ = s.pluginProxyReq(c, "GET", "/apps/"+f.tenant.ID+"/plugin-api/instances/x", expired, nil)
	c.Assert(code, Equals, 401)
	select {
	case r := <-got:
		c.Fatalf("plugin saw a refused request: %+v", r)
	default:
	}
}

// NEW-44: a tenant may run an attached resource's release by id (the
// resource's external id names it), but must not get that release's env:
// the appliance key and the server TLS key are the instance's, not the
// tenant's. Seen live: release_env:true printed APPLIANCE_KEY and
// REDIS_TLS_SERVER_KEY into the tenant's job.
func (s *S) TestRunJobForeignResourceReleaseDropsReleaseEnv(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, f.tok, &ct.NewJob{
		ReleaseID:  f.resourceRel.ID,
		ReleaseEnv: true,
		Args:       []string{"env"},
	})
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	env, _, _ := f.onlyHostJob(c)
	c.Assert(env["APPLIANCE_KEY"], Equals, "")
}

// NEW-89: scheduler, autoscale, github and pipeline register their API as
// scheduler.discoverd, github.discoverd, ..., not <plugin app>.discoverd. The
// proxy aims at the service the plugin's web process registers, and falls
// back to the app name (redis-plugin, postgres-plugin) when it names none.
func (s *S) TestPluginAPIBaseUsesTheWebService(c *C) {
	suffix := random.String(6)
	named := s.createTestApp(c, &ct.App{Name: "pj-" + suffix + "-sched", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}})
	rel := s.createTestRelease(c, named.ID, &ct.Release{Processes: map[string]ct.ProcessType{
		"web": {Ports: []ct.Port{{Port: 8080, Proto: "tcp", Service: &host.Service{Name: "sched-" + suffix, Create: true}}}},
	}})
	c.Assert(s.c.SetAppRelease(named.ID, rel.ID), IsNil)
	c.Assert(s.api.pluginAPIBase(named, false), Equals, "http://sched-"+suffix+".discoverd")
	c.Assert(s.api.pluginAPIBase(named, true), Equals, "http://leader.sched-"+suffix+".discoverd")

	bare := s.createTestApp(c, &ct.App{Name: "pj-" + suffix + "-plugin", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}})
	c.Assert(s.api.pluginAPIBase(bare, false), Equals, "http://"+bare.Name+".discoverd")
}

// setResourceImage gives the fixture's resource a current release whose
// image artifact has meta (a plugin image_version stamp or none).
func (s *S) setResourceImage(c *C, f *pluginJobFixture, meta map[string]string) {
	art := s.createTestArtifact(c, &ct.Artifact{Meta: meta})
	f.resourceRel = s.createTestRelease(c, f.resource.ID, &ct.Release{ArtifactIDs: []string{art.ID}})
	c.Assert(s.c.SetAppRelease(f.resource.ID, f.resourceRel.ID), IsNil)
}

// NEW-54: an action that runs in the resource's image names the oldest
// plugin image_version it works with. The controller compares it with the
// image the resource runs now and refuses an older one (or one that
// records no version) with a 412 the CLI turns into "run maintenance",
// before any job starts.
func (s *S) TestRunJobPluginResourceJobChecksTheImageVersion(c *C) {
	f := s.newPluginJobFixture(c)
	run := func(min int) *httptest.ResponseRecorder {
		return s.runJobWithToken(c, f.tenant, f.tok, &ct.NewJob{
			Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name, MinImageVersion: min},
			Args:   []string{"/bin/redis-console"},
		})
	}
	detail := func(rec *httptest.ResponseRecorder) map[string]interface{} {
		var body struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Detail  map[string]interface{} `json:"detail"`
		}
		c.Assert(json.Unmarshal(rec.Body.Bytes(), &body), IsNil)
		c.Assert(body.Code, Equals, "precondition_failed")
		body.Detail["message"] = body.Message
		return body.Detail
	}

	// The resource's image records no version: no minimum runs, a
	// minimum is refused and says the version is unknown.
	rec := run(0)
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	rec = run(1)
	c.Assert(rec.Code, Equals, 412, Commentf("%s", rec.Body.String()))
	d := detail(rec)
	c.Assert(d["field"], Equals, "plugin.min_image_version")
	c.Assert(d["resource"], Equals, f.resource.Name)
	c.Assert(d["min_image_version"], Equals, float64(1))
	_, known := d["image_version"]
	c.Assert(known, Equals, false)
	c.Assert(d["message"], Matches, ".*records no image version.*")

	s.setResourceImage(c, f, map[string]string{"flynn.plugin.image_version": "2"})
	rec = run(3)
	c.Assert(rec.Code, Equals, 412, Commentf("%s", rec.Body.String()))
	d = detail(rec)
	c.Assert(d["image_version"], Equals, float64(2))
	c.Assert(d["min_image_version"], Equals, float64(3))
	c.Assert(d["message"], Matches, ".*"+f.resource.Name+" runs image version 2; this needs image version 3 or newer.*")
	for _, min := range []int{0, 1, 2} {
		rec = run(min)
		c.Assert(rec.Code, Equals, 200, Commentf("min %d: %s", min, rec.Body.String()))
	}
	jobs, err := f.hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 4)
}

func (s *S) TestRunJobPluginJobRejectsANegativeMinImageVersion(c *C) {
	f := s.newPluginJobFixture(c)
	rec := s.runJobWithToken(c, f.tenant, f.tok, &ct.NewJob{
		Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name, MinImageVersion: -1},
		Args:   []string{"true"},
	})
	c.Assert(rec.Code, Equals, 400, Commentf("%s", rec.Body.String()))
}

// setPluginCLI stores cli as the fixture plugin's manifest CLI, as the
// installer does (app meta flynn-plugin-cli).
func (s *S) setPluginCLI(c *C, f *pluginJobFixture, cli *plugin.CLI) {
	raw, err := json.Marshal(cli)
	c.Assert(err, IsNil)
	f.plugin.Meta[plugin.MetaPluginCLI] = string(raw)
	c.Assert(s.c.UpdateApp(f.plugin), IsNil)
}

// NEW-97: a flynn CLI built before NEW-54 sends no min_image_version, and one
// built before NEW-44 names the resource's release instead of the plugin.
// Both take the argv from the stored manifest, so the controller finds the
// action's minimum there and refuses the older image all the same.
func (s *S) TestRunJobResourceImageMinimumComesFromTheStoredManifest(c *C) {
	f := s.newPluginJobFixture(c)
	s.setPluginCLI(c, f, &plugin.CLI{Command: "cache", ResourceEnv: "FLYNN_REDIS", Actions: []plugin.CLIAction{
		{Name: "client", Args: []string{"/bin/cache-cli"}, Passthrough: true, MinImageVersion: 2},
		{Name: "dump", Args: []string{"/bin/dump-cache"}},
		{Name: "maintenance", Args: []string{"/bin/flynn-cache-api", "task", "maintenance"}, Owned: true},
	}})
	s.setResourceImage(c, f, map[string]string{"flynn.plugin.image_version": "1"})
	admin := &authorizer.Token{ClusterKey: true}
	bySpec := func(action string, min int) *ct.NewJob {
		return &ct.NewJob{Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name, Action: action, MinImageVersion: min}}
	}
	byRelease := func() *ct.NewJob { return &ct.NewJob{ReleaseID: f.resourceRel.ID} }
	ownImage := byRelease()
	ownImage.ArtifactIDs = []string{s.createTestArtifact(c, &ct.Artifact{}).ID}

	for _, tc := range []struct {
		name string
		job  *ct.NewJob
		tok  *authorizer.Token
		args []string
		code int
		need float64
		hint bool
	}{
		{"old CLI, no minimum", bySpec("", 0), f.tok, []string{"/bin/cache-cli", "client"}, 412, 2, true},
		{"current CLI", bySpec("client", 2), f.tok, []string{"/bin/cache-cli", "client"}, 412, 2, false},
		{"the manifest is higher than the request", bySpec("client", 1), f.tok, []string{"/bin/cache-cli", "client"}, 412, 2, false},
		{"the request is higher than the manifest", bySpec("client", 3), f.tok, []string{"/bin/cache-cli", "client"}, 412, 3, false},
		{"older CLI, the release by id", byRelease(), admin, []string{"/bin/cache-cli", "client"}, 412, 2, true},
		{"an action without a minimum", bySpec("", 0), f.tok, []string{"/bin/dump-cache"}, 200, 0, false},
		{"an action without a minimum by release", byRelease(), admin, []string{"/bin/dump-cache"}, 200, 0, false},
		{"its own artifacts", ownImage, admin, []string{"/bin/cache-cli", "client"}, 200, 0, false},
		{"a command that is no action", bySpec("", 0), f.tok, []string{"sh", "-c", "/bin/cache-cli"}, 200, 0, false},
	} {
		tc.job.Args = tc.args
		rec := s.runJobWithToken(c, f.tenant, tc.tok, tc.job)
		c.Assert(rec.Code, Equals, tc.code, Commentf("%s: %s", tc.name, rec.Body.String()))
		if tc.code != 412 {
			continue
		}
		var body struct {
			Message string                 `json:"message"`
			Detail  map[string]interface{} `json:"detail"`
		}
		c.Assert(json.Unmarshal(rec.Body.Bytes(), &body), IsNil)
		c.Assert(body.Detail["field"], Equals, "plugin.min_image_version", Commentf(tc.name))
		c.Assert(body.Detail["min_image_version"], Equals, tc.need, Commentf(tc.name))
		// An old CLI prints this message as it is, so it says what to run.
		// A current one adds that itself.
		c.Assert(strings.Contains(body.Message, "flynn -a "+f.tenant.Name+" cache:maintenance "+f.resource.Name), Equals, tc.hint, Commentf("%s: %s", tc.name, body.Message))
	}
	jobs, err := f.hc.ListJobs()
	c.Assert(err, IsNil)
	c.Assert(jobs, HasLen, 4)

	// The image is new enough: the old CLI runs as before.
	s.setResourceImage(c, f, map[string]string{"flynn.plugin.image_version": "2"})
	for _, job := range []*ct.NewJob{bySpec("", 0), byRelease()} {
		job.Args = []string{"/bin/cache-cli", "client"}
		rec := s.runJobWithToken(c, f.tenant, admin, job)
		c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
	}

	// Only a plugin's manifest counts: any app may have this meta.
	s.setResourceImage(c, f, map[string]string{"flynn.plugin.image_version": "1"})
	c.Assert(s.hc.db.Exec("UPDATE apps SET meta = meta - 'flynn-plugin' WHERE app_id = $1", f.plugin.ID), IsNil)
	job := byRelease()
	job.Args = []string{"/bin/cache-cli", "client"}
	rec := s.runJobWithToken(c, f.tenant, admin, job)
	c.Assert(rec.Code, Equals, 200, Commentf("%s", rec.Body.String()))
}
