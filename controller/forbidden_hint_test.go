package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	api "github.com/randy-girard/flynn/controller/api"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CORE-30-F2: the controller marks a 403 with detail.hint app_grant only
// when a broader role on the app would have allowed the request. The CLI
// adds its advice about app roles to those, and to no other refusal.
func (s *S) TestForbiddenAppGrantHint(c *C) {
	a := s.createTestApp(c, &ct.App{Name: "core30f2-a"})
	b := s.createTestApp(c, &ct.App{Name: "core30f2-b"})
	grant := func(id string, p ...string) []*api.AppGrant {
		return []*api.AppGrant{{AppId: id, Permissions: p}}
	}
	admin := func(path, body string, out interface{}) {
		req, err := http.NewRequest("POST", s.srv.URL+path, strings.NewReader(body))
		c.Assert(err, IsNil)
		req.SetBasicAuth("", authKey)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		c.Assert(err, IsNil)
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		c.Assert(res.StatusCode, Equals, 200, Commentf("%s", raw))
		c.Assert(json.Unmarshal(raw, out), IsNil)
	}
	u := &ct.User{}
	admin("/users", `{"email":"core30f2@flynn.test","handle":"core30f2user","password":"correct horse battery 9"}`, u)
	admin("/apps/"+a.ID+"/collaborators", `{"email":"core30f2@flynn.test","role":"view"}`, &struct{}{})
	login := s.signUser(c, u.ID, nil)
	pat := func(scopes string) string {
		code, body := s.scopedStatus(c, http.MethodPost, login, "/tokens", `{"name":"p","scopes":"`+scopes+`"}`)
		c.Assert(code, Equals, 200, Commentf("%s", body))
		i := strings.Index(body, "flynn_pat_")
		c.Assert(i >= 0, Equals, true, Commentf("%s", body))
		return body[i : i+strings.Index(body[i:], `"`)]
	}
	patUser, patNone := pat("user"), pat("")
	scoped := func(uid string, scopes []string, grants []*api.AppGrant) string {
		now := time.Now()
		tok, err := s.tokenSigner.Sign(&api.AccessToken{
			UserId: uid, UserEmail: "x@flynn.test", IssueTime: timestamppb.New(now),
			ExpireTime: timestamppb.New(now.Add(15 * time.Minute)), Scopes: scopes, AppGrants: grants,
		})
		c.Assert(err, IsNil)
		return tok
	}
	dashView := s.signUser(c, "core30f2-dash", grant(a.ID, "app:read"))
	dashManage := s.signUser(c, "core30f2-dash", grant(a.ID, "app:write"))
	releaseA := `{"app_id":"` + a.ID + `","processes":{}}`
	releaseB := `{"app_id":"` + b.ID + `","processes":{}}`
	setRelease := `{"id":"x"}`
	for _, t := range []struct {
		who, tok, method, path, body string
		hint                         bool
	}{
		// an app role would have opened these
		{"dashboard View on a", dashView, "POST", "/releases", releaseA, true},
		{"dashboard View on a", dashView, "PUT", "/apps/" + a.ID + "/release", setRelease, true},
		{"dashboard View on a", dashView, "GET", "/apps/" + b.ID, "", true},
		{"dashboard View on a", dashView, "DELETE", "/apps/" + a.ID, "", true},
		{"dashboard Manage on a, release for b", dashManage, "POST", "/releases", releaseB, true},
		{"login user, View on a", login, "POST", "/releases", releaseA, true},
		{"login user, View on a", login, "PUT", "/apps/" + a.ID + "/release", setRelease, true},
		{"login user, View on a", login, "POST", "/apps/" + a.ID + "/collaborators", `{"email":"core30f2@flynn.test","role":"admin"}`, true},
		{"PAT with scope user", patUser, "PUT", "/apps/" + a.ID + "/release", setRelease, true},
		{"PAT with no scope", patNone, "PUT", "/apps/" + a.ID + "/release", setRelease, true},
		// no app role opens these
		{"login user", login, "GET", "/users", "", false},
		{"PAT with scope user", patUser, "GET", "/users", "", false},
		{"PAT with no scope", patNone, "GET", "/users", "", false},
		{"login user, another owner (the ticket case)", login, "POST", "/apps", `{"name":"core30f2-foreign","owner_account":"user:someone-else"}`, false},
		{"account:quota service token", scoped("billing", []string{"account:quota"}, nil), "GET", "/users", "", false},
		{"acme:issue service token", scoped("acme", []string{"acme:issue"}, nil), "GET", "/users", "", false},
		{"build token", scoped("build:x", []string{"build:artifacts"}, grant(a.ID, "app:write")), "GET", "/users", "", false},
	} {
		code, body := s.scopedStatus(c, t.method, t.tok, t.path, t.body)
		comment := Commentf("%s: %s %s -> %d %s", t.who, t.method, t.path, code, strings.TrimSpace(body))
		c.Assert(code, Equals, 403, comment)
		var je httphelper.JSONError
		c.Assert(json.Unmarshal([]byte(body), &je), IsNil, comment)
		c.Assert(httphelper.IsAppGrantForbidden(je), Equals, t.hint, comment)
	}
}
