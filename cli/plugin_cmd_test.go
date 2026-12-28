package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cliutil"
	"github.com/randy-girard/flynn/pkg/plugin"
)

func redisPluginCLI() *plugin.CLI {
	return &plugin.CLI{
		Command:         "redis",
		App:             "redis-plugin",
		Usage:           "manage redis databases",
		ResourceEnv:     "FLYNN_REDIS",
		ResourceMissing: "No redis server found. Provision one with `flynn addons:create redis`",
		Doc:             "usage: flynn redis redis-cli [--] [<argument>...]",
		Actions: []plugin.CLIAction{{
			Name:   "redis-cli",
			Args:   []string{"redis-cli", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}"},
			Append: "<argument>",
			Env:    map[string]string{"REDISCLI_AUTH": "${app.REDIS_PASSWORD}"},
		}},
	}
}

type fakeRedisReleaseClient struct {
	releases  map[string]*ct.Release
	resources map[string][]*ct.Resource
	apps      map[string]*ct.App
	catalog   []*ct.Resource
}

func (f fakeRedisReleaseClient) GetAppRelease(appID string) (*ct.Release, error) {
	if r, ok := f.releases[appID]; ok {
		return r, nil
	}
	return nil, ct.ErrNotFound
}

func (f fakeRedisReleaseClient) AppResourceList(appID string) ([]*ct.Resource, error) {
	if f.resources == nil {
		return nil, nil
	}
	return f.resources[appID], nil
}

func (f fakeRedisReleaseClient) GetApp(id string) (*ct.App, error) {
	if f.apps != nil {
		if a, ok := f.apps[id]; ok {
			return a, nil
		}
	}
	return nil, ct.ErrNotFound
}

func (f fakeRedisReleaseClient) ResourceListAll() ([]*ct.Resource, error) {
	return f.catalog, nil
}

func pgPluginCLI() *plugin.CLI {
	return &plugin.CLI{
		Command:         "pg",
		App:             "postgres-plugin",
		ResourceEnv:     "FLYNN_POSTGRES",
		ResourceMissing: "No postgres database found. Provision one with `flynn addons:create postgres`",
		Actions: []plugin.CLIAction{{
			Name:   "psql",
			Args:   []string{"psql", "${app.POSTGRES_URL}"},
			Append: "<argument>",
		}},
	}
}

func TestPluginDocoptAllowsColonAndSpaceForm(t *testing.T) {
	spec := &plugin.CLI{
		Command: "pg",
		Doc:     "usage: flynn pg\n       flynn pg:psql [--] [<argument>...]\n       flynn pg:create <database>\n",
		Actions: []plugin.CLIAction{{Name: "psql"}, {Name: "create"}},
	}
	doc := spec.DocoptUsage()
	if i, j := strings.Index(doc, "flynn pg:psql"), strings.Index(doc, "flynn pg psql"); i < 0 || j < 0 || i > j {
		t.Fatalf("colon form must parse and be listed before space fallback:\n%s", doc)
	}
	colon, err := docopt.Parse(doc, []string{"pg:psql", "--", "-c", "SELECT 1"}, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	plugin.FoldColonBools(spec, colon.Bool)
	if got := spec.MatchAction(colon.Bool); got == nil || got.Name != "psql" {
		t.Fatalf("colon argv MatchAction: %#v bools=%#v", got, colon.Bool)
	}
	space, err := docopt.Parse(doc, []string{"pg", "psql", "--", "-c", "SELECT 1"}, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	plugin.FoldColonBools(spec, space.Bool)
	if got := spec.MatchAction(space.Bool); got == nil || got.Name != "psql" {
		t.Fatalf("space argv MatchAction: %#v bools=%#v", got, space.Bool)
	}
}

func TestPluginInterpRedisDialsLeaderDiscoverd(t *testing.T) {
	redisApp := "redis-11111111-2222-3333-4444-555555555555"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		redisApp: {ID: "redis-release"},
	}}
	in, rel, err := pluginInterp(client, redisPluginCLI(), &ct.Release{
		Env: map[string]string{
			"FLYNN_REDIS":    redisApp,
			"REDIS_PASSWORD": "s3cret",
		},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if rel.ID != "redis-release" {
		t.Fatalf("Release=%q", rel.ID)
	}
	args, err := plugin.InterpolateAll(redisPluginCLI().Action("redis-cli").Args, in)
	if err != nil {
		t.Fatal(err)
	}
	wantHost := "leader." + redisApp + ".discoverd"
	if !containsArgPair(args, "-h", wantHost) {
		t.Fatalf("redis-cli args %q must pass -h %s", strings.Join(args, " "), wantHost)
	}
	if strings.Contains(strings.Join(args, " "), " "+redisApp+".discoverd") {
		t.Fatalf("must not dial %s.discoverd: %q", redisApp, args)
	}
	if containsArgPair(args, "-a", "s3cret") {
		t.Fatalf("password must not be on argv: %q", args)
	}
	auth, err := plugin.Interpolate(redisPluginCLI().Action("redis-cli").Env["REDISCLI_AUTH"], in)
	if err != nil || auth != "s3cret" {
		t.Fatalf("REDISCLI_AUTH: %q %v", auth, err)
	}
}

func TestPluginInterpRedisUsesREDISHost(t *testing.T) {
	redisApp := "redis-11111111-2222-3333-4444-555555555555"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		redisApp: {ID: "redis-release"},
	}}
	host := "leader." + redisApp + ".discoverd"
	in, _, err := pluginInterp(client, redisPluginCLI(), &ct.Release{
		Env: map[string]string{
			"FLYNN_REDIS":    redisApp,
			"REDIS_HOST":     host,
			"REDIS_PASSWORD": "s3cret",
		},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	args, err := plugin.InterpolateAll(redisPluginCLI().Action("redis-cli").Args, in)
	if err != nil {
		t.Fatal(err)
	}
	if !containsArgPair(args, "-h", host) {
		t.Fatalf("args %q must pass provisioned REDIS_HOST", strings.Join(args, " "))
	}
}

func TestPluginInterpRequiresResource(t *testing.T) {
	_, _, err := pluginInterp(fakeRedisReleaseClient{}, redisPluginCLI(), &ct.Release{Env: map[string]string{}}, nil, "")
	if err == nil || !strings.Contains(err.Error(), "No redis server found") {
		t.Fatalf("got %v", err)
	}

	_, _, err = pluginInterp(fakeRedisReleaseClient{}, &plugin.CLI{Command: "widget"}, &ct.Release{}, nil, "")
	if err == nil || !strings.Contains(err.Error(), "does not declare a resource") {
		t.Fatalf("got %v", err)
	}

	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{"widget": {ID: "rel"}}}
	in, rel, err := pluginInterp(client, &plugin.CLI{Command: "widget", App: "widget"}, &ct.Release{}, nil, "")
	if err != nil || in.Resource != "widget" || rel.ID != "rel" {
		t.Fatalf("app-named plugin: %+v %v %v", in, rel, err)
	}
}

func TestPluginJobConfigAndIO(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "demo"

	redisApp := "redis-abc"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"demo":   {Env: map[string]string{"FLYNN_REDIS": redisApp, "REDIS_PASSWORD": "s3cret"}},
		redisApp: {ID: "redis-rel", Env: map[string]string{"REDIS_PASSWORD": "appliance"}},
	}}
	spec := redisPluginCLI()
	spec.Actions[0].Env = map[string]string{"PAGER": "less"}
	args := &docopt.Args{
		Bool:   map[string]bool{"redis-cli": true, "--quiet": true},
		String: map[string]string{},
		All:    map[string]interface{}{"<argument>": []string{"PING"}},
	}
	cfg, err := pluginJobConfig(client, spec, spec.Action("redis-cli"), args)
	if err != nil {
		t.Fatal(err)
	}
	// NEW-44: the controller runs it in the resource's release; the CLI
	// names the plugin and the resource instead of reading the release.
	if cfg.App != "demo" || cfg.Release != "" || cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "redis-plugin", Resource: redisApp, Action: "redis-cli"}) || !cfg.DisableLog || !cfg.Exit {
		t.Fatalf("%+v", cfg)
	}
	if cfg.App == redisApp {
		t.Fatal("native redis-cli must run on the user app, not the database appliance")
	}
	// A client tool needs only its datastore, which a user job resolves.
	if cfg.Partition == ct.PartitionTypeSystem {
		t.Fatalf("plugin resource jobs run in the user partition, got %q", cfg.Partition)
	}
	if containsArgPair(cfg.Args, "-a", "s3cret") {
		t.Fatalf("password must not be on argv: %q", cfg.Args)
	}
	if cfg.Env["REDISCLI_AUTH"] != "s3cret" {
		t.Fatalf("REDISCLI_AUTH=%q env=%v", cfg.Env["REDISCLI_AUTH"], cfg.Env)
	}
	if cfg.Args[len(cfg.Args)-1] != "PING" {
		t.Fatalf("append: %q", cfg.Args)
	}
	if cfg.Env["PAGER"] != "less" {
		t.Fatalf("env=%v", cfg.Env)
	}

	empty := fakeRedisReleaseClient{releases: map[string]*ct.Release{"demo": {Env: map[string]string{}}}}
	if _, err = pluginJobConfig(empty, redisPluginCLI(), redisPluginCLI().Action("redis-cli"), args); err == nil {
		t.Fatal("missing resource must fail")
	}

	dump := filepath.Join(t.TempDir(), "db.dump")
	ioArgs := &docopt.Args{
		Bool:   map[string]bool{"--quiet": true},
		String: map[string]string{"--file": dump},
	}
	cfg = &runConfig{}
	cleanup, err := pluginJobIO(cfg, &plugin.CLIAction{StdoutFile: "--file", Quiet: "--quiet", Progress: true}, ioArgs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Stdout.Write([]byte("RDB")); err != nil {
		t.Fatal(err)
	}
	cleanup()
	got, err := os.ReadFile(dump)
	if err != nil || string(got) != "RDB" {
		t.Fatalf("dump file %q %v", got, err)
	}

	restore := filepath.Join(t.TempDir(), "in.dump")
	if err := os.WriteFile(restore, []byte("IN"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = &runConfig{}
	cleanup, err = pluginJobIO(cfg, &plugin.CLIAction{StdinFile: "--file", Quiet: "--quiet"}, &docopt.Args{
		Bool:   map[string]bool{"--quiet": true},
		String: map[string]string{"--file": restore},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(cfg.Stdin)
	cleanup()
	if err != nil || string(body) != "IN" {
		t.Fatalf("restore stdin %q %v", body, err)
	}

	if _, err := pluginJobIO(&runConfig{}, &plugin.CLIAction{StdoutFile: "--file"}, &docopt.Args{
		String: map[string]string{"--file": filepath.Join(t.TempDir(), "missing-dir", "x")},
	}); err == nil {
		t.Fatal("create in missing dir must fail")
	}
}

func TestExecutePluginCLINoMatchingAction(t *testing.T) {
	err := executePluginCLI(nil, redisPluginCLI(), &docopt.Args{Bool: map[string]bool{}}, nil)
	if err == nil || !strings.Contains(err.Error(), "no matching plugin CLI action") {
		t.Fatalf("got %v", err)
	}
}

func TestRunPluginFlynnCommand(t *testing.T) {
	spec := &plugin.CLI{Command: "widget", App: "widget"}
	err := runPluginFlynnCommand(nil, spec, &plugin.CLIAction{Name: "route", Flynn: "not-a-flynn-cmd"}, nil)
	if err == nil || !strings.Contains(err.Error(), "not a built-in CLI command") {
		t.Fatalf("unknown flynn cmd: %v", err)
	}
	err = runPluginFlynnCommand(nil, &plugin.CLI{Command: "widget"}, &plugin.CLIAction{Name: "route", Flynn: "route"}, nil)
	if err == nil || !strings.Contains(err.Error(), "plugin app name") {
		t.Fatalf("missing app: %v", err)
	}
	err = runPluginFlynnCommand(nil, spec, &plugin.CLIAction{Flynn: ""}, nil)
	if err == nil || !strings.Contains(err.Error(), "missing flynn command") {
		t.Fatalf("empty flynn: %v", err)
	}
}

func TestExecutePluginCLIFlynnDelegate(t *testing.T) {
	spec := &plugin.CLI{
		Command: "widget",
		App:     "widget",
		Actions: []plugin.CLIAction{{Name: "route", Flynn: "not-a-flynn-cmd"}},
	}
	err := executePluginCLI(nil, spec, &docopt.Args{Bool: map[string]bool{"route": true}}, []string{"route"})
	if err == nil || !strings.Contains(err.Error(), "not a built-in CLI command") {
		t.Fatalf("got %v", err)
	}
}

func TestPluginJobConfigClusterUsesPluginApp(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = ""

	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"enterprise": {ID: "ent-rel", Env: map[string]string{"ENTERPRISE_URL": "http://enterprise.discoverd"}},
	}}
	spec := &plugin.CLI{
		Command: "enterprise",
		App:     "enterprise",
		Actions: []plugin.CLIAction{{
			Name:    "show",
			Args:    []string{"/bin/enterprise-cli"},
			Cluster: true,
		}},
	}
	cfg, err := pluginJobConfig(client, spec, spec.Action("show"), &docopt.Args{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "enterprise" || cfg.Release != "ent-rel" {
		t.Fatalf("%+v", cfg)
	}

	account := &plugin.CLI{
		Command: "pipeline",
		App:     "pipeline-plugin",
		Actions: []plugin.CLIAction{{
			Name:  "create",
			Args:  []string{"/bin/pipeline-cli"},
			Scope: plugin.CLIScopeAccount,
		}},
	}
	cfg, err = pluginJobConfig(fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"pipeline-plugin": {ID: "pipe-rel"},
	}}, account, account.Action("create"), &docopt.Args{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "pipeline-plugin" || cfg.Release != "pipe-rel" {
		t.Fatalf("account scope must use plugin app: %+v", cfg)
	}
}

func TestCheckPluginActionScope(t *testing.T) {
	oldApp, oldRemote := flagApp, flagRemote
	t.Cleanup(func() { flagApp, flagRemote = oldApp, oldRemote })

	pipe := &plugin.CLI{Command: "pipeline", Actions: []plugin.CLIAction{{Name: "create", Scope: plugin.CLIScopeAccount}}}
	flagApp, flagRemote = "", ""
	if err := checkPluginActionScope(pipe, pipe.Action("create")); err != nil {
		t.Fatal(err)
	}
	flagApp = "shop"
	err := checkPluginActionScope(pipe, pipe.Action("create"))
	if err == nil || !strings.Contains(err.Error(), "pipeline does not use an app") {
		t.Fatalf("account -a: %v", err)
	}
	flagApp, flagRemote = "", "staging"
	err = checkPluginActionScope(pipe, pipe.Action("create"))
	if err == nil || !strings.Contains(err.Error(), "pipeline does not use an app") {
		t.Fatalf("account -r: %v", err)
	}

	ent := &plugin.CLI{Command: "enterprise", Actions: []plugin.CLIAction{{Name: "license", Scope: plugin.CLIScopeCluster}}}
	flagApp, flagRemote = "", ""
	err = checkPluginActionScope(ent, ent.Action("license"))
	if err == nil || !strings.Contains(err.Error(), "flynn-host enterprise license") {
		t.Fatalf("cluster redirect: %v", err)
	}

	redis := redisPluginCLI()
	flagApp = "shop"
	if err := checkPluginActionScope(redis, redis.Action("redis-cli")); err != nil {
		t.Fatal(err)
	}
}

func TestPluginJobConfigErrors(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "demo"
	spec := redisPluginCLI()
	args := &docopt.Args{Bool: map[string]bool{"redis-cli": true}, All: map[string]interface{}{}}

	if _, err := pluginJobConfig(fakeRedisReleaseClient{}, spec, spec.Action("redis-cli"), args); err == nil || !strings.Contains(err.Error(), "No redis server found") {
		t.Fatalf("missing app release: %v", err)
	}

	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"demo":      {Env: map[string]string{"FLYNN_REDIS": "redis-abc"}},
		"redis-abc": {ID: "rel"},
	}}
	bad := spec.Action("redis-cli")
	bad.Env = map[string]string{"X": "${nope}"}
	if _, err := pluginJobConfig(client, spec, bad, args); err == nil {
		t.Fatal("bad interpolate")
	}
}

func TestPluginInterpDefaultMissingAndReleaseError(t *testing.T) {
	spec := &plugin.CLI{Command: "cache", ResourceEnv: "FLYNN_CACHE"}
	_, _, err := pluginInterp(fakeRedisReleaseClient{}, spec, &ct.Release{Env: map[string]string{}}, nil, "")
	if err == nil || !strings.Contains(err.Error(), "flynn addons:create cache") {
		t.Fatalf("default missing: %v", err)
	}

	_, _, err = pluginInterp(fakeRedisReleaseClient{}, &plugin.CLI{Command: "cache", App: "cache"}, nil, nil, "")
	if err == nil || !strings.Contains(err.Error(), "error getting cache release") {
		t.Fatalf("release lookup: %v", err)
	}
}

func TestPluginJobIOStdoutDefaultAndMissingStdin(t *testing.T) {
	cfg := &runConfig{}
	cleanup, err := pluginJobIO(cfg, &plugin.CLIAction{StdoutFile: "--file"}, &docopt.Args{String: map[string]string{"--file": ""}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Stdout == nil {
		t.Fatal("stdout")
	}
	cleanup()

	if _, err := pluginJobIO(&runConfig{}, &plugin.CLIAction{StdinFile: "--file"}, &docopt.Args{
		String: map[string]string{"--file": filepath.Join(t.TempDir(), "missing")},
	}); err == nil {
		t.Fatal("missing stdin file")
	}
}

func TestPluginInterpPasswordNotRescanned(t *testing.T) {
	redisApp := "redis-abc"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		redisApp: {ID: "rel"},
	}}
	in, _, err := pluginInterp(client, redisPluginCLI(), &ct.Release{
		Env: map[string]string{
			"FLYNN_REDIS":    redisApp,
			"REDIS_PASSWORD": "x${resource}y",
		},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := plugin.Interpolate(redisPluginCLI().Action("redis-cli").Env["REDISCLI_AUTH"], in)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "x${resource}y" {
		t.Fatalf("password re-expanded: %q", auth)
	}
}

func TestQuietRedisCLIAuthMovesPasswordOffArgv(t *testing.T) {
	args, env := quietRedisCLIAuth([]string{"redis-cli", "-h", "leader.x.discoverd", "-a", "s3cret", "PING"}, nil)
	if containsArgPair(args, "-a", "s3cret") || strings.Contains(strings.Join(args, " "), "s3cret") {
		t.Fatalf("password still on argv: %q", args)
	}
	if env["REDISCLI_AUTH"] != "s3cret" {
		t.Fatalf("REDISCLI_AUTH=%q", env["REDISCLI_AUTH"])
	}
	args, env = quietRedisCLIAuth([]string{"redis-cli", "--pass=hidden", "PING"}, map[string]string{})
	if strings.Contains(strings.Join(args, " "), "hidden") {
		t.Fatalf(" --pass still on argv: %q", args)
	}
	if env["REDISCLI_AUTH"] != "hidden" {
		t.Fatalf("REDISCLI_AUTH=%q", env["REDISCLI_AUTH"])
	}

	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "demo"
	redisApp := "redis-abc"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"demo":   {Env: map[string]string{"FLYNN_REDIS": redisApp, "REDIS_PASSWORD": "s3cret"}},
		redisApp: {ID: "redis-rel"},
	}}
	spec := redisPluginCLI()
	spec.Actions[0].Args = []string{"redis-cli", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}", "-a", "${app.REDIS_PASSWORD}"}
	spec.Actions[0].Env = nil
	cfg, err := pluginJobConfig(client, spec, spec.Action("redis-cli"), &docopt.Args{
		Bool: map[string]bool{"redis-cli": true},
		All:  map[string]interface{}{"<argument>": []string{"PING"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if containsArgPair(cfg.Args, "-a", "s3cret") {
		t.Fatalf("old catalog -a must be stripped: %q", cfg.Args)
	}
	if cfg.Env["REDISCLI_AUTH"] != "s3cret" {
		t.Fatalf("REDISCLI_AUTH=%q", cfg.Env["REDISCLI_AUTH"])
	}
}

func TestPluginMatchActionPrefersLongestName(t *testing.T) {
	spec := &plugin.CLI{Actions: []plugin.CLIAction{
		{Name: "topics", Args: []string{"list"}},
		{Name: "topics create", Args: []string{"create"}},
		{Name: "consumer-groups create", Args: []string{"cg-create"}},
	}}
	got := spec.MatchAction(map[string]bool{"topics": true, "create": true})
	if got == nil || got.Name != "topics create" {
		t.Fatalf("got %+v", got)
	}
	got = spec.MatchAction(map[string]bool{"consumer-groups": true, "create": true})
	if got == nil || got.Name != "consumer-groups create" {
		t.Fatalf("got %+v", got)
	}
	got = spec.MatchAction(map[string]bool{"topics": true})
	if got == nil || got.Name != "topics" {
		t.Fatalf("got %+v", got)
	}
}

func TestPgDumpUsesAttachedAppWhenAppIsTheResource(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	instance := "postgresql-cedar-55684"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop":            {ID: "shop-rel", Env: map[string]string{"FLYNN_POSTGRES": instance}},
			instance:          {ID: "inst-rel", Env: map[string]string{"FLYNN_POSTGRES": instance}},
			"postgres-plugin": {ID: "plugin-rel", Env: map[string]string{"CONTROLLER_KEY": "plugin-key"}},
		},
		resources: map[string][]*ct.Resource{
			"shop": {{
				Env:      map[string]string{"FLYNN_POSTGRES": instance},
				Apps:     []string{"shop"},
				OwnerApp: "shop",
			}},
		},
		apps: map[string]*ct.App{
			"shop": {ID: "shop", Name: "shop"},
			instance: {
				ID:   instance,
				Name: instance,
				Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"},
			},
		},
		catalog: []*ct.Resource{{
			Env:      map[string]string{"FLYNN_POSTGRES": instance},
			Apps:     []string{instance, "shop"},
			OwnerApp: "shop",
		}},
	}
	spec := &plugin.CLI{
		Command:     "pg",
		App:         "postgres-plugin",
		ResourceEnv: "FLYNN_POSTGRES",
		Actions: []plugin.CLIAction{{
			Name: "dump",
			Args: []string{"/bin/flynn-postgres-api", "task", "dump", "${resource}"},
		}},
	}
	parsed := &docopt.Args{String: map[string]string{"<name>": instance}}
	flagApp = instance
	cfg, err := pluginJobConfig(client, spec, spec.Action("dump"), parsed)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "shop" {
		t.Fatalf("job app %q, want the attached user app", cfg.App)
	}
	if got := strings.Join(cfg.Args, " "); got != "/bin/flynn-postgres-api task dump "+instance {
		t.Fatalf("dump args %q", got)
	}

	flagApp = "shop"
	cfg, err = pluginJobConfig(client, spec, spec.Action("dump"), parsed)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "shop" {
		t.Fatalf("explicit user app %q", cfg.App)
	}

	flagApp = ""
	cfg, err = pluginJobConfig(client, spec, spec.Action("dump"), parsed)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "shop" {
		t.Fatalf("resource name without -a ran on %q", cfg.App)
	}
}

func TestPgBackupCommandsKeepTheResourceName(t *testing.T) {
	usage := `usage: flynn pg:dump [<resource>]
       flynn pg dump [<resource>]
       flynn pg:backups [<resource>]
       flynn pg backups [<resource>]
       flynn pg:restore [<timestamp>]
       flynn pg restore [<timestamp>]
`
	parse := func(args []string) (string, *docopt.Args) {
		t.Helper()
		name, rest := peelResourceName("pg", args)
		argv := append([]string{"pg"}, rest...)
		parsed, err := docopt.Parse(usage, argv, true, "", false)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if name != "" {
			if parsed.String == nil {
				parsed.String = map[string]string{}
			}
			parsed.String["<name>"] = name
		}
		return resourceNameArg(parsed), parsed
	}
	if got, _ := parse([]string{"dump", "postgresql-reef-55266"}); got != "postgresql-reef-55266" {
		t.Fatalf("dump name %q", got)
	}
	if got, _ := parse([]string{"backups", "postgresql-reef-55266"}); got != "postgresql-reef-55266" {
		t.Fatalf("backups name %q", got)
	}
	got, parsed := parse([]string{"restore", "postgresql-reef-55266", "20261111T160405Z"})
	if got != "postgresql-reef-55266" || parsed.String["<timestamp>"] != "20261111T160405Z" {
		t.Fatalf("restore name %q timestamp %#v", got, parsed.String)
	}
	got, parsed = parse([]string{"restore", "20261111T160405Z"})
	if got != "" || parsed.String["<timestamp>"] != "20261111T160405Z" {
		t.Fatalf("timestamp-only restore name %q timestamp %#v", got, parsed.String)
	}
}

func TestPgRestoreAppendsOnlyTheTimestamp(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	instance := "postgresql-reef-55266"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop":            {Env: map[string]string{"FLYNN_POSTGRES": instance}},
			instance:          {ID: "inst-rel", Env: map[string]string{"FLYNN_POSTGRES": instance}},
			"postgres-plugin": {ID: "plugin-rel"},
		},
		resources: map[string][]*ct.Resource{
			"shop": {{Env: map[string]string{"FLYNN_POSTGRES": instance}}},
		},
	}
	spec := &plugin.CLI{
		Command:     "pg",
		App:         "postgres-plugin",
		ResourceEnv: "FLYNN_POSTGRES",
		Actions: []plugin.CLIAction{{
			Name:   "restore",
			Args:   []string{"/bin/flynn-postgres-api", "task", "restore", "${resource}"},
			Append: "<timestamp>",
		}},
	}
	usage := `usage: flynn pg:restore [<timestamp>]
       flynn pg restore [<timestamp>]
`
	name, _ := peelResourceName("pg", []string{"restore", instance, "20261111T160405Z"})
	parsed, err := docopt.Parse(usage, []string{"pg", "restore", "20261111T160405Z"}, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.String == nil {
		parsed.String = map[string]string{}
	}
	parsed.String["<name>"] = name
	cfg, err := pluginJobConfig(client, spec, spec.Action("restore"), parsed)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(cfg.Args, " ")
	want := "/bin/flynn-postgres-api task restore " + instance + " 20261111T160405Z"
	if got != want {
		t.Fatalf("restore args %q", got)
	}
}

func TestPeelResourceNameLeavesConsoleArgs(t *testing.T) {
	name, rest := peelResourceName("redis", []string{"redis-cli", "PING"})
	if name != "" || len(rest) != 2 || rest[1] != "PING" {
		t.Fatalf("PING must stay an argument, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("pg", []string{"psql", "pg-harbor-kxmnpq", "--", "-c", "SELECT 1"})
	if name != "pg-harbor-kxmnpq" || strings.Join(rest, " ") != "psql -- -c SELECT 1" {
		t.Fatalf("name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("pg", []string{"psql", "postgresql-concave-48291", "--", "-c", "SELECT 1"})
	if name != "postgresql-concave-48291" || strings.Join(rest, " ") != "psql -- -c SELECT 1" {
		t.Fatalf("postgresql name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"redis-cli", "redis-harbor-48291", "--", "PING"})
	if name != "redis-harbor-48291" || strings.Join(rest, " ") != "redis-cli -- PING" {
		t.Fatalf("redis digit name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("mysql", []string{"mysql", "mysql-inlet-48291", "--", "-e", "SELECT 1"})
	if name != "mysql-inlet-48291" || strings.Join(rest, " ") != "mysql -- -e SELECT 1" {
		t.Fatalf("mysql digit name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"redis-cli", "redis-kelp-20218"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "redis-cli" {
		t.Fatalf("redis:cli NAME without --: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"redis-cli", "redis-kelp-20218", "PING"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "redis-cli PING" {
		t.Fatalf("redis:cli NAME PING: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"redis-cli", "redis-harbor-abcdef", "--", "PING"})
	if name != "redis-harbor-abcdef" || strings.Join(rest, " ") != "redis-cli -- PING" {
		t.Fatalf("redis letter name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"info", "redis-kelp-20218"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "info" {
		t.Fatalf("redis:info NAME: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"dump", "redis-kelp-20218", "-q", "-f", "db.dump"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "dump -q -f db.dump" {
		t.Fatalf("redis:dump NAME: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"restore", "redis-lagoon-59415", "-q", "-f", "db.dump"})
	if name != "redis-lagoon-59415" || strings.Join(rest, " ") != "restore -q -f db.dump" {
		t.Fatalf("redis:restore NAME: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"follow", "redis-kelp-20218"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "follow" {
		t.Fatalf("redis:follow NAME: name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("pg", []string{"psql", "--", "pg-harbor-kxmnpq"})
	if name != "" {
		t.Fatalf("tokens after -- are arguments: %q", name)
	}
	name, rest = peelResourceName("pg", []string{"wait", "pg-timber-bdwoby"})
	if name != "" || strings.Join(rest, " ") != "wait pg-timber-bdwoby" {
		t.Fatalf("pg wait must keep <resource>, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"wait", "redis-kelp-20218"})
	if name != "" || strings.Join(rest, " ") != "wait redis-kelp-20218" {
		t.Fatalf("redis wait must keep <resource>, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("pg", []string{"promote", "pg-timber-bdwoby"})
	if name != "" || rest[1] != "pg-timber-bdwoby" {
		t.Fatalf("pg promote must keep <follower>, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"promote", "redis-lagoon-59415"})
	if name != "" || rest[1] != "redis-lagoon-59415" {
		t.Fatalf("redis promote must keep <follower>, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("pg", []string{"unfollow", "pg-timber-bdwoby"})
	if name != "" || rest[1] != "pg-timber-bdwoby" {
		t.Fatalf("pg unfollow must keep <follower>, got name %q rest %#v", name, rest)
	}
	name, rest = peelResourceName("redis", []string{"unfollow", "redis-lagoon-59415"})
	if name != "" || rest[1] != "redis-lagoon-59415" {
		t.Fatalf("redis unfollow must keep <follower>, got name %q rest %#v", name, rest)
	}
}

func TestRedisCLINamedArgSelectsInstance(t *testing.T) {
	spec := redisPluginCLI()
	spec.Doc = "usage: flynn redis redis-cli [--] [<argument>...]\n       flynn redis info\n       flynn redis wait <resource>\n       flynn redis dump [-q] [-f <file>]\n"
	resourceName, args := peelResourceName("redis", []string{"redis-cli", "redis-kelp-20218", "PING"})
	if resourceName != "redis-kelp-20218" {
		t.Fatalf("peel %q rest %#v", resourceName, args)
	}
	argv := append([]string{"redis"}, args...)
	parsed, err := docopt.Parse(spec.DocoptUsage(), argv, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	plugin.FoldColonBools(spec, parsed.Bool)
	if parsed.String == nil {
		parsed.String = map[string]string{}
	}
	parsed.String["<name>"] = resourceName
	if resourceNameArg(parsed) != "redis-kelp-20218" {
		t.Fatalf("resourceNameArg %q", resourceNameArg(parsed))
	}
	got := cliutil.List(parsed, "<argument>")
	if len(got) != 1 || got[0] != "PING" {
		t.Fatalf("redis-cli arguments %#v", got)
	}
	if act := spec.MatchAction(parsed.Bool); act == nil || act.Name != "redis-cli" {
		t.Fatalf("MatchAction %#v bools=%#v", act, parsed.Bool)
	}

	parsed, err = docopt.Parse(spec.DocoptUsage(), []string{"redis", "redis-cli", "redis-kelp-20218", "PING"}, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if takePluginInstanceArg("redis", parsed) != "redis-kelp-20218" {
		t.Fatalf("takePluginInstanceArg missed digit name")
	}
	got = cliutil.List(parsed, "<argument>")
	if len(got) != 1 || got[0] != "PING" {
		t.Fatalf("must strip instance from redis-cli args, got %#v", got)
	}

	waitArgs, err := docopt.Parse(spec.DocoptUsage(), []string{"redis", "wait", "redis-kelp-20218"}, true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	plugin.FoldColonBools(spec, waitArgs.Bool)
	if resourceNameArg(waitArgs) != "redis-kelp-20218" {
		t.Fatalf("redis:wait <resource> %q", resourceNameArg(waitArgs))
	}
}

func TestPluginInterpRedisRequiresNameWhenMultiple(t *testing.T) {
	primary := "redis-kelp-20218"
	follower := "redis-lagoon-59415"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		primary:  {ID: "primary-rel", Env: map[string]string{"REDIS_URL": "rediss://:pw@leader." + primary + ".discoverd:6379", "REDIS_PASSWORD": "pw"}},
		follower: {ID: "follower-rel", Env: map[string]string{"REDIS_URL": "rediss://:pw@leader." + follower + ".discoverd:6379", "REDIS_PASSWORD": "pw"}},
	}}
	env := &ct.Release{Env: map[string]string{
		"FLYNN_REDIS":          primary,
		"REDIS_URL":            "rediss://:pw@leader." + primary + ".discoverd:6379",
		"FLYNN_REDIS_TEAL_URL": "rediss://:pw@leader." + follower + ".discoverd:6379",
	}}
	resources := []*ct.Resource{
		{Env: map[string]string{"FLYNN_REDIS": primary, "REDIS_URL": env.Env["REDIS_URL"], "REDIS_PASSWORD": "pw"}},
		{Env: map[string]string{"FLYNN_REDIS": follower, "REDIS_URL": env.Env["FLYNN_REDIS_TEAL_URL"], "REDIS_PASSWORD": "pw"}},
	}
	_, _, err := pluginInterp(client, redisPluginCLI(), env, resources, "")
	if err == nil || !strings.Contains(err.Error(), "multiple redis resources") || !strings.Contains(err.Error(), primary) || !strings.Contains(err.Error(), follower) {
		t.Fatalf("multiple: %v", err)
	}

	in, rel, err := pluginInterp(client, redisPluginCLI(), env, resources, primary)
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != primary || rel.ID != "primary-rel" {
		t.Fatalf("named primary %q %v", in.Resource, rel)
	}
	if !strings.Contains(in.App["REDIS_URL"], primary) {
		t.Fatalf("primary url %q", in.App["REDIS_URL"])
	}

	in, rel, err = pluginInterp(client, redisPluginCLI(), env, resources, follower)
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != follower || rel.ID != "follower-rel" {
		t.Fatalf("named follower %q %v", in.Resource, rel)
	}
	if !strings.Contains(in.App["REDIS_URL"], follower) {
		t.Fatalf("follower url %q", in.App["REDIS_URL"])
	}
}

func TestResourceNameArgUsesResourceAndFollower(t *testing.T) {
	if got := resourceNameArg(&docopt.Args{String: map[string]string{"<resource>": "pg-timber-bdwoby"}}); got != "pg-timber-bdwoby" {
		t.Fatalf("resource %q", got)
	}
	if got := resourceNameArg(&docopt.Args{String: map[string]string{"<follower>": "pg-willow-abcdef"}}); got != "pg-willow-abcdef" {
		t.Fatalf("follower %q", got)
	}
}

func TestPluginInterpNamedResource(t *testing.T) {
	named := "pg-harbor-kxmnpq"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		named: {ID: "pg-rel", Env: map[string]string{
			"POSTGRES_URL":      "postgres://app:pw@leader." + named + ".discoverd:5432/db?sslmode=require",
			"POSTGRES_PASSWORD": "pw",
		}},
	}}
	in, rel, err := pluginInterp(client, &plugin.CLI{Command: "pg", ResourceEnv: "FLYNN_POSTGRES"}, &ct.Release{
		Env: map[string]string{
			"FLYNN_POSTGRES": "pg-other-aaaaaa",
			"POSTGRES_URL":   "postgres://wrong",
		},
	}, nil, "harbor-kxmnpq")
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != named || rel.ID != "pg-rel" {
		t.Fatalf("resource %q release %v", in.Resource, rel)
	}
	if in.App["POSTGRES_URL"] != client.releases[named].Env["POSTGRES_URL"] {
		t.Fatalf("named URL: %q", in.App["POSTGRES_URL"])
	}
	args, err := plugin.InterpolateAll([]string{"psql", "${app.POSTGRES_URL}"}, in)
	if err != nil {
		t.Fatal(err)
	}
	if args[1] != in.App["POSTGRES_URL"] {
		t.Fatalf("psql %q", args)
	}
}

func TestPluginInterpUsesControllerResourceWithoutAppRelease(t *testing.T) {
	leader := "pg-prairie-uctdxy"
	url := "postgres://app:pw@leader." + leader + ".discoverd:5432/db?sslmode=require"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"postgres-plugin": {ID: "plugin-rel"},
		},
	}
	in, rel, err := pluginInterp(client, pgPluginCLI(), nil, []*ct.Resource{{
		Env: map[string]string{"FLYNN_POSTGRES": leader, "POSTGRES_URL": url},
	}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != leader || rel.ID != "plugin-rel" {
		t.Fatalf("resource %q release %v", in.Resource, rel)
	}
	if in.App["POSTGRES_URL"] != url {
		t.Fatalf("url %q", in.App["POSTGRES_URL"])
	}
}

func TestPluginInterpRequiresNameWhenMultiple(t *testing.T) {
	primary := "pg-prairie-uctdxy"
	follower := "pg-juniper-iipvbw"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"postgres-plugin": {ID: "plugin-rel"},
		primary:           {ID: "primary-rel", Env: map[string]string{"POSTGRES_URL": "postgres://p@leader." + primary + ".discoverd:5432/db"}},
		follower:          {ID: "follower-rel", Env: map[string]string{"POSTGRES_URL": "postgres://f@leader." + follower + ".discoverd:5432/db"}},
	}}
	env := &ct.Release{Env: map[string]string{
		"FLYNN_POSTGRES":                 primary,
		"POSTGRES_URL":                   "postgres://p@leader." + primary + ".discoverd:5432/db",
		"PG_JUNIPER_IIPVBW_DATABASE_URL": "postgres://f@leader." + follower + ".discoverd:5432/db",
	}}
	_, _, err := pluginInterp(client, pgPluginCLI(), env, nil, "")
	if err == nil || !strings.Contains(err.Error(), "multiple pg resources") || !strings.Contains(err.Error(), primary) || !strings.Contains(err.Error(), follower) {
		t.Fatalf("multiple: %v", err)
	}

	in, rel, err := pluginInterp(client, pgPluginCLI(), env, nil, follower)
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != follower || rel.ID != "follower-rel" {
		t.Fatalf("named follower %q %v", in.Resource, rel)
	}
	if !strings.Contains(in.App["POSTGRES_URL"], follower) {
		t.Fatalf("follower url %q", in.App["POSTGRES_URL"])
	}
}

func TestPluginInterpNamedEnvWithoutInstanceApp(t *testing.T) {
	primary := "pg-prairie-uctdxy"
	follower := "pg-juniper-iipvbw"
	followerURL := "postgres://f:pw@leader." + follower + ".discoverd:5432/db?sslmode=require"
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"postgres-plugin": {ID: "plugin-rel"},
	}}
	in, rel, err := pluginInterp(client, pgPluginCLI(), &ct.Release{Env: map[string]string{
		"FLYNN_POSTGRES":                 primary,
		"POSTGRES_URL":                   "postgres://p@leader." + primary + ".discoverd:5432/db",
		"PG_JUNIPER_IIPVBW_DATABASE_URL": followerURL,
	}}, nil, follower)
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != follower || rel.ID != "plugin-rel" {
		t.Fatalf("resource %q release %v", in.Resource, rel)
	}
	if in.App["POSTGRES_URL"] != followerURL {
		t.Fatalf("url %q", in.App["POSTGRES_URL"])
	}
}

func TestOwnedMaintenanceStaysOnAttachedResources(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"

	primary := "postgresql-harbor-12345"
	other := "postgresql-other-99999"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop":            {Env: map[string]string{"FLYNN_POSTGRES": primary}},
			"postgres-plugin": {ID: "plugin-rel", Env: map[string]string{"CONTROLLER_KEY": "plugin-key", "DATABASE_URL": "plugin-db"}},
		},
		resources: map[string][]*ct.Resource{
			"shop": {
				{Env: map[string]string{"FLYNN_POSTGRES": primary}},
				{Env: map[string]string{"FLYNN_POSTGRES": "postgresql-meadow-10001"}},
			},
		},
	}
	spec := &plugin.CLI{
		Command:         "pg",
		App:             "postgres-plugin",
		ResourceEnv:     "FLYNN_POSTGRES",
		ResourceMissing: "missing",
		JobToken:        true,
		Actions: []plugin.CLIAction{{
			Name:  "maintenance",
			Args:  []string{"/bin/flynn-postgres-api", "task", "maintenance"},
			Owned: true,
			Scope: plugin.CLIScopeApp,
		}},
	}
	action := spec.MatchScopedAction(map[string]bool{"maintenance": true}, plugin.CLIScopeApp, plugin.CLIScopeAccount)
	cfg, err := pluginJobConfig(client, spec, action, &docopt.Args{Bool: map[string]bool{}, String: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "multiple pg resources") || !strings.Contains(err.Error(), "--all") {
		t.Fatalf("multiple: %v", err)
	}
	cfg, err = pluginJobConfig(client, spec, action, &docopt.Args{Bool: map[string]bool{"--all": true}})
	if err != nil {
		t.Fatal(err)
	}
	// NEW-11/DATA-69: the plugin app is a datastore app, so a job on it is
	// refused by the CLI and the controller. The task runs on the user app
	// in the plugin's current image and carries only the plugin API key.
	// NEW-44: the controller runs it in the plugin's image with a job token.
	if cfg.App != "shop" || cfg.Release != "" || cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "postgres-plugin", API: true}) {
		t.Fatalf("job must run on the user app in the plugin image: %+v", cfg)
	}
	if err := errIfDatastoreApp(&ct.App{Name: cfg.App}); err != nil {
		t.Fatalf("owned job app refused: %v", err)
	}
	if _, ok := cfg.Env["CONTROLLER_KEY"]; ok {
		t.Fatalf("owned job must not carry the plugin key, env %v", cfg.Env)
	}
	if _, leaked := cfg.Env["DATABASE_URL"]; leaked || cfg.ReleaseEnv {
		t.Fatalf("owned job must not get the plugin release env: %+v", cfg)
	}
	if got := cfg.Args[len(cfg.Args)-1]; got != primary+","+"postgresql-meadow-10001" && got != "postgresql-meadow-10001,"+primary {
		t.Fatalf("owned list %q args %q", got, cfg.Args)
	}
	_, err = pluginJobConfig(client, spec, action, &docopt.Args{String: map[string]string{"<instances>": other}})
	if err == nil || !strings.Contains(err.Error(), "not attached") {
		t.Fatalf("foreign: %v", err)
	}
	cfg, err = pluginJobConfig(client, spec, action, &docopt.Args{String: map[string]string{"<name>": primary}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Args[len(cfg.Args)-1] != primary {
		t.Fatalf("named %q", cfg.Args)
	}
}

func TestPluginJobConfigNoTenantReleaseNamesTheResource(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "demo"

	leader := "pg-prairie-uctdxy"
	url := "postgres://app:pw@leader." + leader + ".discoverd:5432/db?sslmode=require"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"postgres-plugin": {ID: "plugin-rel"},
		},
		resources: map[string][]*ct.Resource{
			"demo": {{Env: map[string]string{"FLYNN_POSTGRES": leader, "POSTGRES_URL": url, "PGHOST": "leader." + leader + ".discoverd"}}},
		},
	}
	spec := pgPluginCLI()
	cfg, err := pluginJobConfig(client, spec, spec.Action("psql"), &docopt.Args{
		Bool: map[string]bool{"psql": true},
		All:  map[string]interface{}{"<argument>": []string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "demo" || cfg.Release != "" || cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "postgres-plugin", Resource: leader, Action: "psql"}) {
		t.Fatalf("%+v", cfg)
	}
	// The URL is on argv without its password, which is in PGPASSWORD (NEW-67).
	if got := strings.Join(cfg.Args, " "); !strings.Contains(got, strings.Replace(url, "app:pw@", "app@", 1)) || strings.Contains(got, ":pw@") {
		t.Fatalf("psql args %q", cfg.Args)
	}
	if cfg.Env["PGPASSWORD"] != "pw" {
		t.Fatalf("PGPASSWORD %q", cfg.Env["PGPASSWORD"])
	}
	if cfg.Env["PGHOST"] != "leader."+leader+".discoverd" {
		t.Fatalf("pghost %q", cfg.Env["PGHOST"])
	}
}

func TestApplyNamedResourcePrefersMysqlAppPassword(t *testing.T) {
	app := map[string]string{
		"MYSQL_HOST": "leader.mysql-orchid-aaaaaa.discoverd",
		"MYSQL_USER": "app_leader",
		"MYSQL_PWD":  "apppw_leader",
	}
	applyNamedResource(app, "mysql-fjord-bbbbbb", map[string]string{
		"MYSQL_USER":         "app_leader",
		"MYSQL_PWD":          "supw_secret",
		"MYSQL_APP_PASSWORD": "apppw_leader",
	})
	if app["MYSQL_PWD"] != "apppw_leader" {
		t.Fatalf("MYSQL_PWD=%q, want the app user not the superuser", app["MYSQL_PWD"])
	}
	if app["MYSQL_HOST"] != "leader.mysql-fjord-bbbbbb.discoverd" {
		t.Fatalf("MYSQL_HOST=%q", app["MYSQL_HOST"])
	}
}

func TestApplyNamedResourcePrefersMongoAppPassword(t *testing.T) {
	app := map[string]string{
		"MONGO_HOST": "leader.mongodb-orchid-aaaaaa.discoverd",
		"MONGO_USER": "app_leader",
		"MONGO_PWD":  "apppw_leader",
	}
	applyNamedResource(app, "mongodb-fjord-bbbbbb", map[string]string{
		"MONGO_USER":         "app_leader",
		"MONGO_PWD":          "supw_secret",
		"MONGO_APP_PASSWORD": "apppw_leader",
	})
	if app["MONGO_PWD"] != "apppw_leader" {
		t.Fatalf("MONGO_PWD=%q, want the app user not the superuser", app["MONGO_PWD"])
	}
}

func TestApplyNamedResourceClickhouseUsesFollowerAdmin(t *testing.T) {
	app := map[string]string{
		"CLICKHOUSE_HOST":               "leader.clickhouse-quartz-aaaaaa.discoverd",
		"CLICKHOUSE_USER":               "u_clickhouse-quartz-aaaaaa",
		"CLICKHOUSE_PASSWORD":           "tenant-leader",
		"FLYNN_CLICKHOUSE_TRUSTED_CERT": "leader-ca",
		"CLICKHOUSE_URL":                "clickhouses://u_leader@leader.clickhouse-quartz-aaaaaa.discoverd:9440",
	}
	applyNamedResource(app, "clickhouse-willow-bbbbbb", map[string]string{
		"CLICKHOUSE_PASSWORD":           "admin-follower",
		"FLYNN_CLICKHOUSE_TRUSTED_CERT": "follower-ca",
		"FLYNN_CLICKHOUSE":              "clickhouse-willow-bbbbbb",
	})
	if app["CLICKHOUSE_HOST"] != "leader.clickhouse-willow-bbbbbb.discoverd" {
		t.Fatalf("host %q", app["CLICKHOUSE_HOST"])
	}
	if app["CLICKHOUSE_USER"] != "" {
		t.Fatalf("user %q, want default interpolation", app["CLICKHOUSE_USER"])
	}
	if app["CLICKHOUSE_PASSWORD"] != "admin-follower" {
		t.Fatalf("password %q", app["CLICKHOUSE_PASSWORD"])
	}
	if app["FLYNN_CLICKHOUSE_TRUSTED_CERT"] != "follower-ca" {
		t.Fatalf("tls ca %q", app["FLYNN_CLICKHOUSE_TRUSTED_CERT"])
	}
}

// Each instance has its own CA, so the one of the app's own add-on is wrong for
// another. Without any the command says what is missing.
func TestApplyNamedResourceDropsTheCAOfTheAttachment(t *testing.T) {
	for _, name := range []string{"REDIS", "MYSQL", "MONGODB", "MONGO", "CLICKHOUSE", "KAFKA"} {
		for _, prefix := range []string{"FLYNN_", ""} {
			key := prefix + name + "_TRUSTED_CERT"
			app := map[string]string{key: "leader-ca"}
			applyNamedResource(app, "x-willow-bbbbbb", map[string]string{"OTHER": "v"})
			if app[key] != "" {
				t.Errorf("%s=%s", key, app[key])
			}
		}
	}
	app := map[string]string{"FLYNN_MONGODB_TRUSTED_CERT": "leader-ca"}
	applyNamedResource(app, "mongodb-willow-bbbbbb", map[string]string{"FLYNN_MONGODB_TRUSTED_CERT": "follower-ca"})
	if app["FLYNN_MONGODB_TRUSTED_CERT"] != "follower-ca" {
		t.Errorf("the CA of the instance: %q", app["FLYNN_MONGODB_TRUSTED_CERT"])
	}
}

func TestApplyNamedResourceKafkaUsesFollowerBootstrap(t *testing.T) {
	app := map[string]string{
		"FLYNN_KAFKA_BOOTSTRAP_SERVERS": "leader.kafka-quartz-aaaaaa.discoverd:9092",
		"FLYNN_KAFKA_TRUSTED_CERT":      "leader-ca",
		"FLYNN_KAFKA_SASL_USERNAME":     "u-leader",
		"FLYNN_KAFKA_SASL_PASSWORD":     "leader-pw",
	}
	applyNamedResource(app, "kafka-willow-bbbbbb", map[string]string{
		"KAFKA_SUPERUSER_PASSWORD":    "super-secret",
		"FLYNN_KAFKA_TRUSTED_CERT":    "follower-ca",
		"FLYNN_KAFKA_CLIENT_CERT":     "follower-cert",
		"FLYNN_KAFKA_CLIENT_CERT_KEY": "follower-key",
	})
	if app["FLYNN_KAFKA_BOOTSTRAP_SERVERS"] != "leader.kafka-willow-bbbbbb.discoverd:9092" {
		t.Fatalf("bootstrap %q", app["FLYNN_KAFKA_BOOTSTRAP_SERVERS"])
	}
	if app["FLYNN_KAFKA_TRUSTED_CERT"] != "follower-ca" {
		t.Fatalf("tls ca %q", app["FLYNN_KAFKA_TRUSTED_CERT"])
	}
	if app["FLYNN_KAFKA_SASL_USERNAME"] != "flynn-admin" || app["FLYNN_KAFKA_SASL_PASSWORD"] != "super-secret" {
		t.Fatalf("sasl user=%q pass=%q", app["FLYNN_KAFKA_SASL_USERNAME"], app["FLYNN_KAFKA_SASL_PASSWORD"])
	}
}

func TestPluginInterpClusterCreateNameIsNotResource(t *testing.T) {
	client := fakeRedisReleaseClient{releases: map[string]*ct.Release{
		"pipeline": {ID: "pipeline-release"},
	}}
	in, rel, err := pluginInterp(client, &plugin.CLI{Command: "pipeline", App: "pipeline"}, &ct.Release{
		Env: map[string]string{"DATABASE_URL": "postgres://leader.postgres.discoverd/db"},
	}, nil, "smoke-pipe")
	if err != nil {
		t.Fatal(err)
	}
	if in.Resource != "pipeline" || rel.ID != "pipeline-release" {
		t.Fatalf("pipeline:create <name> must use the plugin app, got resource %q release %v", in.Resource, rel)
	}
}

func TestCompactPluginArgsDropsEmptyURL(t *testing.T) {
	got := compactPluginArgs([]string{"psql", "", "-tAc", "SELECT 1"})
	if strings.Join(got, " ") != "psql -tAc SELECT 1" {
		t.Fatalf("%q", got)
	}
}

func TestCopyAppPGEnvFillsPlatformConsole(t *testing.T) {
	env := map[string]string{"PAGER": "less"}
	copyAppPGEnv(env, map[string]string{
		"PGHOST":     "leader.postgres.discoverd",
		"PGUSER":     "blob",
		"PGPASSWORD": "pw",
		"PGDATABASE": "blobdb",
		"PGSSLMODE":  "require",
	})
	if env["PGHOST"] != "leader.postgres.discoverd" || env["PGDATABASE"] != "blobdb" || env["PAGER"] != "less" {
		t.Fatalf("%v", env)
	}
}

func TestPluginWantsResourceList(t *testing.T) {
	redis := redisPluginCLI()
	if !pluginWantsResourceList(redis, nil) || !pluginWantsResourceList(redis, []string{"list"}) {
		t.Fatal("redis bare and :list must list resources")
	}
	if pluginWantsResourceList(redis, []string{"redis-cli"}) {
		t.Fatal("redis-cli is not list")
	}
	sched := &plugin.CLI{Command: "scheduler", ResourceEnv: "", Actions: []plugin.CLIAction{{Name: "list"}}}
	if pluginWantsResourceList(sched, nil) {
		t.Fatal("scheduler has a list action")
	}
	if got := pluginDefaultArgs(sched, nil); len(got) != 1 || got[0] != "list" {
		t.Fatalf("inject list %q", got)
	}
}

func containsArgPair(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestEnvForNamedInstanceFindsColorKeys(t *testing.T) {
	env := map[string]string{
		"FLYNN_POSTGRESQL_SAGE_URL": "postgres://u:p@leader.postgresql-glen-33110.discoverd/db",
		"FLYNN_MYSQL_AMBER_URL":     "mysql://u:p@leader.mysql-valley-77924.discoverd:3306/db",
		"FLYNN_MONGODB_WHEAT_URL":   "mongodb://u:p@leader.mongodb-lake-18489.discoverd/?tls=true",
		"FLYNN_CLICKHOUSE_JADE_URL": "clickhouse://u:p@leader.clickhouse-hill-41027.discoverd:9440/db",
		"FLYNN_KAFKA_OLIVE_URL":     "kafka://u:p@leader.kafka-reef-55210.discoverd:9092",
		"FLYNN_REDIS_IVORY_URL":     "redis://u:p@leader.redis-wood-22001.discoverd:6379",
	}
	aliases := map[string]string{
		"postgresql-glen-33110": "POSTGRES_URL",
		"redis-wood-22001":      "REDIS_URL",
		"mysql-valley-77924":    "MYSQL_URL",
		"mongodb-lake-18489":    "MONGO_URL",
		"clickhouse-hill-41027": "CLICKHOUSE_URL",
		"kafka-reef-55210":      "KAFKA_URL",
	}
	for name, alias := range aliases {
		out := envForNamedInstance(env, name)
		if !strings.Contains(out["DATABASE_URL"], name) {
			t.Fatalf("%s: DATABASE_URL = %q", name, out["DATABASE_URL"])
		}
		if !strings.Contains(out[alias], name) {
			t.Fatalf("%s: %s = %q", name, alias, out[alias])
		}
	}
	// A color key belonging to another instance must not be picked.
	if out := envForNamedInstance(env, "mysql-unknown-00000"); out["DATABASE_URL"] != "" {
		t.Fatalf("wrong instance picked: %#v", out)
	}
	// The older instance-named key still resolves.
	legacy := map[string]string{
		"MYSQL_VALLEY_77924_DATABASE_URL": "mysql://u:p@leader.mysql-valley-77924.discoverd:3306/db",
	}
	if out := envForNamedInstance(legacy, "mysql-valley-77924"); !strings.Contains(out["DATABASE_URL"], "mysql-valley-77924") {
		t.Fatalf("legacy key not honored: %#v", out)
	}
}

func TestPluginAPITaskGetsAJobTokenNotTheControllerKey(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"

	instance := "postgresql-rock-59699"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop": {Env: map[string]string{"FLYNN_POSTGRES": instance}},
			instance: {ID: "inst-rel", Env: map[string]string{
				"PGHOST": "leader." + instance + ".discoverd",
			}},
			"postgres-plugin": {ID: "plugin-rel", Env: map[string]string{
				"CONTROLLER_KEY": "cluster-secret",
			}},
		},
		resources: map[string][]*ct.Resource{
			"shop": {{Env: map[string]string{"FLYNN_POSTGRES": instance}}},
		},
	}
	spec := &plugin.CLI{
		Command:         "pg",
		App:             "postgres-plugin",
		ResourceEnv:     "FLYNN_POSTGRES",
		ResourceMissing: "missing",
		JobToken:        true,
		Actions: []plugin.CLIAction{
			{
				Name: "wait",
				Args: []string{"/bin/flynn-postgres-api", "task", "wait", "${resource}"},
			},
			{
				Name: "psql",
				Args: []string{"psql", "${app.POSTGRES_URL}"},
			},
		},
	}
	cfg, err := pluginJobConfig(client, spec, spec.Action("wait"), &docopt.Args{
		Bool:   map[string]bool{"wait": true},
		String: map[string]string{"<resource>": instance},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "shop" {
		t.Fatalf("task must stay on the user app, got %s", cfg.App)
	}
	// NEW-44: the controller mints a token for the job; no key is copied.
	if _, ok := cfg.Env["CONTROLLER_KEY"]; ok {
		t.Fatalf("controller key copied: %#v", cfg.Env)
	}
	if cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "postgres-plugin", API: true}) || cfg.Release != "" {
		t.Fatalf("task config %+v", cfg)
	}
	if _, ok := cfg.Env["PGHOST"]; ok {
		t.Fatal("instance env must not be copied into an API task")
	}

	psql, err := pluginJobConfig(client, spec, spec.Action("psql"), &docopt.Args{
		Bool: map[string]bool{"psql": true},
		All:  map[string]interface{}{"<argument>": []string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := psql.Env["CONTROLLER_KEY"]; ok {
		t.Fatal("psql must not receive the controller key")
	}
}

// DATA-03: pg:promote <follower> --force reaches the plugin task; without
// the flag nothing extra is appended.
func TestPluginPromoteForwardsForce(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	instance := "postgresql-reef-55266"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop":            {Env: map[string]string{"FLYNN_POSTGRES": instance}},
			instance:          {ID: "inst-rel", Env: map[string]string{"FLYNN_POSTGRES": instance}},
			"postgres-plugin": {ID: "plugin-rel"},
		},
		resources: map[string][]*ct.Resource{
			"shop": {{Env: map[string]string{"FLYNN_POSTGRES": instance}}},
		},
	}
	spec := &plugin.CLI{
		Command:     "pg",
		App:         "postgres-plugin",
		ResourceEnv: "FLYNN_POSTGRES",
		Actions: []plugin.CLIAction{{
			Name: "promote",
			Args: []string{"/bin/flynn-postgres-api", "task", "promote", "${resource}"},
		}},
	}
	usage := `usage: flynn pg:promote [--force] <follower>
       flynn pg promote [--force] <follower>
`
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"pg", "promote", instance}, "/bin/flynn-postgres-api task promote " + instance},
		{[]string{"pg", "promote", instance, "--force"}, "/bin/flynn-postgres-api task promote " + instance + " --force"},
		{[]string{"pg", "promote", "--force", instance}, "/bin/flynn-postgres-api task promote " + instance + " --force"},
	} {
		parsed, err := docopt.Parse(usage, tc.argv, true, "", false)
		if err != nil {
			t.Fatalf("%v: %v", tc.argv, err)
		}
		cfg, err := pluginJobConfig(client, spec, spec.Action("promote"), parsed)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cfg.Args, " "); got != tc.want {
			t.Fatalf("%v: args %q, want %q", tc.argv, got, tc.want)
		}
	}
}

// NEW-192: --runtime of redis:follow, pg:follow and mysql:follow was dropped,
// and the follower had the size of its leader. An action that takes the option
// has it in append, which older CLIs send as an argument of the job too. An
// older plugin does not take it: then the CLI refuses.
func TestPluginFollowForwardsRuntime(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	const instance = "redis-kelp-20218"
	client := fakeRedisReleaseClient{
		releases: map[string]*ct.Release{
			"shop":         {Env: map[string]string{"FLYNN_REDIS": instance}},
			instance:       {ID: "inst-rel", Env: map[string]string{"FLYNN_REDIS": instance}},
			"redis-plugin": {ID: "plugin-rel"},
		},
		resources: map[string][]*ct.Resource{"shop": {{Env: map[string]string{"FLYNN_REDIS": instance}}}},
	}
	const task = "/bin/flynn-redis-api task follow " + instance + " shop"
	for _, jobToken := range []bool{true, false} {
		for _, tc := range []struct {
			append, line, want, refused string
		}{
			{"--runtime", "redis:follow", task, ""},
			{"--runtime", "redis:follow --auto-failover", task + " --auto-failover", ""},
			{"--runtime", "redis:follow --runtime perf-l", task + " perf-l", ""},
			{"--runtime", "redis:follow --runtime=perf-l --auto-failover", task + " perf-l --auto-failover", ""},
			{"--runtime", "redis follow --auto-failover --runtime perf-l", task + " perf-l --auto-failover", ""},
			{"", "redis:follow --auto-failover", task + " --auto-failover", ""},
			{"", "redis:follow --runtime perf-l", "", "flynn addons:create redis --follow " + instance + " --runtime perf-l"},
			{"<argument>", "redis:follow --runtime perf-l", "", "flynn-host plugin:update redis"},
			{"", "redis:follow --runtime perf-l --auto-failover", "", " --runtime perf-l --auto-failover, or"},
			{"--runtime", "redis:follow --runtime --auto-failover", "", "give the name of a database runtime after --runtime"},
		} {
			spec := &plugin.CLI{
				Command: "redis", App: "redis-plugin", ResourceEnv: "FLYNN_REDIS", JobToken: jobToken,
				Actions: []plugin.CLIAction{{
					Name: "follow", Append: tc.append,
					Args: []string{"/bin/flynn-redis-api", "task", "follow", "${resource}", "${app}"},
				}},
			}
			usage := "usage: flynn redis:follow [--runtime <name>] [--auto-failover]\n       flynn redis follow [--runtime <name>] [--auto-failover]\n\nOptions:\n\t--runtime=<name>   database runtime\n\t--auto-failover    fail over\n"
			parsed, err := docopt.Parse(usage, strings.Fields(tc.line), true, "", false)
			if err != nil {
				t.Fatalf("%s: %v", tc.line, err)
			}
			cfg, err := pluginJobConfig(client, spec, spec.Action("follow"), parsed)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), "--runtime") || !strings.Contains(err.Error(), tc.refused) {
					t.Errorf("job token %v, append %q, %s: error %v, want %q", jobToken, tc.append, tc.line, err, tc.refused)
				}
				continue
			}
			if err != nil {
				t.Errorf("job token %v, %s: %v", jobToken, tc.line, err)
				continue
			}
			if got := strings.Join(cfg.Args, " "); got != tc.want {
				t.Errorf("job token %v, %s: args %q, want %q", jobToken, tc.line, got, tc.want)
			}
		}
	}
}

// NEW-175: after a failover the resource names the instance that serves, and its URLs
// keep the name of the first primary. That is one instance, and the first is stopped.
func TestOwnedInstanceThatServesTheNameOfAnother(t *testing.T) {
	const first, serving = "postgresql-harbor-12345", "postgresql-meadow-10001"
	env := map[string]string{"FLYNN_POSTGRES": serving, "DATABASE_URL": "postgres://u:p@leader." + first + ".discoverd:5432/db"}
	list := []*ct.Resource{{Env: env}}
	app := &ct.Release{Env: env}
	for _, all := range []bool{false, true} {
		got, err := ownedInstanceNames(pgPluginCLI(), app, list, &docopt.Args{Bool: map[string]bool{"--all": all}})
		if err != nil || !slices.Equal(got, []string{serving}) {
			t.Errorf("all %v: %v %v", all, got, err)
		}
	}
	for name, want := range map[string]string{serving: serving, first: first} {
		got, err := ownedInstanceNames(pgPluginCLI(), app, list, &docopt.Args{String: map[string]string{"<instances>": name}})
		if err != nil || !slices.Equal(got, []string{want}) {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	if got, err := ownedInstanceNames(pgPluginCLI(), app, nil, &docopt.Args{Bool: map[string]bool{"--all": true}}); err != nil || len(got) != 2 {
		t.Errorf("without a resource: %v %v", got, err)
	}
}

// A caller who cannot read the plugin release (no cluster admin login) or a
// plugin release without a key gets a message naming the operator command.
func TestOwnedMaintenanceWithoutPluginKeyNamesFlynnHost(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	primary := "kafka-amber-12345"
	spec := &plugin.CLI{
		Command:     "kafka",
		App:         "kafka-plugin",
		ResourceEnv: "FLYNN_KAFKA",
		Actions: []plugin.CLIAction{{
			Name: "maintenance", Args: []string{"/bin/flynn-kafka-api", "task", "maintenance"}, Owned: true, Scope: plugin.CLIScopeApp,
		}},
	}
	action := spec.MatchScopedAction(map[string]bool{"maintenance": true}, plugin.CLIScopeApp, plugin.CLIScopeAccount)
	for name, plugRel := range map[string]*ct.Release{"unreadable": nil, "keyless": {ID: "plugin-rel"}} {
		releases := map[string]*ct.Release{"shop": {Env: map[string]string{"FLYNN_KAFKA": primary}}}
		if plugRel != nil {
			releases["kafka-plugin"] = plugRel
		}
		client := fakeRedisReleaseClient{
			releases:  releases,
			resources: map[string][]*ct.Resource{"shop": {{Env: map[string]string{"FLYNN_KAFKA": primary}}}},
		}
		_, err := pluginJobConfig(client, spec, action, &docopt.Args{Bool: map[string]bool{}, String: map[string]string{}})
		if err == nil || !strings.Contains(err.Error(), "flynn-host kafka:maintenance") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// DATA-57 / NEW-10: mysql:follow's usage has <resource>, so peeling the
// instance name out left docopt with no operand and it printed the usage.
// pg:follow and redis:follow have no positional and still peel.
// mongodb:restore <resource> <timestamp> lost the timestamp: the name was taken
// out of the arguments, the timestamp became <resource>, and the plugin restored
// the newest backup.
func TestRestoreKeepsTheChosenTimestamp(t *testing.T) {
	const ts = "20261224T030000Z"
	spec := &plugin.CLI{
		Command:     "mongodb",
		Subcommands: []string{"dump", "restore", "scale"},
		Doc:         "usage: flynn mongodb:dump [<resource>]\n       flynn mongodb:restore [<resource>] [<timestamp>]\n       flynn mongodb:scale <nodes> [<resource>]\n",
	}
	for line, want := range map[string][2]string{
		"restore mongodb-kelp-20218 " + ts: {"mongodb-kelp-20218", ts},
		"restore mongodb-kelp-20218":       {"mongodb-kelp-20218", ""},
		"restore my-color " + ts:           {"my-color", ts},
		"restore " + ts:                    {"", ts},
		"restore":                          {"", ""},
		"dump mongodb-kelp-20218":          {"mongodb-kelp-20218", ""},
		// Only restore takes a timestamp. These name a resource that is not there.
		"dump " + ts:                 {ts, ""},
		"scale 3 " + ts:              {ts, ""},
		"scale 3 mongodb-kelp-20218": {"mongodb-kelp-20218", ""},
	} {
		parsed, _, err := parsePluginArgs(spec, "mongodb", strings.Fields(line), false)
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		if name, got := resourceNameArg(parsed), parsed.String["<timestamp>"]; name != want[0] || got != want[1] {
			t.Errorf("%s: resource %q, timestamp %q, want %q", line, name, got, want)
		}
	}
}

func TestPeelResourceNameKeepsFollowOperand(t *testing.T) {
	mysqlUsage := "usage: flynn mysql:follow <resource> [--runtime <name>] [--auto-failover]\n       flynn mysql:wait <resource>\n"
	name, rest := peelResourceNameFor(mysqlUsage, "mysql", []string{"follow", "mysql-gorge-85967"})
	if name != "" || strings.Join(rest, " ") != "follow mysql-gorge-85967" {
		t.Fatalf("mysql:follow must keep <resource>: name %q rest %#v", name, rest)
	}
	parsed, err := docopt.Parse(mysqlUsage, append([]string{"mysql:follow"}, rest[1:]...), true, "", false)
	if err != nil || parsed.String["<resource>"] != "mysql-gorge-85967" {
		t.Fatalf("docopt must get <resource>: %#v %v", parsed, err)
	}
	redisUsage := "usage: flynn redis:follow [--runtime <name>] [--auto-failover]\n"
	name, rest = peelResourceNameFor(redisUsage, "redis", []string{"follow", "redis-kelp-20218"})
	if name != "redis-kelp-20218" || strings.Join(rest, " ") != "follow" {
		t.Fatalf("redis:follow has no positional and still peels: name %q rest %#v", name, rest)
	}
	// An example line ($ flynn ...) is not the usage.
	name, _ = peelResourceNameFor("usage: flynn redis:follow [--runtime <name>]\n\n  $ flynn redis:follow <resource> --runtime perf-l\n", "redis", []string{"follow", "redis-kelp-20218"})
	if name != "redis-kelp-20218" {
		t.Fatalf("examples must not count as usage: %q", name)
	}
}

// NEW-65: after a promote two add-ons name the promoted instance. That is one
// instance: a plugin command needs no name, and takes that name.
func TestPluginInstanceOfTwoAddonsWithOneName(t *testing.T) {
	spec := pgPluginCLI()
	list := []*ct.Resource{
		{ID: "res-old", Env: map[string]string{"FLYNN_POSTGRES": "postgresql-basin-15891"}},
		{ID: "res-new", Env: map[string]string{"FLYNN_POSTGRES": "postgresql-basin-15891"}},
	}
	for _, ref := range []string{"", "postgresql-basin-15891", "res-new"} {
		name, res, err := resolvePluginInstance(spec, nil, list, ref)
		if err != nil || name != "postgresql-basin-15891" || res == nil {
			t.Errorf("%q: %s %v %v", ref, name, res, err)
		}
	}
	list[1].Env["FLYNN_POSTGRES"] = "postgresql-reef-11111"
	if _, _, err := resolvePluginInstance(spec, nil, list, ""); err == nil || !strings.Contains(err.Error(), "postgresql-reef-11111") {
		t.Errorf("two instances: %v", err)
	}
}
