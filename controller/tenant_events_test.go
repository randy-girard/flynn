package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
)

func (s *S) addEvent(c *C, appID, objectID string, typ ct.EventType, payload interface{}) {
	c.Assert(data.CreateEvent(s.hc.db, &ct.Event{AppID: appID, ObjectID: objectID, ObjectType: typ}, payload), IsNil)
}

// NEW-249: the client follows the events of what it asked for, and the controller let no
// user read any. So `flynn scale` and `release:destroy` did nothing, and a deploy that
// went on was reported as refused.
func (s *S) TestUsersFollowTheirOwnWork(c *C) {
	name := "new249-" + random.String(8)
	owner := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	mate := s.createLoginUser(c, name+"-m@flynn.test", name+"-m", "pw", false)
	for who, token := range map[string]string{
		"login token of the owner": s.signLogin(c, owner.ID, nil),
		"access token":             s.storePAT(c, owner.ID, "user"),
		"collaborator":             s.signLogin(c, mate.ID, nil),
	} {
		client, err := controller.NewClientWithToken(s.srv.URL, token)
		c.Assert(err, IsNil)
		app := s.createTestApp(c, &ct.App{Name: "new249-" + random.String(8), OwnerAccount: "user:" + owner.ID})
		c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, mate.ID, "manage"), IsNil)
		procs := map[string]ct.ProcessType{"web": {}}
		first := s.createTestRelease(c, app.ID, &ct.Release{Processes: procs})
		second := s.createTestRelease(c, app.ID, &ct.Release{Processes: procs})
		old := s.createTestRelease(c, app.ID, &ct.Release{Processes: procs})
		s.createTestFormation(c, &ct.Formation{AppID: app.ID, ReleaseID: first.ID, Processes: map[string]int{"web": 1}})
		s.setAppRelease(c, app.ID, first.ID)

		var failed []string
		try := func(what string, do func() error) {
			done := make(chan error, 1)
			go func() { done <- do() }()
			select {
			case err := <-done:
				if err != nil {
					failed = append(failed, what+": "+err.Error())
				}
			case <-time.After(5 * time.Second):
				failed = append(failed, what+": no answer")
			}
		}
		try("scale", func() error {
			timeout := 4 * time.Second
			return client.ScaleAppRelease(app.Name, first.ID, ct.ScaleOptions{
				Processes: map[string]int{"web": 2}, Timeout: &timeout,
				ScaleRequestCallback: func(req *ct.ScaleRequest) {
					done := *req
					done.State = ct.ScaleRequestStateComplete
					c.Check(s.api.formationRepo.UpdateScaleRequest(&done), IsNil)
				},
			})
		})
		try("deploy", func() error {
			go func() {
				for i := 0; i < 100; i++ {
					if list, _ := s.c.DeploymentList(app.ID); len(list) > 0 && list[0].NewReleaseID == second.ID {
						s.addEvent(c, app.ID, list[0].ID, ct.EventTypeDeployment, ct.DeploymentEvent{AppID: app.ID, DeploymentID: list[0].ID, ReleaseID: second.ID, Status: "complete"})
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
			return client.DeployAppRelease(app.ID, second.ID, nil)
		})
		try("release:destroy", func() error {
			_, err := client.DeleteRelease(app.ID, old.ID)
			return err
		})
		try("job events", func() error {
			w, err := client.WatchJobEvents(app.Name, first.ID)
			if err == nil {
				w.Close()
			}
			return err
		})
		try("a deployment", func() error {
			list, err := client.DeploymentList(app.ID)
			if err != nil || len(list) == 0 {
				return err
			}
			st, err := client.StreamDeployment(list[0], make(chan *ct.DeploymentEvent))
			if err == nil {
				st.Close()
			}
			return err
		})
		if who != "collaborator" { // a role that may not delete the app
			try("apps:destroy", func() error {
				// The worker: the app goes first, with the access, and then the event comes.
				go func() {
					time.Sleep(200 * time.Millisecond)
					c.Check(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
					s.addEvent(c, app.ID, app.ID, ct.EventTypeAppDeletion, &ct.AppDeletionEvent{AppDeletion: &ct.AppDeletion{AppID: app.ID, DeletedReleases: []*ct.Release{first, second}}})
				}()
				res, err := client.DeleteApp(app.Name)
				if err == nil && (res.SummaryUnknown || len(res.DeletedReleases) != 2) {
					return fmt.Errorf("got %+v", res)
				}
				return err
			})
		}
		c.Check(failed, HasLen, 0, Commentf("%s", who))
	}
}

// What a user may read of the events is what the other routes show them (NEW-249).
func (s *S) TestWhichEventsAUserMayRead(c *C) {
	name := "new249-" + random.String(8)
	owner := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	viewer := s.createLoginUser(c, name+"-v@flynn.test", name+"-v", "pw", false)
	other := s.createLoginUser(c, name+"-o@flynn.test", name+"-o", "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + owner.ID})
	foreign := s.createTestApp(c, &ct.App{Name: name + "-f", OwnerAccount: "user:" + other.ID})
	system := s.createTestApp(c, &ct.App{Name: name + "-s", OwnerAccount: "user:" + owner.ID, Meta: map[string]string{"flynn-system-app": "true"}})
	c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, viewer.ID, "view"), IsNil)

	const secret = "s3cr3t-value"
	env := map[string]string{"TOKEN": secret}
	s.createTestRelease(c, app.ID, &ct.Release{Env: env})
	s.addEvent(c, app.ID, "job-web", ct.EventTypeJob, &ct.Job{UUID: "job-web", Type: "web"})
	s.addEvent(c, app.ID, "job-internal", ct.EventTypeJob, &ct.Job{UUID: "job-internal", Type: "slugrunner"})
	s.addEvent(c, app.ID, random.UUID(), ct.EventTypeDeployment, &ct.DeploymentEvent{Status: "failed", Error: "why it failed"})
	s.addEvent(c, app.ID, "s1", ct.EventTypeScaleRequest, &ct.ScaleRequest{ID: "s1"})
	s.addEvent(c, app.ID, app.ID, ct.EventTypeAppDeletion, &ct.AppDeletionEvent{Error: "try again", AppDeletion: &ct.AppDeletion{
		AppID:            app.ID,
		DeletedRoutes:    []*router.Route{{ID: "route-1", LegacyTLSKey: secret, Certificate: &router.Certificate{Key: secret}}},
		DeletedReleases:  []*ct.Release{{ID: "release-1", Env: env}, {ID: "release-2", Processes: map[string]ct.ProcessType{"web": {Env: env}}}},
		DeletedResources: []*ct.Resource{{ID: "resource-1", Env: env}},
	}})
	s.addEvent(c, app.ID, "release-1", ct.EventTypeReleaseDeletion, &ct.ReleaseDeletionEvent{ReleaseDeletion: &ct.ReleaseDeletion{
		AppID: app.ID, ReleaseID: "release-1", RemainingApps: []string{foreign.ID}, DeletedFiles: []string{"http://blobstore.discoverd/" + secret},
	}})
	s.addEvent(c, foreign.ID, "job-foreign", ct.EventTypeJob, &ct.Job{UUID: "job-foreign", Type: "web"})
	s.addEvent(c, system.ID, "job-system", ct.EventTypeJob, &ct.Job{UUID: "job-system", Type: "web"})

	const all = "app_deletion deployment job release_deletion scale_request"
	list := func(token, query string) (int, string, string) {
		code, body := s.scopedStatus(c, http.MethodGet, token, "/events?"+query, "")
		var events []*ct.Event
		seen := map[string]bool{}
		if code == http.StatusOK {
			c.Assert(json.Unmarshal([]byte(body), &events), IsNil)
		}
		for _, e := range events {
			seen[string(e.ObjectType)] = true
		}
		return code, strings.Join(slices.Sorted(maps.Keys(seen)), " "), body
	}
	for who, token := range map[string]string{
		"owner":  s.signLogin(c, owner.ID, nil),
		"PAT":    s.storePAT(c, owner.ID, "user"),
		"viewer": s.signLogin(c, viewer.ID, nil),
	} {
		for _, ref := range []string{app.ID, app.Name} {
			code, types, body := list(token, "app_id="+ref)
			c.Assert(code, Equals, http.StatusOK, Commentf("%s: %s", who, body))
			c.Assert(types, Equals, all, Commentf(who))
			for _, no := range []string{secret, "job-internal", "job-foreign", foreign.ID, "blobstore"} {
				c.Assert(strings.Contains(body, no), Equals, false, Commentf("%s sees %q: %s", who, no, body))
			}
			c.Assert(strings.Contains(body, "why it failed"), Equals, true)
		}
		// The CLI counts what was deleted.
		var gone []*ct.Event
		_, _, body := list(token, "object_types=app_deletion&app_id="+app.ID)
		c.Assert(json.Unmarshal([]byte(body), &gone), IsNil)
		c.Assert(gone, HasLen, 1)
		var e ct.AppDeletionEvent
		c.Assert(json.Unmarshal(gone[0].Data, &e), IsNil)
		c.Assert(e.Error, Equals, "try again")
		c.Assert(e.AppDeletion.AppID, Equals, app.ID)
		c.Assert([]int{len(e.AppDeletion.DeletedRoutes), len(e.AppDeletion.DeletedReleases), len(e.AppDeletion.DeletedResources)}, DeepEquals, []int{1, 2, 1})
		_, _, body = list(token, "object_types=release_deletion&app_id="+app.ID)
		c.Assert(json.Unmarshal([]byte(body), &gone), IsNil)
		var r ct.ReleaseDeletionEvent
		c.Assert(json.Unmarshal(gone[0].Data, &r), IsNil)
		c.Assert([]int{len(r.ReleaseDeletion.RemainingApps), len(r.ReleaseDeletion.DeletedFiles)}, DeepEquals, []int{1, 1})

		code, types, _ := list(token, "object_types=job,deployment&app_id="+app.ID)
		c.Assert(code, Equals, http.StatusOK)
		c.Assert(types, Equals, "deployment job")
		for _, typ := range []string{"release", "app_release", "resource", "route", "job,release", "volume", "nonsense"} {
			code, _, body := list(token, "object_types="+typ+"&app_id="+app.ID)
			c.Assert(code, Equals, http.StatusForbidden, Commentf("%s %s", who, typ))
			c.Assert(strings.Contains(body, "app_deletion, deployment, job, release_deletion, scale_request"), Equals, true, Commentf(body))
		}
		// An app that is not there looks like one of somebody else.
		_, _, want := list(token, "app_id="+foreign.ID)
		for _, query := range []string{"app_id=" + foreign.ID, "app_id=" + foreign.Name, "app_id=" + system.ID, "app_id=controller", "app_id=no-such-app", "app_id=" + random.UUID()} {
			code, _, body := list(token, query)
			c.Assert(code, Equals, http.StatusForbidden, Commentf("%s %s", who, query))
			c.Assert(body, Equals, want, Commentf("%s %s", who, query))
		}
		code, _, _ = list(token, "")
		c.Assert(code, Equals, http.StatusForbidden)
		code, _, _ = list(token, "object_types=job")
		c.Assert(code, Equals, http.StatusForbidden)
	}

	// One event by its id.
	ids := map[string]int64{}
	events, err := s.c.ListEvents(ct.ListEventsOptions{})
	c.Assert(err, IsNil)
	for _, e := range events {
		if e.AppID == app.ID || e.AppID == foreign.ID {
			ids[string(e.ObjectType)+" "+e.ObjectID] = e.ID
		}
		if e.AppID == app.ID && e.ObjectType == ct.EventTypeRelease {
			ids["release"] = e.ID
		}
	}
	token := s.signLogin(c, viewer.ID, nil)
	one := func(id int64) (int, string) {
		return s.scopedStatus(c, http.MethodGet, token, fmt.Sprintf("/events/%d", id), "")
	}
	code, body := one(ids["job job-web"])
	c.Assert(code, Equals, http.StatusOK, Commentf(body))
	code, body = one(ids["app_deletion "+app.ID])
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(strings.Contains(body, secret), Equals, false)
	_, want := one(ids["job job-foreign"])
	for what, id := range map[string]int64{"another app": ids["job job-foreign"], "no such event": 1 << 40} {
		code, body := one(id)
		c.Assert(code, Equals, http.StatusForbidden, Commentf(what))
		c.Assert(body, Equals, want, Commentf(what))
	}
	c.Assert(ids["release"], Not(Equals), int64(0))
	code, _ = one(ids["release"])
	c.Assert(code, Equals, http.StatusForbidden)
	code, _ = one(ids["job job-internal"])
	c.Assert(code, Equals, http.StatusNotFound)

	// The token of one app's events does not get the env of a deleted app either.
	watcher := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	code, _, body = list(watcher, "app_id="+app.ID)
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(strings.Contains(body, secret), Equals, false)
	// The cluster key gets all of it.
	code, body = s.scopedStatus(c, http.MethodGet, s.signLogin(c, "admin-sso", []string{"cluster:admin"}), "/events?object_types=app_deletion&app_id="+app.ID, "")
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(strings.Contains(body, secret), Equals, true)
}

// A role with one permission sees the events of that one.
func (s *S) TestEventsNeedThePermissionOfTheirRoute(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "new249-" + random.String(8)})
	for typ, perm := range map[string]string{
		"job": "app:jobs:read", "deployment": "app:activity:read", "scale_request": "app:scale:read", "release_deletion": "app:activity:read",
	} {
		s.addEvent(c, app.ID, random.UUID(), ct.EventType(typ), map[string]string{})
		for _, has := range []string{"app:jobs:read", "app:activity:read", "app:scale:read", "app:logs:read"} {
			// A user of the dashboard who has no user here: the grant is all there is.
			token := s.signLogin(c, "q3Jt0s9m1cYb2n8VvQf4xXyZ_-aBcDeFgHiJkLmNoPq", nil, &api.AppGrant{AppId: app.ID, Permissions: []string{has}})
			want := http.StatusForbidden
			if has == perm {
				want = http.StatusOK
			}
			code, body := s.scopedStatus(c, http.MethodGet, token, "/events?object_types="+typ+"&app_id="+app.ID, "")
			c.Assert(code, Equals, want, Commentf("%s with %s: %s", typ, has, body))
		}
	}
}

// A grant on an app with the name of a platform app opens nothing, as on all routes.
func (s *S) TestNoEventsOfAPlatformName(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "new249-" + random.String(8)})
	s.addEvent(c, app.ID, random.UUID(), ct.EventTypeJob, &ct.Job{Type: "web"})
	token := s.signLogin(c, "q3Jt0s9m1cYb2n8VvQf4xXyZ_-aBcDeFgHiJkLmNoPq", nil, &api.AppGrant{AppId: app.ID, Permissions: []string{"app:admin"}})
	ask := func() int {
		code, _ := s.scopedStatus(c, http.MethodGet, token, "/events?app_id="+app.ID, "")
		return code
	}
	c.Assert(ask(), Equals, http.StatusOK)
	c.Assert(s.hc.db.Exec("UPDATE apps SET name = 'flannel' WHERE app_id = $1", app.ID), IsNil)
	defer s.hc.db.Exec("UPDATE apps SET name = $2 WHERE app_id = $1", app.ID, app.Name)
	c.Assert(ask(), Equals, http.StatusForbidden)
}

// The stream of a user ends with their access to the app (CORE-48-F1).
func (s *S) TestAUsersEventStreamEndsWithTheApp(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	const sse = "text/event-stream"
	for what, tc := range map[string]struct {
		admin bool
		query string
		end   func(app *ct.App, u *ct.User)
	}{
		"collaborator removed": {query: "&object_types=job", end: func(app *ct.App, u *ct.User) {
			c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		}},
		"user suspended": {end: func(_ *ct.App, u *ct.User) { u.Suspended = true; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }},
		"user deleted":   {end: func(_ *ct.App, u *ct.User) { c.Assert(s.api.tenancy.DeleteUser(u.ID), IsNil) }},
		"app deleted": {end: func(app *ct.App, _ *ct.User) {
			c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
		}},
		// They are still a collaborator, but the stream was opened as an administrator.
		"administrator demoted": {admin: true, query: "&object_types=job", end: func(_ *ct.App, u *ct.User) {
			u.ClusterAdmin = false
			c.Assert(s.api.tenancy.UpdateUser(u), IsNil)
		}},
	} {
		name := "new249-" + random.String(8)
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", tc.admin)
		mate := s.createLoginUser(c, name+"-m@flynn.test", name+"-m", "pw", false)
		app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:" + name})
		for _, id := range []string{u.ID, mate.ID} {
			c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, id, "view"), IsNil)
		}
		path := "/events?app_id=" + app.Name + tc.query
		login := s.openStream(c, s.signLogin(c, u.ID, nil), path, sse)
		pat := s.openStream(c, s.storePAT(c, u.ID, "user"), path, sse)
		of := s.openStream(c, s.signLogin(c, mate.ID, nil), path, sse)
		login.mustGoOn(c, what)
		pat.mustGoOn(c, what)
		tc.end(app, u)
		login.mustEnd(c, what)
		pat.mustEnd(c, what)
		if what == "app deleted" {
			of.mustEnd(c, what)
		} else {
			of.mustGoOn(c, what+": somebody else")
		}
		for _, st := range []*openStream{login, pat, of} {
			st.res.Body.Close()
		}
	}
}
