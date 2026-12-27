package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"golang.org/x/net/context"
)

func TestRedactJobsAndRelease(t *testing.T) {
	jobs := []*ct.Job{
		{UUID: "1", Type: "web"},
		{UUID: "2", Type: "slugbuilder"},
		{UUID: "3", Type: "dockerbuilder"},
		{UUID: "4", Type: "worker"},
		{UUID: "5", Type: "slugrunner"},
	}
	got := redactJobs(jobs)
	if len(got) != 4 || got[0].Type != "web" || got[1].Type != "slugbuilder" || got[2].Type != "dockerbuilder" || got[3].Type != "worker" {
		t.Fatalf("redactJobs = %+v", got)
	}

	rel := &ct.Release{Processes: map[string]ct.ProcessType{
		"web":         {Args: []string{"web"}},
		"slugbuilder": {Args: []string{"/builder/build.sh"}},
		"worker":      {Args: []string{"worker"}},
	}}
	out := redactRelease(rel)
	if _, ok := out.Processes["slugbuilder"]; ok {
		t.Fatal("slugbuilder must be stripped from the release copy")
	}
	if _, ok := rel.Processes["slugbuilder"]; !ok {
		t.Fatal("redactRelease must not mutate the original")
	}
	if len(out.Processes) != 2 {
		t.Fatalf("processes = %v, want web and worker", out.Processes)
	}
}

func TestPreserveInternalProcessCounts(t *testing.T) {
	dst := map[string]int{"web": 2}
	stripInternalProcessCounts(dst)
	dst = preserveInternalProcessCounts(dst, map[string]int{"web": 9, "slugbuilder": 0})
	if dst["web"] != 2 {
		t.Fatalf("web = %d, want 2", dst["web"])
	}
	if dst["slugbuilder"] != 0 {
		t.Fatalf("slugbuilder = %d, want preserved 0", dst["slugbuilder"])
	}
}

func TestLockInternalProcessCounts(t *testing.T) {
	got := lockInternalProcessCounts(
		map[string]int{"web": 2, "slugbuilder": 0},
		map[string]int{"web": 5, "slugbuilder": 9},
	)
	if got["web"] != 5 || got["slugbuilder"] != 0 {
		t.Fatalf("got %v", got)
	}
	if lockInternalProcessCounts(nil, nil) != nil {
		t.Fatal("nil incoming must stay nil")
	}
}

func TestLogLineInternalProcess(t *testing.T) {
	if logLineInternalProcess([]byte(`{"process_type":"slugbuilder","msg":"build"}`)) {
		t.Fatal("slugbuilder log line is the git-push output and must stay visible")
	}
	if !logLineInternalProcess([]byte(`{"process_type":"slugrunner","msg":"boot"}`)) {
		t.Fatal("slugrunner log line must be hidden")
	}
	if logLineInternalProcess([]byte(`{"process_type":"web","msg":"hello"}`)) {
		t.Fatal("web log line must stay visible")
	}
}

func TestFilterInternalProcessLogs(t *testing.T) {
	in := io.NopCloser(strings.NewReader(
		`{"process_type":"web","msg":"hello"}` + "\n" +
			`{"process_type":"slugbuilder","msg":"build"}` + "\n" +
			`{"process_type":"slugrunner","msg":"boot"}` + "\n" +
			`{"process_type":"worker","msg":"ok"}` + "\n",
	))
	out, err := io.ReadAll(filterInternalProcessLogs(in))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, `"process_type":"web"`) || !strings.Contains(got, `"process_type":"worker"`) || !strings.Contains(got, `"msg":"build"`) {
		t.Fatalf("user and build logs missing: %s", got)
	}
	if strings.Contains(got, "slugrunner") {
		t.Fatalf("slugrunner leaked: %s", got)
	}
}

func TestRedactEventsDropsInternalJobs(t *testing.T) {
	jobWeb, _ := json.Marshal(ct.Job{UUID: "1", Type: "web"})
	jobSB, _ := json.Marshal(ct.Job{UUID: "2", Type: "slugbuilder"})
	scale, _ := json.Marshal(ct.ScaleRequest{
		OldProcesses: map[string]int{"web": 1, "slugbuilder": 0},
		NewProcesses: &map[string]int{"web": 2, "slugbuilder": 0},
	})
	got := redactEvents([]*ct.Event{
		{ObjectType: ct.EventTypeJob, Data: jobWeb},
		{ObjectType: ct.EventTypeJob, Data: jobSB},
		{ObjectType: ct.EventTypeScaleRequest, Data: scale},
	})
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if dropInternalEvent(got[0]) {
		t.Fatal("web job event must stay")
	}
	var sr ct.ScaleRequest
	if err := json.Unmarshal(got[1].Data, &sr); err != nil {
		t.Fatal(err)
	}
	if _, ok := sr.OldProcesses["slugbuilder"]; ok {
		t.Fatal("slugbuilder must be stripped from scale events")
	}
	if sr.NewProcesses == nil || (*sr.NewProcesses)["web"] != 2 {
		t.Fatalf("web scale missing: %+v", sr.NewProcesses)
	}
}

func TestHideInternalRespectsClusterKey(t *testing.T) {
	app := &ct.App{Meta: map[string]string{}}
	jwt := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{Scopes: []string{"cluster:admin"}})
	if !hideInternal(jwt, app) {
		t.Fatal("dashboard JWT must hide internals on user apps")
	}
	key := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	if hideInternal(key, app) {
		t.Fatal("cluster key must still see internals")
	}
	sys := &ct.App{Meta: map[string]string{"flynn-system-app": "true"}}
	if hideInternal(jwt, sys) {
		t.Fatal("system apps stay visible to dashboard JWTs")
	}
}

func TestPreserveInternalProcessTypes(t *testing.T) {
	prev := &ct.Release{Processes: map[string]ct.ProcessType{
		"web":         {Args: []string{"web"}},
		"slugbuilder": {Args: []string{"/builder/build.sh"}, RuntimeProfile: "large"},
	}}
	got := preserveInternalProcessTypes(map[string]ct.ProcessType{
		"web":         {Args: []string{"web"}},
		"slugbuilder": {Args: []string{"hack"}, RuntimeProfile: "small"},
		"worker":      {Args: []string{"worker"}},
	}, prev)
	if _, ok := got["web"]; !ok {
		t.Fatal("web must stay")
	}
	if got["slugbuilder"].RuntimeProfile != "large" {
		t.Fatalf("slugbuilder limits must be taken from the previous release, got %+v", got["slugbuilder"])
	}
	if _, ok := got["worker"]; !ok {
		t.Fatal("worker must stay")
	}

	stripped := preserveInternalProcessTypes(map[string]ct.ProcessType{"slugbuilder": {RuntimeProfile: "small"}}, nil)
	if _, ok := stripped["slugbuilder"]; ok {
		t.Fatal("first release must not invent slugbuilder")
	}
}

func TestPresentReleaseHidesEnvWithoutEnvRead(t *testing.T) {
	app := &ct.App{ID: "app-1", Name: "shop"}
	rel := &ct.Release{
		ID:  "rel-1",
		Env: map[string]string{"DATABASE_URL": "postgres://secret", "PLAIN": "ok"},
		Processes: map[string]ct.ProcessType{
			"web": {Args: []string{"bin/web"}, Env: map[string]string{"TOKEN": "sekret"}},
		},
	}
	with := func(perms ...string) context.Context {
		return context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{
			AppGrants: []authorizer.AppGrant{{AppID: app.ID, Permissions: perms}},
		})
	}

	got := presentRelease(with("app:logs:read"), app, rel)
	if len(got.Env) != 0 {
		t.Fatalf("logs-only release env = %v, want omitted", got.Env)
	}
	if len(got.Processes["web"].Env) != 0 {
		t.Fatalf("logs-only process env = %v, want omitted", got.Processes["web"].Env)
	}
	if len(got.Processes["web"].Args) != 1 || got.Processes["web"].Args[0] != "bin/web" {
		t.Fatalf("process command must stay, got %+v", got.Processes["web"])
	}
	if rel.Env["DATABASE_URL"] != "postgres://secret" || rel.Processes["web"].Env["TOKEN"] != "sekret" {
		t.Fatal("presentRelease must not mutate the stored release")
	}

	for _, perms := range [][]string{
		{"app:env:read"},
		{"app:env:write"},
		{"app:read"},
		{"app:write"},
		{"app:admin"},
	} {
		got = presentRelease(with(perms...), app, rel)
		if got.Env["DATABASE_URL"] != "postgres://secret" {
			t.Fatalf("perms %v release env = %v, want DATABASE_URL", perms, got.Env)
		}
		if got.Processes["web"].Env["TOKEN"] != "sekret" {
			t.Fatalf("perms %v process env = %v", perms, got.Processes["web"].Env)
		}
	}

	scale := presentRelease(with("app:scale:read"), app, rel)
	if len(scale.Env) != 0 || len(scale.Processes["web"].Env) != 0 {
		t.Fatalf("scale:read must not receive env: release=%v process=%v", scale.Env, scale.Processes["web"].Env)
	}

	admin := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	got = presentRelease(admin, app, rel)
	if got.Env["DATABASE_URL"] != "postgres://secret" {
		t.Fatalf("cluster key env = %v", got.Env)
	}
}

func TestHideInternalLimits(t *testing.T) {
	app := &ct.App{ID: "app-1", Name: "demo", Meta: map[string]string{}}
	jwt := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{Scopes: []string{"cluster:admin"}})
	if !hideInternalLimits(jwt, app) {
		t.Fatal("dashboard JWTs must not see builder limits on the release")
	}
	if !hideInternal(jwt, app) {
		t.Fatal("cluster admins still must not see builder jobs")
	}
	write := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{
		AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:write"}}},
	})
	if !hideInternalLimits(write, app) {
		t.Fatal("app:write must not see builder limits")
	}
	admin := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{
		AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:admin"}}},
	})
	if !hideInternalLimits(admin, app) {
		t.Fatal("app:admin must not see builder limits")
	}
	key := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	if hideInternalLimits(key, app) {
		t.Fatal("cluster key must still see builder limits")
	}
}

func TestStripPrivilegedProcessTypes(t *testing.T) {
	in := map[string]ct.ProcessType{
		"web": {
			HostNetwork:       true,
			HostPIDNamespace:  true,
			WriteableCgroups:  true,
			LinuxCapabilities: []string{"CAP_SYS_ADMIN"},
			Mounts:            []host.Mount{{Target: "/var/run/docker.sock", Location: "/sock"}},
			Profiles:          []host.JobProfile{host.JobProfileZFS},
			Args:              []string{"web"},
		},
	}
	out := stripPrivilegedProcessTypes(in)
	p := out["web"]
	if p.HostNetwork || p.HostPIDNamespace || p.WriteableCgroups || len(p.LinuxCapabilities) != 0 || len(p.Mounts) != 0 || len(p.Profiles) != 0 {
		t.Fatalf("privileged fields survived: %+v", p)
	}
	if len(p.Args) != 1 || p.Args[0] != "web" {
		t.Fatalf("args = %v", p.Args)
	}
	if !in["web"].HostNetwork {
		t.Fatal("strip must not mutate the input process type")
	}
}

func TestStripSystemAppMetaUnlessAdmin(t *testing.T) {
	jwt := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{
		AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:write"}}},
	})
	meta := map[string]string{"flynn-system-app": "true", "keep": "yes"}
	stripSystemAppMetaUnlessAdmin(jwt, meta)
	if _, ok := meta["flynn-system-app"]; ok {
		t.Fatal("tenants must not be able to mark an app as flynn-system-app")
	}
	if meta["keep"] != "yes" {
		t.Fatalf("meta = %v", meta)
	}

	admin := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	sys := map[string]string{"flynn-system-app": "true"}
	stripSystemAppMetaUnlessAdmin(admin, sys)
	if sys["flynn-system-app"] != "true" {
		t.Fatal("cluster key must still be able to create system apps")
	}
}

func tenantCtx() context.Context {
	return context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{
		AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:write"}}},
	})
}

func TestStripSystemAppMetaRemovesPluginAndDatastore(t *testing.T) {
	meta := map[string]string{"flynn-plugin": "true", "flynn-datastore": "true", "keep": "yes"}
	stripSystemAppMetaUnlessAdmin(tenantCtx(), meta)
	if _, ok := meta["flynn-plugin"]; ok {
		t.Fatal("tenant must not set flynn-plugin")
	}
	if _, ok := meta["flynn-datastore"]; ok {
		t.Fatal("tenant must not set flynn-datastore")
	}
	if meta["keep"] != "yes" {
		t.Fatalf("meta = %v", meta)
	}
	admin := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	m := map[string]string{"flynn-plugin": "true"}
	stripSystemAppMetaUnlessAdmin(admin, m)
	if m["flynn-plugin"] != "true" {
		t.Fatal("cluster key may set flynn-plugin")
	}
}

func TestSanitizeAppMetaUpdateRemovesPlugin(t *testing.T) {
	got := sanitizeAppMetaUpdate(tenantCtx(), nil, map[string]interface{}{
		"flynn-plugin": "true", "flynn-datastore": "true", "flynn-controller.x": "1", "keep": "yes",
	}).(map[string]string)
	if len(got) != 1 || got["keep"] != "yes" {
		t.Fatalf("meta = %v", got)
	}
	// non-string values must not bypass the sanitizer
	raw := sanitizeAppMetaUpdate(tenantCtx(), nil, map[string]interface{}{"flynn-plugin": "true", "n": 1})
	if m, ok := raw.(map[string]interface{}); !ok || m["flynn-plugin"] != nil {
		t.Fatalf("meta = %v", raw)
	}
	// existing reserved keys are preserved on update
	existing := &ct.App{Meta: map[string]string{"flynn-plugin": "true"}}
	got = sanitizeAppMetaUpdate(tenantCtx(), existing, map[string]string{"keep": "yes"}).(map[string]string)
	if got["flynn-plugin"] != "true" || got["keep"] != "yes" {
		t.Fatalf("meta = %v", got)
	}
}

func TestAppMetaSanitizersUseReservedKeys(t *testing.T) {
	for _, k := range []string{metaSystemApp, metaDatastore, metaPlugin, metaControllerPrefix + "app_name"} {
		if !reservedAppMetaKey(k) {
			t.Errorf("%s must be reserved", k)
		}
		meta := map[string]string{k: "x"}
		stripSystemAppMetaUnlessAdmin(tenantCtx(), meta)
		if len(meta) != 0 {
			t.Errorf("create sanitizer kept %s", k)
		}
		out := sanitizeAppMetaUpdate(tenantCtx(), nil, map[string]string{k: "x"}).(map[string]string)
		if len(out) != 0 {
			t.Errorf("update sanitizer kept %s", k)
		}
		jm := map[string]string{k: "x"}
		stripReservedJobMeta(jm)
		if len(jm) != 0 {
			t.Errorf("job sanitizer kept %s", k)
		}
	}
}

func TestRedactLogLineOmitsReleaseEnv(t *testing.T) {
	rel := &ct.Release{
		Env: map[string]string{
			"DATABASE_URL": "postgres://user:s3cret-db@10.0.0.1/app",
			"PLAIN":        "ok",
			"FLAG":         "true",
		},
		Processes: map[string]ct.ProcessType{
			"web": {Env: map[string]string{"TOKEN": "web-token-secret"}},
		},
	}
	line := []byte(`{"process_type":"web","msg":"connecting postgres://user:s3cret-db@10.0.0.1/app token=web-token-secret flag=true status=ok"}`)
	got := string(redactLogLine(line, releaseLogSecrets(rel)))
	if strings.Contains(got, "s3cret-db") || strings.Contains(got, "web-token-secret") {
		t.Fatalf("release env leaked into log line: %s", got)
	}
	if !strings.Contains(got, "connecting") || !strings.Contains(got, "flag=true") || !strings.Contains(got, "status=ok") {
		t.Fatalf("non-secret log text changed: %s", got)
	}
	if !strings.Contains(got, logRedacted) {
		t.Fatalf("want %s marker: %s", logRedacted, got)
	}

	// A quote in the env value is JSON-escaped inside the log line.
	quoted := &ct.Release{Env: map[string]string{"PASS": `pass"word-secret`}}
	escaped, err := json.Marshal(`token=pass"word-secret`)
	if err != nil {
		t.Fatal(err)
	}
	raw := append([]byte(`{"msg":`), escaped...)
	raw = append(raw, '}')
	got = string(redactLogLine(raw, releaseLogSecrets(quoted)))
	if strings.Contains(got, "word-secret") {
		t.Fatalf("json-escaped release env leaked: %s", got)
	}
}

func TestRedactLogStreamOmitsReleaseEnv(t *testing.T) {
	rel := &ct.Release{Env: map[string]string{"DATABASE_URL": "postgres://user:s3cret-db@10.0.0.1/app"}}
	in := io.NopCloser(strings.NewReader("{\"msg\":\"postgres://user:s3cret-db@10.0.0.1/app\"}\n{\"msg\":\"hello\"}\n"))
	rc := redactLogSecrets(in, releaseLogSecrets(rel))
	defer rc.Close()
	buf, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	got := string(buf)
	if strings.Contains(got, "s3cret-db") {
		t.Fatalf("stream leaked release env: %s", got)
	}
	if !strings.Contains(got, "hello") || !strings.Contains(got, logRedacted) {
		t.Fatalf("stream = %s", got)
	}
}

func TestPresentEventRedactsAppReleaseAndResourceEnv(t *testing.T) {
	const secret = "core09-secret"
	rel := func() *ct.Release {
		return &ct.Release{ID: "r1", Env: map[string]string{"K": secret}, Processes: map[string]ct.ProcessType{"web": {Env: map[string]string{"P": secret}}}}
	}
	mk := func(typ ct.EventType, v interface{}) *ct.Event {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return &ct.Event{AppID: "app-1", ObjectType: typ, Data: b}
	}
	events := []*ct.Event{
		mk(ct.EventTypeAppRelease, &ct.AppRelease{PrevRelease: rel(), Release: rel()}),
		mk(ct.EventTypeResource, &ct.Resource{ID: "res", Env: map[string]string{"DB": secret}, Apps: []string{"app-1"}}),
		mk(ct.EventTypeResourceDeletion, &ct.Resource{ID: "res", Env: map[string]string{"DB": secret}, Apps: []string{"app-1"}}),
		mk(ct.EventTypeResourceAppDeletion, &ct.Resource{ID: "res", Env: map[string]string{"DB": secret}, Apps: []string{"app-1"}}),
	}
	app := &ct.App{ID: "app-1"}
	ctxWith := func(tok *authorizer.Token) context.Context {
		return context.WithValue(context.Background(), authz.TokenContextKey, tok)
	}
	events_only := ctxWith(&authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{authz.ScopeEventsRead}}}})
	envReader := ctxWith(&authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{authz.PermAppEnvRead}}}})
	admin := ctxWith(&authorizer.Token{ClusterKey: true})

	for _, ev := range events {
		shown := presentEvent(events_only, app, ev)
		if strings.Contains(string(shown.Data), secret) {
			t.Fatalf("%s event leaked env to events-only token: %s", ev.ObjectType, shown.Data)
		}
		if !strings.Contains(string(ev.Data), secret) {
			t.Fatalf("presentEvent mutated the stored %s event", ev.ObjectType)
		}
		// Appless resource events are redacted too.
		noApp := *ev
		noApp.AppID = ""
		if strings.Contains(string(presentEvent(events_only, nil, &noApp).Data), secret) {
			t.Fatalf("appless %s event leaked env", ev.ObjectType)
		}
		for name, ctx := range map[string]context.Context{"env reader": envReader, "admin": admin} {
			if !strings.Contains(string(presentEvent(ctx, app, ev).Data), secret) {
				t.Fatalf("%s lost env for %s", ev.ObjectType, name)
			}
		}
	}
	// Non-secret fields survive.
	shown := presentEvent(events_only, app, events[1])
	if !strings.Contains(string(shown.Data), `"id":"res"`) {
		t.Fatalf("resource metadata dropped: %s", shown.Data)
	}
}
