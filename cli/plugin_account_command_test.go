package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

type pluginCommandClient struct {
	controller.Client
	plugin string
	args   []string
	res    ct.PluginCommandResult
	err    error
}

func (c *pluginCommandClient) RunPluginCommand(plugin string, cmd *ct.PluginCommand) (*ct.PluginCommandResult, error) {
	c.plugin, c.args = plugin, cmd.Args
	return &c.res, c.err
}

// NEW-92: the plugin's API runs an account command for the caller. No release
// is read and no job is started, so a tenant can use it.
func TestAccountCommandIsACallToThePlugin(t *testing.T) {
	oldApp, oldRemote := flagApp, flagRemote
	t.Cleanup(func() { flagApp, flagRemote = oldApp, oldRemote })
	flagApp, flagRemote = "", ""
	spec := &plugin.CLI{
		Command:    "pipeline",
		App:        "pipeline-plugin",
		AccountAPI: true,
		JobToken:   true,
		Actions: []plugin.CLIAction{
			{Name: "show", Args: []string{"/bin/pipeline-cli"}, Passthrough: true, Scope: plugin.CLIScopeAccount},
			{Name: "create", Args: []string{"/bin/pipeline-cli"}, Passthrough: true, Scope: plugin.CLIScopeAccount},
		},
	}
	create := &docopt.Args{Bool: map[string]bool{"create": true}}

	client := &pluginCommandClient{res: ct.PluginCommandResult{Output: "created shop\n"}}
	out := captureStdout(t, func() {
		if err := executePluginCLI(client, spec, create, []string{"create", "shop"}); err != nil {
			t.Error(err)
		}
	})
	if out != "created shop\n" || client.plugin != "pipeline-plugin" || !reflect.DeepEqual(client.args, []string{"create", "shop"}) {
		t.Fatalf("out %q, called %q with %q", out, client.plugin, client.args)
	}

	// A command that fails halfway prints what it did, and fails.
	client.res = ct.PluginCommandResult{Output: "updated shop\n", Error: "the name shop is taken"}
	out = captureStdout(t, func() {
		if err := executePluginCLI(client, spec, create, []string{"create", "shop"}); err == nil || err.Error() != "the name shop is taken" {
			t.Errorf("err %v", err)
		}
	})
	if out != "updated shop\n" {
		t.Fatalf("out %q", out)
	}
	client.err = errors.New("refused")
	if err := executePluginCLI(client, spec, create, []string{"create", "shop"}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err %v", err)
	}

	client.plugin = ""
	flagApp = "shop"
	if err := executePluginCLI(client, spec, create, []string{"create", "shop"}); err == nil || client.plugin != "" {
		t.Fatalf("-a accepted: %v", err)
	}
}
