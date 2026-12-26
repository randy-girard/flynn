package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
)

const chInstance = "clickhouse-lake-41016"

func clickhouseImageCLI() *plugin.CLI {
	return &plugin.CLI{
		Command:         "clickhouse",
		App:             "clickhouse-plugin",
		ResourceEnv:     "FLYNN_CLICKHOUSE",
		ResourceMissing: "missing",
		JobToken:        true,
		Actions: []plugin.CLIAction{
			{Name: "client", Args: []string{"/bin/flynn-clickhouse-cli"}, MinImageVersion: 1},
			{Name: "maintenance", Args: []string{"/bin/flynn-clickhouse-api", "task", "maintenance"}, Owned: true, Scope: plugin.CLIScopeApp},
		},
	}
}

func clickhouseImageClient(artifacts map[string]*ct.Artifact) imageFakeClient {
	return imageFakeClient{
		fakeRedisReleaseClient: fakeRedisReleaseClient{
			releases: map[string]*ct.Release{
				"shop":     {Env: map[string]string{"FLYNN_CLICKHOUSE": chInstance}},
				chInstance: {ID: "inst-rel", ArtifactIDs: []string{"inst-image"}},
			},
			resources: map[string][]*ct.Resource{"shop": {{Env: map[string]string{"FLYNN_CLICKHOUSE": chInstance}}}},
		},
		artifacts: artifacts,
	}
}

type imageFakeClient struct {
	fakeRedisReleaseClient
	artifacts map[string]*ct.Artifact
}

func (f imageFakeClient) GetArtifact(id string) (*ct.Artifact, error) {
	if a, ok := f.artifacts[id]; ok {
		return a, nil
	}
	return nil, ct.ErrNotFound
}

// NEW-54: a resource-image action sends its min_image_version with the
// plugin job, so the controller (which can read the resource's image even
// for a tenant) refuses an older image before the job starts. It also names
// the action, so the controller reads the minimum in the stored manifest
// (NEW-97).
func TestResourceImageJobSendsMinImageVersion(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	spec := clickhouseImageCLI()
	cfg, err := pluginJobConfig(clickhouseImageClient(nil), spec, spec.Action("client"), &docopt.Args{Bool: map[string]bool{"client": true}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Plugin == nil || *cfg.Plugin != (ct.PluginJobRequest{Plugin: "clickhouse-plugin", Resource: chInstance, Action: "client", MinImageVersion: 1}) {
		t.Fatalf("plugin job %+v", cfg.Plugin)
	}
	// An action without a minimum sends none (any image).
	spec.Actions[0].MinImageVersion = 0
	cfg, err = pluginJobConfig(clickhouseImageClient(nil), spec, spec.Action("client"), &docopt.Args{Bool: map[string]bool{"client": true}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Plugin.MinImageVersion != 0 || cfg.Plugin.Action != "client" {
		t.Fatalf("plugin job %+v", cfg.Plugin)
	}
}

func controllerImageErr(t *testing.T, msg string, detail map[string]interface{}) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Errorf("run job: %w", httphelper.JSONError{Code: httphelper.PreconditionFailedErrorCode, Message: msg, Detail: raw})
}

// The controller's 412 becomes a message that names the action, the
// resource and the command that rolls it forward.
func TestImageTooOldErrorTellsTheUserToRunMaintenance(t *testing.T) {
	spec := clickhouseImageCLI()
	err := explainImageTooOld(spec, spec.Action("client"), "shop", controllerImageErr(t,
		chInstance+" runs image version 1; this needs image version 2 or newer",
		map[string]interface{}{"field": "plugin.min_image_version", "resource": chInstance, "image_version": 1, "min_image_version": 2}))
	want := []string{
		"clickhouse:cli needs a newer clickhouse image",
		chInstance + " runs image version 1; this needs image version 2 or newer",
		"run `flynn -a shop clickhouse:maintenance " + chInstance + "`",
		"`flynn-host clickhouse:maintenance " + chInstance + "`",
	}
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Fatalf("want %q in %v", w, err)
		}
	}

	// A plugin without an owned maintenance action: only an operator can.
	noOwned := clickhouseImageCLI()
	noOwned.Actions = noOwned.Actions[:1]
	err = explainImageTooOld(noOwned, noOwned.Action("client"), "shop", controllerImageErr(t, "x",
		map[string]interface{}{"field": "plugin.min_image_version", "resource": chInstance, "min_image_version": 1}))
	if err == nil || strings.Contains(err.Error(), "flynn -a shop") || !strings.Contains(err.Error(), "ask an operator to run `flynn-host clickhouse:maintenance "+chInstance+"`") {
		t.Fatalf("no owned maintenance: %v", err)
	}

	// Any other error passes through unchanged.
	other := httphelper.JSONError{Code: httphelper.PreconditionFailedErrorCode, Message: "something else"}
	if got := explainImageTooOld(spec, spec.Action("client"), "shop", other); !errors.Is(got, other) && got.Error() != other.Error() {
		t.Fatalf("other 412: %v", got)
	}
	if got := explainImageTooOld(spec, spec.Action("client"), "shop", nil); got != nil {
		t.Fatalf("nil: %v", got)
	}
}

// The legacy path (an operator, the CLI names the resource release itself)
// checks the image in the CLI: refused below the minimum, with the same text.
func TestLegacyResourceImageJobChecksTheImageVersion(t *testing.T) {
	old := flagApp
	t.Cleanup(func() { flagApp = old })
	flagApp = "shop"
	spec := clickhouseImageCLI()
	spec.JobToken = false
	spec.Actions[0].Env = map[string]string{"KEY": "${resource.APPLIANCE_KEY}"}
	args := &docopt.Args{Bool: map[string]bool{"client": true}}

	_, err := pluginJobConfig(clickhouseImageClient(map[string]*ct.Artifact{"inst-image": {Meta: map[string]string{"flynn.plugin.version": "dev"}}}), spec, spec.Action("client"), args)
	if err == nil || !strings.Contains(err.Error(), "records no image version") || !strings.Contains(err.Error(), "clickhouse:maintenance "+chInstance) {
		t.Fatalf("unversioned image: %v", err)
	}
	cfg, err := pluginJobConfig(clickhouseImageClient(map[string]*ct.Artifact{"inst-image": {Meta: map[string]string{plugin.ArtifactMetaImageVersion: "1"}}}), spec, spec.Action("client"), args)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Release != "inst-rel" {
		t.Fatalf("legacy job %+v", cfg)
	}
}
