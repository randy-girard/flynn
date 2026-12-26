package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/randy-girard/flynn/pkg/clihelp"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/resname"
)

func clusterPluginCatalog() (*plugin.Catalog, error) {
	return fetchPluginCatalog()
}

// clusterCatalogs is what each cluster answered, by controller URL: one command
// asks for the catalog many times.
var clusterCatalogs = map[string]*plugin.Catalog{}

func fetchClusterPluginCatalog() (*plugin.Catalog, error) {
	cluster, err := getCluster()
	if err != nil {
		return nil, err
	}
	if cat := clusterCatalogs[cluster.ControllerURL]; cat != nil {
		return cat, nil
	}
	client, err := cluster.Client()
	if err != nil {
		return nil, err
	}
	cat, err := plugin.LoadCatalog(client)
	if err == nil {
		clusterCatalogs[cluster.ControllerURL] = cat
	}
	return cat, err
}

// enginesOf are the engines of the installed plugins, for resources with these
// env. It asks the cluster only when flynn does not know the engine of one of
// them by itself.
func enginesOf(envs ...map[string]string) (resname.Engines, error) {
	for _, env := range envs {
		if name, _ := resname.Identity(env); name != "" || !namesAnInstance(env) {
			continue
		}
		cat, err := clusterPluginCatalog()
		if err != nil {
			return nil, err
		}
		return cat.Engines(), nil
	}
	return nil, nil
}

// instanceByManifest is whether command is that of a datastore plugin whose
// addon.env names the variables. A pipeline or a scheduler job has names of the
// same form.
func instanceByManifest(command string) bool {
	cat, err := clusterPluginCatalog()
	if err != nil || cat == nil {
		return false
	}
	spec := cat.Lookup(command)
	return slices.ContainsFunc(cat.Addons, func(a plugin.AddonSpec) bool {
		return (a.MatchesType(command) || spec != nil && spec.App != "" && spec.App == a.App) && len(plugin.Engines(a)) > 0
	})
}

func namesAnInstance(env map[string]string) bool {
	for k := range env {
		if strings.HasPrefix(k, "FLYNN_") {
			return true
		}
	}
	return false
}

// fetchPluginCatalog is the live cluster catalog. CLI tests replace it so
// help and usage checks cannot hang on ~/.flynnrc.
var fetchPluginCatalog = fetchClusterPluginCatalog

func requirePluginCommand(name string) error {
	if !plugin.IsCorePluginCommand(name) {
		return nil
	}
	cat, err := clusterPluginCatalog()
	return missingPluginCommand(name, cat, err)
}

func missingPluginCommand(name string, cat *plugin.Catalog, catErr error) error {
	if catErr != nil || cat == nil || !cat.HasCommand(name) {
		return fmt.Errorf("%s is not installed on this cluster. Operators: flynn-host plugin:install %s", name, name)
	}
	return nil
}

func hideUnavailablePluginCommands(usage string) string {
	cat, err := clusterPluginCatalog()
	return mergePluginUsage(usage, cat, err)
}

func pluginAwareUsage(usage string) string {
	return hideUnavailablePluginCommands(usage)
}

func mergePluginUsage(usage string, cat *plugin.Catalog, catErr error) string {
	return appendCatalogCommands(filterPluginUsage(usage, cat, catErr), cat, catErr)
}

func filterPluginUsage(usage string, cat *plugin.Catalog, catErr error) string {
	lines := strings.Split(usage, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) > 0 && plugin.IsCorePluginCommand(fields[0]) {
			if catErr != nil || cat == nil || !cat.HasCommand(fields[0]) {
				continue
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func appendCatalogCommands(usage string, cat *plugin.Catalog, catErr error) string {
	if catErr != nil || cat == nil {
		return usage
	}
	present := usageCommandNames(usage)
	var extra []clihelp.Item
	for _, cmd := range cat.Commands {
		if cmd.Command == "" {
			continue
		}
		if !cmd.Runnable() {
			continue
		}
		if !cmd.HasFlynnVisibleActions() {
			continue
		}
		desc := cmd.Usage
		if desc == "" {
			desc = "plugin command"
		}
		names := pluginHelpNames(cmd)
		for _, name := range names {
			if _, ok := present[name]; ok {
				continue
			}
			extra = append(extra, clihelp.Item{Name: name, Desc: desc})
			present[name] = struct{}{}
		}
	}
	if len(extra) == 0 {
		return usage
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i].Name < extra[j].Name })
	formatted := strings.TrimRight(clihelp.FormatItemsWidth(extra, usageNameColumnWidth(usage)), "\n")
	section := []string{"", "Plugins:"}
	section = append(section, strings.Split(formatted, "\n")...)
	section = append(section, "")
	return insertPluginHelpSection(usage, section)
}

// insertPluginHelpSection puts Plugins: after the core command list with a
// blank line before them, then restores the footer (See 'flynn help …').
func insertPluginHelpSection(usage string, section []string) string {
	lines := strings.Split(usage, "\n")
	out := make([]string, 0, len(lines)+len(section))
	inserted := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inserted && strings.HasPrefix(trimmed, "See '") {
			for len(out) > 0 && out[len(out)-1] == "" {
				out = out[:len(out)-1]
			}
			out = append(out, section...)
			inserted = true
		}
		out = append(out, line)
	}
	if !inserted {
		for len(out) > 0 && out[len(out)-1] == "" {
			out = out[:len(out)-1]
		}
		out = append(out, section...)
	}
	return strings.Join(out, "\n")
}

func pluginHelpNames(cmd plugin.CLI) []string {
	if cmd.Command == "" {
		return nil
	}
	return []string{cmd.Command}
}

// pluginActionNames is every colon command a plugin publishes (redis:dump).
func pluginActionNames(cmd plugin.CLI) []string {
	if len(cmd.Actions) == 0 {
		if cmd.Command == "" {
			return nil
		}
		return []string{cmd.Command}
	}
	names := make([]string, 0, len(cmd.Actions))
	seen := map[string]struct{}{}
	for _, a := range cmd.Actions {
		if strings.TrimSpace(a.Name) == "" {
			continue
		}
		if a.EffectiveScope() == plugin.CLIScopeCluster {
			continue
		}
		name := pluginColonName(cmd.Command, a.Name)
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return []string{cmd.Command}
	}
	sort.Strings(names)
	return names
}

// usageCommandNames is every indented command in the help list. Scanning
// every line treated "See" from the footer as a command and could hide a
// plugin of that name.
func usageCommandNames(usage string) map[string]struct{} {
	present := map[string]struct{}{}
	for _, line := range strings.Split(usage, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "See '") {
			break
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			present[fields[0]] = struct{}{}
		}
	}
	return present
}

// usageNameColumnWidth is the Commands list name pad so Plugins rows line
// up with whoami / collaborator instead of shrinking to "pg".
func usageNameColumnWidth(usage string) int {
	width := 8
	for name := range usageCommandNames(usage) {
		if n := len(name); n > width {
			width = n
		}
	}
	return width
}
