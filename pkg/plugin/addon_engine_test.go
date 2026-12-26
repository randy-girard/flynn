package plugin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

// NEW-148: names in a manifest are the input of a plugin author. The rule is
// the same with a dashboard.resource block, which can have the names too.
func TestManifestRefusesEnvOfOthers(t *testing.T) {
	const block = `{"instance": ["FLYNN_RABBITMQ"]}`
	for name, tc := range map[string]struct{ typ, env, dashboard, want string }{
		"mysql's prefix": {"percona", `{"prefix": "FLYNN_MYSQL_", "conventional": "DATABASE_URL"}`, "",
			`addon.env.prefix "FLYNN_MYSQL_" belongs to mysql`},
		"mysql's prefix, another URL": {"mysql", `{"prefix": "FLYNN_MYSQL_", "conventional": "REDIS_URL"}`, "",
			`addon.env.conventional "REDIS_URL" must be DATABASE_URL`},
		"part of redis": {"rabbitmq", `{"prefix": "FLYNN_REDIS_Q_"}`, "",
			`addon.env.prefix "FLYNN_REDIS_Q_" belongs to another datastore`},
		"REDIS_URL": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "REDIS_URL"}`, "",
			`addon.env.conventional "REDIS_URL" must be DATABASE_URL or RABBITMQ_URL`},
		"Flynn's": {"app", `{"prefix": "FLYNN_APP_"}`, "",
			`addon.env.prefix "FLYNN_APP_" belongs to Flynn`},
		"the tenant's": {"rabbitmq", `{"prefix": "AWS_"}`, "",
			`addon.env.prefix "AWS_" must be FLYNN_<NAME>_`},
		"the tenant's, with a block": {"rabbitmq", `{"prefix": "AWS_", "conventional": "RABBITMQ_URL"}`, block,
			`addon.env.prefix "AWS_" must be FLYNN_<NAME>_`},
		"client": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "client": ["SECRET_KEY"]}`, "",
			`addon.env.client "SECRET_KEY" must start with FLYNN_RABBITMQ_`},
		"an instance of Kafka": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "instance": ["FLYNN_KAFKA"]}`, "",
			`addon.env.instance "FLYNN_KAFKA" belongs to another datastore`},
		"the block has the instance": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"}`, `{"instance": ["FLYNN_REDIS"]}`,
			`dashboard.resource.env.instance "FLYNN_REDIS" belongs to another datastore`},
		"the block has the client": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"}`, `{"instance": ["FLYNN_RABBITMQ"], "client": ["SECRET_KEY"]}`,
			`dashboard.resource.env.client "SECRET_KEY" must start with FLYNN_RABBITMQ_`},
		"both have the instance": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL", "instance": ["FLYNN_KAFKA"]}`, block,
			`addon.env.instance "FLYNN_KAFKA" belongs to another datastore`},
		"no conventional with a block": {"rabbitmq", `{"prefix": "FLYNN_RABBITMQ_"}`, block,
			`addon.env.conventional is required`},
	} {
		_, _, err := envManifest(t, tc.typ, tc.env, tc.dashboard)
		if err == nil || !strings.HasPrefix(err.Error(), ManifestName+": "+tc.want) || strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: %v\nwant %s", name, err, tc.want)
		}
	}
	for name, tc := range map[string]struct{ typ, env string }{
		"a fork of mysql":     {"mysql", `{"prefix": "FLYNN_MYSQL_", "conventional": "DATABASE_URL"}`},
		"no conventional":     {"mysql", `{"prefix": "FLYNN_MYSQL_"}`},
		"its own":             {"percona", `{"prefix": "FLYNN_PERCONA_", "conventional": "DATABASE_URL"}`},
		"no names":            {"percona", ``},
		"only a conventional": {"percona", `{"conventional": "DATABASE_URL"}`},
	} {
		if _, _, err := envManifest(t, tc.typ, tc.env, ""); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An add-on that the plugin itself keeps (backend plugin) has no resource, so
// there is nothing to attach. A wrong name is refused all the same.
func TestPluginBackendHasNoEngine(t *testing.T) {
	spec := AddonSpec{Type: "queue", Backend: BackendPlugin, Env: &AddonEnv{Prefix: "FLYNN_QUEUE_", Conventional: "QUEUE_URL"}}
	if got := Engines(spec); len(got) != 0 {
		t.Errorf("engines %+v", got)
	}
	spec.Backend = BackendResource
	if got := Engines(spec); len(got) != 1 {
		t.Errorf("engines %+v", got)
	}
	m := &Manifest{Addon: &AddonSpec{Type: "queue", Backend: BackendPlugin, Env: &AddonEnv{Prefix: "FLYNN_APP_"}}}
	if err := m.validateEnv(); err == nil {
		t.Error("FLYNN_APP_ was accepted")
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
	err  error
}

func (c appListClient) AppList() ([]*ct.App, error) { return c.apps, c.err }

func (c appListClient) GetApp(name string) (*ct.App, error) {
	for _, app := range c.apps {
		if app.Name == name {
			return app, nil
		}
	}
	return nil, controller.ErrNotFound
}

// Two plugins cannot have the same variables. The one that was installed first
// keeps them and can be updated.
func TestInstallRefusesEnvOfAnInstalledPlugin(t *testing.T) {
	const own = `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"}`
	installed := func(typ, env, dashboard string, day int) *ct.App {
		_, m, err := envManifest(t, typ, env, dashboard)
		if err != nil {
			t.Fatal(err)
		}
		app := installedApp(t, m)
		at := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		app.CreatedAt = &at
		return app
	}
	web := &ct.App{ID: "x", Name: "web"}
	rabbit := installed("rabbitmq", own, "", 2)
	// An older flynn-host did not look.
	ignored := installed("beaver", own, "", 1)
	ignored.Meta[MetaPluginAddon] = strings.Replace(ignored.Meta[MetaPluginAddon], "RABBITMQ_URL", "SLUG_URL", 1)
	inBlock := installed("beaver", `{"prefix": "FLYNN_BEAVER_", "conventional": "BEAVER_URL"}`, `{"instance": ["FLYNN_RABBITMQ"]}`, 1)

	const taken, next = "names variables of the installed plugin ", "dist"
	for name, tc := range map[string]struct {
		apps                      []*ct.App
		err                       error
		typ, env, dashboard, want string
	}{
		"the prefix":                           {[]*ct.App{web, rabbit}, nil, "lavinmq", `{"prefix": "FLYNN_RABBITMQ_"}`, "", taken + "rabbitmq-plugin"},
		"the instance":                         {[]*ct.App{web, rabbit}, nil, "lavinmq", `{"prefix": "FLYNN_LAVINMQ_", "instance": ["FLYNN_RABBITMQ"]}`, "", taken + "rabbitmq-plugin"},
		"the instance in the block":            {[]*ct.App{web, rabbit}, nil, "lavinmq", `{"prefix": "FLYNN_LAVINMQ_", "conventional": "LAVINMQ_URL"}`, `{"instance": ["FLYNN_RABBITMQ"]}`, taken + "rabbitmq-plugin"},
		"the block has them":                   {[]*ct.App{web, inBlock}, nil, "rabbitmq", own, "", taken + "beaver-plugin"},
		"names of its own":                     {[]*ct.App{web, rabbit}, nil, "lavinmq", `{"prefix": "FLYNN_LAVINMQ_", "conventional": "LAVINMQ_URL"}`, "", next},
		"an update":                            {[]*ct.App{web, rabbit}, nil, "rabbitmq", `{"prefix": "FLYNN_RABBITMQ_"}`, "", next},
		"an update of the first":               {[]*ct.App{installed("lavinmq", own, "", 3), rabbit}, nil, "rabbitmq", own, "", next},
		"an update of the second":              {[]*ct.App{installed("lavinmq", own, "", 1), rabbit}, nil, "rabbitmq", own, "", taken + "lavinmq-plugin"},
		"names that are not used":              {[]*ct.App{ignored}, nil, "rabbitmq", own, "", next},
		"the first takes names of a later one": {[]*ct.App{rabbit, installed("bunny", "", "", 1)}, nil, "bunny", `{"prefix": "FLYNN_RABBITMQ_"}`, "", taken + "rabbitmq-plugin"},
		"the first had other names":            {[]*ct.App{rabbit, installed("bunny", `{"prefix": "FLYNN_BUNNY_"}`, "", 1)}, nil, "bunny", `{"prefix": "FLYNN_RABBITMQ_"}`, "", taken + "rabbitmq-plugin"},
		"the first had names not used":         {[]*ct.App{rabbit, ignored}, nil, "beaver", `{"prefix": "FLYNN_RABBITMQ_"}`, "", taken + "rabbitmq-plugin"},
		"no list of the apps":                  {[]*ct.App{web, rabbit}, errors.New("controller is down"), "lavinmq", own, "", "controller is down"},
	} {
		dir, _, err := envManifest(t, tc.typ, tc.env, tc.dashboard)
		if err != nil {
			t.Fatal(err)
		}
		// Without dist/ the install stops at the step after the check.
		err = (&Installer{Client: appListClient{apps: tc.apps, err: tc.err}}).Install(InstallOptions{Source: dir, NoBuild: true, Yes: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v\nwant %s", name, err, tc.want)
		}
	}
}

// An older flynn-host installed both. The first keeps the names, in whatever
// order the controller lists the apps.
func TestCatalogEnginesOfTheFirstInstalled(t *testing.T) {
	app := func(typ, env string, day int) *ct.App {
		_, m, err := envManifest(t, typ, env, "")
		if err != nil {
			t.Fatal(err)
		}
		a := installedApp(t, m)
		at := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		a.CreatedAt = &at
		return a
	}
	first := app("rabbitmq", `{"prefix": "FLYNN_RABBITMQ_", "conventional": "RABBITMQ_URL"}`, 1)
	second := app("lavinmq", `{"prefix": "FLYNN_RABBITMQ_"}`, 2)
	third := app("minio", `{"prefix": "FLYNN_MINIO_"}`, 3)
	for _, apps := range [][]*ct.App{{first, second, third}, {third, second, first}} {
		cat := UserCatalog(apps, nil, nil)
		if len(cat.Addons) != 3 {
			t.Fatalf("add-ons %+v", cat.Addons)
		}
		for what, got := range map[string]resname.Engines{"catalog": cat.Engines(), "apps": InstalledEngines(apps)} {
			if len(got) != 2 || got[0].URL != "RABBITMQ_URL" || got[1].Prefix != "FLYNN_MINIO_" {
				t.Errorf("%s: %+v", what, got)
			}
		}
	}
	// Without a time (an older controller) it is the first by name.
	first.CreatedAt, second.CreatedAt = nil, nil
	if got := InstalledEngines([]*ct.App{first, second}); len(got) != 1 || got[0].URL != "" {
		t.Errorf("without a time: %+v", got)
	}
}

// typeManifest is a plugin called name for the add-on type typ. extra is more
// of its addon block.
func typeManifest(t *testing.T, name, typ, provider string, extra map[string]any) (string, *Manifest) {
	t.Helper()
	addon := map[string]any{"type": typ, "verbs": []string{"create", "destroy"}, "backend": "resource"}
	for k, v := range extra {
		addon[k] = v
	}
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]any{
		"name": name, "kind": KindResourceProvider,
		"provider": map[string]string{"name": provider, "url": "http://" + name + "-plugin.discoverd/things"},
		"app":      map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
		"addon":    addon,
		"cli":      map[string]any{"command": typ, "doc": "usage: flynn " + typ, "actions": []any{}},
	})
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, m
}

func typeApp(t *testing.T, day int, name, typ, provider string, extra map[string]any) *ct.App {
	t.Helper()
	_, m := typeManifest(t, name, typ, provider, extra)
	app := installedApp(t, m)
	at := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
	app.CreatedAt = &at
	return app
}

// NEW-166: a type is of one plugin. addons:create, and the API that a provision
// goes to, are chosen by it.
func TestInstallRefusesATakenType(t *testing.T) {
	frob := typeApp(t, 2, "frobdb", "frobdb", "frobdb", map[string]any{"aliases": []string{"frob"}})
	noAddon := typeApp(t, 2, "wobble", "wobble", "wobbles", nil)
	delete(noAddon.Meta, MetaPluginAddon)
	noAddon.Meta[MetaPluginRecord] = `{"provider": "wobbles", "github_repo": "flynn-plugin-wobble"}`
	command := typeApp(t, 2, "wobble", "wobble", "wobble", nil)
	command.Meta[MetaPluginRecord] = `{"aliases": ["wobble", "frobdb-ha"], "github_repo": "flynn-plugin-wobble"}`
	command.Meta[MetaPluginCLI] = `{"command": "frobdb-ha"}`
	renamed := typeApp(t, 2, "frobdb", "frobdb", "frobdb", nil)
	// An older flynn-host kept no record.
	old := typeApp(t, 2, "frobdb", "frobdb", "frobdb", nil)
	delete(old.Meta, MetaPluginRecord)
	alias := func(names ...string) map[string]any { return map[string]any{"aliases": names} }
	const next = "dist"
	taken := func(name, app string) string { return `"` + name + `" belongs to the installed plugin ` + app }
	for what, tc := range map[string]struct {
		apps                []*ct.App
		name, typ, provider string
		extra               map[string]any
		want                string
	}{
		"the type":               {[]*ct.App{frob}, "frobdb-ha", "frobdb", "frobdb-ha", nil, taken("frobdb", "frobdb-plugin")},
		"its alias":              {[]*ct.App{frob}, "frobdb-ha", "frob", "frobdb-ha", nil, taken("frob", "frobdb-plugin")},
		"the type as an alias":   {[]*ct.App{frob}, "frobdb-ha", "frobdb-ha", "frobdb-ha", alias("frobdb"), taken("frobdb", "frobdb-plugin")},
		"the provider":           {[]*ct.App{frob}, "frobdb-ha", "frobdb-ha", "frobdb", nil, taken("frobdb", "frobdb-plugin")},
		"a provider of no type":  {[]*ct.App{noAddon}, "frobdb-ha", "frobdb-ha", "wobbles", nil, taken("wobbles", "wobble-plugin")},
		"names of its own":       {[]*ct.App{frob, noAddon}, "frobdb-ha", "frobdb-ha", "frobdb-ha", alias("ha"), next},
		"the same plugin again":  {[]*ct.App{frob}, "frobdb", "frobdb", "frobdb", alias("frob", "frobs"), next},
		"an app of a tenant":     {[]*ct.App{{ID: "x", Name: "shop", Meta: map[string]string{MetaPluginAddon: frob.Meta[MetaPluginAddon], MetaPluginRecord: frob.Meta[MetaPluginRecord]}}}, "frobdb", "frobdb", "frobdb", nil, next},
		"an update to the type":  {[]*ct.App{frob, typeApp(t, 3, "frobdb-ha", "frobdb-ha", "frobdb-ha", nil)}, "frobdb-ha", "frobdb", "frobdb-ha", nil, taken("frobdb", "frobdb-plugin")},
		"an update of the first": {[]*ct.App{frob, typeApp(t, 1, "frobdb-ha", "frobdb-ha", "frobdb-ha", nil)}, "frobdb-ha", "frobdb", "frobdb-ha", nil, taken("frobdb", "frobdb-plugin")},
		// An older flynn-host installed both. Each can be updated as it is.
		"both have it":            {[]*ct.App{frob, typeApp(t, 3, "frobdb-ha", "frobdb", "frobdb-ha", nil)}, "frobdb-ha", "frobdb", "frobdb-ha", nil, next},
		"both, and an alias more": {[]*ct.App{frob, typeApp(t, 3, "frobdb-ha", "frobdb", "frobdb-ha", nil)}, "frobdb-ha", "frobdb", "frobdb-ha", alias("frob"), taken("frob", "frobdb-plugin")},
		// The install took the first plugin for an older version of the second
		// one and deployed over it.
		"only the command":           {[]*ct.App{command}, "frobdb-ha", "frobdb-ha", "frobdb-ha", nil, "the installed plugin wobble-plugin has the command, the provider or an alias of frobdb-ha"},
		"the provider of the add-on": {[]*ct.App{frob}, "frobdb-ha", "frobdb-ha", "frobdb-ha", map[string]any{"provider": "frobdb"}, taken("frobdb", "frobdb-plugin")},
		"a new name, no record":      {[]*ct.App{old}, "frobdb-ha", "frobdb", "frobdb", nil, next},
		"a new name":                 {[]*ct.App{renamed}, "frobdb-ha", "frobdb", "frobdb", nil, next},
	} {
		dir, _ := typeManifest(t, tc.name, tc.typ, tc.provider, tc.extra)
		renamed.Meta[MetaPluginSource] = dir // the same checkout
		// Without dist/ the install stops at the step after the check.
		err := (&Installer{Client: appListClient{apps: tc.apps}}).Install(InstallOptions{Source: dir, NoBuild: true, Yes: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v\nwant %s", what, err, tc.want)
		}
	}
}

// A plugin that got a new name and a new repo lists its old name under aliases.
// The app of the old name is still its install.
func TestInstallUpdatesTheAppOfAnOldName(t *testing.T) {
	old := typeApp(t, 2, "frob", "frobdb", "frobdb", nil)
	old.Name = "frob"
	old.Meta[MetaPluginRecord] = `{"provider": "frobdb", "github_repo": "flynn-plugin-frob"}`
	dir, _ := typeManifest(t, "frobdb", "frobdb", "frobdb", nil)
	path := filepath.Join(dir, ManifestName)
	for what, tc := range map[string]struct {
		aliases []string
		want    string
	}{
		"its old name": {[]string{"frob"}, "dist"},
		"no old name":  {nil, `belongs to the installed plugin frob`},
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m["aliases"] = tc.aliases
		writeJSON(t, path, m)
		err = (&Installer{Client: appListClient{apps: []*ct.App{old}}}).Install(InstallOptions{Source: dir, NoBuild: true, Yes: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v\nwant %s", what, err, tc.want)
		}
	}
}

// The plugins of Flynn can all be installed.
func TestOfficialPluginsShareNoType(t *testing.T) {
	owner := map[string]string{}
	for _, p := range mustOfficial().Plugins {
		if p.Addon == nil {
			continue
		}
		for _, name := range append([]string{p.Addon.Type}, p.Addon.Aliases...) {
			if owner[name] != "" {
				t.Errorf("%s and %s have the type %s", owner[name], p.Name, name)
			}
			owner[name] = p.Name
		}
	}
}

// An older flynn-host installed two plugins with one type. The first one has it
// for the CLI and for the controller, which lists the newest first. The names
// of the variables of both stay known: apps have add-ons of either.
func TestTheFirstPluginHasTheType(t *testing.T) {
	env := func(env string) map[string]any { return map[string]any{"env": json.RawMessage(env)} }
	first := typeApp(t, 1, "frobdb", "frobdb", "frobdb", env(`{"prefix": "FLYNN_FROBDB_", "conventional": "FROBDB_URL", "client": ["FLYNN_FROBDB_TRUSTED_CERT"]}`))
	for what, tc := range map[string]struct {
		env      string
		prefixes []string
	}{
		"the same variables": {`{"prefix": "FLYNN_FROBDB_"}`, []string{"FLYNN_FROBDB_"}},
		"other variables":    {`{"prefix": "FLYNN_FROBHA_"}`, []string{"FLYNN_FROBDB_", "FLYNN_FROBHA_"}},
	} {
		second := typeApp(t, 2, "frobdb-ha", "frobdb", "frobdb-ha", env(tc.env))
		for _, apps := range [][]*ct.App{{second, first}, {first, second}} {
			cat := UserCatalog(apps, nil, nil)
			if spec := cat.AddonByType("frobdb"); spec == nil || spec.App != "frobdb-plugin" {
				t.Errorf("%s: the type is of %+v", what, spec)
			}
			if spec := cat.AddonByProvider("frobdb-ha"); spec == nil || spec.App != "frobdb-ha-plugin" {
				t.Errorf("%s: the provider is of %+v", what, spec)
			}
			if cmd := cat.Lookup("frobdb"); cmd == nil || cmd.App != "frobdb-plugin" {
				t.Errorf("%s: the command is of %+v", what, cmd)
			}
			for who, es := range map[string]resname.Engines{"CLI": cat.Engines(), "controller": InstalledEngines(apps)} {
				var got []string
				for _, e := range es {
					got = append(got, e.Prefix)
				}
				if !slices.Equal(got, tc.prefixes) || len(es[0].Client) != 1 {
					t.Errorf("%s: the %s has %+v", what, who, es)
				}
			}
			if got := UsedEnv(apps, "frobdb"); got == nil || len(got.Client) != 1 {
				t.Errorf("%s: names of frobdb %+v", what, got)
			}
			// Names that the first one has are not in use for the second.
			if got := UsedEnv(apps, "frobdb-ha"); (got != nil) != (len(tc.prefixes) == 2) || got != nil && got.Prefix != "FLYNN_FROBHA_" {
				t.Errorf("%s: names of frobdb-ha %+v", what, got)
			}
		}
	}
}

// The name of a provider can be the type of another plugin.
func TestAddonOfProvider(t *testing.T) {
	apps := []*ct.App{
		typeApp(t, 1, "frobdb", "frobdb", "frobdb-a", nil),
		typeApp(t, 2, "frobdb-b", "frobdb-b", "frobdb", nil),
		typeApp(t, 1, "wobble", "wobble", "wobble", map[string]any{"backend": "plugin", "api": "http://wobble.discoverd"}),
	}
	cat := UserCatalog(apps, nil, nil)
	for name, want := range map[string]string{"frobdb": "frobdb-b-plugin", "FrobDB-A ": "frobdb-plugin", "frobdb-b": "frobdb-b-plugin", "": "", "other": ""} {
		for who, spec := range map[string]*AddonSpec{"controller": AddonOfProvider(apps, name), "CLI": cat.AddonByProvider(name)} {
			if (spec == nil) != (want == "") || spec != nil && spec.App != want {
				t.Errorf("%s: the add-on of provider %q is %+v", who, name, spec)
			}
		}
	}
	// A plugin with an API of its own has no provider.
	if spec := cat.AddonByProvider("wobble"); spec != nil {
		t.Errorf("wobble: %+v", spec)
	}
}

// The names that the controller gives for an attached add-on are in use. A type
// in the same answer that claims them is not.
func TestAttachedNamesComeFirst(t *testing.T) {
	cat := &Catalog{
		Addons:      []AddonSpec{{Type: "frobdb-ha", Backend: BackendResource, Env: &AddonEnv{Prefix: "FLYNN_FROBDB_"}}},
		AttachedEnv: []AddonEnv{{Prefix: "FLYNN_FROBDB_", Conventional: "FROBDB_URL"}},
	}
	if es := cat.Engines(); len(es) != 1 || es[0].URL != "FROBDB_URL" {
		t.Errorf("engines %+v", es)
	}
}

// NEW-162: Flynn has sizes for its own engines only, and exposes only them. Such
// a manifest was installed and the first create or expose failed.
func TestManifestRefusesWhatOnlyBuiltinEnginesHave(t *testing.T) {
	const own = `{"prefix": "FLYNN_FROBDB_", "conventional": "FROBDB_URL"}`
	expose := []string{"create", "expose"}
	catalog := func(engine string) map[string]any { return map[string]any{"source": "catalog", "engine": engine} }
	for what, tc := range map[string]struct {
		extra map[string]any
		want  string
	}{
		"sizes of the catalog":        {map[string]any{"runtimes": catalog("frobdb")}, `addon.runtimes.engine "frobdb" has no sizes in Flynn's catalog`},
		"sizes of a built-in engine":  {map[string]any{"runtimes": catalog("Redis ")}, ""},
		"a list":                      {map[string]any{"runtimes": map[string]any{"source": "list", "names": []map[string]string{{"name": "small"}}}}, ""},
		"expose":                      {map[string]any{"env": json.RawMessage(own), "verbs": expose, "expose": map[string]string{"protocol": "tcp"}}, `addon.verbs: Flynn cannot expose an engine with an addon.env of its own`},
		"no expose":                   {map[string]any{"env": json.RawMessage(own)}, ""},
		"expose, no names":            {map[string]any{"verbs": expose, "expose": map[string]string{"protocol": "tcp"}}, ""},
		"expose of its own interface": {map[string]any{"env": json.RawMessage(own), "verbs": expose, "expose": map[string]string{"protocol": "tcp"}, "backend": "plugin", "api": "http://frobdb.discoverd"}, ""},
	} {
		addon := map[string]any{"type": "frobdb", "verbs": []string{"create"}, "backend": "resource"}
		for k, v := range tc.extra {
			addon[k] = v
		}
		dir := t.TempDir()
		writeJSON(t, filepath.Join(dir, ManifestName), map[string]any{
			"name": "frobdb", "kind": KindResourceProvider, "addon": addon,
			"provider": map[string]string{"name": "frobdb", "url": "http://frobdb.discoverd/things"},
			"app":      map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
		})
		_, err := LoadManifest(dir)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", what, err, tc.want)
		}
		// An installed plugin can still be uninstalled with its hook.
		if _, err := loadManifestAnyNames(dir); err != nil {
			t.Errorf("%s: uninstall: %v", what, err)
		}
	}
	for _, p := range mustOfficial().Plugins {
		if err := p.Addon.validateBuiltinOnly(); err != nil {
			t.Errorf("%s: %v", p.Name, err)
		}
	}
}
