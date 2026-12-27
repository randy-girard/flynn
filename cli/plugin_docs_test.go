package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// The commands of the first-party plugins are not registered here, and most plugin
// repositories are private, so testdata/plugin-commands.json has their names:
// cli.command and cli.subcommands of each flynn-plugin.json, without list and help,
// which every command has (EDGE-58).
func recordedPluginCommands(t *testing.T) map[string][]string {
	t.Helper()
	b, err := os.ReadFile("testdata/plugin-commands.json")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string][]string
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEveryPluginCommandIsInCLIDoc(t *testing.T) {
	b, err := os.ReadFile("../docs/content/cli.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	var missing []string
	for command, subs := range recordedPluginCommands(t) {
		if !docMentionsCommand(doc, command) {
			missing = append(missing, command)
		}
		for _, sub := range subs {
			if !docMentionsCommand(doc, command+":"+sub) && !docMentionsCommand(doc, command+" "+sub) {
				missing = append(missing, command+":"+sub)
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("plugin commands missing from docs/content/cli.md:\n  %s", strings.Join(missing, "\n  "))
	}
}

// The record is what the plugins publish. FLYNN_PLUGINS_DIR is the folder that has the
// flynn-plugin-* checkouts; the default is the one beside this repository.
func TestRecordedPluginCommandsAreCurrent(t *testing.T) {
	dir := os.Getenv("FLYNN_PLUGINS_DIR")
	if dir == "" {
		dir = "../.."
	}
	manifests, err := filepath.Glob(filepath.Join(dir, "flynn-plugin-*", "flynn-plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) == 0 {
		t.Skipf("skip: no flynn-plugin-* is checked out in %s", dir)
	}
	recorded := recordedPluginCommands(t)
	for _, path := range manifests {
		if filepath.Base(filepath.Dir(path)) == "flynn-plugin-template" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			CLI struct {
				Command     string   `json:"command"`
				Subcommands []string `json:"subcommands"`
			} `json:"cli"`
		}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %s", path, err)
		}
		if m.CLI.Command == "" {
			continue
		}
		published := []string{}
		for _, sub := range m.CLI.Subcommands {
			if sub != "list" && sub != "help" {
				published = append(published, sub)
			}
		}
		if got := recorded[m.CLI.Command]; !reflect.DeepEqual(got, published) {
			t.Errorf("%s publishes %q, testdata/plugin-commands.json has %q: change the record and docs/content/cli.md", path, published, got)
		}
	}
}
