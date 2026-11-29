package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/plugin"
)

// githubPluginCLI is the github plugin's cli section as of NEW-55: the
// connect flags --auto-deploy / --wait-checks and the set values
// --auto-deploy=<on|off> / --wait-checks=<on|off> share option names.
func githubPluginCLI() *plugin.CLI {
	return &plugin.CLI{
		Command: "github",
		User:    true,
		App:     "github-plugin",
		Doc: "usage: flynn github\n" +
			"       flynn github:show\n" +
			"       flynn github:connect [--installation=<id>] [--branch=<branch>] [--auto-deploy] [--wait-checks] <owner/repo>\n" +
			"       flynn github:disconnect\n" +
			"       flynn github:deploy [--branch=<branch>]\n" +
			"       flynn github:set [--branch=<branch>] [--auto-deploy=<on|off>] [--wait-checks=<on|off>]\n" +
			"\nConnect a GitHub repository.\n\nOptions:\n" +
			"  --installation=<id>     GitHub App installation id\n" +
			"  --branch=<branch>       Branch to deploy\n" +
			"  --auto-deploy           github:connect: deploy on push\n" +
			"  --wait-checks           github:connect: wait for checks\n" +
			"  --auto-deploy=<on|off>  github:set: enable or disable push auto-deploys\n" +
			"  --wait-checks=<on|off>  github:set: wait for checks\n",
		Actions: []plugin.CLIAction{
			{Name: "connect", Args: []string{"/bin/github-cli"}, Passthrough: true},
			{Name: "disconnect", Args: []string{"/bin/github-cli"}, Passthrough: true},
			{Name: "deploy", Args: []string{"/bin/github-cli"}, Passthrough: true},
			{Name: "set", Args: []string{"/bin/github-cli"}, Passthrough: true},
			{Name: "show", Args: []string{"/bin/github-cli"}, Passthrough: true},
		},
	}
}

// NEW-55: every documented github invocation parses and selects its action.
func TestParsePluginArgsGithubInvocations(t *testing.T) {
	spec := githubPluginCLI()
	for _, tc := range []struct {
		cmd    string
		action string
	}{
		{"github", "show"},
		{"github:show", "show"},
		{"github:connect --auto-deploy --wait-checks o/r", "connect"},
		{"github:connect --installation=7 --branch=main o/r", "connect"},
		{"github:set --auto-deploy=off", "set"},
		{"github:set --branch=main", "set"},
		{"github:deploy --branch=x", "deploy"},
		{"github:disconnect", "disconnect"},
		{"github set --wait-checks=on", "set"},
	} {
		fields := strings.Fields(tc.cmd)
		args := fields[1:]
		if base, suffix, ok := splitColonCommand(fields[0]); ok {
			args = append(expandColonSuffixWith(base, suffix, spec), args...)
		}
		parsed, rest, err := parsePluginArgs(spec, "github", args, false)
		if err != nil {
			t.Errorf("%s: %v", tc.cmd, err)
			continue
		}
		action := spec.MatchScopedAction(parsed.Bool, plugin.CLIScopeApp, plugin.CLIScopeAccount)
		if action == nil || action.Name != tc.action {
			t.Errorf("%s: action %+v, want %s", tc.cmd, action, tc.action)
		}
		if strings.Join(rest, " ") != strings.Join(args, " ") {
			t.Errorf("%s: passthrough %q, want %q", tc.cmd, rest, args)
		}
	}
}

// NEW-55: `flynn "github:set --branch=main"` (one quoted word, as a shell
// that does not split a variable sends it) is not a rename to
// github:set:branch=main. The CLI refuses the word before any hint or
// cluster call.
func TestCommandWordWithSpacesIsRefusedWithoutRenameHint(t *testing.T) {
	spec := githubPluginCLI()
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return &plugin.Catalog{Commands: []plugin.CLI{*spec}}, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
	t.Setenv("FLYNNRC", t.TempDir()+"/flynnrc")
	prevConfig, prevCluster := config, clusterConf
	config, clusterConf = nil, nil
	t.Cleanup(func() { config, clusterConf = prevConfig, prevCluster })

	for _, name := range []string{"github:set --branch=main", "github:connect --auto-deploy o/r", "github set"} {
		if to, from := pluginColonRename(name); to != "" || from != "" {
			t.Errorf("%q: rename hint %q -> %q", name, from, to)
		}
		var err error
		stderr := captureStderr(t, func() { err = runCommand(name, nil) })
		if err == nil || !strings.Contains(err.Error(), "separate words") {
			t.Errorf("%q: err %v, want a separate-words error", name, err)
		}
		if strings.Contains(stderr, "is now") {
			t.Errorf("%q: printed rename hint %q", name, stderr)
		}
	}
}

// The colon form with flags as separate words prints no rename hint.
func TestGithubColonCommandWithFlagsHasNoRenameHint(t *testing.T) {
	spec := githubPluginCLI()
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return &plugin.Catalog{Commands: []plugin.CLI{*spec}}, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
	for _, name := range []string{"github:set", "github:connect", "github:deploy", "github:show"} {
		if to, from := pluginColonRename(name); to != "" || from != "" {
			t.Errorf("%q: rename hint %q -> %q", name, from, to)
		}
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = old
	var b bytes.Buffer
	io.Copy(&b, r)
	return b.String()
}
