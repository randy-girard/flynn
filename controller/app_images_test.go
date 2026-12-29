package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/buildtoken"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CORE-90: a user names the images of a release and of a one-off by their IDs. An ID is no
// secret (everybody who ever had a role on an app has seen those of the app), so the
// controller checks whose image it is.

// imagesFixture is the app of a user, and the images that the user can try to put into it.
type imagesFixture struct {
	mine, readable, metrics, foreign *ct.App
	release                          *ct.Release
	images                           map[string]string
}

func (s *S) newImagesFixture(c *C, name string) *imagesFixture {
	f := &imagesFixture{images: map[string]string{}}
	app := func(kind string) *ct.App {
		return s.createTestApp(c, &ct.App{Name: name + "-" + kind, OwnerAccount: "org:" + random.UUID()})
	}
	f.mine, f.readable, f.metrics, f.foreign = app("mine"), app("readable"), app("metrics"), app("foreign")
	released := func(key string, app *ct.App) *ct.Release {
		r := s.createTestRelease(c, app.ID, &ct.Release{})
		f.images[key] = r.ArtifactIDs[0]
		return r
	}
	uploaded := func(key string, app *ct.App, layersOf string) {
		uri := "http://blobstore.discoverd/tarreceive/apps/" + app.ID + "/images/" + random.UUID() + ".json"
		a := &ct.Artifact{}
		c.Assert(json.Unmarshal([]byte(buildArtifactBody(c, uri, "http://blobstore.discoverd/tarreceive/apps/"+layersOf+"/layers/{id}.squashfs", nil)), a), IsNil)
		f.images[key] = s.createTestArtifact(c, a).ID
	}
	f.release = released("of the app", f.mine)
	uploaded("uploaded for the app", f.mine, f.mine.ID)
	f.images["the slugrunner"] = s.createTestArtifact(c, &ct.Artifact{Meta: map[string]string{"flynn.component": "slugrunner-24"}}).ID
	released("of an app whose env the user reads", f.readable)
	released("of an app whose metrics the user reads", f.metrics)
	released("of another account", f.foreign)
	uploaded("uploaded for another account", f.foreign, f.foreign.ID)
	uploaded("with layers of another account", f.mine, f.foreign.ID)
	f.images["of the platform"] = s.createTestArtifact(c, &ct.Artifact{}).ID
	gone := released("of a deleted release", f.mine)
	// Another release has the image too, or it would be deleted with this one.
	s.createTestRelease(c, f.foreign.ID, &ct.Release{ArtifactIDs: gone.ArtifactIDs})
	_, err := s.c.DeleteRelease(f.mine.ID, gone.ID)
	c.Assert(err, IsNil)
	f.images["that does not exist"] = random.UUID()
	f.images["that is no ID"] = "../" + f.images["of another account"]
	return f
}

func (s *S) grantToken(c *C, grants map[string][]string) string {
	now := time.Now()
	in := &api.AccessToken{UserEmail: "scoped@flynn.test", IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(15 * time.Minute))}
	for app, perms := range grants {
		in.AppGrants = append(in.AppGrants, &api.AppGrant{AppId: app, Permissions: perms})
	}
	tok, err := s.tokenSigner.Sign(in)
	c.Assert(err, IsNil)
	return tok
}

// imageCallers are the tokens that can make a release of f.mine.
func (s *S) imageCallers(c *C, f *imagesFixture) map[string]string {
	build, err := buildtoken.MintReceive(s.tokenSigner, f.mine, time.Minute)
	c.Assert(err, IsNil)
	others := func(perms ...string) map[string][]string {
		return map[string][]string{
			f.mine.ID:     perms,
			f.readable.ID: {authz.PermAppRead},
			f.metrics.ID:  {authz.PermAppMetricsRead, authz.PermAppActivityRead},
		}
	}
	return map[string]string{
		"manage": s.grantToken(c, others(authz.PermAppWrite)),
		"admin":  s.grantToken(c, others(authz.PermAppAdmin)),
		"custom": s.grantToken(c, others(authz.PermAppEnvWrite, authz.PermAppJobsRun)),
		"build":  build,
	}
}

var imagesForUsers = map[string]bool{
	"of the app":                         true,
	"uploaded for the app":               true,
	"the slugrunner":                     true,
	"of an app whose env the user reads": true,
}

const imageRefused = "is not an image of this app"

func (s *S) TestAReleaseOfAUserHasImagesOfItsApp(c *C) {
	var f *imagesFixture
	for _, who := range []string{"manage", "admin", "custom", "build"} {
		// Its own apps for each: an image that one of them put into the app is one of the app.
		f = s.newImagesFixture(c, "core90-rel-"+who)
		token := s.imageCallers(c, f)[who]
		for what, id := range f.images {
			want := imagesForUsers[what] && !(who == "build" && what == "of an app whose env the user reads")
			own := f.images["of the app"]
			for how, body := range map[string]string{
				"artifacts":           fmt.Sprintf(`{"app_id":%q,"artifacts":[%q]}`, f.mine.ID, id),
				"the second artifact": fmt.Sprintf(`{"app_id":%q,"artifacts":[%q,%q]}`, f.mine.ID, f.images["the slugrunner"], id),
				"the old field":       fmt.Sprintf(`{"app_id":%q,"artifact":%q}`, f.mine.ID, id),
				"a process":           fmt.Sprintf(`{"app_id":%q,"artifacts":[%q],"processes":{"web":{"artifact":%q}}}`, f.mine.ID, own, id),
			} {
				if how == "the second artifact" && what == "the slugrunner" {
					continue // twice the same one is an error of the database
				}
				note := Commentf("%s, image %s in %s", who, what, how)
				code, answer := s.scopedStatus(c, http.MethodPost, token, "/releases", body)
				// A process runs one of the images of its release.
				if want && (how != "a process" || what == "of the app") {
					c.Assert(code, Equals, 200, Commentf("%s: %s", note.CheckCommentString(), answer))
					continue
				}
				c.Assert(code, Equals, 400, Commentf("%s: %s", note.CheckCommentString(), answer))
				if how == "a process" {
					continue
				}
				// The same answer for one that does not exist: nobody can look for images.
				c.Assert(strings.Contains(answer, imageRefused), Equals, true, Commentf("%s: %s", note.CheckCommentString(), answer))
				c.Assert(strings.Contains(answer, f.foreign.ID) || strings.Contains(answer, f.foreign.Name), Equals, false, note)
			}
		}
	}
	// The cluster key and an admin deploy every image.
	for what, id := range f.images {
		if what == "that does not exist" || what == "that is no ID" {
			continue
		}
		code, answer := s.keyStatus(c, http.MethodPost, "/releases", fmt.Sprintf(`{"app_id":%q,"artifacts":[%q]}`, f.mine.ID, id))
		c.Assert(code, Equals, 200, Commentf("cluster key, image %s: %s", what, answer))
	}
}

// The same with real users: a login and an access token name nobody's rights, and the
// controller looks up the role on each request.
func (s *S) TestTheRolesOfAnAppReleaseItsImages(c *C) {
	f := s.newImagesFixture(c, "core90-role")
	for role, may := range map[string]bool{"view": false, "deploy": false, "manage": true, "admin": true, "of another app": false} {
		name := "core90-" + strings.Replace(role, " ", "-", -1)
		u := s.createLoginUser(c, name+"@flynn.test", name, "correct horse battery 9", false)
		app, grant := f.mine, role
		if role == "of another app" {
			app, grant = f.foreign, "admin"
		}
		code, answer := s.keyStatus(c, http.MethodPost, "/apps/"+app.ID+"/collaborators", fmt.Sprintf(`{"email":%q,"role":%q}`, u.Email, grant))
		c.Assert(code, Equals, 200, Commentf("%s: %s", role, answer))
		login := s.signUser(c, u.ID, nil)
		code, answer = s.scopedStatus(c, http.MethodPost, login, "/tokens", `{"name":"core90","scopes":"user"}`)
		c.Assert(code, Equals, 200, Commentf("%s: %s", role, answer))
		pat := regexp.MustCompile(`flynn_pat_[^"]+`).FindString(answer)
		c.Assert(pat, Not(Equals), "")
		for kind, token := range map[string]string{"login": login, "access token": pat} {
			for what, want := range map[string]int{
				"of the app":                   200,
				"uploaded for the app":         200,
				"of another account":           400,
				"uploaded for another account": 400,
				"that does not exist":          400,
			} {
				if !may {
					want = 403
				}
				code, answer := s.scopedStatus(c, http.MethodPost, token, "/releases", fmt.Sprintf(`{"app_id":%q,"artifacts":[%q]}`, f.mine.ID, f.images[what]))
				c.Assert(code, Equals, want, Commentf("%s, %s, image %s: %s", role, kind, what, answer))
			}
		}
	}
}

func (s *S) TestAOneOffOfAUserHasImagesOfItsApp(c *C) {
	f := s.newImagesFixture(c, "core90-job")
	s.cc.AddHost(tu.NewFakeHostClient(fakeHostID(), false))
	// Older controllers let a user put any image into a process.
	old := s.createTestRelease(c, f.mine.ID, &ct.Release{Processes: map[string]ct.ProcessType{"web": {Artifact: f.images["of another account"]}}})
	for who, token := range s.imageCallers(c, f) {
		if who == "build" {
			continue
		}
		for what, id := range f.images {
			note := fmt.Sprintf("%s, image %s", who, what)
			code, answer := s.scopedStatus(c, http.MethodPost, token, "/apps/"+f.mine.ID+"/jobs", fmt.Sprintf(`{"release":%q,"args":["true"],"artifacts":[%q]}`, f.release.ID, id))
			if imagesForUsers[what] {
				c.Assert(code, Equals, 200, Commentf("%s: %s", note, answer))
				continue
			}
			c.Assert(code, Equals, 400, Commentf("%s: %s", note, answer))
			c.Assert(strings.Contains(answer, imageRefused), Equals, true, Commentf("%s: %s", note, answer))
		}
		code, answer := s.scopedStatus(c, http.MethodPost, token, "/apps/"+f.mine.ID+"/jobs", fmt.Sprintf(`{"release":%q,"type":"web","args":["true"]}`, old.ID))
		c.Assert(code, Equals, 400, Commentf("%s, a process with the image of another account: %s", who, answer))
	}
	code, answer := s.keyStatus(c, http.MethodPost, "/apps/"+f.mine.ID+"/jobs", fmt.Sprintf(`{"release":%q,"args":["true"],"artifacts":[%q]}`, f.release.ID, f.images["of another account"]))
	c.Assert(code, Equals, 200, Commentf("cluster key: %s", answer))
}

// An app can run the release of another app since before CORE-18. A change of its env goes on
// with the image that it runs.
func (s *S) TestAnAppKeepsTheImageThatItRuns(c *C) {
	f := s.newImagesFixture(c, "core90-cur")
	theirs := s.createTestRelease(c, f.foreign.ID, &ct.Release{})
	c.Assert(s.api.appRepo.SetRelease(f.mine, theirs.ID), IsNil)
	body := fmt.Sprintf(`{"app_id":%q,"artifacts":[%q]}`, f.mine.ID, theirs.ArtifactIDs[0])
	code, answer := s.scopedStatus(c, http.MethodPost, s.grantToken(c, map[string][]string{f.mine.ID: {authz.PermAppWrite}}), "/releases", body)
	c.Assert(code, Equals, 200, Commentf("%s", answer))
	// That is no way to the image for the users of a third app.
	body = fmt.Sprintf(`{"app_id":%q,"artifacts":[%q]}`, f.readable.ID, theirs.ArtifactIDs[0])
	token := s.grantToken(c, map[string][]string{f.readable.ID: {authz.PermAppWrite}, f.mine.ID: {authz.PermAppMetricsRead}})
	code, answer = s.scopedStatus(c, http.MethodPost, token, "/releases", body)
	c.Assert(code, Equals, 400, Commentf("%s", answer))
}

// flynn docker:push reads the last image of the app, to take what its ENV set out of the env.
func (s *S) TestAUserReadsTheImagesOfTheirApp(c *C) {
	f := s.newImagesFixture(c, "read-images")
	system := s.createTestApp(c, &ct.App{Name: "read-images-system", Meta: map[string]string{"flynn-system-app": "true"}})
	f.images["of a system app"] = s.createTestRelease(c, system.ID, &ct.Release{}).ArtifactIDs[0]
	both := s.createTestRelease(c, system.ID, &ct.Release{}).ArtifactIDs
	s.createTestRelease(c, f.mine.ID, &ct.Release{ArtifactIDs: both})
	f.images["of a system app and of the app"] = both[0]
	f.images["that is no ID"] = "not-an-id"

	grants := func(mine ...string) map[string][]string {
		return map[string][]string{
			f.mine.ID:     mine,
			f.readable.ID: {authz.PermAppRead},
			f.metrics.ID:  {authz.PermAppMetricsRead, authz.PermAppActivityRead},
			system.ID:     {authz.PermAppAdmin},
		}
	}
	mine := map[string]bool{"of the app": true, "of a system app and of the app": true}
	all := map[string]bool{"of an app whose env the user reads": true}
	for k := range mine {
		all[k] = true
	}
	now := time.Now()
	labelled := func(scope string) string {
		tok, err := s.tokenSigner.Sign(&api.AccessToken{Scopes: []string{scope}, IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(time.Minute)),
			AppGrants: []*api.AppGrant{{AppId: f.mine.ID, Permissions: []string{authz.PermAppAdmin, authz.PermPluginJob}}}})
		c.Assert(err, IsNil)
		return tok
	}
	const refused = `{"code":"forbidden","message":"this credential is not allowed to perform this operation on the controller","retry":false}`
	for who, t := range map[string]struct {
		token string
		reads map[string]bool
	}{
		"admin":                {s.grantToken(c, grants(authz.PermAppAdmin)), all},
		"manage":               {s.grantToken(c, grants(authz.PermAppWrite)), all},
		"view":                 {s.grantToken(c, grants(authz.PermAppRead)), all},
		"env only":             {s.grantToken(c, map[string][]string{f.mine.ID: {authz.PermAppEnvRead}}), mine},
		"without the env":      {s.grantToken(c, map[string][]string{f.mine.ID: {authz.PermAppActivityRead, authz.PermAppMetricsRead}}), nil},
		"another account":      {s.grantToken(c, map[string][]string{s.createTestApp(c, &ct.App{Name: "read-images-none"}).ID: {authz.PermAppAdmin}}), nil},
		"nobody":               {s.grantToken(c, nil), nil},
		"an events token":      {labelled(authz.ScopeEventsRead), nil},
		"a plugin job":         {labelled(authz.ScopePluginJob), nil},
		"a quota token":        {labelled(authz.ScopeAccountQuota), nil},
		"a token of a compile": {labelled(authz.ScopeBuildArtifacts), nil},
	} {
		for key, id := range f.images {
			code, body := s.scopedStatus(c, http.MethodGet, t.token, "/artifacts/"+id, "")
			comment := Commentf("%s reads the image %s: %d %s", who, key, code, body)
			if !t.reads[key] {
				c.Check(code, Equals, http.StatusForbidden, comment)
				c.Check(strings.TrimSpace(body), Equals, refused, comment)
				continue
			}
			c.Check(code, Equals, http.StatusOK, comment)
			c.Check(strings.Contains(body, id) && strings.Contains(body, `"manifest"`), Equals, true, comment)
		}
	}

	// What a push and the cluster read is as before.
	build, err := buildtoken.MintReceive(s.tokenSigner, f.mine, time.Minute)
	c.Assert(err, IsNil)
	for key, id := range f.images {
		want := http.StatusOK
		switch key {
		case "that does not exist":
			want = http.StatusNotFound
		case "that is no ID":
			continue
		}
		code, body := s.scopedStatus(c, http.MethodGet, build, "/artifacts/"+id, "")
		c.Check(code, Equals, want, Commentf("the push reads the image %s: %s", key, body))
		code, body = s.keyStatus(c, http.MethodGet, "/artifacts/"+id, "")
		c.Check(code, Equals, want, Commentf("the cluster reads the image %s: %s", key, body))
	}
}
