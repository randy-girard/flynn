package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	docopt "github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// rabbitClient is a cluster with a datastore plugin that flynn has no rules
// for. Its manifest names the variables.
type rabbitClient struct {
	*addonFakeClient
	provision *ct.Resource
}

func (c *rabbitClient) ListDBRuntimes() (*dbruntime.Catalog, error) {
	return &dbruntime.Catalog{Runtimes: []dbruntime.Runtime{{Name: "small", Engine: "redis"}}}, nil
}

func (c *rabbitClient) ProvisionResource(*ct.ResourceReq) (*ct.Resource, error) {
	c.resources = append(c.resources, c.provision)
	return c.provision, nil
}

func newRabbitClient(t *testing.T, env *plugin.AddonEnv) *rabbitClient {
	t.Helper()
	cat := addonTestCatalog()
	cat.Addons = append(cat.Addons, plugin.AddonSpec{
		Type:     "rabbitmq",
		Provider: "rabbitmq",
		Backend:  plugin.BackendResource,
		Verbs:    []string{"create", "attach", "detach", "destroy"},
		Env:      env,
	})
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return cat, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
	c := newAddonFakeClient()
	c.provider = &ct.Provider{ID: "prov-rabbitmq", Name: "rabbitmq"}
	return &rabbitClient{addonFakeClient: c}
}

// rabbitEnv decodes addon.env as the catalog of the controller has it.
func rabbitEnv(t *testing.T) *plugin.AddonEnv {
	t.Helper()
	var env plugin.AddonEnv
	if err := json.Unmarshal([]byte(`{
		"prefix": "FLYNN_RABBITMQ_",
		"conventional": "RABBITMQ_URL",
		"client": ["FLYNN_RABBITMQ_TRUSTED_CERT", "FLYNN_RABBITMQ_ROLE"]
	}`), &env); err != nil {
		t.Fatal(err)
	}
	return &env
}

const rabbitCA = "-----BEGIN CERTIFICATE-----"

func rabbit(id, name, color, role string, apps ...string) *ct.Resource {
	url := "amqps://" + id + ":pw@leader." + name + ".discoverd:5671"
	return &ct.Resource{
		ID: id, ExternalID: id + "-external", ProviderID: "prov-rabbitmq", OwnerApp: apps[0], Apps: apps,
		Env: map[string]string{
			"FLYNN_RABBITMQ":                   name,
			"FLYNN_RABBITMQ_" + color + "_URL": url,
			"FLYNN_RABBITMQ_TRUSTED_CERT":      rabbitCA,
			"FLYNN_RABBITMQ_ROLE":              role,
			"RABBITMQ_USER":                    id,
		},
	}
}

// NEW-148: addons:create said "Created add-on" and set nothing on the app.
func TestAddonsCreateSetsTheVariablesOfTheManifest(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	app := c.addApp("shop", map[string]string{"KEEP": "yes"})
	c.provision = rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", app.ID)
	url := c.provision.Env["FLYNN_RABBITMQ_AMBER_URL"]
	c.provision.Env["RABBITMQ_URL"] = url
	useApp(t, "shop")
	out := captureLog(t)
	err := runAddonsCreate(&docopt.Args{String: map[string]string{"<type>": "rabbitmq"}, Bool: map[string]bool{}}, c)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"KEEP":                        "yes",
		"RABBITMQ_URL":                url,
		"FLYNN_RABBITMQ_AMBER_URL":    url,
		"FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA,
		"FLYNN_RABBITMQ_ROLE":         "primary",
	}
	if got := c.env("shop"); !maps.Equal(got, want) {
		t.Errorf("env\n%v\nwant\n%v", got, want)
	}
	if !strings.Contains(out.String(), "Created add-on rabbitmq-harbor-48291 ") {
		t.Errorf("output %q does not name the instance", out)
	}
	if !strings.Contains(c.apps["shop"].Meta[metaAddonAttachments], `"AMBER"`) {
		t.Errorf("attachments %q", c.apps["shop"].Meta[metaAddonAttachments])
	}
}

// NEW-148: attach said "already attached", and detach left what it had set.
func TestAddonsAttachAndDetachOfAManifestEngine(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	owner := c.addApp("shop", map[string]string{})
	mine := map[string]string{"KEEP": "yes", "FLYNN_RABBITMQ_NOTE": "mine", "RABBITMQ_URL": "amqp://elsewhere.example.com"}
	c.addApp("reports", maps.Clone(mine))
	a := rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", owner.ID)
	b := rabbit("res-b", "rabbitmq-kelp-20218", "BLUE", "follower", owner.ID)
	c.resources = []*ct.Resource{a, b}
	useApp(t, "reports")

	attach := func(name string) {
		t.Helper()
		if err := runAddonsAttach(addonArgs(name), c); err != nil {
			t.Fatal(err)
		}
	}
	detach := func(name string) {
		t.Helper()
		if err := runAddonsDetach(detachArgs(name), c); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string, more map[string]string) {
		t.Helper()
		want := maps.Clone(mine)
		maps.Copy(want, more)
		if got := c.env("reports"); !maps.Equal(got, want) {
			t.Fatalf("%s: env\n%v\nwant\n%v", step, got, want)
		}
	}
	amber, blue := a.Env["FLYNN_RABBITMQ_AMBER_URL"], b.Env["FLYNN_RABBITMQ_BLUE_URL"]
	attach("rabbitmq-harbor-48291")
	check("attach a", map[string]string{"FLYNN_RABBITMQ_AMBER_URL": amber, "FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA, "FLYNN_RABBITMQ_ROLE": "primary"})
	attach("rabbitmq-kelp-20218")
	check("attach b", map[string]string{"FLYNN_RABBITMQ_AMBER_URL": amber, "FLYNN_RABBITMQ_BLUE_URL": blue, "FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA, "FLYNN_RABBITMQ_ROLE": "follower"})

	// The CA is that of both. The one that stays needs it.
	detach("BLUE")
	check("detach b", map[string]string{"FLYNN_RABBITMQ_AMBER_URL": amber, "FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA, "FLYNN_RABBITMQ_ROLE": "primary"})
	detach("rabbitmq-harbor-48291")
	check("detach a", nil)
}

// NEW-148: after a promote two add-ons are on one instance. Destroying one of
// them took the variables of the instance that the other still serves.
func TestAddonsDestroyAfterAPromoteOfAManifestEngine(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	app := c.addApp("shop", nil)
	old := rabbit("res-old", "rabbitmq-kelp-20218", "AMBER", "primary", app.ID)
	promoted := rabbit("res-new", "rabbitmq-kelp-20218", "BLUE", "primary", app.ID)
	c.resources = []*ct.Resource{old, promoted}
	env := map[string]string{
		"RABBITMQ_URL":                old.Env["FLYNN_RABBITMQ_AMBER_URL"],
		"FLYNN_RABBITMQ_AMBER_URL":    old.Env["FLYNN_RABBITMQ_AMBER_URL"],
		"FLYNN_RABBITMQ_BLUE_URL":     promoted.Env["FLYNN_RABBITMQ_BLUE_URL"],
		"FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA,
		"FLYNN_RABBITMQ_ROLE":         "primary",
		"KEEP":                        "yes",
	}
	c.releases[app.ID] = &ct.Release{ID: "shop-r0", Env: maps.Clone(env)}
	useApp(t, "shop")
	out := captureLog(t)
	if err := runAddonsDestroy(destroyArgs("res-old"), c); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Add-on res-new is on the same instance") {
		t.Errorf("output %q", out)
	}
	if got := c.env("shop"); !maps.Equal(got, env) {
		t.Fatalf("env after the first\n%v\nwant\n%v", got, env)
	}
	if err := runAddonsDestroy(destroyArgs("res-new"), c); err != nil {
		t.Fatal(err)
	}
	if got := c.env("shop"); !maps.Equal(got, map[string]string{"KEEP": "yes"}) {
		t.Fatalf("env after the last: %v", got)
	}
}

// NEW-148: env:set could replace the CA of an attached add-on. A variable that
// no add-on provides is the tenant's.
func TestEnvSetIsRefusedForVariablesOfAManifestEngine(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	app := c.addApp("shop", map[string]string{"FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA, "FLYNN_RABBITMQ_NOTE": "mine"})
	val := "x"
	set := func(key string) error {
		return rejectEnvSetAttachedURLs(c, "shop", map[string]*string{key: &val})
	}
	if err := set("FLYNN_RABBITMQ_TRUSTED_CERT"); err != nil {
		t.Fatalf("no add-on is attached: %v", err)
	}
	c.resources = []*ct.Resource{rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", app.ID)}
	if err := set("FLYNN_RABBITMQ_TRUSTED_CERT"); err == nil {
		t.Error("env:set replaced the CA of an attached add-on")
	}
	if err := set("FLYNN_RABBITMQ_NOTE"); err != nil {
		t.Errorf("a variable of the tenant: %v", err)
	}
}

// A plugin without addon.env works as before: nothing is set on the app.
func TestAddonsOfAnEngineWithoutEnvNames(t *testing.T) {
	c := newRabbitClient(t, nil)
	app := c.addApp("shop", map[string]string{"KEEP": "yes"})
	c.provision = rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", app.ID)
	useApp(t, "shop")
	err := runAddonsCreate(&docopt.Args{String: map[string]string{"<type>": "rabbitmq"}, Bool: map[string]bool{}}, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.env("shop"); !maps.Equal(got, map[string]string{"KEEP": "yes"}) {
		t.Errorf("env %v", got)
	}
	if got := resourceDisplayName(c.provision); got != "res-a-external" {
		t.Errorf("name %q", got)
	}
}

// The names of the built-in engines need no answer of the cluster.
func TestBuiltInEnginesDoNotReadTheCatalog(t *testing.T) {
	calls := 0
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { calls++; return &plugin.Catalog{}, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
	enginesOf(mysqlPrimary("a").Env, nil, map[string]string{"FOO": "bar"})
	if calls != 0 {
		t.Fatalf("%d reads", calls)
	}
	enginesOf(mysqlPrimary("a").Env, rabbit("r", "rabbitmq-harbor-48291", "RED", "", "a").Env)
	if calls != 1 {
		t.Fatalf("%d reads", calls)
	}
}

// rabbitmq:promote rabbitmq-harbor-48291: the name is the instance, not an
// argument of the command.
func TestInstanceNameOfAManifestEngine(t *testing.T) {
	for token, want := range map[string]bool{
		"rabbitmq-harbor-48291":                         true,
		"rabbitmq-harbor-kxmnpq":                        true,
		"rabbitmq-0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11": true,
		"rabbitmq-plugins":                              false,
		"minio-harbor-48291":                            false,
		"queue-48291":                                   false,
	} {
		if got := pluginInstanceToken("rabbitmq", token); got != want {
			t.Errorf("%s: %v", token, got)
		}
	}
}
