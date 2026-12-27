package plugincheck

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCommandHelp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flynn-plugin.json")
	write := func(doc string) {
		if err := os.WriteFile(path, []byte(`{"cli": {"command": "bp", "doc": "`+doc+`",
			"subcommands": ["list", "create", "org", "delete", "help"],
			"actions": [{"name": "show"}, {"name": "create"}, {"name": "org add"}, {"name": "org drop"}]}}`), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(`usage: flynn bp\n\nCommands:\n  bp  Show all\n  bp:create  Make one\n  org add   Add one\n`)
	got, err := CommandHelp(path)
	want := []string{"bp:org:drop has no line under Commands: in cli.doc", `subcommand "delete" has no action`}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%q %v, want %q", got, err, want)
	}
	if err := os.WriteFile(path, []byte(`{"kind": "app"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := CommandHelp(path); err != nil || len(got) != 0 {
		t.Errorf("a plugin without commands: %q %v", got, err)
	}
}
