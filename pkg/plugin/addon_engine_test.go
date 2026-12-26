package plugin

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

// envManifest is a third-party datastore plugin with this addon.env.
func envManifest(t *testing.T, typ string, env, dashboardEnv string) (string, *Manifest, error) {
	t.Helper()
	m := map[string]any{
		"name":     typ,
		"kind":     "resource-provider",
		"provider": map[string]string{"name": typ, "url": "http://" + typ + "-plugin.discoverd/clusters"},
		"app":      map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
	}
	addon := map[string]any{"type": typ, "verbs": []string{"create", "attach", "detach", "destroy"}, "backend": "resource"}
	if env != "" {
		addon["env"] = json.RawMessage(env)
	}
	m["addon"] = addon
	if dashboardEnv != "" {
		m["dashboard"] = map[string]any{
			"base_url": "http://" + typ + "-plugin.discoverd/dashboard",
			"card":     map[string]string{"title": "RabbitMQ"},
			"resource": map[string]any{
				"noun": "broker", "description": "Queues.", "env": json.RawMessage(dashboardEnv),
				"commands": map[string]string{"connect": "rabbitmq:shell"},
			},
		}
	}
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, ManifestName), m)
	loaded, err := LoadManifest(dir)
	return dir, loaded, err
}

func installedApp(t *testing.T, m *Manifest) *ct.App {
	t.Helper()
	return &ct.App{ID: m.Name + "-id", Name: m.Name + "-plugin", Meta: m.AppMeta()}
}

// NEW-148: what the manifest says reaches the CLI through GET /plugin-catalog.
func TestCatalogEnginesComeFromTheManifest(t *testing.T) {
	const names = `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"`
	want := resname.Engine{
		Prefix: "FLYNN_RABBITMQ_", Instance: []string{"FLYNN_RABBITMQ"}, URL: "RABBITMQ_URL",
		Client: []string{"FLYNN_RABBITMQ_TRUSTED_CERT"},
	}
	alone := want
	alone.Client = nil
	renamed := want
	renamed.Instance = []string{"FLYNN_RABBIT", "FLYNN_RABBITMQ"}
	const client = `"client": ["FLYNN_RABBITMQ_TRUSTED_CERT"]`
	for name, tc := range map[string]struct {
		env, dashboard string
		want           resname.Engine
	}{
		"only the prefix":    {names + `}`, "", alone},
		"addon.env":          {names + `, ` + client + `, "instance": ["FLYNN_RABBIT", " FLYNN_RABBITMQ "]}`, "", renamed},
		"dashboard.resource": {names + `}`, `{"instance": ["FLYNN_RABBITMQ"], ` + client + `}`, want},
		"addon.env is first": {names + `, ` + client + `}`, `{"instance": ["FLYNN_RABBITMQ"], "client": ["FLYNN_RABBITMQ_NOTE"]}`, want},
	} {
		t.Run(name, func(t *testing.T) {
			_, m, err := envManifest(t, "rabbitmq", tc.env, tc.dashboard)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(UserCatalog([]*ct.App{installedApp(t, m)}, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			var cat Catalog
			if err := json.Unmarshal(raw, &cat); err != nil {
				t.Fatal(err)
			}
			if got := cat.Engines(); !reflect.DeepEqual(got, resname.Engines{tc.want}) {
				t.Fatalf("engines %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// The built-in rules stay the rules of the official plugins, and a type
// without names has none.
func TestCatalogEnginesOfOtherPlugins(t *testing.T) {
	var cat Catalog
	for _, p := range mustOfficial().Plugins {
		if p.Addon != nil {
			cat.Addons = append(cat.Addons, *p.Addon)
		}
	}
	_, m, err := envManifest(t, "minio", "", "")
	if err != nil {
		t.Fatal(err)
	}
	cat.Addons = append(cat.Addons, *AddonFromApp(installedApp(t, m)))
	if got := cat.Engines(); len(got) != 0 {
		t.Fatalf("engines %+v", got)
	}
	var none *Catalog
	if got := none.Engines(); got != nil {
		t.Fatalf("no catalog: %+v", got)
	}
}

// NEW-148: names in a manifest are the input of a plugin author.
func TestManifestRefusesEnvOfOthers(t *testing.T) {
	for name, tc := range map[string]struct{ typ, env, dashboard, want string }{
		"mysql's prefix":       {"percona", `{"prefix": "FLYNN_MYSQL_", "conventional": "DATABASE_URL"}`, "", "belongs to mysql"},
		"part of redis":        {"rabbitmq", `{"prefix": "FLYNN_REDIS_Q_"}`, "", "belongs to another datastore"},
		"REDIS_URL":            {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "REDIS_URL"}`, "", "REDIS_URL belongs to another datastore"},
		"Flynn's":              {"app", `{"prefix": "FLYNN_APP_"}`, "", "belongs to Flynn"},
		"BUILDPACK_URL":        {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "BUILDPACK_URL"}`, "", "belongs to Flynn"},
		"the tenant's":         {"rabbitmq", `{"prefix": "AWS_"}`, "", "must be FLYNN_<NAME>_"},
		"client":               {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "client": ["SECRET_KEY"]}`, "", "must start with FLYNN_RABBITMQ_"},
		"dashboard's names":    {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_"}`, `{"instance": ["FLYNN_REDIS"]}`, "belongs to another datastore"},
		"an instance of Kafka": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "instance": ["FLYNN_KAFKA"]}`, "", "belongs to another datastore"},
	} {
		_, _, err := envManifest(t, tc.typ, tc.env, tc.dashboard)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "addon.env") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct{ typ, env string }{
		"a fork of mysql":     {"mysql", `{"prefix": "FLYNN_MYSQL_", "conventional": "DATABASE_URL"}`},
		"its own":             {"percona", `{"prefix": "FLYNN_PERCONA_", "conventional": "DATABASE_URL"}`},
		"no names":            {"percona", ``},
		"only a conventional": {"percona", `{"conventional": "DATABASE_URL"}`},
	} {
		if _, _, err := envManifest(t, tc.typ, tc.env, ""); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An older flynn-host installed it all the same. Its claims are not used, and
// the type stays installed.
func TestCatalogEnginesLeaveOutClaimsOfOthers(t *testing.T) {
	_, m, err := envManifest(t, "rabbitmq", `{"prefix": "FLYNN_RABBITMQ_"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	app := installedApp(t, m)
	for _, env := range []string{
		`{"prefix":"FLYNN_APP_"}`,
		`{"prefix":"FLYNN_MYSQL_"}`,
		`{"prefix":"FLYNN_RABBITMQ_","conventional":"REDIS_URL"}`,
		`{"prefix":"FLYNN_RABBITMQ_","client":["FLYNN_STACK"]}`,
	} {
		var spec AddonSpec
		if err := json.Unmarshal([]byte(app.Meta[MetaPluginAddon]), &spec); err != nil {
			t.Fatal(err)
		}
		spec.Env = nil
		if err := json.Unmarshal([]byte(env), &spec.Env); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(spec)
		bad := &ct.App{ID: app.ID, Name: app.Name, Meta: map[string]string{}}
		for k, v := range app.Meta {
			bad.Meta[k] = v
		}
		bad.Meta[MetaPluginAddon] = string(raw)
		cat := UserCatalog([]*ct.App{bad}, nil, nil)
		if cat.AddonByType("rabbitmq") == nil {
			t.Errorf("%s: the type is gone", env)
		}
		if got := cat.Engines(); len(got) != 0 {
			t.Errorf("%s: engines %+v", env, got)
		}
	}
}

type appListClient struct {
	controller.Client
	apps []*ct.App
}

func (c appListClient) AppList() ([]*ct.App, error) { return c.apps, nil }

func (c appListClient) GetApp(name string) (*ct.App, error) {
	for _, app := range c.apps {
		if app.Name == name {
			return app, nil
		}
	}
	return nil, controller.ErrNotFound
}

// Two plugins cannot have the same variables. The one that is installed keeps
// them, and can still be updated itself.
func TestInstallRefusesEnvOfAnInstalledPlugin(t *testing.T) {
	_, rabbit, err := envManifest(t, "rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	client := appListClient{apps: []*ct.App{{ID: "x", Name: "web"}, installedApp(t, rabbit)}}
	for _, tc := range []struct{ typ, env, want string }{
		{"lavinmq", `{"prefix": "FLYNN_RABBITMQ_"}`, "installed plugin rabbitmq-plugin"},
		{"lavinmq", `{"prefix": "FLYNN_LAVINMQ_", "conventional": "RABBITMQ_URL"}`, "installed plugin rabbitmq-plugin"},
		{"lavinmq", `{"prefix": "FLYNN_LAVINMQ_", "conventional": "AMQP_URL"}`, "dist"},
		{"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_"}`, "dist"},
	} {
		dir, _, err := envManifest(t, tc.typ, tc.env, "")
		if err != nil {
			t.Fatal(err)
		}
		// Without dist/ the install stops at the step after the check.
		err = (&Installer{Client: client}).Install(InstallOptions{Source: dir, NoBuild: true, Yes: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: %v", tc.typ, tc.env, err)
		}
	}
}
