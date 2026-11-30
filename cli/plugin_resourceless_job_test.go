package main

import (
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// schedulerFixture is a plugin without resources (scheduler, autoscale,
// github, pipeline:promote) seen by a tenant: its own app's release, and a
// 403 for the plugin app's release.
func schedulerFixture(jobToken bool) (*tenantReleaseClient, *plugin.CLI) {
	c := &tenantReleaseClient{
		fakeRedisReleaseClient: fakeRedisReleaseClient{
			releases: map[string]*ct.Release{
				"shop":      {ID: "shop-rel", Env: map[string]string{"PORT": "8080"}},
				"scheduler": {ID: "sched-rel", Env: map[string]string{"CONTROLLER_KEY": "plugin-key"}},
			},
		},
		system: map[string]bool{"scheduler": true},
	}
	spec := &plugin.CLI{
		Command:  "scheduler",
		App:      "scheduler",
		JobToken: jobToken,
		Actions: []plugin.CLIAction{
			{Name: "list", Args: []string{"/bin/scheduler-cli", "--app", "${app}"}, Passthrough: true, ReleaseEnv: true, Scope: plugin.CLIScopeApp},
		},
	}
	return c, spec
}

// NEW-89: an app command of a plugin without resources runs as a plugin API
// job on the user's app: the controller picks the plugin's release and mints
// a token for that one job. The CLI reads no system release and copies no
// plugin key or release env into the job, so a tenant can run it.
func TestResourcelessPluginAppCommandIsAPluginAPIJob(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	client, spec := schedulerFixture(true)
	action := spec.Action("list")
	cfg, err := pluginJobConfig(client, spec, action, &docopt.Args{Bool: map[string]bool{"list": true}, String: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != "shop" || cfg.Release != "" || cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "scheduler", API: true}) {
		t.Fatalf("config %+v plugin %+v", cfg, cfg.Plugin)
	}
	if strings.Join(cfg.Args, " ") != "/bin/scheduler-cli --app shop" {
		t.Fatalf("args %q", cfg.Args)
	}
	if cfg.Partition == ct.PartitionTypeSystem {
		t.Fatal("system partition")
	}
	if len(cfg.Env) != 0 {
		t.Fatalf("env copied into the job: %#v", cfg.Env)
	}
	for _, a := range client.asked {
		if a == "scheduler" {
			t.Fatal("read the plugin app's release")
		}
	}
	if pluginJobReleaseEnv(cfg, action) {
		t.Fatal("a plugin API job must not ask for the plugin's release env")
	}
}

// Without job_token in its manifest the plugin's API does not take job
// tokens: an operator keeps the old path, and a tenant is told why.
func TestResourcelessPluginWithoutJobTokenNeedsAnOperator(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"

	client, spec := schedulerFixture(false)
	client.system = nil
	cfg, err := pluginJobConfig(client, spec, spec.Action("list"), &docopt.Args{Bool: map[string]bool{"list": true}, String: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Plugin != nil || cfg.Release != "sched-rel" || cfg.App != "shop" {
		t.Fatalf("operator path %+v", cfg)
	}

	client, spec = schedulerFixture(false)
	_, err = pluginJobConfig(client, spec, spec.Action("list"), &docopt.Args{Bool: map[string]bool{"list": true}, String: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "cluster admin") || !strings.Contains(err.Error(), "scheduler:list") {
		t.Fatalf("tenant error %v", err)
	}
}

// An account command (pipeline:list, pipeline:create) has no user app to
// run on: it runs on the plugin's own app, which only a cluster admin may
// use. A tenant gets a clear refusal that names the dashboard.
func TestAccountPluginCommandRefusesATenantClearly(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = ""
	client := &tenantReleaseClient{system: map[string]bool{"pipeline-plugin": true}}
	spec := &plugin.CLI{
		Command:  "pipeline",
		App:      "pipeline-plugin",
		JobToken: true,
		Actions:  []plugin.CLIAction{{Name: "create", Args: []string{"/bin/pipeline-cli"}, Passthrough: true, Scope: plugin.CLIScopeAccount}},
	}
	_, err := pluginJobConfig(client, spec, spec.Action("create"), &docopt.Args{Bool: map[string]bool{"create": true}, String: map[string]string{}})
	if err == nil || !strings.Contains(err.Error(), "pipeline:create") || !strings.Contains(err.Error(), "cluster admin") || !strings.Contains(err.Error(), "dashboard") {
		t.Fatalf("tenant error %v", err)
	}
}
