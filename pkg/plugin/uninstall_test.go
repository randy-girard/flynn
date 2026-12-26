package plugin

import (
	"encoding/json"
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
)

type uninstallStub struct {
	apps         []*ct.App
	deleted      []string
	deleteErr    error
	removeOnErr  bool
	listErr      error
	resources    map[string][]*ct.Resource
	resErr       error
	appResources map[string][]*ct.Resource
	appResErr    error
	releases     map[string]*ct.Release
	getApp       func(id string) (*ct.App, error)
}

func (s *uninstallStub) AppList() ([]*ct.App, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.apps, nil
}

func (s *uninstallStub) GetApp(id string) (*ct.App, error) {
	if s.getApp != nil {
		return s.getApp(id)
	}
	for _, a := range s.apps {
		if a != nil && (a.ID == id || a.Name == id) {
			return a, nil
		}
	}
	return nil, ct.ErrNotFound
}

func (s *uninstallStub) DeleteApp(appID string) (*ct.AppDeletion, error) {
	if s.deleteErr != nil && !s.removeOnErr {
		return nil, s.deleteErr
	}
	s.deleted = append(s.deleted, appID)
	out := s.apps[:0]
	for _, a := range s.apps {
		if a != nil && a.ID != appID {
			out = append(out, a)
		}
	}
	s.apps = out
	if s.deleteErr != nil {
		return nil, s.deleteErr
	}
	return &ct.AppDeletion{AppID: appID}, nil
}

func (s *uninstallStub) ResourceList(providerID string) ([]*ct.Resource, error) {
	if s.resErr != nil {
		return nil, s.resErr
	}
	if s.resources == nil {
		return nil, nil
	}
	return s.resources[providerID], nil
}

func (s *uninstallStub) AppResourceList(appID string) ([]*ct.Resource, error) {
	if s.appResErr != nil {
		return nil, s.appResErr
	}
	if s.appResources == nil {
		return nil, nil
	}
	return s.appResources[appID], nil
}

func (s *uninstallStub) GetAppRelease(appID string) (*ct.Release, error) {
	if s.releases != nil {
		if r, ok := s.releases[appID]; ok {
			return r, nil
		}
	}
	return nil, ct.ErrNotFound
}

func uninstallPluginApp(name string) *ct.App {
	return &ct.App{
		ID:   name + "-id",
		Name: name,
		Meta: map[string]string{
			MetaPlugin:       "true",
			MetaPluginKind:   KindApp,
			MetaPluginSource: name,
		},
	}
}

func TestUninstallDeletesPluginApp(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 || stub.deleted[0] != "widget-id" {
		t.Fatalf("deleted=%v", stub.deleted)
	}
}

func TestUninstallMissingPlugin(t *testing.T) {
	in := &Installer{Stdout: io.Discard, UninstallClient: &uninstallStub{}}
	err := in.Uninstall(UninstallOptions{Name: "missing"})
	if err == nil || !strings.Contains(err.Error(), "not an installed plugin") {
		t.Fatalf("got %v", err)
	}
	if err := in.Uninstall(UninstallOptions{}); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("empty: %v", err)
	}
}

func TestUninstallRemovesPluginWebhooks(t *testing.T) {
	app := uninstallPluginApp("dashboard")
	keep := &host.WebhookConfig{ID: "manual-other", URL: "http://other"}
	mine := &host.WebhookConfig{ID: pluginWebhookID("dashboard", "http://dashboard.discoverd/webhooks/flynn"), URL: "http://dashboard.discoverd/webhooks/flynn"}
	h := &webhookHostStub{id: "host1", listed: []*host.WebhookConfig{keep, mine}}
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{
		Stdout:          io.Discard,
		UninstallClient: stub,
		Hosts:           func() ([]WebhookHost, error) { return []WebhookHost{h}, nil },
	}
	if err := in.Uninstall(UninstallOptions{Name: "dashboard"}); err != nil {
		t.Fatal(err)
	}
	if len(h.removed) != 1 || h.removed[0] != mine.ID {
		t.Fatalf("removed=%v want %s", h.removed, mine.ID)
	}
}

func TestUninstallRefusesProviderWithResources(t *testing.T) {
	app := uninstallPluginApp("redis")
	app.Meta[MetaPluginKind] = KindResourceProvider
	raw, err := json.Marshal(Installed{Name: "redis", Kind: KindResourceProvider, Provider: "redis"})
	if err != nil {
		t.Fatal(err)
	}
	app.Meta[MetaPluginRecord] = string(raw)
	stub := &uninstallStub{
		apps: []*ct.App{app},
		resources: map[string][]*ct.Resource{
			"redis": {{ID: "r1", ProviderID: "redis", Apps: []string{"demo"}}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	err = in.Uninstall(UninstallOptions{Name: "redis"})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete while resources remain")
	}

	if err := in.Uninstall(UninstallOptions{Name: "redis", Force: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("force deleted=%v", stub.deleted)
	}
}

func uninstallProviderApp(t *testing.T) *ct.App {
	t.Helper()
	app := uninstallPluginApp("redis")
	app.Meta[MetaPluginKind] = KindResourceProvider
	raw, err := json.Marshal(Installed{Name: "redis", Kind: KindResourceProvider, Provider: "redis"})
	if err != nil {
		t.Fatal(err)
	}
	app.Meta[MetaPluginRecord] = string(raw)
	return app
}

func TestUninstallRefusesProviderWithUnattachedResource(t *testing.T) {
	app := uninstallProviderApp(t)
	stub := &uninstallStub{
		apps: []*ct.App{app},
		resources: map[string][]*ct.Resource{
			"redis": {{ID: "orphan", ProviderID: "redis"}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	err := in.Uninstall(UninstallOptions{Name: "redis"})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete while an unattached resource remains")
	}
	if err := in.Uninstall(UninstallOptions{Name: "redis", Force: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("force deleted=%v", stub.deleted)
	}
}

func TestUninstallRefusesProviderResourceSharedWithPluginApp(t *testing.T) {
	app := uninstallProviderApp(t)
	stub := &uninstallStub{
		apps: []*ct.App{app},
		resources: map[string][]*ct.Resource{
			"redis": {{ID: "shared", ProviderID: "redis", Apps: []string{app.ID, "demo"}}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "redis"}); err == nil {
		t.Fatal("expected refusal")
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete")
	}
}

func TestUninstallRefusesWhenResourceListFails(t *testing.T) {
	app := uninstallProviderApp(t)
	stub := &uninstallStub{apps: []*ct.App{app}, resErr: fmt.Errorf("controller down")}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	err := in.Uninstall(UninstallOptions{Name: "redis"})
	if err == nil || !strings.Contains(err.Error(), "controller down") {
		t.Fatalf("got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete when resources cannot be listed")
	}
	if err := in.Uninstall(UninstallOptions{Name: "redis", Force: true}); err != nil {
		t.Fatalf("force should proceed: %v", err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("force deleted=%v", stub.deleted)
	}
}

func TestUninstallAllowsProviderResourcesOnPluginApp(t *testing.T) {
	app := uninstallPluginApp("redis")
	app.Meta[MetaPluginKind] = KindResourceProvider
	raw, err := json.Marshal(Installed{Name: "redis", Kind: KindResourceProvider, Provider: "redis"})
	if err != nil {
		t.Fatal(err)
	}
	app.Meta[MetaPluginRecord] = string(raw)
	stub := &uninstallStub{
		apps: []*ct.App{app},
		resources: map[string][]*ct.Resource{
			"redis": {{ID: "self", ProviderID: "redis", Apps: []string{app.ID}}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "redis"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("deleted=%v", stub.deleted)
	}
}

func TestUninstallRunsHook(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]interface{}{
		"name": "widget",
		"kind": KindApp,
		"app": map[string]interface{}{
			"name": "widget",
			"processes": map[string]interface{}{
				"web": map[string]interface{}{"args": []string{"/bin/widget"}},
			},
		},
		"hooks": map[string]string{"uninstall": "script/uninstall.sh"},
	})
	if err := os.MkdirAll(filepath.Join(dir, "script"), 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "uninstalled")
	script := "#!/bin/sh\necho ok > \"" + marker + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "script", "uninstall.sh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	app := uninstallPluginApp("widget")
	app.Meta[MetaPluginSource] = dir
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{Stdout: io.Discard, Stderr: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("uninstall hook did not run: %v", err)
	}
}

// An older flynn-host installed a plugin with names that are refused now. The
// uninstall still cleans up (NEW-148).
func TestUninstallHookRunsWithRefusedNames(t *testing.T) {
	for name, change := range map[string]func(m map[string]interface{}){
		"addon.env": func(m map[string]interface{}) {
			m["addon"].(map[string]interface{})["env"] = map[string]string{"prefix": "FLYNN_APP_"}
		},
		"dashboard.resource": func(m map[string]interface{}) {
			m["dashboard"].(map[string]interface{})["resource"] = map[string]interface{}{"noun": "a\nb"}
		},
	} {
		dir := t.TempDir()
		marker := filepath.Join(dir, "ran")
		m := map[string]interface{}{
			"name":      "widget",
			"kind":      KindApp,
			"addon":     map[string]interface{}{"type": "widget", "backend": "resource", "verbs": []string{"create", "destroy"}},
			"dashboard": map[string]interface{}{"base_url": "http://widget.discoverd/dashboard"},
			"app": map[string]interface{}{
				"processes": map[string]interface{}{"web": map[string]interface{}{"args": []string{"/bin/widget"}}},
			},
			"hooks": map[string]string{"uninstall": "script/uninstall.sh"},
		}
		change(m)
		writeJSON(t, filepath.Join(dir, ManifestName), m)
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: the names are not refused: %v", name, err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "script"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "script", "uninstall.sh"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		app := uninstallPluginApp("widget")
		app.Meta[MetaPluginSource] = dir
		in := &Installer{
			Stdout: io.Discard, Stderr: io.Discard, UninstallClient: &uninstallStub{apps: []*ct.App{app}},
			Hosts: func() ([]WebhookHost, error) { return nil, nil },
		}
		if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("%s: the uninstall hook did not run: %v", name, err)
		}
	}
}

// The source of such a plugin is found by its name, and its hook is fetched from
// the GitHub release.
func TestRefusedNamesAreStillFound(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "flynn-plugin-widget")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]interface{}{
		"name":  "widget",
		"kind":  KindApp,
		"addon": map[string]interface{}{"type": "widget", "backend": "resource", "verbs": []string{"create"}, "env": map[string]string{"prefix": "FLYNN_APP_"}},
		"app":   map[string]interface{}{"processes": map[string]interface{}{"web": map[string]interface{}{"args": []string{"/bin/widget"}}}},
		"hooks": map[string]string{"uninstall": "script/uninstall.sh"},
	})
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("the names are not refused")
	}
	if got := DiscoverLocalPlugins(root)["widget"]; got.Path != dir {
		t.Errorf("alias %+v", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "#!/bin/sh\n") }))
	defer srv.Close()
	in := &Installer{GitHubHTTP: srv.Client(), Stdout: io.Discard}
	rel := &githubRelease{TagName: "v1", Assets: []githubAsset{{Name: "script-uninstall.sh", BrowserDownloadURL: srv.URL + "/uninstall.sh"}}}
	if err := in.fetchGitHubHooks(dir, &GitHubSource{Host: "github.com", Owner: "acme", Repo: "flynn-plugin-widget", API: srv.URL}, "", rel); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "script", "uninstall.sh")); err != nil {
		t.Error(err)
	}
}

func TestUninstallHookMissingFails(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]interface{}{
		"name": "widget",
		"kind": KindApp,
		"app": map[string]interface{}{
			"name": "widget",
			"processes": map[string]interface{}{
				"web": map[string]interface{}{"args": []string{"/bin/widget"}},
			},
		},
		"hooks": map[string]string{"uninstall": "script/uninstall.sh"},
	})
	app := uninstallPluginApp("widget")
	app.Meta[MetaPluginSource] = dir
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "hook") {
		t.Fatalf("missing declared uninstall hook must fail, got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete after hook failure")
	}
}

func TestPluginWebhookIDPrefix(t *testing.T) {
	id := pluginWebhookID("dashboard", "http://dashboard.discoverd/webhooks/flynn")
	prefix := pluginWebhookIDPrefix("dashboard")
	if !strings.HasPrefix(id, prefix) {
		t.Fatalf("id=%s prefix=%s", id, prefix)
	}
}

func TestUninstallSkipsHookWhenSourceMissing(t *testing.T) {
	app := uninstallPluginApp("widget")
	app.Meta[MetaPluginSource] = "./missing-plugin-checkout"
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("deleted=%v", stub.deleted)
	}
}

func TestUninstallContinuesWhenHostsUnavailable(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{
		Stdout:          io.Discard,
		UninstallClient: stub,
		Hosts:           func() ([]WebhookHost, error) { return nil, fmt.Errorf("no hosts") },
	}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("deleted=%v", stub.deleted)
	}
}

func TestUninstallWaitsUntilAppGone(t *testing.T) {
	app := uninstallPluginApp("widget")
	n := 0
	stub := &uninstallStub{
		apps: []*ct.App{app},
		getApp: func(id string) (*ct.App, error) {
			n++
			if n < 2 {
				return app, nil
			}
			return nil, ct.ErrNotFound
		},
	}
	oldTimeout, oldPoll := appGoneTimeout, appGonePoll
	appGoneTimeout = time.Second
	appGonePoll = time.Millisecond
	t.Cleanup(func() {
		appGoneTimeout, appGonePoll = oldTimeout, oldPoll
	})
	in := &Installer{Stdout: io.Discard, UninstallClient: stub, Hosts: func() ([]WebhookHost, error) { return nil, nil }}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("GetApp calls=%d, want to wait until gone", n)
	}
}

func TestUninstallSucceedsWhenDeleteTimesOutButAppGoesAway(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{
		apps:        []*ct.App{app},
		deleteErr:   fmt.Errorf("timed out waiting for app deletion"),
		removeOnErr: true,
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub, Hosts: func() ([]WebhookHost, error) { return nil, nil }}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallFailsWhenAppRemainsAfterDeleteError(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{apps: []*ct.App{app}, deleteErr: fmt.Errorf("controller down")}
	oldTimeout, oldPoll := appGoneTimeout, appGonePoll
	appGoneTimeout = 20 * time.Millisecond
	appGonePoll = 5 * time.Millisecond
	t.Cleanup(func() {
		appGoneTimeout, appGonePoll = oldTimeout, oldPoll
	})
	in := &Installer{Stdout: io.Discard, UninstallClient: stub, Hosts: func() ([]WebhookHost, error) { return nil, nil }}
	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "controller down") {
		t.Fatalf("got %v", err)
	}
}

func TestUninstallFailsWhenWebhookListErrors(t *testing.T) {
	app := uninstallPluginApp("widget")
	h := &webhookHostStub{id: "host1", listErr: fmt.Errorf("boom")}
	stub := &uninstallStub{apps: []*ct.App{app}}
	in := &Installer{
		Stdout:          io.Discard,
		UninstallClient: stub,
		Hosts:           func() ([]WebhookHost, error) { return []WebhookHost{h}, nil },
	}
	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "list webhooks") {
		t.Fatalf("got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete after webhook list failure")
	}
}

func TestUninstallConfirmsExclusiveDatabase(t *testing.T) {
	app := uninstallPluginApp("widget")
	db := &ct.Resource{
		ID:         "db1",
		ProviderID: "uuid-postgres",
		Apps:       []string{app.ID},
		Env:        map[string]string{"DATABASE_URL": "postgres://widget/db", "FLYNN_POSTGRES": "postgres"},
	}
	stub := &uninstallStub{
		apps:         []*ct.App{app},
		appResources: map[string][]*ct.Resource{app.ID: {db}},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub, Interactive: func() bool { return false }}

	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive must require --yes, got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete the app or database without confirm")
	}

	if err := in.Uninstall(UninstallOptions{Name: "widget", Yes: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("yes deleted=%v", stub.deleted)
	}
}

func TestUninstallConfirmsDatabaseFromReleaseURL(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{
		apps: []*ct.App{app},
		releases: map[string]*ct.Release{
			app.ID: {Env: map[string]string{"DATABASE_URL": "postgres://widget/db"}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub, Interactive: func() bool { return false }}
	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "platform-postgres") {
		t.Fatalf("release DATABASE_URL must require confirm, got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("must not delete")
	}
}

func TestUninstallInteractiveDatabaseDecline(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{
		apps: []*ct.App{app},
		appResources: map[string][]*ct.Resource{
			app.ID: {{ID: "db1", Apps: []string{app.ID}, Env: map[string]string{"DATABASE_URL": "postgres://widget/db"}}},
		},
	}
	in := &Installer{
		Stdout:          io.Discard,
		Stdin:           strings.NewReader("n\n"),
		UninstallClient: stub,
		Interactive:     func() bool { return true },
	}
	err := in.Uninstall(UninstallOptions{Name: "widget"})
	if err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("got %v", err)
	}
	if len(stub.deleted) != 0 {
		t.Fatal("decline must keep the database")
	}
}

func TestUninstallInteractiveDatabaseAccept(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{
		apps: []*ct.App{app},
		appResources: map[string][]*ct.Resource{
			app.ID: {{ID: "db1", Apps: []string{app.ID}, Env: map[string]string{"DATABASE_URL": "postgres://widget/db"}}},
		},
	}
	in := &Installer{
		Stdout:          io.Discard,
		Stdin:           strings.NewReader("yes\n"),
		UninstallClient: stub,
		Interactive:     func() bool { return true },
	}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("deleted=%v", stub.deleted)
	}
}

func TestUninstallSkipsSharedDatabaseConfirm(t *testing.T) {
	app := uninstallPluginApp("widget")
	stub := &uninstallStub{
		apps: []*ct.App{app},
		appResources: map[string][]*ct.Resource{
			app.ID: {{
				ID:   "shared",
				Apps: []string{app.ID, "other-app"},
				Env:  map[string]string{"DATABASE_URL": "postgres://shared/db"},
			}},
		},
	}
	in := &Installer{Stdout: io.Discard, UninstallClient: stub}
	if err := in.Uninstall(UninstallOptions{Name: "widget"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatalf("shared database is not dropped by DeleteApp, deleted=%v", stub.deleted)
	}
}

func TestPluginWouldDropDatabase(t *testing.T) {
	if pluginWouldDropDatabase(nil, nil) {
		t.Fatal("empty")
	}
	if !pluginWouldDropDatabase(nil, &ct.Release{Env: map[string]string{"DATABASE_URL": "postgres://x"}}) {
		t.Fatal("release URL")
	}
	if pluginWouldDropDatabase([]*ct.Resource{{
		Apps: []string{"a", "b"},
		Env:  map[string]string{"DATABASE_URL": "postgres://x"},
	}}, nil) {
		t.Fatal("shared")
	}
}
