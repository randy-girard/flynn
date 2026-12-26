package main

import (
	"encoding/json"
	"errors"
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
	if _, err := enginesOf(mysqlPrimary("a").Env, nil, map[string]string{"FOO": "bar"}); err != nil || calls != 0 {
		t.Fatalf("%d reads, %v", calls, err)
	}
	if _, err := enginesOf(mysqlPrimary("a").Env, rabbit("r", "rabbitmq-harbor-48291", "RED", "", "a").Env); err != nil || calls != 1 {
		t.Fatalf("%d reads, %v", calls, err)
	}
}

// The add-on is named, not the attachment, and another one stays. Both have the
// CA.
func TestAddonsDetachByNameKeepsWhatTheOtherNeeds(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	owner := c.addApp("shop", nil)
	c.addApp("reports", map[string]string{"KEEP": "yes"})
	a := rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", owner.ID)
	b := rabbit("res-b", "rabbitmq-kelp-20218", "BLUE", "follower", owner.ID)
	c.resources = []*ct.Resource{a, b}
	useApp(t, "reports")
	for _, name := range []string{"rabbitmq-harbor-48291", "rabbitmq-kelp-20218"} {
		if err := runAddonsAttach(addonArgs(name), c); err != nil {
			t.Fatal(err)
		}
	}
	if err := runAddonsDetach(detachArgs("rabbitmq-kelp-20218"), c); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"KEEP": "yes", "FLYNN_RABBITMQ_AMBER_URL": a.Env["FLYNN_RABBITMQ_AMBER_URL"],
		"FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA, "FLYNN_RABBITMQ_ROLE": "primary",
	}
	if got := c.env("reports"); !maps.Equal(got, want) {
		t.Fatalf("env\n%v\nwant\n%v", got, want)
	}
}

// A follower has the URL of its primary under a client name. That is not the
// attachment: attach set nothing else, and PRIMARY could be its name.
func TestAddonsAttachOfAFollowerWithAClientURL(t *testing.T) {
	env := rabbitEnv(t)
	env.Client = append(env.Client, "FLYNN_RABBITMQ_PRIMARY_URL")
	follower := func(owner *ct.App) *ct.Resource {
		r := rabbit("res-f", "rabbitmq-kelp-20218", "RED", "follower", owner.ID)
		r.Env["FLYNN_RABBITMQ_PRIMARY_URL"] = "amqps://primary"
		return r
	}
	for range 20 { // the order of a map is random
		c := newRabbitClient(t, env)
		f := follower(c.addApp("shop", nil))
		c.addApp("reports", nil)
		c.resources = []*ct.Resource{f}
		useApp(t, "reports")
		if err := runAddonsAttach(addonArgs("rabbitmq-kelp-20218"), c); err != nil {
			t.Fatal(err)
		}
		got := c.env("reports")
		if got["FLYNN_RABBITMQ_RED_URL"] != f.Env["FLYNN_RABBITMQ_RED_URL"] || got["FLYNN_RABBITMQ_PRIMARY_URL"] != "amqps://primary" {
			t.Fatalf("env %v", got)
		}
		stored, err := loadAddonAttachments(c)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 1 || stored["RED"].EnvKey != "FLYNN_RABBITMQ_RED_URL" {
			t.Fatalf("attachments %v", stored)
		}
		// An app from before the records.
		names := attachmentNamesFor(nil, f, got, env.Prefix, env.Conventional, env.Client...)
		if len(names) != 1 || names[0] != "RED" {
			t.Fatalf("names %v", names)
		}
		delete(c.apps["reports"].Meta, metaAddonAttachments)
		if err := runAddonsDetach(detachArgs("PRIMARY"), c); err == nil {
			t.Fatal("PRIMARY is an attachment")
		}
		if err := runAddonsDetach(detachArgs("RED"), c); err != nil {
			t.Fatal(err)
		}
		if got := c.env("reports"); len(got) != 0 {
			t.Fatalf("env after the detach %v", got)
		}
	}
	// The user can still ask for that name.
	c := newRabbitClient(t, env)
	f := follower(c.addApp("shop", nil))
	c.addApp("reports", nil)
	c.resources = []*ct.Resource{f}
	useApp(t, "reports")
	args := addonArgs("rabbitmq-kelp-20218")
	args.String["--as"] = "FLYNN_RABBITMQ_PRIMARY"
	if err := runAddonsAttach(args, c); err != nil {
		t.Fatal(err)
	}
	stored, err := loadAddonAttachments(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.env("reports")["FLYNN_RABBITMQ_PRIMARY_URL"]; got != f.Env["FLYNN_RABBITMQ_RED_URL"] || stored["PRIMARY"].EnvKey == "" {
		t.Fatalf("--as: %q, attachments %v", got, stored)
	}
}

// Without the catalog nothing says whether an add-on set the variable, so
// env:set and env:unset do not go on.
func TestEnvSetNeedsTheCatalogForAFlynnName(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	app := c.addApp("shop", map[string]string{"FLYNN_RABBITMQ_TRUSTED_CERT": rabbitCA})
	c.resources = []*ct.Resource{rabbit("res-a", "rabbitmq-harbor-48291", "AMBER", "primary", app.ID)}
	calls := 0
	fetchPluginCatalog = func() (*plugin.Catalog, error) { calls++; return nil, errors.New("controller is down") }
	val := "x"
	for _, v := range []*string{&val, nil} {
		err := rejectEnvSetAttachedURLs(c, "shop", map[string]*string{"FOO": &val, "FLYNN_RABBITMQ_TRUSTED_CERT": v})
		if err == nil || !strings.Contains(err.Error(), "controller is down") || !strings.Contains(err.Error(), "FLYNN_RABBITMQ_TRUSTED_CERT") {
			t.Errorf("error %v", err)
		}
	}
	calls = 0
	if err := rejectEnvSetAttachedURLs(c, "shop", map[string]*string{"FOO": &val}); err != nil || calls != 0 {
		t.Errorf("FOO: %v, %d reads", err, calls)
	}
	// flynn knows the names of its own engines.
	c.resources = []*ct.Resource{mysqlPrimary(app.ID)}
	if err := rejectEnvSetAttachedURLs(c, "shop", map[string]*string{"FLYNN_NOTE": &val}); err != nil || calls != 0 {
		t.Errorf("FLYNN_NOTE: %v, %d reads", err, calls)
	}
}

// rabbitmq:info rabbitmq-harbor-48291: the name is the instance, not an argument
// of the command. The command can have another name than the type.
func TestInstanceNameOfAManifestEngine(t *testing.T) {
	set := func(env *plugin.AddonEnv) {
		newRabbitClient(t, env)
		cat, _ := fetchPluginCatalog()
		cat.Addons[len(cat.Addons)-1].App = "rabbitmq-plugin"
		cat.Commands = append(cat.Commands, plugin.CLI{Command: "rmq", App: "rabbitmq-plugin"}, plugin.CLI{Command: "other", App: "other-plugin"})
	}
	const uuid = "0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11"
	check := func(what string, tokens map[[2]string]bool) {
		t.Helper()
		for token, want := range tokens {
			if got := pluginInstanceToken(token[0], token[1]); got != want {
				t.Errorf("%s: %s %s: %v", what, token[0], token[1], got)
			}
		}
	}
	set(rabbitEnv(t))
	check("addon.env", map[[2]string]bool{
		{"rabbitmq", "rabbitmq-harbor-48291"}:  true,
		{"rabbitmq", "rabbitmq-harbor-kxmnpq"}: true,
		{"rabbitmq", "rabbitmq-" + uuid}:       true,
		{"rabbitmq", "rabbitmq-plugins"}:       false,
		{"rabbitmq", "minio-harbor-48291"}:     false,
		{"rabbitmq", "queue-48291"}:            false,
		{"rmq", "rmq-harbor-48291"}:            true,
		{"other", "other-harbor-48291"}:        false,
		// As before for the engines that flynn has rules for.
		{"redis", "redis-" + uuid}:              false,
		{"pg", "pg-harbor-48291"}:               false,
		{"pg", "pg-" + uuid}:                    false,
		{"postgres", "postgres-harbor-48291"}:   false,
		{"redis", "redis-harbor-48291"}:         true,
		{"pg", "postgresql-harbor-48291"}:       true,
		{"postgres", "postgresql-harbor-48291"}: true,
		{"mysql", "mysql-harbor-48291"}:         true,
	})
	set(nil)
	check("no addon.env", map[[2]string]bool{
		{"rabbitmq", "rabbitmq-harbor-48291"}:  false,
		{"rabbitmq", "rabbitmq-harbor-kxmnpq"}: true,
		{"rabbitmq", "rabbitmq-" + uuid}:       false,
	})
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return nil, errors.New("controller is down") }
	check("no catalog", map[[2]string]bool{{"rabbitmq", "rabbitmq-harbor-48291"}: false})
}

// A pipeline, a job or a plan can have a name that looks like an instance. It is
// the operand of the command. The usage texts here have only what the cases below need.
func TestOperandThatLooksLikeAnInstance(t *testing.T) {
	newRabbitClient(t, rabbitEnv(t))
	cat, _ := fetchPluginCatalog()
	for _, c := range []struct{ command, usage string }{
		{"pipeline", `usage: flynn pipeline
       flynn pipeline create <name>
       flynn pipeline info <pipeline>
       flynn pipeline delete <pipeline>
       flynn pipeline add <pipeline> <app> <environment>
`},
		{"scheduler", `usage: flynn scheduler
       flynn scheduler info <id>
       flynn scheduler remove <id>
`},
		{"github", `usage: flynn github
       flynn github connect [--branch=<branch>] <owner/repo>

Options:
  --branch=<branch>  Branch
`},
		{"billing", `usage: flynn billing
       flynn billing subscribe --plan=<id>

Options:
  --plan=<id>  Plan
`},
	} {
		cli := plugin.CLI{Command: c.command, App: c.command + "-plugin", User: true, Doc: c.usage}
		for _, line := range strings.Split(c.usage, "\n") {
			if words := strings.Fields(strings.TrimPrefix(line, "usage:")); len(words) > 2 && words[0] == "flynn" {
				cli.Actions = append(cli.Actions, plugin.CLIAction{Name: words[2], Args: []string{"/bin/" + c.command + "-cli"}})
			}
		}
		cat.Commands = append(cat.Commands, cli)
	}
	// An add-on of which flynn knows no names: its plugin attaches it itself.
	cat.Addons = append(cat.Addons, plugin.AddonSpec{App: "scheduler-plugin", Type: "scheduler"})
	const uuid = "0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11"
	for line, want := range map[string]map[string]string{
		"pipeline info pipeline-shop-48291":            {"<pipeline>": "pipeline-shop-48291"},
		"pipeline info pipeline-" + uuid:               {"<pipeline>": "pipeline-" + uuid},
		"pipeline delete pipeline-2026-12345":          {"<pipeline>": "pipeline-2026-12345"},
		"pipeline create pipeline-shop-48291":          {"<name>": "pipeline-shop-48291"},
		"pipeline add pipeline-shop-48291 web staging": {"<pipeline>": "pipeline-shop-48291", "<app>": "web", "<environment>": "staging"},
		"scheduler info scheduler-" + uuid:             {"<id>": "scheduler-" + uuid},
		"scheduler remove scheduler-nightly-20261":     {"<id>": "scheduler-nightly-20261"},
		"github connect --branch github-fix-48291 a/b": {"--branch": "github-fix-48291", "<owner/repo>": "a/b"},
		"billing subscribe --plan billing-pro-20261":   {"--plan": "billing-pro-20261"},
	} {
		words := strings.Fields(line)
		parsed, _, err := parsePluginArgs(cat.Lookup(words[0]), words[0], words[1:], false)
		if err != nil {
			t.Errorf("%s: %v", line, err)
			continue
		}
		for k, v := range want {
			if parsed.String[k] != v {
				t.Errorf("%s: %s is %q", line, k, parsed.String[k])
			}
		}
	}
}

// The catalog has both of two plugins with one type (NEW-166). The type is of
// the first one.
func TestAddonsTypesListsATypeOnce(t *testing.T) {
	c := newRabbitClient(t, nil)
	cat, _ := fetchPluginCatalog()
	cat.Addons = []plugin.AddonSpec{
		{Type: "frobdb", Description: "The first", Verbs: []string{"create"}},
		{Type: "wobble", Description: "Another type", Verbs: []string{"create"}},
		{Type: "frobdb", Description: "The second", Verbs: []string{"create"}},
	}
	out := captureStdout(t, func() {
		if err := runAddonsTypes(nil, c); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Count(out, "frobdb") != 1 || !strings.Contains(out, "The first") || !strings.Contains(out, "wobble") {
		t.Errorf("types:\n%s", out)
	}
}
