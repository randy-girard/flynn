package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/randy-girard/flynn/pkg/clihelp"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// topAliases rewrites a single-token command (flynn create → apps:create).
var topAliases = map[string]string{
	"create":         "apps:create",
	"delete":         "apps:destroy",
	"info":           "apps:info",
	"kill":           "ps:kill",
	"export":         "apps:export",
	"import":         "apps:import",
	"plugins":        "plugin:list",
	"deployment":     "deploy",
	"logsink":        "log-sink",
	"logsink:add":    "log-sink:add",
	"logsink:remove": "log-sink:remove",
	"resource":       "addons",
}

// subAliases rewrites flynn <noun> <verb> to flynn <noun>:<verb>.
var subAliases = map[string]map[string]string{
	"alert": {
		"add":     "alert:add",
		"enable":  "alert:enable",
		"disable": "alert:disable",
		"remove":  "alert:remove",
	},
	"env": {
		"set":   "env:set",
		"unset": "env:unset",
		"get":   "env:get",
	},
	"meta": {
		"set":   "meta:set",
		"unset": "meta:unset",
	},
	"limit": {
		"set":      "limit:set",
		"profiles": "limit:profiles",
		"runtime":  "limit:runtime",
	},
	"ps": {
		"kill":  "ps:kill",
		"scale": "ps:scale",
		"run":   "ps:run",
	},
	"release": {
		"add":      "release:add",
		"update":   "release:update",
		"show":     "release:show",
		"delete":   "release:destroy",
		"destroy":  "release:destroy",
		"rollback": "release:rollback",
	},
	"deploy": {
		"timeout":    "deploy:timeout",
		"batch-size": "deploy:batch-size",
	},
	"deployment": {
		"timeout":    "deploy:timeout",
		"batch-size": "deploy:batch-size",
	},
	"stack": {
		"set": "stack:set",
	},
	"route": {
		"add":    "route:add",
		"update": "route:update",
		"remove": "route:remove",
	},
	"addons": {
		"list":     "addons",
		"create":   "addons:create",
		"destroy":  "addons:destroy",
		"attach":   "addons:attach",
		"detach":   "addons:detach",
		"expose":   "addons:expose",
		"unexpose": "addons:unexpose",
		"types":    "addons:types",
	},
	"resource": {
		"add":      "addons:create",
		"remove":   "addons:destroy",
		"list":     "addons",
		"expose":   "addons:expose",
		"unexpose": "addons:unexpose",
	},
	"volume": {
		"show":         "volume:show",
		"decommission": "volume:decommission",
	},
	"cluster": {
		"list":           "cluster:list",
		"add":            "cluster:add",
		"remove":         "cluster:remove",
		"default":        "cluster:default",
		"update-pin":     "cluster:refresh",
		"refresh":        "cluster:refresh",
		"ca":             "cluster:ca",
		"backup":         "cluster:backup",
		"log-sink":       "cluster:log-sink",
		"migrate-domain": "cluster:migrate-domain",
	},
	"token": {
		"create": "token:create",
		"list":   "token:list",
		"revoke": "token:revoke",
	},
	"context": {
		"list": "context:list",
		"use":  "context:use",
	},
	"collaborator": {
		"list":   "collaborator:list",
		"add":    "collaborator:add",
		"remove": "collaborator:remove",
	},
	"account": {
		"suspend":   "account:suspend",
		"unsuspend": "account:unsuspend",
	},
	"account:quota": {
		"set": "account:quota:set",
	},
	"apps": {
		"create":   "apps:create",
		"destroy":  "apps:destroy",
		"info":     "apps:info",
		"export":   "apps:export",
		"import":   "apps:import",
		"transfer": "apps:transfer",
	},
	"docker": {
		"push":         "docker:push",
		"set-push-url": "docker:set-push-url",
		"login":        "docker:login",
		"logout":       "docker:logout",
	},
	"github": {
		"connect":    "github:connect",
		"disconnect": "github:disconnect",
		"deploy":     "github:deploy",
		"set":        "github:set",
	},
	"remote": {
		"add": "git:remote",
	},
	"plugin": {
		"list": "plugin",
	},
	"log-sink": {
		"add":    "log-sink:add",
		"remove": "log-sink:remove",
	},
	"logsink": {
		"add":    "log-sink:add",
		"remove": "log-sink:remove",
	},
	"letsencrypt": {
		"list":    "letsencrypt:list",
		"enable":  "letsencrypt:enable",
		"disable": "letsencrypt:disable",
		"status":  "letsencrypt:status",
	},
}

// movedToHost is printed for commands that now live on flynn-host. The old
// flynn implementation still runs for one release.
var movedToHost = map[string]string{
	"cluster:backup":         "flynn-host backup",
	"cluster:migrate-domain": "flynn-host migrate-domain",
	"cluster:log-sink":       "flynn-host log-sink",
}

func resolveCommand(name string, args []string) (string, []string, string) {
	if name == "" {
		return name, args, ""
	}
	name, args = applyHelpListRewrite(name, args)
	if len(args) > 0 {
		if subs, ok := subAliases[name]; ok {
			if target, ok := subs[args[0]]; ok {
				from := name + " " + args[0]
				return target, args[1:], from
			}
		}
	}
	if target, ok := topAliases[name]; ok {
		return target, args, name
	}
	return name, args, ""
}

// applyHelpListRewrite maps noun:help → noun --help and unregistered noun:list
// → noun (resource:list is flynn resource). Registered commands such as
// letsencrypt:list and plugin:list keep their names.
func applyHelpListRewrite(cmd string, cmdArgs []string) (string, []string) {
	rewritten, rewrittenArgs := clihelp.RewriteHelpList(cmd, cmdArgs)
	if rewritten == cmd {
		return cmd, cmdArgs
	}
	if commands[cmd] != nil && !strings.HasSuffix(cmd, ":help") {
		return cmd, cmdArgs
	}
	return rewritten, rewrittenArgs
}

func printCommandRename(from, to string) {
	if from == "" || from == to {
		return
	}
	if host, ok := movedToHost[to]; ok {
		fmt.Fprintf(os.Stderr, "flynn %s has moved to %s (still running the old command this release)\n", from, host)
		return
	}
	fmt.Fprintf(os.Stderr, "flynn %s is now flynn %s\n", from, to)
}

func splitColonCommand(name string) (base, suffix string, ok bool) {
	i := strings.IndexByte(name, ':')
	if i <= 0 || i == len(name)-1 {
		return "", "", false
	}
	return name[:i], name[i+1:], true
}

// pluginColonName is the canonical flynn <command>:<verb> spelling.
func pluginColonName(command, actionName string) string {
	return plugin.ColonName(command, actionName)
}

func pluginSpaceAlias(name string, args []string) (to, from string) {
	if len(args) == 0 {
		return "", ""
	}
	cat, err := clusterPluginCatalog()
	if err != nil || cat == nil {
		return "", ""
	}
	spec := cat.Lookup(name)
	if spec == nil {
		return "", ""
	}
	bestN := 0
	bestName := ""
	for _, a := range spec.Actions {
		parts := strings.Fields(a.Name)
		if len(parts) == 0 || len(args) < len(parts) {
			continue
		}
		ok := true
		for i, p := range parts {
			if args[i] != p {
				ok = false
				break
			}
		}
		if ok && len(parts) > bestN {
			bestN = len(parts)
			bestName = a.Name
		}
	}
	if bestN == 0 {
		return "", ""
	}
	return pluginColonName(name, bestName), name + " " + strings.Join(args[:bestN], " ")
}

// commandWordError refuses a command word that holds spaces, such as
// "github:set --branch=main" passed as one argument by a shell that did not
// split it. Without this the colon rewrite turned the flags into a bogus
// github:set:branch=main rename hint.
func commandWordError(name string) error {
	if !strings.ContainsAny(name, " \t\n") {
		return nil
	}
	return fmt.Errorf("%q is not a flynn command; pass the command and its flags as separate words (flynn %s)", name, strings.Join(strings.Fields(name), " "))
}

func pluginColonRename(name string) (to, from string) {
	if commandWordError(name) != nil {
		return "", ""
	}
	base, suffix, ok := splitColonCommand(name)
	if !ok {
		return "", ""
	}
	cat, err := clusterPluginCatalog()
	if err != nil || cat == nil {
		return "", ""
	}
	spec := cat.Lookup(base)
	if spec == nil {
		return "", ""
	}
	tokens := expandColonSuffixWith(base, suffix, spec)
	if len(tokens) == 0 {
		return "", ""
	}
	canonical := pluginColonName(base, strings.Join(tokens, " "))
	if canonical != name {
		return canonical, name
	}
	return "", ""
}

// expandColonSuffix turns redis:cli / kafka:topics:create into plugin action tokens.
// Hyphen form kafka:topics-create remains an alias. The cluster catalog, when
// reachable, keeps hyphenated nouns such as kafka:consumer-groups intact.
func expandColonSuffix(pluginName, suffix string) []string {
	var spec *plugin.CLI
	if cat, err := clusterPluginCatalog(); err == nil && cat != nil {
		spec = cat.Lookup(pluginName)
	}
	return expandColonSuffixWith(pluginName, suffix, spec)
}

// pluginActionTokens matches suffix against the plugin's declared action
// names so a hyphenated noun (consumer-groups) is one token rather than being
// split on "-". Both the colon form (consumer-groups:create) and the hyphen
// alias (consumer-groups-create) resolve to the declared fields; a declared
// noun followed by extra colon tokens keeps the noun and splits the rest.
func pluginActionTokens(suffix string, spec *plugin.CLI) []string {
	if spec == nil {
		return nil
	}
	var best []string
	for _, a := range spec.Actions {
		fields := strings.Fields(a.Name)
		if len(fields) == 0 {
			continue
		}
		colon := strings.Join(fields, ":")
		if suffix == colon || suffix == strings.Join(fields, "-") {
			return fields
		}
		if strings.HasPrefix(suffix, colon+":") && len(fields) > len(best) {
			rest := strings.Split(strings.TrimPrefix(suffix, colon+":"), ":")
			best = append(append([]string{}, fields...), rest...)
		}
	}
	return best
}

func expandColonSuffixWith(pluginName, suffix string, spec *plugin.CLI) []string {
	if suffix == "cli" {
		switch pluginName {
		case "redis":
			return []string{"redis-cli"}
		case "mysql":
			return []string{"console"}
		case "mongodb":
			return []string{"mongo"}
		case "clickhouse":
			return []string{"client"}
		case "pg":
			return []string{"psql"}
		default:
			return []string{"cli"}
		}
	}
	if tokens := pluginActionTokens(suffix, spec); tokens != nil {
		return tokens
	}
	if strings.Contains(suffix, ":") {
		return strings.Split(suffix, ":")
	}
	return strings.Split(suffix, "-")
}

// hostOnlyCommandError rejects flynn firewall*. Those commands exist only on flynn-host.
func hostOnlyCommandError(name string) error {
	base := name
	if i := strings.IndexByte(name, ':'); i > 0 {
		base = name[:i]
	}
	if base != "firewall" {
		return nil
	}
	shown := strings.ReplaceAll(name, ":", " ")
	return fmt.Errorf("%s is a flynn-host command; run `flynn-host %s`", name, shown)
}
