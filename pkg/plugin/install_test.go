package plugin

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	router "github.com/randy-girard/flynn/router/types"
)

func writeAppPlugin(t *testing.T, dir, name string) {
	t.Helper()
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]interface{}{
		"name": name,
		"kind": "app",
		"app": map[string]interface{}{
			"processes": map[string]interface{}{
				"web": map[string]interface{}{"args": []string{"/bin/" + name}},
			},
		},
	})
}

func TestInstallRejectsGitHubRebuild(t *testing.T) {
	err := (&Installer{}).Install(InstallOptions{
		Source:  "https://github.com/acme/flynn-plugin-redis.git",
		Rebuild: true,
	})
	if err == nil || !strings.Contains(err.Error(), "--rebuild") {
		t.Fatalf("got %v", err)
	}
}

func TestInstallRefusesIncompatiblePluginRef(t *testing.T) {
	in := &Installer{FlynnVersion: "v20260919.0"}
	err := in.Install(InstallOptions{
		Source: "https://github.com/acme/flynn-plugin-redis.git",
		Ref:    "v20260920.0.1",
	})
	if err == nil || !strings.Contains(err.Error(), "v20260920.0") || !strings.Contains(err.Error(), "v20260919.0") {
		t.Fatalf("newer Flynn plugin must be refused: %v", err)
	}
	err = in.Update(InstallOptions{
		Source: "https://github.com/acme/flynn-plugin-redis.git",
		Ref:    "v1",
	})
	if err == nil || !strings.Contains(err.Error(), "v1") {
		t.Fatalf("non-calver --ref must be refused on a calver cluster: %v", err)
	}
	if err := in.refuseIncompatiblePlugin("v20260919.0.4"); err != nil {
		t.Fatalf("compatible patch must be allowed: %v", err)
	}
	dev := &Installer{FlynnVersion: "dev"}
	if err := dev.refuseIncompatiblePlugin("v20260920.0.1"); err != nil {
		t.Fatalf("dev Flynn skips calver refuse: %v", err)
	}
}

func TestInstallNoBuildWithoutDist(t *testing.T) {
	dir := t.TempDir()
	writeAppPlugin(t, dir, "widget")
	err := (&Installer{}).Install(InstallOptions{Source: dir, NoBuild: true, Yes: true})
	if err == nil || !strings.Contains(err.Error(), "--no-build") {
		t.Fatalf("got %v", err)
	}
}

func TestPluginImageBuildNeeded(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		opts      InstallOptions
		distReady bool
		want      bool
	}{
		{name: "install reuses dist", opts: InstallOptions{}, distReady: true, want: false},
		{name: "install builds when dist missing", opts: InstallOptions{}, distReady: false, want: true},
		{name: "install --rebuild", opts: InstallOptions{Rebuild: true}, distReady: true, want: true},
		{name: "update local checkout rebuilds", opts: InstallOptions{Update: true}, distReady: true, want: true},
		{name: "update --no-build reuses dist", opts: InstallOptions{Update: true, NoBuild: true}, distReady: true, want: false},
		{name: "--no-build never compiles", opts: InstallOptions{NoBuild: true}, distReady: false, want: false},
		{name: "--rebuild wins over --no-build", opts: InstallOptions{Rebuild: true, NoBuild: true}, distReady: false, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pluginImageBuildNeeded(tc.opts, tc.distReady); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestInstallMissingBuildScript(t *testing.T) {
	dir := t.TempDir()
	writeAppPlugin(t, dir, "widget")
	err := (&Installer{Stderr: io.Discard}).Install(InstallOptions{Source: dir, Yes: true})
	if err == nil || !strings.Contains(err.Error(), "plugin-build") {
		t.Fatalf("got %v", err)
	}
}

func TestInstallInvokesBuildHook(t *testing.T) {
	dir := t.TempDir()
	writeAppPlugin(t, dir, "widget")
	called := false
	err := (&Installer{
		Build: func(root string) error {
			called = true
			if root != dir {
				t.Fatalf("root=%s want %s", root, dir)
			}
			return fmt.Errorf("stop")
		},
	}).Install(InstallOptions{Source: dir, Yes: true})
	if !called {
		t.Fatal("Build was not called")
	}
	if err == nil || !strings.Contains(err.Error(), "plugin-build") {
		t.Fatalf("got %v", err)
	}
}

func TestWaitHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := waitHTTP(srv.Client(), srv.URL, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := waitHTTP(http.DefaultClient, "http://127.0.0.1:1", 0); err == nil {
		t.Fatal("zero timeout must fail")
	}
}

func TestRunBuildRequiresFlynnCheckout(t *testing.T) {
	isolateFlynnSourceRoot(t)
	in := &Installer{Stdout: io.Discard, Stderr: io.Discard}
	err := in.runBuild(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "DISCOVERD_AUTH_KEY") {
		t.Fatalf("got %v", err)
	}
}

func TestStartClusterUpgradesPostsAfterPing(t *testing.T) {
	t.Setenv("CONTROLLER_KEY", "cluster-secret")
	t.Setenv("AUTH_KEY", "")
	posted := false
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/cluster/upgrades", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method %s", r.Method)
		}
		_, pass, ok := r.BasicAuth()
		if !ok || pass != "cluster-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		posted = true
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"tasks":[],"skipped":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var log bytes.Buffer
	in := &Installer{HTTP: srv.Client(), Stdout: &log}
	m := &Manifest{
		Kind: KindResourceProvider,
		Wait: srv.URL + "/ping",
		Provider: &Provider{
			Name: "postgres",
			URL:  srv.URL + "/databases",
		},
	}
	in.startClusterUpgrades(m, nil)
	if !posted {
		t.Fatalf("expected POST /cluster/upgrades, log=%q", log.String())
	}
}

func TestStartClusterUpgradesIgnores404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster/upgrades" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	var log bytes.Buffer
	in := &Installer{HTTP: srv.Client(), Stdout: &log}
	m := &Manifest{
		Kind: KindResourceProvider,
		Wait: srv.URL + "/ping",
	}
	in.startClusterUpgrades(m, nil)
	if strings.Contains(log.String(), "instance upgrades:") {
		t.Fatalf("404 must be silent, log=%q", log.String())
	}
}

func TestPutFileAndBytes(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("method=%s", r.Method)
		}
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "layer.squashfs")
	if err := os.WriteFile(path, []byte("layer-bytes"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := putFile(srv.Client(), srv.URL+"/layers/a.squashfs", path); err != nil {
		t.Fatal(err)
	}
	if string(got) != "layer-bytes" {
		t.Fatalf("putFile body=%q", got)
	}
	if err := putBytes(srv.Client(), srv.URL+"/manifest.json", []byte("manifest")); err != nil {
		t.Fatal(err)
	}
	if string(got) != "manifest" {
		t.Fatalf("putBytes body=%q", got)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fail.Close()
	if err := putBytes(fail.Client(), fail.URL, []byte("x")); err == nil {
		t.Fatal("500 must fail")
	}
}

func TestDisplaySourceAndLogf(t *testing.T) {
	if got := displaySource(&Resolved{GitHub: &GitHubSource{Owner: "acme", Repo: "plug", Ref: "v1"}}, "/tmp"); got != "acme/plug@v1" {
		t.Fatalf("github display=%s", got)
	}
	if got := displaySource(&Resolved{}, "/tmp/plugin"); got != "/tmp/plugin" {
		t.Fatalf("local display=%s", got)
	}
	if got := displaySource(nil, "/tmp/plugin"); got != "/tmp/plugin" {
		t.Fatalf("nil display=%s", got)
	}

	in := &Installer{}
	in.logf("hello %s", "world")
	var buf bytes.Buffer
	in.Stdout = &buf
	in.logf("hello %s", "world")
	if !strings.Contains(buf.String(), "hello world") {
		t.Fatalf("log=%q", buf.String())
	}
}

func TestWaitHTTPRetriesThenOK(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := waitHTTP(srv.Client(), srv.URL, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("retries=%d", n)
	}
}

func TestWaitHTTPPerRequestTimeoutRetriesPastHungPeer(t *testing.T) {
	oldProbe, oldDelay := waitHTTPProbeTimeout, waitHTTPRetryDelay
	waitHTTPProbeTimeout = 50 * time.Millisecond
	waitHTTPRetryDelay = time.Millisecond
	defer func() {
		waitHTTPProbeTimeout = oldProbe
		waitHTTPRetryDelay = oldDelay
	}()

	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	start := time.Now()
	if err := waitHTTP(srv.Client(), srv.URL, time.Second); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("hung GET burned too much of the wait: %s", elapsed)
	}
	if n < 2 {
		t.Fatalf("retries=%d", n)
	}
}

func TestWaitHTTPLogSkipsFirstFailure(t *testing.T) {
	oldDelay, oldInterval := waitHTTPRetryDelay, waitHTTPLogInterval
	waitHTTPRetryDelay = time.Millisecond
	waitHTTPLogInterval = time.Hour
	defer func() {
		waitHTTPRetryDelay = oldDelay
		waitHTTPLogInterval = oldInterval
	}()

	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var logs []string
	if err := waitHTTPLog(srv.Client(), srv.URL, time.Second, func(format string, args ...interface{}) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 0 {
		t.Fatalf("first miss must not log, got %v", logs)
	}
}

func TestWaitHTTPLogAfterInterval(t *testing.T) {
	oldDelay, oldInterval := waitHTTPRetryDelay, waitHTTPLogInterval
	waitHTTPRetryDelay = time.Millisecond
	waitHTTPLogInterval = 15 * time.Millisecond
	defer func() {
		waitHTTPRetryDelay = oldDelay
		waitHTTPLogInterval = oldInterval
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var logs []string
	err := waitHTTPLog(srv.Client(), srv.URL, 40*time.Millisecond, func(format string, args ...interface{}) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	if err == nil {
		t.Fatal("must keep failing")
	}
	if len(logs) == 0 {
		t.Fatal("expected a still-waiting log after the interval")
	}
}

func TestWaitHTTPProgressDiscoverdServiceMissing(t *testing.T) {
	dialErr := fmt.Errorf(`Get "http://dashboard.discoverd/.well-known/status": object_not_found: service not found: "dashboard"`)
	if got := waitHTTPProgress(dialErr); got != "discoverd service not registered yet (web job still starting)" {
		t.Fatalf("progress=%q", got)
	}
	if got := waitHTTPProgress(fmt.Errorf("status 503 Service Unavailable")); got != "status 503 Service Unavailable" {
		t.Fatalf("other=%q", got)
	}
}

func TestWaitHTTPDoesNotSetClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := srv.Client()
	if c.Timeout != 0 {
		t.Fatalf("httptest client Timeout=%s", c.Timeout)
	}
	if err := waitHTTP(c, srv.URL, time.Second); err != nil {
		t.Fatal(err)
	}
	if c.Timeout != 0 {
		t.Fatalf("waitHTTP must not set Client.Timeout (blobstore PUTs share the client), got %s", c.Timeout)
	}
}

func TestPutFileMissingAndRunHookSecrets(t *testing.T) {
	if err := putFile(http.DefaultClient, "http://127.0.0.1/x", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file must fail")
	}

	root := t.TempDir()
	script := filepath.Join(root, "install.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nset -e\ntest \"$CONTROLLER_KEY\" = secret\ntest -n \"$FLYNN_PLUGIN_NAME\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	in := &Installer{Stdout: io.Discard, Stderr: io.Discard}
	m := &Manifest{Name: "widget", Kind: KindApp}
	if err := in.runHook(root, m, "install.sh", map[string]string{"CONTROLLER_KEY": "secret", "CLUSTER_DOMAIN": "example.local"}); err != nil {
		t.Fatal(err)
	}
	if err := in.runHook(root, m, "install.sh", map[string]string{"CONTROLLER_KEY": "wrong"}); err == nil {
		t.Fatal("hook must see injected CONTROLLER_KEY")
	}
}

func TestInstallHookAndRunHook(t *testing.T) {
	m := &Manifest{Name: "widget", Kind: KindApp}
	if m.installHook() != "" {
		t.Fatal("empty hooks")
	}
	m.Hooks = &Hooks{Install: "hooks/install.sh", Upgrade: "hooks/upgrade.sh", Uninstall: "hooks/uninstall.sh", Ready: "hooks/ready.sh"}
	if m.installHook() != "hooks/install.sh" {
		t.Fatal(m.installHook())
	}
	if m.upgradeHook() != "hooks/upgrade.sh" {
		t.Fatal(m.upgradeHook())
	}
	if m.readyHook() != "hooks/ready.sh" {
		t.Fatal(m.readyHook())
	}
	if m.deployHook(false) != "hooks/install.sh" {
		t.Fatal("first install must run hooks.install")
	}
	if m.deployHook(true) != "hooks/upgrade.sh" {
		t.Fatal("update must run hooks.upgrade")
	}
	m.Hooks.Upgrade = ""
	if m.deployHook(true) != "" {
		t.Fatal("update must not re-run hooks.install when upgrade is unset")
	}
	if m.uninstallHook() != "hooks/uninstall.sh" {
		t.Fatal(m.uninstallHook())
	}
	in := &Installer{}
	if err := in.runHook(t.TempDir(), m, "", nil); err != nil {
		t.Fatal(err)
	}
	err := in.runHook(t.TempDir(), m, "hooks/missing.sh", map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "hook") {
		t.Fatalf("missing hook must fail, got %v", err)
	}
}

func TestPluginScaleNoWaitWhenWaitURL(t *testing.T) {
	if pluginScaleNoWait(nil) {
		t.Fatal("nil manifest")
	}
	if pluginScaleNoWait(&Manifest{}) {
		t.Fatal("no wait URL must wait on ScaleAppRelease")
	}
	m := &Manifest{Wait: "http://dashboard.discoverd/.well-known/status"}
	if !pluginScaleNoWait(m) {
		t.Fatal("dashboard wait URL must skip the scale event-stream wait")
	}
}

func TestPluginAppLookupNamesPrefersManifestApp(t *testing.T) {
	m := &Manifest{
		Name: "dashboard",
		App:  AppSpec{Name: "dashboard-plugin"},
	}
	got := pluginAppLookupNames(m)
	if len(got) < 2 || got[0] != "dashboard-plugin" {
		t.Fatalf("prefer app name first, got %v", got)
	}
	seen := map[string]int{}
	for _, n := range got {
		seen[n]++
		if seen[n] > 1 {
			t.Fatalf("duplicate %q in %v", n, got)
		}
	}
	if seen["dashboard"] != 1 {
		t.Fatalf("aliases should include plugin name, got %v", got)
	}
}

func TestAcceptPluginAppIgnoresPlatformPostgres(t *testing.T) {
	platform := &ct.App{Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}}
	if acceptPluginApp(platform) != nil {
		t.Fatal("platform postgres must not count as the tenant plugin")
	}
	plugin := &ct.App{Name: "postgres-plugin", Meta: map[string]string{"flynn-plugin": "true", "flynn-system-app": "true"}}
	if acceptPluginApp(plugin) != plugin {
		t.Fatal("postgres-plugin")
	}
	if acceptPluginApp(nil) != nil {
		t.Fatal("nil")
	}
}

type providerStub struct {
	list      []*ct.Provider
	listErr   error
	created   *ct.Provider
	createErr error
	updated   []*ct.Provider
	updateErr error
	apps      []*ct.App
	appErr    error
	// oldController does not change the URL.
	oldController bool
}

func (s *providerStub) ProviderList() ([]*ct.Provider, error) {
	return s.list, s.listErr
}

func (s *providerStub) CreateProvider(p *ct.Provider) error {
	s.created = p
	return s.createErr
}

func (s *providerStub) UpdateProvider(p *ct.Provider) error {
	sent := *p
	s.updated = append(s.updated, &sent)
	if s.oldController {
		for _, stored := range s.list {
			if stored.ID == p.ID {
				p.URL = stored.URL
			}
		}
	}
	return s.updateErr
}

func (s *providerStub) AppList() ([]*ct.App, error) { return s.apps, s.appErr }

func ensureProvider(client providerClient, name, url string, tenantSafe bool) error {
	return (&Installer{}).ensureProvider(client, &ct.App{ID: "own", Name: name + "-plugin"}, &Provider{Name: name, URL: url, TenantSafe: tenantSafe})
}

// NEW-191: a plugin that is installed or updated can have another URL than the
// one before. A row that leads to another app of the system is not its own.
func TestEnsureProviderUpdatesTheURL(t *testing.T) {
	const next = "http://frobdb-plugin.discoverd/v2"
	system := func(id, name string) *ct.App {
		return &ct.App{ID: id, Name: name, Meta: map[string]string{"flynn-system-app": "true"}}
	}
	// Its service does not have the name of its app.
	plugin := func(id, name, provider string) *ct.App {
		app := system(id, name)
		app.Meta["flynn-plugin"], app.Meta[MetaPluginKind] = "true", KindResourceProvider
		app.Meta[MetaPluginRecord] = `{"provider": "` + provider + `"}`
		return app
	}
	for what, tc := range map[string]struct {
		url    string // of the row
		apps   []*ct.App
		appErr error
		old    bool   // controller
		want   string // the URL that is sent
		log    string
		fails  bool
	}{
		"another path":                 {"http://frobdb-plugin.discoverd/v1", []*ct.App{system("own", "frobdb-plugin")}, nil, false, next, "http://frobdb-plugin.discoverd/v1", false},
		"an app that is gone":          {"http://frob-plugin.discoverd/v1", []*ct.App{system("own", "frobdb-plugin")}, nil, false, next, "", false},
		"the name of a tenant's app":   {"http://frob-plugin.discoverd/v1", []*ct.App{{ID: "t", Name: "frob-plugin"}, {ID: "u", Name: "frob"}}, nil, false, next, "", false},
		"another server":               {"https://frob.example.com/", nil, nil, false, next, "", false},
		"another plugin":               {"http://frobdb-ha-plugin.discoverd/v1", []*ct.App{system("own", "frobdb-plugin"), system("ha", "frobdb-ha-plugin")}, nil, false, "", "frobdb-ha-plugin", false},
		"another plugin's record":      {"http://frobdb.discoverd/v1", []*ct.App{plugin("own", "frobdb-plugin", "frobdb"), plugin("ha", "frobdb-ha-plugin", "frobdb")}, nil, false, "", "frobdb-ha-plugin", false},
		"plugins of other providers":   {"http://frobdb.discoverd/v1", []*ct.App{plugin("own", "frobdb-plugin", "frobdb"), plugin("x", "demo-plugin", "demo")}, nil, false, next, "", false},
		"an appliance of older Flynns": {"http://frobdb-api.discoverd:80/v1", []*ct.App{system("own", "frobdb-plugin"), system("x", "frobdb")}, nil, false, "", "frobdb", false},
		// Its own app has the longest name that the service can belong to.
		"its own, next to such an appliance":  {"http://frobdb-plugin.discoverd/v1", []*ct.App{system("own", "frobdb-plugin"), system("x", "frobdb")}, nil, false, next, "", false},
		"its older one, next to an appliance": {"http://frobdb-plugin-api.discoverd/v1", []*ct.App{plugin("own", "frobdb-plugin", "frobdb"), system("x", "frobdb")}, nil, false, next, "", false},
		"the database of the platform":        {"http://postgres-api.discoverd/databases", nil, nil, false, "", "platform", false},
		"an older controller":                 {"http://frobdb-plugin.discoverd/v1", nil, nil, true, next, "older", false},
		"the apps cannot be listed":           {"http://frobdb-plugin.discoverd/v1", nil, fmt.Errorf("down"), false, "", "", true},
	} {
		t.Run(what, func(t *testing.T) {
			for _, safe := range []bool{false, true} {
				stub := &providerStub{list: []*ct.Provider{{ID: "p1", Name: "frobdb", URL: tc.url}}, apps: tc.apps, appErr: tc.appErr, oldController: tc.old}
				var log strings.Builder
				err := (&Installer{Stdout: &log}).ensureProvider(stub, &ct.App{ID: "own", Name: "frobdb-plugin"}, &Provider{Name: "frobdb", URL: next, TenantSafe: safe})
				if (err != nil) != tc.fails {
					t.Fatal(err)
				}
				if tc.fails {
					continue
				}
				var got []string
				for _, p := range stub.updated {
					got = append(got, p.ID+" "+p.URL)
					if p.TenantSafe != safe {
						t.Errorf("tenant_safe %v", p.TenantSafe)
					}
				}
				// The flag is about the service that the URL leads to.
				want := tc.want
				if want != "" {
					want = "p1 " + want
				}
				if strings.Join(got, ",") != want {
					t.Errorf("tenant_safe %v: sent %q, want %q", safe, got, want)
				}
				if !strings.Contains(log.String(), tc.log) {
					t.Errorf("log %q, want %q", log.String(), tc.log)
				}
			}
		})
	}
}

// An existing provider row keeps the tenant_safe value it was first created
// with unless ensureProvider syncs it, so a plugin that turns the flag on
// (or off) in a later release never reaches hosted tenants.
func TestEnsureProviderUpdatesTenantSafe(t *testing.T) {
	stub := &providerStub{list: []*ct.Provider{{ID: "p1", Name: "redis", URL: "http://redis-plugin.discoverd"}}}
	if err := ensureProvider(stub, "redis", "http://redis-plugin.discoverd", true); err != nil {
		t.Fatal(err)
	}
	if stub.created != nil {
		t.Fatal("must not recreate an existing provider")
	}
	if len(stub.updated) != 1 || stub.updated[0].ID != "p1" || !stub.updated[0].TenantSafe {
		t.Fatalf("want one update of p1 to tenant_safe=true, got %+v", stub.updated)
	}

	off := &providerStub{list: []*ct.Provider{{ID: "p2", Name: "redis", URL: "http://redis-plugin.discoverd", TenantSafe: true}}}
	if err := ensureProvider(off, "redis", "http://redis-plugin.discoverd", false); err != nil {
		t.Fatal(err)
	}
	if len(off.updated) != 1 || off.updated[0].ID != "p2" || off.updated[0].TenantSafe {
		t.Fatalf("want one update of p2 to tenant_safe=false, got %+v", off.updated)
	}

	same := &providerStub{list: []*ct.Provider{{ID: "p3", Name: "redis", URL: "http://redis-plugin.discoverd", TenantSafe: true}}}
	if err := ensureProvider(same, "redis", "http://redis-plugin.discoverd", true); err != nil {
		t.Fatal(err)
	}
	if len(same.updated) != 0 {
		t.Fatalf("unchanged flag must not update: %+v", same.updated)
	}

	failing := &providerStub{
		list:      []*ct.Provider{{ID: "p4", Name: "redis", URL: "http://redis-plugin.discoverd"}},
		updateErr: fmt.Errorf("denied"),
	}
	if err := ensureProvider(failing, "redis", "http://redis-plugin.discoverd", true); err == nil {
		t.Fatal("update error must fail ensureProvider")
	}
}

func TestEnsureProviderIdempotentAndCreates(t *testing.T) {
	existing := &providerStub{list: []*ct.Provider{{Name: "redis", URL: "http://redis-plugin.discoverd"}}}
	if err := ensureProvider(existing, "redis", "http://other", false); err != nil {
		t.Fatal(err)
	}
	if existing.created != nil {
		t.Fatal("must not recreate an existing provider")
	}

	created := &providerStub{}
	if err := ensureProvider(created, "redis", "http://redis-plugin.discoverd/clusters", true); err != nil {
		t.Fatal(err)
	}
	if created.created == nil || created.created.Name != "redis" || created.created.URL != "http://redis-plugin.discoverd/clusters" || !created.created.TenantSafe {
		t.Fatalf("%+v", created.created)
	}

	if err := ensureProvider(&providerStub{listErr: fmt.Errorf("down")}, "redis", "http://x", false); err == nil {
		t.Fatal("list error")
	}
	if err := ensureProvider(&providerStub{createErr: fmt.Errorf("denied")}, "redis", "http://x", false); err == nil {
		t.Fatal("create error")
	}
}

func TestMergeGoBinPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	goBin := filepath.Join(dir, "gobin")
	if err := os.Mkdir(goBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goBin, "go"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := mergeGoBinPath([]string{"FOO=bar", "PATH=/usr/bin"}, goBin)
	var path string
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			path = strings.TrimPrefix(e, "PATH=")
		}
	}
	wantPrefix := goBin + string(os.PathListSeparator)
	if !strings.HasPrefix(path, wantPrefix) {
		t.Fatalf("PATH=%q want prefix %q", path, wantPrefix)
	}
	again := mergeGoBinPath(env, goBin)
	for _, e := range again {
		if strings.HasPrefix(e, "PATH=") && strings.Count(e, goBin) != 1 {
			t.Fatalf("must not duplicate go bin: %s", e)
		}
	}
	if got := mergeGoBinPath([]string{"PATH=/usr/bin"}, filepath.Join(dir, "missing")); len(got) != 1 || got[0] != "PATH=/usr/bin" {
		t.Fatalf("missing go binary must leave env: %v", got)
	}
}

func TestGoOnPATH(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !goOnPATH([]string{"PATH=" + dir}) {
		t.Fatal("expected to find go on PATH")
	}
	if goOnPATH([]string{"PATH=/no/such/dir"}) {
		t.Fatal("missing go must be false")
	}
}

func TestEnsurePluginBuildGoKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	in := &Installer{}
	env, err := in.ensurePluginBuildGo([]string{"PATH=" + dir})
	if err != nil {
		t.Fatal(err)
	}
	if !goOnPATH(env) {
		t.Fatal("go should stay on PATH")
	}
}

func TestInstallerHTTPAndRunBuildMissing(t *testing.T) {
	in := &Installer{}
	if in.http() != http.DefaultClient {
		t.Fatal("default HTTP client")
	}
	in.persistInventory() // nil Client must be a no-op
	if err := in.runBuild(t.TempDir()); err == nil || !strings.Contains(err.Error(), "plugin-build") {
		t.Fatalf("missing plugin-build script: %v", err)
	}
}

type webhookHostStub struct {
	id        string
	listed    []*host.WebhookConfig
	listErr   error
	added     []webhookAdd
	addErr    error
	removed   []string
	removeErr error
}

type webhookAdd struct {
	id      string
	url     string
	headers map[string]string
}

func (s *webhookHostStub) ID() string { return s.id }

func (s *webhookHostStub) ListWebhooks() ([]*host.WebhookConfig, error) {
	return s.listed, s.listErr
}

func (s *webhookHostStub) AddWebhook(id, url string, headers map[string]string) (*host.WebhookConfig, error) {
	s.added = append(s.added, webhookAdd{id: id, url: url, headers: headers})
	if s.addErr != nil {
		return nil, s.addErr
	}
	return &host.WebhookConfig{ID: id, URL: url, Headers: headers}, nil
}

func (s *webhookHostStub) RemoveWebhook(id string) error {
	s.removed = append(s.removed, id)
	if s.removeErr != nil {
		return s.removeErr
	}
	return nil
}

func TestExpandWebhookSpecSecretEnv(t *testing.T) {
	url, headers, err := expandWebhookSpec(WebhookSpec{
		URL:       "http://${APP}.discoverd/webhooks/flynn",
		SecretEnv: "WEBHOOK_INGEST_SECRET",
		Headers:   map[string]string{"X-Extra": "v-${CLUSTER_DOMAIN}"},
	}, map[string]string{
		"APP":                   "dashboard",
		"WEBHOOK_INGEST_SECRET": "s3cret",
		"CLUSTER_DOMAIN":        "ex.local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if url != "http://dashboard.discoverd/webhooks/flynn" {
		t.Fatalf("url=%q", url)
	}
	if headers["X-Flynn-Webhook-Secret"] != "s3cret" || headers["X-Extra"] != "v-ex.local" {
		t.Fatalf("headers=%v", headers)
	}
	_, _, err = expandWebhookSpec(WebhookSpec{URL: "http://x", SecretEnv: "WEBHOOK_INGEST_SECRET"}, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "WEBHOOK_INGEST_SECRET") {
		t.Fatalf("empty secret: %v", err)
	}

	url, headers, err = expandWebhookSpec(WebhookSpec{
		URL:       "http://widget.discoverd/hook",
		SecretEnv: "WEBHOOK_INGEST_SECRET",
		Headers:   map[string]string{"X-Flynn-Webhook-Secret": "explicit"},
	}, map[string]string{"WEBHOOK_INGEST_SECRET": "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if headers["X-Flynn-Webhook-Secret"] != "explicit" {
		t.Fatalf("explicit secret header must win, got %v", headers)
	}

	url, headers, err = expandWebhookSpec(WebhookSpec{URL: "http://widget.discoverd/hook"}, nil)
	if err != nil || url != "http://widget.discoverd/hook" || headers != nil {
		t.Fatalf("no headers: url=%q headers=%v err=%v", url, headers, err)
	}

	_, _, err = expandWebhookSpec(WebhookSpec{URL: "ftp://widget.discoverd/hook"}, nil)
	if err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("ftp: %v", err)
	}
	_, _, err = expandWebhookSpec(WebhookSpec{URL: "${MISSING}"}, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("unexpanded: %v", err)
	}
	_, _, err = expandWebhookSpec(WebhookSpec{URL: "${EMPTY}"}, map[string]string{"EMPTY": ""})
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty expand: %v", err)
	}
}

func TestEnsureWebhooksRegistersAndIsIdempotent(t *testing.T) {
	stub := &webhookHostStub{id: "node1"}
	in := &Installer{
		Stdout: io.Discard,
		Hosts:  func() ([]WebhookHost, error) { return []WebhookHost{stub}, nil },
	}
	m := &Manifest{
		Name: "dashboard",
		Webhooks: []WebhookSpec{{
			URL:       "http://dashboard.discoverd/webhooks/flynn",
			SecretEnv: "WEBHOOK_INGEST_SECRET",
		}},
	}
	cluster := map[string]string{"WEBHOOK_INGEST_SECRET": "s3cret"}
	if err := in.ensureWebhooks(m, cluster); err != nil {
		t.Fatal(err)
	}
	if len(stub.added) != 1 || stub.added[0].url != "http://dashboard.discoverd/webhooks/flynn" {
		t.Fatalf("added=%+v", stub.added)
	}
	if stub.added[0].headers["X-Flynn-Webhook-Secret"] != "s3cret" {
		t.Fatalf("headers=%v", stub.added[0].headers)
	}
	wantID := pluginWebhookID("dashboard", "http://dashboard.discoverd/webhooks/flynn")
	if stub.added[0].id != wantID {
		t.Fatalf("id=%s want %s", stub.added[0].id, wantID)
	}

	stub.listed = []*host.WebhookConfig{{ID: "manual", URL: "http://dashboard.discoverd/webhooks/flynn"}}
	stub.added = nil
	if err := in.ensureWebhooks(m, cluster); err != nil {
		t.Fatal(err)
	}
	if len(stub.added) != 0 {
		t.Fatalf("must not duplicate an existing URL, added=%+v", stub.added)
	}

	if err := in.ensureWebhooks(&Manifest{Name: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	in.Hosts = func() ([]WebhookHost, error) { return nil, nil }
	if err := in.ensureWebhooks(m, cluster); err == nil {
		t.Fatal("no hosts must fail")
	}

	stub2 := &webhookHostStub{id: "node1"}
	in.Hosts = func() ([]WebhookHost, error) { return []WebhookHost{stub2}, fmt.Errorf("discoverd down") }
	if err := in.ensureWebhooks(m, cluster); err == nil || !strings.Contains(err.Error(), "discoverd down") {
		t.Fatalf("hosts error: %v", err)
	}

	failAdd := &webhookHostStub{id: "node1", addErr: fmt.Errorf("denied")}
	in.Hosts = func() ([]WebhookHost, error) { return []WebhookHost{failAdd}, nil }
	if err := in.ensureWebhooks(m, cluster); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("add error: %v", err)
	}

	failList := &webhookHostStub{id: "node1", listErr: fmt.Errorf("list failed")}
	in.Hosts = func() ([]WebhookHost, error) { return []WebhookHost{failList}, nil }
	if err := in.ensureWebhooks(m, cluster); err == nil || !strings.Contains(err.Error(), "list failed") {
		t.Fatalf("list error: %v", err)
	}

	n1 := &webhookHostStub{id: "n1"}
	n2 := &webhookHostStub{id: "n2"}
	in.Hosts = func() ([]WebhookHost, error) { return []WebhookHost{n1, n2}, nil }
	if err := in.ensureWebhooks(m, cluster); err != nil {
		t.Fatal(err)
	}
	if len(n1.added) != 1 || len(n2.added) != 1 {
		t.Fatalf("must register on every host n1=%d n2=%d", len(n1.added), len(n2.added))
	}

	sameID := &webhookHostStub{
		id:     "node1",
		listed: []*host.WebhookConfig{{ID: wantID, URL: "http://dashboard.discoverd/webhooks/flynn"}},
	}
	in.Hosts = func() ([]WebhookHost, error) { return []WebhookHost{sameID}, nil }
	if err := in.ensureWebhooks(m, cluster); err != nil {
		t.Fatal(err)
	}
	if len(sameID.added) != 1 {
		t.Fatalf("same plugin id must upsert headers, added=%d", len(sameID.added))
	}
}

func TestPluginWebhookIDStable(t *testing.T) {
	a := pluginWebhookID("dashboard", "http://dashboard.discoverd/webhooks/flynn")
	b := pluginWebhookID("dashboard", "http://dashboard.discoverd/webhooks/flynn")
	c := pluginWebhookID("other", "http://dashboard.discoverd/webhooks/flynn")
	if a != b || !strings.HasPrefix(a, "plugin-dashboard-") {
		t.Fatalf("id=%s", a)
	}
	if a == c {
		t.Fatal("plugin name must be part of the id")
	}
}

type routeStub struct {
	routes    []*router.Route
	created   []*router.Route
	updated   []*router.Route
	deleted   []string
	acme      *ct.ACMEConfig
	acmeErr   error
	listErr   error
	createErr error
	updateErr error
	deleteErr error
}

func (s *routeStub) AppRouteList(string) ([]*router.Route, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.routes, nil
}

func (s *routeStub) CreateRoute(_ string, route *router.Route) error {
	if s.createErr != nil {
		return s.createErr
	}
	cp := *route
	if cp.ID == "" {
		cp.ID = fmt.Sprintf("r%d", len(s.created)+1)
	}
	s.created = append(s.created, &cp)
	s.routes = append(s.routes, &cp)
	return nil
}

func (s *routeStub) UpdateRoute(_ string, routeID string, route *router.Route) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	cp := *route
	s.updated = append(s.updated, &cp)
	for i, r := range s.routes {
		if r == nil {
			continue
		}
		if r.FormattedID() == routeID || r.ID == routeID || (route.ID != "" && r.ID == route.ID) {
			s.routes[i] = &cp
			break
		}
	}
	return nil
}

func (s *routeStub) DeleteRoute(_ string, routeID string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	found := false
	out := s.routes[:0]
	for _, r := range s.routes {
		if r != nil && (r.FormattedID() == routeID || r.ID == routeID) {
			found = true
			continue
		}
		out = append(out, r)
	}
	if !found {
		return fmt.Errorf("route %s not found", routeID)
	}
	s.routes = out
	s.deleted = append(s.deleted, routeID)
	return nil
}

func (s *routeStub) GetACMEConfig() (*ct.ACMEConfig, error) {
	if s.acmeErr != nil {
		return nil, s.acmeErr
	}
	if s.acme == nil {
		return &ct.ACMEConfig{Enabled: false}, nil
	}
	return s.acme, nil
}

func TestHasHTTPRoute(t *testing.T) {
	if hasHTTPRoute(nil) || hasHTTPRoute(&Manifest{}) {
		t.Fatal("empty")
	}
	if hasHTTPRoute(&Manifest{Routes: []RouteSpec{{Type: "tcp", Service: "db"}}}) {
		t.Fatal("tcp only")
	}
	if !hasHTTPRoute(&Manifest{Routes: []RouteSpec{{Service: "web", Domain: "x.example"}}}) {
		t.Fatal("default type is http")
	}
}

func TestEnsureRoutesAutoTLS(t *testing.T) {
	app := &ct.App{ID: "app1", Name: "widget"}
	cluster := map[string]string{"CLUSTER_DOMAIN": "ex.local"}
	m := &Manifest{
		Name: "widget",
		Kind: KindApp,
		App:  AppSpec{Name: "widget"},
		Routes: []RouteSpec{
			{Type: "http", Domain: "widget.${CLUSTER_DOMAIN}", Service: "widget", AutoTLS: true},
		},
	}

	stub := &routeStub{acme: &ct.ACMEConfig{Enabled: true}}
	in := &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, cluster, false); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 1 {
		t.Fatalf("created=%d", len(stub.created))
	}
	if !routeHasAutoTLS(stub.created[0]) || *stub.created[0].ManagedCertificateDomain != "widget.ex.local" {
		t.Fatalf("route %+v", stub.created[0])
	}

	warn := &bytes.Buffer{}
	noACME := &routeStub{}
	in = &Installer{Stdout: warn, RouteClient: noACME}
	if err := in.ensureRoutes(app, m, cluster, false); err != nil {
		t.Fatal(err)
	}
	if len(noACME.created) != 1 || routeHasAutoTLS(noACME.created[0]) {
		t.Fatalf("manifest auto_tls without ACME must still create HTTP: %+v", noACME.created)
	}
	if !strings.Contains(warn.String(), "skipping auto TLS") {
		t.Fatalf("warn=%q", warn.String())
	}

	fail := &routeStub{}
	in = &Installer{Stdout: io.Discard, RouteClient: fail}
	err := in.ensureRoutes(app, m, cluster, true)
	if err == nil || !strings.Contains(err.Error(), "ACME") {
		t.Fatalf("--auto-tls without ACME must fail, got %v", err)
	}
	if len(fail.created) != 0 {
		t.Fatal("must not create routes when --auto-tls cannot run")
	}
}

func TestEnsureRoutesAutoTLSUpdatesExisting(t *testing.T) {
	app := &ct.App{ID: "app1", Name: "widget"}
	cluster := map[string]string{"CLUSTER_DOMAIN": "ex.local"}
	m := &Manifest{
		Routes: []RouteSpec{
			{Type: "http", Domain: "widget.${CLUSTER_DOMAIN}", Service: "widget", AutoTLS: true},
		},
	}
	existing := &router.Route{Type: "http", ID: "abc", Domain: "widget.ex.local", Service: "widget"}
	stub := &routeStub{
		routes: []*router.Route{existing},
		acme:   &ct.ACMEConfig{Enabled: true},
	}
	in := &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, cluster, false); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 0 || len(stub.updated) != 1 {
		t.Fatalf("created=%d updated=%d", len(stub.created), len(stub.updated))
	}
	if !routeHasAutoTLS(stub.updated[0]) {
		t.Fatalf("updated %+v", stub.updated[0])
	}

	already := &router.Route{Type: "http", ID: "abc", Domain: "widget.ex.local", Service: "widget"}
	d := already.Domain
	already.ManagedCertificateDomain = &d
	stub = &routeStub{
		routes: []*router.Route{already},
		acme:   &ct.ACMEConfig{Enabled: true},
	}
	in = &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, cluster, true); err != nil {
		t.Fatal(err)
	}
	if len(stub.updated) != 1 {
		t.Fatal("already-managed cert must be re-touched so ACME can retry")
	}
}

func TestEnsureRoutesAutoTLSMatchesExistingDomain(t *testing.T) {
	app := &ct.App{ID: "app1", Name: "www"}
	cluster := map[string]string{"CLUSTER_DOMAIN": "ex.local"}
	m := &Manifest{
		Routes: []RouteSpec{
			{Type: "http", Domain: "www.${CLUSTER_DOMAIN}", Service: "www", AutoTLS: true},
		},
	}
	existing := &router.Route{Type: "http", ID: "inc", Domain: "www.ex.local", Service: "www-web"}
	stub := &routeStub{
		routes: []*router.Route{existing},
		acme:   &ct.ACMEConfig{Enabled: true},
	}
	in := &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, cluster, false); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 0 || len(stub.updated) != 1 {
		t.Fatalf("created=%d updated=%d", len(stub.created), len(stub.updated))
	}
	if stub.updated[0].ID != "inc" || !routeHasAutoTLS(stub.updated[0]) {
		t.Fatalf("updated %+v", stub.updated[0])
	}
}

func TestEnsureRoutesFlagAutoTLSWithoutManifest(t *testing.T) {
	app := &ct.App{ID: "app1", Name: "widget"}
	m := &Manifest{
		Routes: []RouteSpec{
			{Type: "http", Domain: "widget.ex.local", Service: "widget"},
		},
	}
	stub := &routeStub{acme: &ct.ACMEConfig{Enabled: true}}
	in := &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, nil, true); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 1 || !routeHasAutoTLS(stub.created[0]) {
		t.Fatalf("CLI --auto-tls must attach ACME even when the manifest omits auto_tls: %+v", stub.created)
	}
}

func TestEnsureRoutesAutoTLSWhenClusterACMEEnabled(t *testing.T) {
	app := &ct.App{ID: "app1", Name: "widget"}
	m := &Manifest{
		Routes: []RouteSpec{
			{Type: "http", Domain: "widget.ex.local", Service: "widget"},
		},
	}
	stub := &routeStub{acme: &ct.ACMEConfig{Enabled: true}}
	in := &Installer{Stdout: io.Discard, RouteClient: stub}
	if err := in.ensureRoutes(app, m, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 1 || !routeHasAutoTLS(stub.created[0]) {
		t.Fatalf("enabled cluster ACME must attach TLS on HTTP plugin routes without --auto-tls: %+v", stub.created)
	}

	off := &routeStub{}
	in = &Installer{Stdout: io.Discard, RouteClient: off}
	if err := in.ensureRoutes(app, m, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(off.created) != 1 || routeHasAutoTLS(off.created[0]) {
		t.Fatalf("ACME off and no auto_tls must stay HTTP: %+v", off.created)
	}
}

func TestApplyProvisionedResourcesProvisionsWhenOnlyStaleDatabaseURL(t *testing.T) {
	cluster := map[string]string{
		"DATABASE_URL": "postgres://old-user:old-pass@leader.postgres.discoverd:5432/olddb",
	}
	var provisioned []string
	err := applyProvisionedResources(nil, nil, []string{"postgres"}, cluster, func(name string) (*ct.Resource, error) {
		provisioned = append(provisioned, name)
		return &ct.Resource{
			ProviderID: "uuid-postgres",
			Env: map[string]string{
				"FLYNN_POSTGRES": "postgres",
				"DATABASE_URL":   "postgres://new-user:new-pass@leader.postgres.discoverd:5432/newdb",
			},
		}, nil
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(provisioned) != 1 || provisioned[0] != "postgres" {
		t.Fatalf("provisioned=%v", provisioned)
	}
	if cluster["DATABASE_URL"] != "postgres://new-user:new-pass@leader.postgres.discoverd:5432/newdb" {
		t.Fatalf("stale DATABASE_URL must be replaced, got %q", cluster["DATABASE_URL"])
	}
}

func TestApplyProvisionedResourcesUpdateKeepsPreviousDatabaseURL(t *testing.T) {
	cluster := map[string]string{
		"DATABASE_URL": "postgres://dashboard:secret@leader.postgres.discoverd:5432/metrics",
	}
	var provisioned int
	err := applyProvisionedResources(nil, nil, []string{"platform-postgres"}, cluster, func(string) (*ct.Resource, error) {
		provisioned++
		return &ct.Resource{
			Env: map[string]string{"DATABASE_URL": "postgres://new-empty/db"},
		}, nil
	}, nil, func(name string) bool {
		return pluginResourceProvider(name) == "platform-postgres" && cluster["DATABASE_URL"] != ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if provisioned != 0 {
		t.Fatal("plugin update must not provision a new database over an existing DATABASE_URL")
	}
	if cluster["DATABASE_URL"] != "postgres://dashboard:secret@leader.postgres.discoverd:5432/metrics" {
		t.Fatalf("DATABASE_URL=%q", cluster["DATABASE_URL"])
	}
}

func TestApplyProvisionedResourcesSkipsAttachedProviderUUID(t *testing.T) {
	aliases := map[string]string{"platform-postgres": "uuid-postgres", "uuid-postgres": "uuid-postgres"}
	cluster := map[string]string{"DATABASE_URL": "postgres://stale"}
	var provisioned int
	err := applyProvisionedResources([]*ct.Resource{{
		ProviderID: "uuid-postgres",
		Env: map[string]string{
			"FLYNN_POSTGRES": "postgres",
			"DATABASE_URL":   "postgres://live",
		},
	}}, aliases, []string{"postgres"}, cluster, func(string) (*ct.Resource, error) {
		provisioned++
		return nil, fmt.Errorf("must not provision")
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if provisioned != 0 {
		t.Fatal("attached postgres must not be provisioned again")
	}
	if cluster["DATABASE_URL"] != "postgres://live" {
		t.Fatalf("resource env must overwrite cluster, got %q", cluster["DATABASE_URL"])
	}
}

func TestApplyProvisionedResourcesIgnoresTenantPostgresPlugin(t *testing.T) {
	aliases := map[string]string{
		"postgres":          "uuid-plugin",
		"uuid-plugin":       "uuid-plugin",
		"platform-postgres": "uuid-appliance",
		"uuid-appliance":    "uuid-appliance",
	}
	cluster := map[string]string{}
	var provisioned []string
	err := applyProvisionedResources([]*ct.Resource{{
		ProviderID: "uuid-plugin",
		Env: map[string]string{
			"FLYNN_POSTGRES": "pg-harbor-kxmnpq",
			"DATABASE_URL":   "postgres://plugin",
		},
	}}, aliases, []string{"postgres"}, cluster, func(name string) (*ct.Resource, error) {
		provisioned = append(provisioned, name)
		return &ct.Resource{
			ProviderID: "uuid-appliance",
			Env: map[string]string{
				"FLYNN_POSTGRES": "postgres",
				"DATABASE_URL":   "postgres://appliance",
			},
		}, nil
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(provisioned) != 1 || provisioned[0] != "postgres" {
		t.Fatalf("tenant postgres plugin must not satisfy platform-postgres, provisioned=%v", provisioned)
	}
	if cluster["DATABASE_URL"] != "postgres://appliance" {
		t.Fatalf("appliance DATABASE_URL, got %q", cluster["DATABASE_URL"])
	}
}

func TestRetryableResourceProvision(t *testing.T) {
	unknown := fmt.Errorf("provision postgres: unknown_error: Something went wrong")
	if !retryableResourceProvision(unknown) {
		t.Fatal("collapsed postgres-api unknown_error must retry")
	}
	if retryableResourceProvision(fmt.Errorf("plugin github is not found")) {
		t.Fatal("not found must not retry")
	}
	if retryableResourceProvision(fmt.Errorf("validation: name is required")) {
		t.Fatal("validation must not retry")
	}
	if !retryableResourceProvision(httphelper.JSONError{Code: httphelper.UnknownErrorCode, Retry: true, Message: "dial tcp: i/o timeout"}) {
		t.Fatal("retry JSONError must retry")
	}
}

func TestApplyProvisionedResourcesSkipsFLYNNPostgres(t *testing.T) {
	cluster := map[string]string{}
	var provisioned int
	err := applyProvisionedResources([]*ct.Resource{{
		ProviderID: "some-uuid",
		Env:        map[string]string{"FLYNN_POSTGRES": "postgres", "DATABASE_URL": "postgres://live"},
	}}, nil, []string{"postgres"}, cluster, func(string) (*ct.Resource, error) {
		provisioned++
		return nil, fmt.Errorf("must not provision")
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if provisioned != 0 {
		t.Fatal("FLYNN_POSTGRES must count as attached")
	}
}

func TestProviderResourceAttached(t *testing.T) {
	have := map[string]bool{"uuid-appliance": true}
	aliases := map[string]string{"platform-postgres": "uuid-appliance", "postgres": "uuid-plugin"}
	if !providerResourceAttached(have, "postgres", aliases) {
		t.Fatal("platform-postgres UUID must match")
	}
	if !providerResourceAttached(have, "platform-postgres", aliases) {
		t.Fatal("explicit platform-postgres must match")
	}
	if providerResourceAttached(map[string]bool{"uuid-plugin": true}, "postgres", aliases) {
		t.Fatal("tenant postgres plugin UUID must not count as the appliance")
	}
	if providerResourceAttached(have, "redis", aliases) {
		t.Fatal("unrelated provider")
	}
	if !providerResourceAttached(map[string]bool{"postgres": true}, "postgres", nil) {
		t.Fatal("FLYNN_POSTGRES=postgres must count as the appliance")
	}
}

func TestPluginResourceProviderUsesPlatformAppliance(t *testing.T) {
	if got := pluginResourceProvider("postgres"); got != "platform-postgres" {
		t.Fatalf("postgres -> %s", got)
	}
	if got := pluginResourceProvider("platform-postgres"); got != "platform-postgres" {
		t.Fatalf("platform-postgres -> %s", got)
	}
	if got := pluginResourceProvider("redis"); got != "redis" {
		t.Fatalf("redis -> %s", got)
	}
}

// NEW-34: plugin redis printed "cluster/upgrades: EOF". The POST runs right
// after the previous release is retired, so it can land on the job that is
// stopping and the connection closes with no answer. A transport error is
// retried; the plugin's handler is idempotent (a running upgrade is reported,
// not started twice).
func TestStartClusterUpgradesRetriesEOF(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cluster/upgrades" {
			w.WriteHeader(http.StatusOK)
			return
		}
		calls++
		if calls == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	orig := clusterUpgradesRetryDelay
	clusterUpgradesRetryDelay = time.Millisecond
	defer func() { clusterUpgradesRetryDelay = orig }()
	var log bytes.Buffer
	in := &Installer{HTTP: srv.Client(), Stdout: &log}
	m := &Manifest{
		Kind:     KindResourceProvider,
		Wait:     srv.URL + "/ping",
		Provider: &Provider{Name: "redis", URL: srv.URL + "/clusters"},
	}
	in.startClusterUpgrades(m, nil)
	if calls != 2 || !strings.Contains(log.String(), "started background instance upgrades") {
		t.Fatalf("calls=%d log=%q", calls, log.String())
	}
}
