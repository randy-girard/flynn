package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/randy-girard/flynn/pkg/clihelp"
)

// topAliases rewrites a single-token command (flynn-host plugin → plugin:list).
var topAliases = map[string]string{
	"plugin":         "plugin:list",
	"volume":         "volume:list",
	"disk":           "disk:reclaim",
	"overlay":        "overlay:show",
	"logsink":        "log-sink",
	"logsink:add":    "log-sink:add",
	"logsink:list":   "log-sink:list",
	"logsink:remove": "log-sink:remove",
	"runtime":        "runtime",
}

// hyphenAliases rewrites nested-noun hyphen names to extra-colon canonical names.
// Hyphenated verbs (plugin:update-all, acme:disable-system-routes) stay as-is.
var hyphenAliases = map[string]string{
	"plugin:credentials-set":   "plugin:credentials:set",
	"plugin:credentials-unset": "plugin:credentials:unset",
	"plugin:credentials-show":  "plugin:credentials:show",
	"firewall:peer-add":        "firewall:peer:add",
	"firewall:peer-remove":     "firewall:peer:remove",
}

// subAliases rewrites flynn-host <noun> <verb> to flynn-host <noun>:<verb>.
var subAliases = map[string]map[string]string{
	"volume": {
		"list":    "volume",
		"create":  "volume:create",
		"delete":  "volume:delete",
		"destroy": "volume:delete",
		"gc":      "volume:gc",
	},
	"disk": {
		"reclaim": "disk:reclaim",
	},
	"overlay": {
		"set":  "overlay:set",
		"show": "overlay:show",
	},
	"log-sink": {
		"list":   "log-sink:list",
		"add":    "log-sink:add",
		"remove": "log-sink:remove",
	},
	"logsink": {
		"list":   "log-sink:list",
		"add":    "log-sink:add",
		"remove": "log-sink:remove",
	},
	"otel": {
		"add":    "otel:add",
		"remove": "otel:remove",
	},
	"domain": {
		"apex": "domain:apex",
	},
	"tenancy": {
		"mode":           "tenancy:mode",
		"check":          "tenancy:check",
		"network-policy": "tenancy:network-policy",
	},
	"placement": {
		"mode": "placement:mode",
	},
	"user": {
		"list":            "user:list",
		"info":            "user:info",
		"create":          "user:create",
		"disable":         "user:disable",
		"enable":          "user:enable",
		"admin":           "user:admin",
		"token":           "user:token",
		"bootstrap-admin": "user:bootstrap-admin",
	},
	"plugin": {
		"install":    "plugin:install",
		"update":     "plugin:update",
		"update-all": "plugin:update-all",
		"uninstall":  "plugin:uninstall",
		"list":       "plugin",
	},
	"plugin:credentials": {
		"set":   "plugin:credentials:set",
		"unset": "plugin:credentials:unset",
		"show":  "plugin:credentials:show",
	},
	"secrets": {
		"enable":     "secrets:enable",
		"disable":    "secrets:disable",
		"status":     "secrets:status",
		"rotate":     "secrets:rotate",
		"export-key": "secrets:export-key",
		"key-saved":  "secrets:key-saved",
	},
	"tags": {
		"set":           "tags:set",
		"del":           "tags:del",
		"max-processes": "tags:max-processes",
	},
	"webhooks": {
		"add":    "webhooks:add",
		"remove": "webhooks:remove",
	},
	"letsencrypt": {
		"configure":             "letsencrypt:configure",
		"enable":                "letsencrypt:enable",
		"disable":               "letsencrypt:disable",
		"status":                "letsencrypt:status",
		"enable-system-routes":  "letsencrypt:enable-system-routes",
		"disable-system-routes": "letsencrypt:disable-system-routes",
	},
	"acme": {
		"configure":             "acme:configure",
		"enable":                "acme:enable",
		"disable":               "acme:disable",
		"status":                "acme:status",
		"enable-system-routes":  "acme:enable-system-routes",
		"disable-system-routes": "acme:disable-system-routes",
	},
	"github": {
		"configure": "github:configure",
		"status":    "github:status",
		"setup":     "github:setup",
		"disable":   "github:disable",
	},
	"runtime": {
		"create":                "runtime:create",
		"update":                "runtime:update",
		"remove":                "runtime:remove",
		"delete":                "runtime:remove",
		"allow-custom":          "runtime:allow-custom",
		"reserve":               "runtime:reserve",
		"allow-user-scale":      "runtime:allow-user-scale",
		"allow-user-scale-tags": "runtime:allow-user-scale-tags",
	},
	"pg": {
		"psql":    "pg:psql",
		"dump":    "pg:dump",
		"restore": "pg:restore",
	},
	"db-runtime": {
		"create":       "db-runtime:create",
		"update":       "db-runtime:update",
		"remove":       "db-runtime:remove",
		"delete":       "db-runtime:remove",
		"ensure":       "db-runtime:ensure",
		"drop-engine":  "db-runtime:drop-engine",
		"allow-custom": "db-runtime:allow-custom",
	},
	"blobstore": {
		"status":      "blobstore:status",
		"set":         "blobstore:set",
		"credentials": "blobstore:credentials",
		"migrate":     "blobstore:migrate",
	},
	"cross-app": {
		"check": "cross-app:check",
	},
	"production": {
		"check":     "production:check",
		"configure": "production:configure",
	},
	"events": {
		"visible": "events:visible",
	},
	"alert": {
		"add":     "alert:add",
		"enable":  "alert:enable",
		"disable": "alert:disable",
		"remove":  "alert:remove",
	},
	"route": {
		"add":     "route:add",
		"orphans": "route:orphans",
		"remove":  "route:remove",
	},
	"region": {
		"list":   "region:list",
		"link":   "region:link",
		"unlink": "region:unlink",
	},
	"firewall": {
		"sync":        "firewall:sync",
		"peer-add":    "firewall:peer:add",
		"peer-remove": "firewall:peer:remove",
		"expose":      "firewall:expose",
		"unexpose":    "firewall:unexpose",
	},
	"firewall:peer": {
		"add":    "firewall:peer:add",
		"remove": "firewall:peer:remove",
	},
}

func aliasUsage(canonical, alias, usage string) string {
	return strings.ReplaceAll(usage, "flynn-host "+canonical, "flynn-host "+alias)
}

// ResolveCommand rewrites space-nested and hyphen-nested flynn-host commands to colon names.
func ResolveCommand(name string, args []string) (string, []string, string) {
	if name == "" {
		return name, args, ""
	}
	name, args = RewriteHelpList(name, args)
	if len(args) >= 2 {
		if subs, ok := subAliases[name+":"+args[0]]; ok {
			if target, ok := subs[args[1]]; ok {
				return target, args[2:], name + " " + args[0] + " " + args[1]
			}
		}
	}
	if name == "plugin" && len(args) >= 1 && args[0] == "credentials" {
		return "plugin:credentials", args[1:], "plugin credentials"
	}
	if name == "plugin" && len(args) >= 2 && args[1] == "route" {
		pluginName := args[0]
		rest := append([]string{pluginName}, args[2:]...)
		return "plugin:route", rest, "plugin " + pluginName + " route"
	}
	if len(args) > 0 {
		if subs, ok := subAliases[name]; ok {
			if target, ok := subs[args[0]]; ok {
				return target, args[1:], name + " " + args[0]
			}
		}
	}
	if target, ok := hyphenAliases[name]; ok {
		return target, args, name
	}
	if name == "plugin" && flagOnlyArgs(args) {
		return "plugin:list", args, "plugin"
	}
	if target, ok := topAliases[name]; ok && target != name && helpOnlyArgs(args) {
		return target, args, name
	}
	return name, args, ""
}

func flagOnlyArgs(args []string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return true
}

func PrintCommandRename(from, to string) {
	if from == "" || from == to {
		return
	}
	fmt.Fprintf(os.Stderr, "flynn-host %s is now flynn-host %s\n", from, to)
}

// RewriteHelpList maps noun:help to noun --help and an unregistered
// noun:list to noun (clihelp.RewriteHelpList). A registered command such as
// user:list or region:list keeps its name: rewriting it ran the parent and
// printed its help instead of the list.
func RewriteHelpList(name string, args []string) (string, []string) {
	if strings.HasSuffix(name, ":list") && commands[name] != nil {
		return name, args
	}
	return clihelp.RewriteHelpList(name, args)
}
