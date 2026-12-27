package main

import (
	"encoding/json"
	"net/http"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
)

// The stored event of a deleted app holds the env of its releases and resources and
// the keys of its routes, and that of a release names other apps and files. The token
// of one app's events may not read env or keys, and got all of it (NEW-249).
func (s *S) TestDeletionEventsGiveNoSecrets(c *C) {
	const secret = "s3cr3t-value"
	env := map[string]string{"TOKEN": secret}
	app := s.createTestApp(c, &ct.App{Name: "new249-" + random.String(8)})
	add := func(objectID string, typ ct.EventType, payload interface{}) {
		c.Assert(data.CreateEvent(s.hc.db.Exec, &ct.Event{AppID: app.ID, ObjectID: objectID, ObjectType: typ}, payload), IsNil)
	}
	add(app.ID, ct.EventTypeAppDeletion, &ct.AppDeletionEvent{Error: "try again", AppDeletion: &ct.AppDeletion{
		AppID:            app.ID,
		DeletedRoutes:    []*router.Route{{ID: "route-1", LegacyTLSKey: secret, Certificate: &router.Certificate{Key: secret}}},
		DeletedReleases:  []*ct.Release{{ID: "release-1", Env: env}, {ID: "release-2", Processes: map[string]ct.ProcessType{"web": {Env: env}}}},
		DeletedResources: []*ct.Resource{{ID: "resource-1", Env: env}},
	}})
	add("release-1", ct.EventTypeReleaseDeletion, &ct.ReleaseDeletionEvent{ReleaseDeletion: &ct.ReleaseDeletion{
		AppID: app.ID, ReleaseID: "release-1", RemainingApps: []string{"other-app"}, DeletedFiles: []string{"http://blobstore.discoverd/" + secret}, KeptFiles: 2,
	}})
	read := func(token, typ string) (string, *ct.Event) {
		code, body := s.scopedStatus(c, http.MethodGet, token, "/events?object_types="+typ+"&app_id="+app.ID, "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		var events []*ct.Event
		c.Assert(json.Unmarshal([]byte(body), &events), IsNil)
		c.Assert(events, HasLen, 1)
		return body, events[0]
	}

	watcher := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	body, event := read(watcher, "app_deletion")
	c.Assert(strings.Contains(body, secret), Equals, false, Commentf(body))
	var a ct.AppDeletionEvent
	c.Assert(json.Unmarshal(event.Data, &a), IsNil)
	c.Assert(a.Error, Equals, "try again")
	c.Assert(a.AppDeletion.AppID, Equals, app.ID)
	c.Assert(a.AppDeletion.DeletedReleases, HasLen, 2)
	c.Assert(a.AppDeletion.DeletedReleases[1].ID, Equals, "release-2")
	c.Assert(a.AppDeletion.DeletedRoutes, HasLen, 1)
	c.Assert(a.AppDeletion.DeletedRoutes[0].ID, Equals, "route-1")
	c.Assert(a.AppDeletion.DeletedResources, HasLen, 1)
	c.Assert(a.AppDeletion.DeletedResources[0].ID, Equals, "resource-1")

	body, event = read(watcher, "release_deletion")
	c.Assert(strings.Contains(body, secret) || strings.Contains(body, "other-app"), Equals, false, Commentf(body))
	var r ct.ReleaseDeletionEvent
	c.Assert(json.Unmarshal(event.Data, &r), IsNil)
	c.Assert(r.ReleaseDeletion.ReleaseID, Equals, "release-1")
	c.Assert(r.ReleaseDeletion.RemainingApps, HasLen, 1)
	c.Assert(r.ReleaseDeletion.DeletedFiles, HasLen, 1)
	c.Assert(r.ReleaseDeletion.KeptFiles, Equals, 2)

	// One event by its id.
	for _, typ := range []string{"app_deletion", "release_deletion"} {
		_, event = read(watcher, typ)
		code, body := s.scopedStatus(c, http.MethodGet, watcher, "/events/"+jsonNumber(event.ID), "")
		c.Assert(code, Equals, http.StatusOK)
		c.Assert(strings.Contains(body, secret), Equals, false, Commentf(body))
	}

	// A cluster admin gets the event as it is.
	admin := s.signLogin(c, "admin-sso", []string{"cluster:admin"})
	body, _ = read(admin, "app_deletion")
	c.Assert(strings.Count(body, secret), Equals, 5)
	body, _ = read(admin, "release_deletion")
	c.Assert(strings.Contains(body, "other-app"), Equals, true)
}

// An add-on that is detached from one app lives on with its env, for the other apps.
func (s *S) TestDetachEventGivesNoEnv(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "new249d-" + random.String(8)})
	other := s.createTestApp(c, &ct.App{Name: "new249o-" + random.String(8)})
	resource, provider := s.provisionTestResource(c, "new249-"+random.String(8), []string{app.ID, other.ID})
	c.Assert(len(resource.Env) > 0, Equals, true)
	_, err := s.c.DeleteResourceApp(provider.ID, resource.ID, app.ID)
	c.Assert(err, IsNil)

	read := func(token string) (env map[string]string) {
		code, body := s.scopedStatus(c, http.MethodGet, token, "/events?object_types=resource_app_deletion&app_id="+app.ID, "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		var events []*ct.Event
		c.Assert(json.Unmarshal([]byte(body), &events), IsNil)
		c.Assert(events, HasLen, 1)
		var r ct.Resource
		c.Assert(json.Unmarshal(events[0].Data, &r), IsNil)
		c.Assert(r.ID, Equals, resource.ID)
		return r.Env
	}
	watcher := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	c.Assert(read(watcher), HasLen, 0)
	c.Assert(read(s.signLogin(c, "admin-sso", []string{"cluster:admin"})), DeepEquals, resource.Env)
}

func jsonNumber(id int64) string {
	b, _ := json.Marshal(id)
	return string(b)
}

// An event that cannot be read is dropped rather than passed on.
func (s *S) TestUnreadableDeletionEventIsDropped(c *C) {
	for _, typ := range []ct.EventType{ct.EventTypeAppDeletion, ct.EventTypeReleaseDeletion} {
		in := &ct.Event{ObjectType: typ, Data: json.RawMessage(`{"error":7,"app_deletion":{"app":"a","deleted_releases":[{"env":{"TOKEN":"s3cr3t"}}]},"release_deletion":{"deleted_files":["s3cr3t"]}}`)}
		out := countDeleted(in)
		c.Assert(strings.Contains(string(out.Data), "s3cr3t"), Equals, false, Commentf(string(out.Data)))
		c.Assert(strings.Contains(string(in.Data), "s3cr3t"), Equals, true)
	}
}
