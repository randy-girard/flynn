package main

import (
	"testing"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// tenantReleaseClient is a tenant's view: its own app's release, its
// resource rows, and a 403 for every system app's release.
type tenantReleaseClient struct {
	fakeRedisReleaseClient
	system map[string]bool
	asked  []string
}

func (f *tenantReleaseClient) GetAppRelease(appID string) (*ct.Release, error) {
	f.asked = append(f.asked, appID)
	if f.system[appID] {
		return nil, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "system apps require the cluster controller credential"}
	}
	return f.fakeRedisReleaseClient.GetAppRelease(appID)
}

func tenantRedisFixture() (*tenantReleaseClient, *plugin.CLI) {
	instance := "redis-timber-53669"
	c := &tenantReleaseClient{
		fakeRedisReleaseClient: fakeRedisReleaseClient{
			releases: map[string]*ct.Release{
				"shop": {ID: "shop-rel", Env: map[string]string{"FLYNN_REDIS": instance, "REDIS_PASSWORD": "pw"}},
			},
			resources: map[string][]*ct.Resource{
				"shop": {{Env: map[string]string{"FLYNN_REDIS": instance, "REDIS_PASSWORD": "pw", "REDIS_URL": "redis://:pw@leader." + instance + ".discoverd:6379"}}},
			},
		},
		system: map[string]bool{instance: true, "redis-plugin": true},
	}
	spec := &plugin.CLI{
		Command:         "redis",
		App:             "redis-plugin",
		ResourceEnv:     "FLYNN_REDIS",
		ResourceMissing: "missing",
		JobToken:        true,
		Actions: []plugin.CLIAction{
			{Name: "info", Args: []string{"/bin/flynn-redis-api", "task", "info", "${resource}"}, Scope: plugin.CLIScopeApp},
			{Name: "wait", Args: []string{"/bin/flynn-redis-api", "task", "wait", "${resource}"}, Scope: plugin.CLIScopeApp},
			{Name: "maintenance", Args: []string{"/bin/flynn-redis-api", "task", "maintenance"}, Owned: true, Scope: plugin.CLIScopeApp},
			{Name: "redis-cli", Args: []string{"redis-cli", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}"}, Append: "<argument>", Env: map[string]string{"REDISCLI_AUTH": "${app.REDIS_PASSWORD}"}, Scope: plugin.CLIScopeApp},
			{Name: "dump", Args: []string{"/bin/dump-flynn-redis", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}"}, ReleaseEnv: true, Scope: plugin.CLIScopeApp},
		},
	}
	return c, spec
}

// NEW-44: a tenant gets 403 reading the resource app's and the plugin app's
// release. Plugin commands that start a job must not need them: the job
// names the plugin (and the resource for a resource-image job) and the
// controller picks the release. No plugin key goes into the job.
func TestTenantPluginJobsDoNotReadSystemReleases(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	instance := "redis-timber-53669"

	for _, tc := range []struct {
		action string
		args   *docopt.Args
		want   ct.PluginJobRequest
	}{
		{"info", &docopt.Args{Bool: map[string]bool{"info": true}, String: map[string]string{}}, ct.PluginJobRequest{Plugin: "redis-plugin", API: true}},
		{"wait", &docopt.Args{Bool: map[string]bool{"wait": true}, String: map[string]string{"<name>": instance}}, ct.PluginJobRequest{Plugin: "redis-plugin", API: true}},
		{"maintenance", &docopt.Args{Bool: map[string]bool{"maintenance": true}, String: map[string]string{}}, ct.PluginJobRequest{Plugin: "redis-plugin", API: true}},
		{"redis-cli", &docopt.Args{Bool: map[string]bool{"redis-cli": true}, String: map[string]string{}, All: map[string]interface{}{"<argument>": []string{"PING"}}}, ct.PluginJobRequest{Plugin: "redis-plugin", Resource: instance, Action: "redis-cli"}},
		{"dump", &docopt.Args{Bool: map[string]bool{"dump": true}, String: map[string]string{}}, ct.PluginJobRequest{Plugin: "redis-plugin", Resource: instance, Action: "dump"}},
	} {
		client, spec := tenantRedisFixture()
		action := spec.Action(tc.action)
		cfg, err := pluginJobConfig(client, spec, action, tc.args)
		if err != nil {
			t.Errorf("%s: %v", tc.action, err)
			continue
		}
		if cfg.App != "shop" || cfg.Release != "" || cfg.Plugin == nil || *cfg.Plugin != tc.want {
			t.Errorf("%s: app %q release %q plugin %+v, want %+v", tc.action, cfg.App, cfg.Release, cfg.Plugin, tc.want)
		}
		if cfg.Partition == ct.PartitionTypeSystem {
			t.Errorf("%s: system partition", tc.action)
		}
		for _, k := range []string{"CONTROLLER_KEY", "AUTH_KEY"} {
			if _, ok := cfg.Env[k]; ok {
				t.Errorf("%s: %s copied into the job", tc.action, k)
			}
		}
	}
}

// A plugin whose manifest has no job_token keeps the operator path for its
// API tasks: the CLI reads the plugin release and copies its key, so a new
// CLI does not break an older plugin. Its client tools still use the
// controller's resource release.
func TestPluginWithoutJobTokenKeepsTheOperatorPath(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	instance := "redis-timber-53669"
	client, spec := tenantRedisFixture()
	spec.JobToken = false
	client.system = nil
	client.releases[instance] = &ct.Release{ID: "inst-rel"}
	client.releases["redis-plugin"] = &ct.Release{ID: "plugin-rel", Env: map[string]string{"CONTROLLER_KEY": "plugin-key"}}

	cfg, err := pluginJobConfig(client, spec, spec.Action("info"), &docopt.Args{Bool: map[string]bool{"info": true}, String: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Plugin != nil || cfg.Release != "inst-rel" || cfg.Env["CONTROLLER_KEY"] != "plugin-key" || cfg.Partition != ct.PartitionTypeSystem {
		t.Fatalf("legacy api task %+v", cfg)
	}
	cfg, err = pluginJobConfig(client, spec, spec.Action("redis-cli"), &docopt.Args{Bool: map[string]bool{"redis-cli": true}, String: map[string]string{}, All: map[string]interface{}{"<argument>": []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Plugin == nil || cfg.Plugin.Resource != instance || cfg.Release != "" {
		t.Fatalf("client tool %+v", cfg)
	}
}

// An action that reads the resource's own env (${resource.APPLIANCE_KEY})
// stays on the operator path.
func TestPluginActionWithResourceEnvKeepsTheOperatorPath(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	client, spec := tenantRedisFixture()
	spec.Actions = append(spec.Actions, plugin.CLIAction{Name: "restore", Args: []string{"/bin/restore-flynn-redis"}, Env: map[string]string{"APPLIANCE_KEY": "${resource.APPLIANCE_KEY}"}, Scope: plugin.CLIScopeApp})
	if _, err := pluginJobConfig(client, spec, spec.Action("restore"), &docopt.Args{Bool: map[string]bool{"restore": true}, String: map[string]string{}}); err == nil {
		t.Fatal("a tenant restore through the appliance key must still need an operator")
	}
}
