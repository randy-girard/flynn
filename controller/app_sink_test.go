package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/buildtoken"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/servicetoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

const appSinkBody = `{"config":{"url":"syslog+tls://logs.example.com:6514","template":"hunter2"}}`

func decodeSinks(c *C, body string) (out []*ct.Sink) {
	c.Assert(json.Unmarshal([]byte(body), &out), IsNil, Commentf("%s", body))
	return out
}

func decodeSink(c *C, body string) *ct.Sink {
	out := &ct.Sink{}
	c.Assert(json.Unmarshal([]byte(body), out), IsNil, Commentf("%s", body))
	return out
}

// CORE-90: who makes, sees and removes the log sinks of an app.
func (s *S) TestWhoHasTheLogSinksOfAnApp(c *C) {
	name := "core90-" + random.String(8)
	user := func(who string) string {
		return s.createLoginUser(c, name+"-"+who+"@flynn.test", name+"-"+who, "pw", false).ID
	}
	owner := user("owner")
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + owner})
	theirs := user("other")
	s.createTestApp(c, &ct.App{Name: name + "-theirs", OwnerAccount: "user:" + theirs})
	role := func(role string) string {
		id := user(role)
		c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, id, role), IsNil)
		return s.signLogin(c, id, nil)
	}
	admin := s.createLoginUser(c, name+"-root@flynn.test", name+"-root", "pw", true)
	quota, err := servicetoken.Mint(s.tokenSigner, authz.ScopeAccountQuota, "billing", 0)
	c.Assert(err, IsNil)
	acme, err := servicetoken.Mint(s.tokenSigner, authz.ScopeACMEIssue, "acme", 0)
	c.Assert(err, IsNil)
	build, err := buildtoken.Mint(s.tokenSigner, app, 0)
	c.Assert(err, IsNil)
	grant := func(perms ...string) string { return s.appBearer(c, app, perms...) }

	path := "/apps/" + app.ID + "/sinks"
	for _, t := range []struct {
		who, token        string
		list, add, remove int
	}{
		{"the owner", s.signLogin(c, owner, nil), 200, 200, 200},
		{"an access token of the owner", s.storePAT(c, owner, "user"), 200, 200, 200},
		{"admin", role("admin"), 200, 200, 200},
		{"manage", role("manage"), 200, 200, 200},
		{"deploy", role("deploy"), 200, 403, 403},
		{"view", role("view"), 200, 403, 403},
		{"the user of another account", s.signLogin(c, theirs, nil), 403, 403, 403},
		{"a cluster admin", s.signLogin(c, admin.ID, []string{"cluster:admin"}), 200, 200, 200},
		{"a token with app:write", grant("app:write"), 200, 200, 200},
		{"a token for the sinks and the env", grant("app:sinks:write", "app:env:read"), 200, 200, 200},
		// The log of an app shows the values of its env only to who may read them. A sink
		// cannot know who reads it.
		{"a token for the sinks", grant("app:sinks:write"), 200, 403, 200},
		{"a token for the log", grant("app:logs:read"), 200, 403, 403},
		{"a token for the routes", grant("app:routes:write"), 403, 403, 403},
		{"a build", build, 200, 403, 403},
		{"the quota token", quota, 403, 403, 403},
		{"the acme token", acme, 403, 403, 403},
		{"the token of an event stream", s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}}), 403, 403, 403},
		{"nobody", "no-token", 401, 401, 401},
	} {
		sink := &ct.Sink{Kind: ct.SinkKindAppSyslog, AppID: app.ID, Config: rawJSON(`{"url":"syslog://logs.example.com:514","format":"rfc6587"}`)}
		c.Assert(s.api.sinkRepo.Add(sink), IsNil)
		list, body := s.scopedStatus(c, "GET", t.token, path, "")
		add, answer := s.scopedStatus(c, "POST", t.token, path, appSinkBody)
		remove, _ := s.scopedStatus(c, "DELETE", t.token, path+"/"+sink.ID, "")
		if list != t.list || add != t.add || remove != t.remove {
			c.Errorf("%s: list %d, add %d, remove %d, want %d, %d, %d (%s)", t.who, list, add, remove, t.list, t.add, t.remove, answer)
		}
		if list == 200 && !strings.Contains(body, sink.ID) {
			c.Errorf("%s: the sink is not in %s", t.who, body)
		}
		left, err := s.api.sinkRepo.ListApp(app.ID)
		c.Assert(err, IsNil)
		if got := slices.ContainsFunc(left, func(l *ct.Sink) bool { return l.ID == sink.ID }); got != (t.remove != 200) {
			c.Errorf("%s: the sink is still there: %v", t.who, got)
		}
		for _, l := range left {
			c.Assert(s.api.sinkRepo.Remove(l.ID), IsNil)
		}
		// The routes of the cluster stay for cluster admins.
		if t.who != "a cluster admin" {
			for _, method := range []string{"GET", "POST"} {
				if code, _ := s.scopedStatus(c, method, t.token, "/sinks", ""); code != 403 && code != 401 {
					c.Errorf("%s: %s /sinks: %d", t.who, method, code)
				}
			}
		}
	}
	// No user has the log of a platform app.
	for _, method := range []string{"GET", "POST"} {
		code, _ := s.scopedStatus(c, method, s.appBearer(c, &ct.App{ID: "controller", Name: "controller"}, "app:admin"), "/apps/controller/sinks", appSinkBody)
		c.Assert(code, Equals, 403)
	}
	system := s.createTestApp(c, &ct.App{Name: name + "-system", Meta: map[string]string{"flynn-system-app": "true"}})
	code, _ := s.scopedStatus(c, "POST", s.appBearer(c, system, "app:admin"), "/apps/"+system.ID+"/sinks", appSinkBody)
	c.Assert(code, Equals, 403)
}

func rawJSON(s string) *json.RawMessage {
	raw := json.RawMessage(s)
	return &raw
}

// What a user sends is not what is stored: the host relies on the kind and the app of a sink.
func (s *S) TestASinkOfAUserHasNoRights(c *C) {
	name := "core90-" + random.String(8)
	app := s.createTestApp(c, &ct.App{Name: name})
	other := s.createTestApp(c, &ct.App{Name: name + "-other"})
	token := s.appBearer(c, app, "app:write")
	path := "/apps/" + app.ID + "/sinks"

	id := random.UUID()
	code, body := s.scopedStatus(c, "POST", token, path, `{"id":"`+id+`","app_id":"`+app.ID+`","kind":"syslog","host_managed":true,`+appSinkBody[1:])
	c.Assert(code, Equals, 200, Commentf("%s", body))
	made := decodeSink(c, body)
	c.Assert(made.ID, Not(Equals), id)
	stored, err := s.api.sinkRepo.Get(made.ID)
	c.Assert(err, IsNil)
	c.Assert(stored.Kind, Equals, ct.SinkKindAppSyslog)
	c.Assert(stored.AppID, Equals, app.ID)
	c.Assert(stored.HostManaged, Equals, false)
	var cfg ct.SyslogSinkConfig
	c.Assert(json.Unmarshal(*stored.Config, &cfg), IsNil)
	c.Assert(cfg, DeepEquals, ct.SyslogSinkConfig{URL: "syslog+tls://logs.example.com:6514", Prefix: "hunter2", Format: ct.SyslogFormatRFC6587})

	for body, want := range map[string]string{
		`{}`: "config is missing",
		`{"app_id":"` + other.ID + `",` + appSinkBody[1:]:                                     "app_id",
		`{"kind":"otel","config":{"url":"http://logs.example.com"}}`:                          "kind",
		`{"kind":"logaggregator","config":{"addr":"10.0.0.1:514"}}`:                           "kind",
		`{"config":{"url":"syslog://10.0.0.1:514"}}`:                                          "not public",
		`{"config":{"url":"syslog://controller.discoverd:80"}}`:                               "internal",
		`{"config":{"url":"syslog://logs.example.com","template":"{{ .Config.Env.TOKEN }}"}}`: "plain text",
		`{"config":{"url":"syslog://logs.example.com","scope":"system"}}`:                     "lines of its app only",
	} {
		code, got := s.scopedStatus(c, "POST", token, path, body)
		if code != 400 || !strings.Contains(got, want) {
			c.Errorf("%s: %d %s, want 400 with %q", body, code, got, want)
		}
	}
	// Another app: neither with the ID of the sink nor with the one of the app.
	code, _ = s.scopedStatus(c, "POST", token, "/apps/"+other.ID+"/sinks", appSinkBody)
	c.Assert(code, Equals, 403)
	code, _ = s.scopedStatus(c, "DELETE", s.appBearer(c, other, "app:write"), "/apps/"+other.ID+"/sinks/"+made.ID, "")
	c.Assert(code, Equals, 404)
	code, body = s.scopedStatus(c, "GET", s.appBearer(c, other, "app:write"), "/apps/"+other.ID+"/sinks", "")
	c.Assert(code, Equals, 200)
	c.Assert(body, Equals, "[]")
	code, _ = s.scopedStatus(c, "DELETE", token, path+"/no-id", "")
	c.Assert(code, Equals, 404)
	left, err := s.api.sinkRepo.ListApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(left, HasLen, 1)
}

// The key for the log service is in the prefix. Whoever joins the app later does not get it.
func (s *S) TestTheSecretOfASinkIsNotShown(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core90-" + random.String(8)})
	token := s.appBearer(c, app, "app:admin")
	path := "/apps/" + app.ID + "/sinks"
	hidden := func(what string, code int, body string) {
		c.Assert(code, Equals, 200, Commentf("%s: %s", what, body))
		if strings.Contains(body, "hunter2") || !strings.Contains(body, "logs.example.com:6514") || !strings.Contains(body, "[redacted]") {
			c.Errorf("%s: %s", what, body)
		}
	}
	code, body := s.scopedStatus(c, "POST", token, path, appSinkBody)
	hidden("the answer", code, body)
	sink := decodeSink(c, body)
	code, body = s.scopedStatus(c, "GET", token, path, "")
	hidden("the list", code, body)
	code, body = s.keyStatus(c, "GET", path, "")
	hidden("the list for the cluster key", code, body)

	watcher := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	code, body = s.scopedStatus(c, "GET", watcher, "/events?app_id="+app.ID+"&object_types=sink", "")
	hidden("the events of the app", code, body)
	// The scheduler and the operator get it: a host needs it.
	code, body = s.keyStatus(c, "GET", "/sinks", "")
	c.Assert(code, Equals, 200)
	c.Assert(strings.Contains(body, "hunter2"), Equals, true)

	code, body = s.scopedStatus(c, "DELETE", token, path+"/"+sink.ID, "")
	hidden("the removed one", code, body)
	code, body = s.scopedStatus(c, "GET", watcher, "/events?app_id="+app.ID+"&object_types=sink_deletion", "")
	c.Assert(code, Equals, 200)
	c.Assert(strings.Contains(body, sink.ID), Equals, true, Commentf("%s", body))
	c.Assert(strings.Contains(body, "hunter2"), Equals, false)
}

// A cluster admin can do for an app what the others cannot, and the others do not see it.
func (s *S) TestTheSinkOfAClusterAdmin(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core90-" + random.String(8)})
	token := s.appBearer(c, app, "app:admin")
	path := "/apps/" + app.ID + "/sinks"
	code, body := s.keyStatus(c, "POST", path, `{"kind":"syslog","config":{"url":"syslog://u:hunter2@10.0.0.1:514","template":"{{ .ID }}"}}`)
	c.Assert(code, Equals, 200, Commentf("%s", body))
	c.Assert(strings.Contains(body, "hunter2"), Equals, false)
	sink := decodeSink(c, body)
	stored, err := s.api.sinkRepo.Get(sink.ID)
	c.Assert(err, IsNil)
	c.Assert(stored.Kind, Equals, ct.SinkKindSyslog)
	c.Assert(stored.AppID, Equals, app.ID)

	code, body = s.scopedStatus(c, "GET", token, path, "")
	c.Assert(code, Equals, 200)
	c.Assert(body, Equals, "[]")
	code, _ = s.scopedStatus(c, "DELETE", token, path+"/"+sink.ID, "")
	c.Assert(code, Equals, 404)
	watcher := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	code, body = s.scopedStatus(c, "GET", watcher, "/events?app_id="+app.ID+"&object_types=sink", "")
	c.Assert(code, Equals, 200)
	c.Assert(strings.Contains(body, "10.0.0.1"), Equals, false, Commentf("%s", body))

	// With the kind of the users it gets the checks of the users.
	code, _ = s.keyStatus(c, "POST", path, `{"kind":"app_syslog","config":{"url":"syslog://10.0.0.1:514"}}`)
	c.Assert(code, Equals, 400)
	code, body = s.keyStatus(c, "POST", path, `{"kind":"app_syslog",`+appSinkBody[1:])
	c.Assert(code, Equals, 200, Commentf("%s", body))
	code, _ = s.scopedStatus(c, "DELETE", token, path+"/"+decodeSink(c, body).ID, "")
	c.Assert(code, Equals, 200)
	code, _ = s.keyStatus(c, "POST", "/sinks", `{"kind":"app_syslog","config":{"url":"syslog://10.0.0.1:514"}}`)
	c.Assert(code, Equals, 400)

	code, body = s.keyStatus(c, "GET", path, "")
	c.Assert(code, Equals, 200)
	c.Assert(decodeSinks(c, body), HasLen, 1)
	code, _ = s.keyStatus(c, "DELETE", path+"/"+sink.ID, "")
	c.Assert(code, Equals, 200)
}

func (s *S) TestAnAppHasAFewSinks(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core90-" + random.String(8)})
	token := s.appBearer(c, app, "app:write")
	path := "/apps/" + app.ID + "/sinks"
	for i := 0; i <= ct.MaxAppSinks; i++ { // a cluster admin has no limit, and takes nothing of the users' one
		c.Assert(s.c.CreateSink(&ct.Sink{Kind: ct.SinkKindSyslog, AppID: app.ID, Config: rawJSON(`{"url":"syslog://10.0.0.1"}`)}), IsNil)
	}

	var wg sync.WaitGroup
	codes := make(chan int, 3*ct.MaxAppSinks)
	for i := 0; i < cap(codes); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := s.scopedStatus(c, "POST", token, path, appSinkBody)
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for code := range codes {
		got[code]++
	}
	c.Assert(got, DeepEquals, map[int]int{200: ct.MaxAppSinks, 400: 2 * ct.MaxAppSinks})
	code, body := s.scopedStatus(c, "POST", token, path, appSinkBody)
	c.Assert(code, Equals, 400)
	c.Assert(strings.Contains(body, fmt.Sprintf("has %d log sinks", ct.MaxAppSinks)), Equals, true, Commentf("%s", body))

	_, body = s.scopedStatus(c, "GET", token, path, "")
	sinks := decodeSinks(c, body)
	c.Assert(sinks, HasLen, ct.MaxAppSinks)
	code, _ = s.scopedStatus(c, "DELETE", token, path+"/"+sinks[0].ID, "")
	c.Assert(code, Equals, 200)
	code, _ = s.scopedStatus(c, "POST", token, path, appSinkBody)
	c.Assert(code, Equals, 200)
}

// The scheduler hears at once that a sink is gone. Its deletion had the time of the sink, and the
// stream leaves out what is older than the list that it began with.
func (s *S) TestTheStreamHasTheDeletionOfASink(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core90-" + random.String(8)})
	add := func() *ct.Sink {
		sink := &ct.Sink{Kind: ct.SinkKindSyslog, AppID: app.ID, Config: rawJSON(`{"url":"syslog://10.0.0.1"}`)}
		c.Assert(s.c.CreateSink(sink), IsNil)
		return sink
	}
	old, inApp := add(), add()
	add()
	ch := make(chan *ct.Sink)
	stream, err := s.c.StreamSinks(nil, ch)
	c.Assert(err, IsNil)
	defer stream.Close()
	next := func(what string) *ct.Sink {
		select {
		case sink, ok := <-ch:
			c.Assert(ok, Equals, true, Commentf("%s: %v", what, stream.Err()))
			return sink
		case <-time.After(10 * time.Second):
			c.Fatalf("%s: nothing comes", what)
			return nil
		}
	}
	for next("the list").ID != "" {
	}
	_, err = s.c.DeleteSink(old.ID)
	c.Assert(err, IsNil)
	gone := next("the deletion")
	c.Assert(gone.ID, Equals, old.ID)
	c.Assert(gone.Config, IsNil)

	tx, err := s.hc.db.Begin()
	c.Assert(err, IsNil)
	c.Assert(data.DeleteAppSinks(tx, app.ID), IsNil)
	c.Assert(tx.Commit(), IsNil)
	ids := []string{next("the first of the app").ID, next("the second of the app").ID}
	c.Assert(slices.Contains(ids, inApp.ID), Equals, true)
	left, err := s.api.sinkRepo.ListApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(left, HasLen, 0)
	c.Assert(s.c.CreateSink(&ct.Sink{Kind: ct.SinkKindSyslog, AppID: random.UUID(), Config: rawJSON(`{}`)}), NotNil)
}
