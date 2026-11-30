package pluginjob

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugincaller"
)

const key = "cluster-key"

func TestClientUsesTheJobTokenAndURL(t *testing.T) {
	t.Setenv(ct.PluginJobTokenEnv, "job-token")
	t.Setenv(ct.PluginJobURLEnv, "http://controller.discoverd/apps/a1/plugin-api/")
	t.Setenv("CONTROLLER_KEY", key)
	if got := APIBase("http://redis-plugin.discoverd"); got != "http://controller.discoverd/apps/a1/plugin-api" {
		t.Fatalf("base %q", got)
	}
	req := httptest.NewRequest("GET", "/x", nil)
	SetAuth(req)
	if got := req.Header.Get("Authorization"); got != "Bearer job-token" {
		t.Fatalf("auth %q: the job token wins over any key in the env", got)
	}
}

func TestClientFallsBackToTheKey(t *testing.T) {
	t.Setenv(ct.PluginJobTokenEnv, "")
	t.Setenv(ct.PluginJobURLEnv, "")
	t.Setenv("CONTROLLER_KEY", key)
	if got := APIBase("http://redis-plugin.discoverd/"); got != "http://redis-plugin.discoverd" {
		t.Fatalf("base %q", got)
	}
	req := httptest.NewRequest("GET", "/x", nil)
	SetAuth(req)
	if _, pass, ok := req.BasicAuth(); !ok || pass != key {
		t.Fatalf("basic auth %v %q", ok, pass)
	}
}

func signed(t *testing.T, signKey string, c plugincaller.Caller, method, uri string) *http.Request {
	t.Helper()
	v, err := plugincaller.Sign(signKey, c, method, uri, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, uri, nil)
	plugincaller.SetHeader(r.Header, v)
	return r
}

func TestFromRequest(t *testing.T) {
	job := &plugincaller.PluginJob{AppID: "a1", AppName: "shop", JobID: "h-j1", Plugin: "self"}
	got, err := FromRequest(signed(t, key, plugincaller.Caller{PluginJob: job}, "GET", "/instances/r1"), key, "self")
	if err != nil || got == nil || got.AppID != "a1" || got.JobID != "h-j1" {
		t.Fatalf("caller %+v err %v", got, err)
	}
	for name, r := range map[string]*http.Request{
		"no header":     httptest.NewRequest("GET", "/instances/r1", nil),
		"other plugin":  signed(t, key, plugincaller.Caller{PluginJob: &plugincaller.PluginJob{AppID: "a1", JobID: "j", Plugin: "other"}}, "GET", "/instances/r1"),
		"no plugin job": signed(t, key, plugincaller.Caller{UserID: "u1"}, "GET", "/instances/r1"),
		"admin caller":  signed(t, key, plugincaller.Caller{Admin: true, PluginJob: job}, "GET", "/instances/r1"),
		"no app":        signed(t, key, plugincaller.Caller{PluginJob: &plugincaller.PluginJob{JobID: "j", Plugin: "self"}}, "GET", "/instances/r1"),
		"wrong key":     signed(t, "other-key", plugincaller.Caller{PluginJob: job}, "GET", "/instances/r1"),
	} {
		if c, err := FromRequest(r, key, "self"); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
	if _, err := FromRequest(signed(t, key, plugincaller.Caller{PluginJob: job}, "GET", "/x"), key, ""); err == nil {
		t.Error("accepted with no own app id")
	}
	if _, err := FromRequest(httptest.NewRequest("GET", "/x", nil), key, "self"); !errors.Is(err, ErrNoJob) {
		t.Errorf("no header: err %v, want ErrNoJob", err)
	}
}

type fakeLister struct {
	res map[string][]*ct.Resource
	err error
}

func (f fakeLister) AppResourceList(app string) ([]*ct.Resource, error) { return f.res[app], f.err }

func TestAttached(t *testing.T) {
	l := fakeLister{res: map[string][]*ct.Resource{
		"a1": {{Env: map[string]string{"FLYNN_REDIS": "redis-r1"}}, {Env: map[string]string{"FLYNN_POSTGRES": "pg-1"}}},
	}}
	job := &plugincaller.PluginJob{AppID: "a1"}
	if !Attached(l, job, "FLYNN_REDIS", "redis-r1") {
		t.Fatal("attached instance refused")
	}
	for _, tc := range []struct {
		l        Lister
		job      *plugincaller.PluginJob
		env, ins string
	}{
		{l, job, "FLYNN_REDIS", "redis-r2"},
		{l, job, "FLYNN_REDIS", "pg-1"},
		{l, &plugincaller.PluginJob{AppID: "a2"}, "FLYNN_REDIS", "redis-r1"},
		{l, job, "FLYNN_REDIS", ""},
		{l, nil, "FLYNN_REDIS", "redis-r1"},
		{fakeLister{err: errors.New("down")}, job, "FLYNN_REDIS", "redis-r1"},
	} {
		if Attached(tc.l, tc.job, tc.env, tc.ins) {
			t.Errorf("%+v %s=%s attached", tc.job, tc.env, tc.ins)
		}
	}
}

// NEW-88: a task that must reach the plugin's discoverd leader uses the
// controller's leader proxy in a plugin API job, def otherwise.
func TestLeaderAPIBase(t *testing.T) {
	t.Setenv(ct.PluginJobURLEnv, "http://controller.discoverd/apps/a1/plugin-api")
	t.Setenv(ct.PluginJobLeaderURLEnv, "http://controller.discoverd/apps/a1/plugin-api-leader/")
	if got := LeaderAPIBase("http://leader.kafka-plugin.discoverd"); got != "http://controller.discoverd/apps/a1/plugin-api-leader" {
		t.Fatalf("leader base %q", got)
	}
	t.Setenv(ct.PluginJobLeaderURLEnv, "")
	t.Setenv(ct.PluginJobURLEnv, "")
	if got := LeaderAPIBase("http://leader.kafka-plugin.discoverd/"); got != "http://leader.kafka-plugin.discoverd" {
		t.Fatalf("operator leader base %q", got)
	}
}

// NEW-89: a plugin without resources checks the starter's own permissions on
// the job's app, so it needs the whole caller, not only the job.
func TestCallerFromRequest(t *testing.T) {
	job := &plugincaller.PluginJob{AppID: "a1", AppName: "shop", JobID: "h-j1", Plugin: "self", UserID: "u1"}
	in := plugincaller.Caller{AppGrants: []plugincaller.AppGrant{{AppID: "a1", Permissions: []string{"plugin:job", "app:scale:write"}}}, PluginJob: job}
	c, err := CallerFromRequest(signed(t, key, in, "PUT", "/apps/shop/policy"), key, "self")
	if err != nil || c == nil || c.PluginJob == nil || c.PluginJob.UserID != "u1" {
		t.Fatalf("caller %+v err %v", c, err)
	}
	if !c.Can("a1", "app:scale:write") || c.Can("a1", "app:github:write") || c.Can("a2", "app:scale:write") {
		t.Fatalf("permissions %+v", c.AppGrants)
	}
	for name, r := range map[string]*http.Request{
		"other plugin": signed(t, key, plugincaller.Caller{PluginJob: &plugincaller.PluginJob{AppID: "a1", JobID: "j", Plugin: "other"}}, "GET", "/x"),
		"admin caller": signed(t, key, plugincaller.Caller{Admin: true, PluginJob: job}, "GET", "/x"),
		"user caller":  signed(t, key, plugincaller.Caller{UserID: "u1"}, "GET", "/x"),
	} {
		if c, err := CallerFromRequest(r, key, "self"); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
	if _, err := CallerFromRequest(httptest.NewRequest("GET", "/x", nil), key, "self"); !errors.Is(err, ErrNoJob) {
		t.Errorf("no header: err %v, want ErrNoJob", err)
	}
}
