package plugincheck

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/randy-girard/flynn/pkg/clihelp"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// CommandHelp reads a flynn-plugin.json and returns what is wrong with the
// command list of its cli.doc: an action without a summary, and a subcommand
// that has a usage line and no action, so that flynn does not know it.
func CommandHelp(manifest string) ([]string, error) {
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return nil, err
	}
	var m struct {
		CLI *plugin.CLI `json:"cli"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.CLI == nil {
		return nil, nil
	}
	var out []string
	actions := map[string]bool{"help": true, "list": true}
	groups := map[string]bool{}
	for _, a := range m.CLI.Actions {
		actions[a.Name] = true
		for i, c := range a.Name {
			if c == ' ' {
				groups[a.Name[:i]] = true
			}
		}
		full := plugin.ColonName(m.CLI.Command, a.Name)
		if clihelp.CommandDescription(m.CLI.Doc, m.CLI.Command, full) == "" && clihelp.CommandDescriptions(m.CLI.Doc)[a.Name] == "" {
			out = append(out, fmt.Sprintf("%s has no line under Commands: in cli.doc", full))
		}
	}
	if len(m.CLI.Actions) == 0 {
		return out, nil // the plugin parses the words itself
	}
	for _, s := range m.CLI.Subcommands {
		if !actions[s] && !groups[s] {
			out = append(out, fmt.Sprintf("subcommand %q has no action", s))
		}
	}
	return out, nil
}
