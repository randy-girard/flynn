package main

import (
	"encoding/json"
	"net/http"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// CORE-90: the image allowlist of the cluster is also for one-off jobs.

const notInTheAllowlist = "is not in the cluster image allowlist"

// useImageAllowlist enforces an image allowlist until the function that it returns is called.
func (s *S) useImageAllowlist(c *C, allow ...string) func() {
	code, _ := s.putClusterPolicy(c, &ct.ClusterPolicy{ImageAllowlist: allow})
	c.Assert(code, Equals, http.StatusOK)
	enterprise := s.createTestApp(c, &ct.App{Name: enterprisePluginApp, Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}})
	return func() {
		c.Assert(s.hc.db.Exec(`UPDATE apps SET deleted_at = now() WHERE app_id = $1`, enterprise.ID), IsNil)
		s.putClusterPolicy(c, &ct.ClusterPolicy{})
	}
}

// checkRefusedImage checks that body is the answer to a release with an image that is not in the list.
func checkRefusedImage(c *C, body string, comment CommentInterface) {
	var e struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Detail  json.RawMessage `json:"detail"`
	}
	c.Assert(json.Unmarshal([]byte(body), &e), IsNil, comment)
	c.Check(e.Code, Equals, "validation_error", comment)
	c.Check(strings.Contains(e.Message, notInTheAllowlist), Equals, true, comment)
	c.Check(string(e.Detail), Equals, `{"field":"artifacts"}`, comment)
}

func (s *S) TestTheImageAllowlistIsForOneOffs(c *C) {
	hc := tu.NewFakeHostClient(fakeHostID(), false)
	s.cc.AddHost(hc)
	app := s.createTestApp(c, &ct.App{Name: "allowlist-one-offs"})
	image := func(uri string, meta map[string]string) string {
		if uri != "" {
			uri = "http://blobstore.discoverd/" + uri + "/apps/" + app.ID + "/images/" + random.UUID() + ".json"
		}
		return s.createTestArtifact(c, &ct.Artifact{URI: uri, Meta: meta}).ID
	}
	runner := image("", map[string]string{"flynn.component": "slugrunner-24"})
	slug, pushed := image("slugs", nil), image("tarreceive", nil)
	release := func(r *ct.Release) string { return s.createTestRelease(c, app.ID, r).ID }
	other := s.createTestRelease(c, "", &ct.Release{}).ArtifactIDs[0]
	// All of them are older than the list.
	listed := release(&ct.Release{ArtifactIDs: []string{runner, slug}})
	unlisted := release(&ct.Release{ArtifactIDs: []string{pushed}})
	both := release(&ct.Release{ArtifactIDs: []string{runner, pushed}, Processes: map[string]ct.ProcessType{
		"web": {Artifact: runner}, "worker": {Artifact: pushed},
	}})

	jobs := map[string]struct {
		job ct.NewJob
		ok  bool
	}{
		"the images of a release in the list":     {ct.NewJob{ReleaseID: listed}, true},
		"an image that the request brings":        {ct.NewJob{ReleaseID: listed, ArtifactIDs: []string{pushed}}, false},
		"an image over one in the list":           {ct.NewJob{ReleaseID: listed, ArtifactIDs: []string{runner, pushed}}, false},
		"an image of the list from the request":   {ct.NewJob{ReleaseID: unlisted, ArtifactIDs: []string{runner, slug}}, true},
		"a release older than the list":           {ct.NewJob{ReleaseID: unlisted}, false},
		"all images of a release":                 {ct.NewJob{ReleaseID: both}, false},
		"a process with an image in the list":     {ct.NewJob{ReleaseID: both, Type: "web"}, true},
		"a process with an image not in the list": {ct.NewJob{ReleaseID: both, Type: "worker"}, false},
	}
	user := s.appBearer(c, app, authz.PermAppJobsRun, authz.PermAppActivityRead, authz.PermAppEnvRead)
	callers := map[string]func(path, body string) (int, string){
		"a user":      func(path, body string) (int, string) { return s.scopedStatus(c, http.MethodPost, user, path, body) },
		"the cluster": func(path, body string) (int, string) { return s.keyStatus(c, http.MethodPost, path, body) },
	}
	run := func(when string, list bool) {
		for who, post := range callers {
			for what, t := range jobs {
				for _, route := range []string{"jobs", "keyed-jobs"} {
					job := t.job
					job.Args = []string{"true"}
					if route == "keyed-jobs" {
						job.IdempotencyKey = random.UUID()
					}
					body, err := json.Marshal(job)
					c.Assert(err, IsNil)
					before := hostJobCount(hc)
					code, out := post("/apps/"+app.ID+"/"+route, string(body))
					comment := Commentf("%s, %s runs %s on %s: %d %s", when, who, what, route, code, out)
					if t.ok || !list {
						c.Check(code, Equals, http.StatusOK, comment)
						c.Check(hostJobCount(hc), Equals, before+1, comment)
						continue
					}
					c.Check(code, Equals, http.StatusBadRequest, comment)
					c.Check(hostJobCount(hc), Equals, before, comment)
					if code == http.StatusBadRequest {
						checkRefusedImage(c, out, comment)
					}
				}
			}
		}
	}
	run("without a list", false)
	// The list is only stored while the enterprise plugin is not installed.
	code, _ := s.putClusterPolicy(c, &ct.ClusterPolicy{ImageAllowlist: []string{"heroku-24"}})
	c.Assert(code, Equals, http.StatusOK)
	run("with a list that is not enforced", false)

	// A run that started before the list is answered again.
	keyed := `{"release":"` + unlisted + `","args":["true"],"idempotency_key":"before-the-list"}`
	code, first := s.keyStatus(c, http.MethodPost, "/apps/"+app.ID+"/keyed-jobs", keyed)
	c.Assert(code, Equals, http.StatusOK, Commentf("%s", first))

	off := s.useImageAllowlist(c, "heroku-24")
	defer func() { off() }()
	run("with a list", true)
	before := hostJobCount(hc)
	code, again := s.keyStatus(c, http.MethodPost, "/apps/"+app.ID+"/keyed-jobs", keyed)
	c.Check(code, Equals, http.StatusOK, Commentf("%s", again))
	c.Check(hostJobCount(hc), Equals, before)

	// An image that is not for the user is no more than that.
	code, out := s.scopedStatus(c, http.MethodPost, user, "/apps/"+app.ID+"/jobs", `{"release":"`+listed+`","artifacts":["`+other+`"]}`)
	c.Check(code, Equals, http.StatusBadRequest)
	c.Check(strings.Contains(out, notInTheAllowlist), Equals, false, Commentf("%s", out))

	// A limit of the runtime is for a new release, not for a job.
	off()
	limits := release(&ct.Release{ArtifactIDs: []string{runner}, Processes: map[string]ct.ProcessType{"web": {Resources: customCPU()}}})
	off = s.useImageAllowlist(c, "heroku-24")
	code, _ = s.putClusterPolicy(c, &ct.ClusterPolicy{ImageAllowlist: []string{"heroku-24"}, DisableCustomCPU: true})
	c.Assert(code, Equals, http.StatusOK)
	code, out = s.scopedStatus(c, http.MethodPost, user, "/apps/"+app.ID+"/jobs", `{"release":"`+limits+`","type":"web"}`)
	c.Check(code, Equals, http.StatusOK, Commentf("%s", out))
}

// What the platform and its plugins run is not in a list of the images of users.
func (s *S) TestTheImageAllowlistLeavesPlatformJobsAlone(c *C) {
	f := s.newPluginJobFixture(c)
	system := s.createTestApp(c, &ct.App{Name: "allowlist-system", Meta: map[string]string{"flynn-system-app": "true"}})
	systemRel := s.createTestRelease(c, system.ID, &ct.Release{})
	pushed := s.createTestArtifact(c, &ct.Artifact{URI: "http://blobstore.discoverd/tarreceive/apps/" + f.tenant.ID + "/images/1.json"}).ID
	tenantRel := s.createTestRelease(c, f.tenant.ID, &ct.Release{ArtifactIDs: []string{pushed}})
	otherRel := s.createTestRelease(c, "", &ct.Release{})
	defer s.useImageAllowlist(c, "heroku-24")()

	admin := &authorizer.Token{ClusterKey: true}
	resource := &ct.PluginJobRequest{Plugin: f.plugin.Name, Resource: f.resource.Name}
	for what, t := range map[string]struct {
		app *ct.App
		tok *authorizer.Token
		job ct.NewJob
		ok  bool
	}{
		"a job of a system app":                      {system, admin, ct.NewJob{ReleaseID: systemRel.ID}, true},
		"redis:info":                                 {f.tenant, f.tok, ct.NewJob{Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, API: true}}, true},
		"redis:cli":                                  {f.tenant, f.tok, ct.NewJob{Plugin: resource}, true},
		"redis:cli of an operator":                   {f.tenant, admin, ct.NewJob{Plugin: resource}, true},
		"redis:cli of an old CLI":                    {f.tenant, f.tok, ct.NewJob{ReleaseID: f.resourceRel.ID}, true},
		"the release of a plugin, by an operator":    {f.tenant, admin, ct.NewJob{ReleaseID: f.pluginRel.ID}, true},
		"the release of another app, by an operator": {f.tenant, admin, ct.NewJob{ReleaseID: otherRel.ID}, false},
		"the app itself":                             {f.tenant, f.tok, ct.NewJob{ReleaseID: tenantRel.ID}, false},
		"redis:info with an own image":               {f.tenant, f.tok, ct.NewJob{Plugin: &ct.PluginJobRequest{Plugin: f.plugin.Name, API: true}, ArtifactIDs: []string{pushed}}, false},
		"redis:cli with an own image":                {f.tenant, f.tok, ct.NewJob{Plugin: resource, ArtifactIDs: []string{pushed}}, false},
		"redis:cli of an old CLI with an own image":  {f.tenant, f.tok, ct.NewJob{ReleaseID: f.resourceRel.ID, ArtifactIDs: []string{pushed}}, false},
		"an own image over the one of the resource":  {f.tenant, f.tok, ct.NewJob{Plugin: resource, ArtifactIDs: []string{f.resourceRel.ArtifactIDs[0], pushed}}, false},
	} {
		t.job.Args = []string{"true"}
		before := hostJobCount(f.hc)
		rec := s.runJobWithToken(c, t.app, t.tok, &t.job)
		comment := Commentf("%s: %d %s", what, rec.Code, rec.Body.String())
		if t.ok {
			c.Check(rec.Code, Equals, http.StatusOK, comment)
			c.Check(hostJobCount(f.hc), Equals, before+1, comment)
			continue
		}
		c.Check(rec.Code, Equals, http.StatusBadRequest, comment)
		c.Check(hostJobCount(f.hc), Equals, before, comment)
	}
}
