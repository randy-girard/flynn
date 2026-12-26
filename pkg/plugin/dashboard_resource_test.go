package plugin

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

const fooResource = `{
	"noun": "queue",
	"description": "Queues for this app.",
	"sizes": "Foo instance sizes",
	"env": {
		"instance": ["FLYNN_FOO"], "database": "FOO_VHOST", "user": "FOO_USER", "host": "FOO_HOST",
		"client": ["FLYNN_FOO_TRUSTED_CERT"], "legacy_prefix": "FOO_", "overview": ["FOO_URL"]
	},
	"commands": {"connect": "foo shell {instance}", "dump": "foo dump -f foo.bin", "restore": "foo restore -f foo.bin"},
	"sections": ["users"],
	"user_roles": [{"name": "monitor", "description": "See the queues."}, {"name": "admin"}],
	"backup": {"file": "foo.bin", "note": "One file."},
	"scale": {"field": "nodes", "noun": "node", "path": "/clusters/{instance}/scale", "count_key": "nodes"},
	"slow_queries": {"title": "Slow queues", "empty": "None.", "source": "foo log"},
	"metrics": {
		"empty": "No samples yet.", "overview": ["queues"], "alert": "queues",
		"alerts": [{"key": "queues", "label": "Queues", "unit": "", "description": "Queues in use"}]
	}
}`

func fooManifest(t *testing.T, resource string, change func(map[string]any)) (*Manifest, error) {
	t.Helper()
	return changedFoo(t, resource, func(m map[string]any) {
		if change != nil {
			change(m["dashboard"].(map[string]any)["resource"].(map[string]any))
		}
	})
}

// setIn changes one value, "addon.env.prefix" for example.
func setIn(path string, v any) func(map[string]any) {
	return func(m map[string]any) {
		keys := strings.Split(path, ".")
		for _, k := range keys[:len(keys)-1] {
			m = m[k].(map[string]any)
		}
		m[keys[len(keys)-1]] = v
	}
}

func changedFoo(t *testing.T, resource string, change func(map[string]any)) (*Manifest, error) {
	t.Helper()
	var block map[string]any
	if err := json.Unmarshal([]byte(resource), &block); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manifest := map[string]any{
		"name":     "foo",
		"kind":     "resource-provider",
		"provider": map[string]any{"name": "foo", "url": "http://foo-plugin.discoverd/clusters"},
		"app":      map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
		"addon": map[string]any{
			"type": "foo", "verbs": []string{"create", "destroy", "attach"}, "backend": "resource",
			"env": map[string]any{"prefix": "FLYNN_FOO_", "conventional": "FOO_URL"},
		},
		"dashboard": map[string]any{
			"base_url": "http://foo-plugin.discoverd/dashboard",
			"card":     map[string]any{"title": "Foo"},
			"resource": block,
		},
	}
	change(manifest)
	writeJSON(t, filepath.Join(dir, ManifestName), manifest)
	return LoadManifest(dir)
}

func TestManifestDashboardResourceReachesTheDashboard(t *testing.T) {
	m, err := fooManifest(t, fooResource, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want DashboardResource
	if err := json.Unmarshal([]byte(fooResource), &want); err != nil {
		t.Fatal(err)
	}
	got := DashboardFromApp(&ct.App{Meta: m.AppMeta()})
	if got == nil || !reflect.DeepEqual(got.Resource, &want) {
		t.Fatalf("app meta: %+v", got)
	}
	rec := m.Record()
	if rec.Dashboard == nil || !reflect.DeepEqual(rec.Dashboard.Resource, &want) {
		t.Fatalf("record: %+v", rec.Dashboard)
	}
	raw, err := json.Marshal(got.Resource)
	if err != nil {
		t.Fatal(err)
	}
	var in, out any
	_ = json.Unmarshal([]byte(fooResource), &in)
	_ = json.Unmarshal(raw, &out)
	in.(map[string]any)["metrics"].(map[string]any)["alerts"] = out.(map[string]any)["metrics"].(map[string]any)["alerts"]
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("a field of the block has no place in the type:\n%v\n%v", in, out)
	}
}

func TestManifestDashboardResourceIsOptional(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]any{
		"name": "foo", "kind": "app",
		"app":       map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
		"dashboard": map[string]any{"base_url": "http://foo.discoverd/dashboard"},
	})
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.AppMeta()[MetaPluginDashboard], "resource") {
		t.Fatal(m.AppMeta()[MetaPluginDashboard])
	}
	// Without an addon block nothing says how the instances are named.
	writeJSON(t, filepath.Join(dir, ManifestName), map[string]any{
		"name": "foo", "kind": "app",
		"app":       map[string]any{"processes": map[string]any{"web": map[string]any{"args": []string{"/bin/api"}}}},
		"dashboard": map[string]any{"base_url": "http://foo.discoverd/dashboard", "resource": json.RawMessage(fooResource)},
	})
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "addon.env.prefix") {
		t.Fatalf("err = %v", err)
	}
	// Without the prefix nothing says which variables are the plugin's own.
	for _, spec := range []*AddonSpec{nil, {}, {Env: &AddonEnv{Conventional: "FOO_URL"}}} {
		r := &DashboardResource{}
		if err := checkDashboardResource(r, "foo", "Foo", spec); err == nil || !strings.Contains(err.Error(), "addon.env.prefix") {
			t.Fatalf("addon %+v: %v", spec, err)
		}
	}
}

func TestManifestDashboardResourceIsChecked(t *testing.T) {
	set := setIn
	many := strings.Split(strings.Repeat("users ", 65), " ")[:65]
	for _, tc := range []struct {
		field string
		bad   []any
	}{
		{"noun", []any{"", "data\nbase", strings.Repeat("x", 501), "data\u202ebase"}},
		{"description", []any{"", "\x1b[31m", "a\u2028b"}},
		{"env.instance", []any{[]string{}, []string{"DATABASE_URL"}, []string{"FLYNN_"}, []string{"FLYNN_FOO "}}},
		{"env.database", []any{"foo", "A B", "<b>", "REDIS_URL", "DATABASE_URL", "FOO_URI", "FOO_DSN", "FOO_PASSWORD", "FOOPASS", "FOO_SECRET_NAME", "FOO_KEY", "FOO_APIKEY", "FOO_TOKEN", "FOO_CERT"}},
		{"env.user", []any{"a", "FOO_PASSWORD"}},
		{"env.host", []any{"1A", "DATABASE_URL"}},
		{"env.client", []any{[]string{"SECRET_KEY"}, []string{"FLYNN_REDIS_ROLE"}}},
		{"env.legacy_prefix", []any{"FOO", "foo_"}},
		{"env.overview", []any{[]string{"FOO"}}},
		{"commands.connect", []any{"", "foo; rm -rf ~", "foo $(id)", "foo {app}", "{instance}", "foo\nbar"}},
		{"commands.dump", []any{"foo | sh"}},
		{"commands.restore", []any{"foo > x"}},
		{"commands.backups", []any{"foo `id`"}},
		{"sections", []any{[]string{"Users"}, []string{"../users"}, many}},
		{"user_roles", []any{[]map[string]string{{"name": "a b"}}, []map[string]string{{"description": "a"}}, []map[string]string{{"name": "a", "description": "a\nb"}}}},
		{"backup.file", []any{"../foo", "a b", ""}},
		{"scale.field", []any{"", "No-de"}},
		{"scale.noun", []any{""}},
		{"scale.count_key", []any{"a b"}},
		{"scale.path", []any{"", "scale", "//evil.example/x", "https://evil.example", "/a/../b", "/a/%2e%2e/b", "/a?x=1", "/a#b", "/a/", `/a\b`}},
		{"slow_queries.title", []any{""}},
		{"metrics.overview", []any{[]string{"a b"}, many}},
		{"metrics.alert", []any{"a.b"}},
		{"metrics.alerts", []any{[]map[string]string{{"key": "a b", "label": "A"}}, []map[string]string{{"key": "a"}}, make([]map[string]string, 65)}},
	} {
		for _, v := range tc.bad {
			_, err := fooManifest(t, fooResource, set(tc.field, v))
			if err == nil {
				t.Errorf("%s = %q passed", tc.field, v)
			} else if !strings.Contains(err.Error(), ManifestName+": dashboard.resource."+tc.field) {
				t.Errorf("%s = %q: the error does not name the field: %v", tc.field, v, err)
			}
		}
	}
	// A newer dashboard may know more sections than this version of flynn.
	if _, err := fooManifest(t, fooResource, set("sections", []string{"users", "exchanges"})); err != nil {
		t.Fatal(err)
	}
}

// The dashboard takes the names of a datastore from the rest of the manifest, and
// ignores the block when one of them is wrong. So the install says it.
func TestManifestDashboardResourceChecksTheNamesOfThePlugin(t *testing.T) {
	for path, bad := range map[string][]any{
		"name":                   {"foo_mq", "foo.mq"},
		"dashboard.card.title":   {"Foo\u202egnp", strings.Repeat("x", 501)},
		"addon.type":             {"foo mq", "foo_mq"},
		"provider.name":          {"foo_mq"},
		"addon.aliases":          {[]string{"foo_mq"}, []string{"foomq", "a/b"}, strings.Fields(manyNames(65))},
		"addon.env.prefix":       {"FOO_", "FLYNN_", "FLYNN_FOO", "flynn_foo_"},
		"addon.env.conventional": {"", "FOO", "foo_url", "FOO_PASSWORD"},
	} {
		for _, v := range bad {
			if _, err := changedFoo(t, fooResource, setIn(path, v)); err == nil {
				t.Errorf("%s = %q passed", path, v)
			} else if want := strings.Replace(path, "provider.name", "addon.provider", 1); !strings.Contains(err.Error(), want) {
				t.Errorf("%s = %q: the error does not name the field: %v", path, v, err)
			}
		}
		// Without the block nothing reads these for a page. Attach and detach
		// use the names in addon.env all the same.
		if path == "dashboard.card.title" {
			continue
		}
		for _, v := range bad {
			_, err := changedFoo(t, fooResource, func(m map[string]any) {
				setIn(path, v)(m)
				delete(m["dashboard"].(map[string]any), "resource")
			})
			if refused := strings.HasPrefix(path, "addon.env.") && v != ""; refused != (err != nil) {
				t.Errorf("%s = %q without the block: %v", path, v, err)
			} else if refused && !strings.Contains(err.Error(), path) {
				t.Errorf("%s = %q without the block: the error does not name the field: %v", path, v, err)
			}
		}
	}
	for path, good := range map[string]any{
		"addon.env.conventional": "DATABASE_URL", "addon.aliases": []string{"FooMQ", "foo-2"}, "addon.type": "foomq", "dashboard.card.title": "Foo",
	} {
		if _, err := changedFoo(t, fooResource, setIn(path, good)); err != nil {
			t.Errorf("%s = %q: %v", path, good, err)
		}
	}
}

func manyNames(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "a%d ", i)
	}
	return b.String()
}
