package cli

import (
	"reflect"
	"strings"
	"testing"
)

func TestResolveCommandVolumeSpaceAlias(t *testing.T) {
	name, args, from := ResolveCommand("volume", []string{"gc"})
	if name != "volume:gc" || from != "volume gc" || len(args) != 0 {
		t.Fatalf("got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("volume", []string{"delete", "vol-1"})
	if name != "volume:delete" || from != "volume delete" || !reflect.DeepEqual(args, []string{"vol-1"}) {
		t.Fatalf("got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("volume", nil)
	if name != "volume:list" || from != "volume" || len(args) != 0 {
		t.Fatalf("bare volume got %q %q from=%q", name, args, from)
	}
}

func TestResolveCommandDiskReclaimAlias(t *testing.T) {
	name, args, from := ResolveCommand("disk", []string{"reclaim"})
	if name != "disk:reclaim" || from != "disk reclaim" || len(args) != 0 {
		t.Fatalf("disk reclaim got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("disk", nil)
	if name != "disk:reclaim" || from != "disk" || len(args) != 0 {
		t.Fatalf("bare disk got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("disk:reclaim", []string{"--host", "localhost"})
	if name != "disk:reclaim" || from != "" || !reflect.DeepEqual(args, []string{"--host", "localhost"}) {
		t.Fatalf("colon got %q %q from=%q", name, args, from)
	}
}

func TestResolveCommandOverlayAlias(t *testing.T) {
	name, args, from := ResolveCommand("overlay", []string{"set", "--network", "100.64.0.0/10"})
	if name != "overlay:set" || from != "overlay set" || !reflect.DeepEqual(args, []string{"--network", "100.64.0.0/10"}) {
		t.Fatalf("overlay set got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("overlay", []string{"show"})
	if name != "overlay:show" || from != "overlay show" || len(args) != 0 {
		t.Fatalf("overlay show got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("overlay", nil)
	if name != "overlay:show" || from != "overlay" || len(args) != 0 {
		t.Fatalf("bare overlay got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("overlay:set", []string{"--network=100.64.0.0/10"})
	if name != "overlay:set" || from != "" || !reflect.DeepEqual(args, []string{"--network=100.64.0.0/10"}) {
		t.Fatalf("colon got %q %q from=%q", name, args, from)
	}
}

func TestResolveCommandPluginSpaceAlias(t *testing.T) {
	name, args, from := ResolveCommand("plugin", []string{"install", "redis", "--ref", "v1"})
	if name != "plugin:install" || from != "plugin install" || !reflect.DeepEqual(args, []string{"redis", "--ref", "v1"}) {
		t.Fatalf("install got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"credentials", "set", "github"})
	if name != "plugin:credentials:set" || from != "plugin credentials set" || !reflect.DeepEqual(args, []string{"github"}) {
		t.Fatalf("credentials got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin:credentials", []string{"set", "github"})
	if name != "plugin:credentials:set" || from != "plugin:credentials set" || !reflect.DeepEqual(args, []string{"github"}) {
		t.Fatalf("credentials colon-space got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin:credentials-set", []string{"github"})
	if name != "plugin:credentials:set" || from != "plugin:credentials-set" || !reflect.DeepEqual(args, []string{"github"}) {
		t.Fatalf("credentials hyphen got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"dashboard", "route", "add", "http", "--auto-tls"})
	if name != "plugin:route" || from != "plugin dashboard route" || !reflect.DeepEqual(args, []string{"dashboard", "add", "http", "--auto-tls"}) {
		t.Fatalf("route got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"credentials", "--help"})
	if name != "plugin:credentials" || from != "plugin credentials" || !reflect.DeepEqual(args, []string{"--help"}) {
		t.Fatalf("credentials help got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"update-all"})
	if name != "plugin:update-all" || from != "plugin update-all" || len(args) != 0 {
		t.Fatalf("update-all got %q %q from=%q args=%q", name, args, from, args)
	}
	name, args, from = ResolveCommand("plugin:update-all", nil)
	if name != "plugin:update-all" || from != "" {
		t.Fatalf("update-all colon got %q from=%q", name, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"--help"})
	if name != "plugin:list" || from != "plugin" || !reflect.DeepEqual(args, []string{"--help"}) {
		t.Fatalf("plugin help got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"--check"})
	if name != "plugin:list" || from != "plugin" || !reflect.DeepEqual(args, []string{"--check"}) {
		t.Fatalf("plugin --check got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin", []string{"list", "--check"})
	if name != "plugin" || from != "plugin list" || !reflect.DeepEqual(args, []string{"--check"}) {
		t.Fatalf("plugin list --check got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin:help", nil)
	if name != "plugin:list" || !reflect.DeepEqual(args, []string{"--help"}) {
		t.Fatalf("plugin:help %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("plugin:list", []string{"--check"})
	if name != "plugin:list" || !reflect.DeepEqual(args, []string{"--check"}) {
		t.Fatalf("plugin:list %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("volume:help", nil)
	if name != "volume:list" || !reflect.DeepEqual(args, []string{"--help"}) {
		t.Fatalf("volume:help %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("volume:list", nil)
	if name != "volume:list" || len(args) != 0 {
		t.Fatalf("volume:list %q %q from=%q", name, args, from)
	}
}

func TestResolveCommandLogSinkAlias(t *testing.T) {
	name, args, from := ResolveCommand("logsink", []string{"add", "syslog", "syslog://x"})
	if name != "log-sink:add" || from != "logsink add" || !reflect.DeepEqual(args, []string{"syslog", "syslog://x"}) {
		t.Fatalf("got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("log-sink", []string{"add", "syslog", "syslog://x"})
	if name != "log-sink:add" || from != "log-sink add" || !reflect.DeepEqual(args, []string{"syslog", "syslog://x"}) {
		t.Fatalf("canonical space got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("log-sink:add", []string{"syslog", "syslog://x"})
	if name != "log-sink:add" || from != "" || !reflect.DeepEqual(args, []string{"syslog", "syslog://x"}) {
		t.Fatalf("colon got %q %q from=%q", name, args, from)
	}
}

func TestHostCommandNamesHaveNoSpaces(t *testing.T) {
	for name := range commands {
		if strings.Contains(name, " ") {
			t.Errorf("command %q uses a space; nested verbs must use a colon", name)
		}
	}
}

func TestHostNestedCommandsAreRegistered(t *testing.T) {
	want := []string{
		"volume", "volume:list", "volume:create", "volume:delete", "volume:gc",
		"disk:reclaim",
		"overlay:set", "overlay:show",
		"log-sink", "log-sink:add", "log-sink:list", "log-sink:remove",
		"otel", "otel:add", "otel:remove",
		"plugin", "plugin:install", "plugin:list", "plugin:update", "plugin:update-all", "plugin:uninstall",
		"plugin:credentials", "plugin:credentials:set", "plugin:credentials:unset", "plugin:credentials:show",
		"plugin:credentials-set", "plugin:credentials-unset", "plugin:credentials-show",
		"plugin:route",
		"tags", "tags:set", "tags:del", "tags:max-processes",
		"webhooks", "webhooks:add", "webhooks:remove",
		"letsencrypt", "letsencrypt:configure", "letsencrypt:enable", "letsencrypt:disable", "letsencrypt:status",
		"letsencrypt:enable-system-routes", "letsencrypt:disable-system-routes",
		"acme", "acme:configure", "acme:enable", "acme:disable", "acme:status",
		"acme:enable-system-routes", "acme:disable-system-routes",
		"github", "github:configure", "github:status", "github:setup", "github:disable",
		"domain", "domain:apps", "domain:apex",
		"runtime", "runtime:create", "runtime:update",
		"runtime:remove", "runtime:allow-custom", "runtime:reserve",
		"runtime:allow-user-scale", "runtime:allow-user-scale-tags",
		"db-runtime", "db-runtime:create", "db-runtime:update",
		"db-runtime:remove", "db-runtime:ensure", "db-runtime:drop-engine",
		"db-runtime:allow-custom",
		"events", "events:visible",
		"route:add", "route:orphans", "route:remove",
		"firewall", "firewall:sync", "firewall:peer:add", "firewall:peer:remove",
		"firewall:peer-add", "firewall:peer-remove",
		"firewall:expose", "firewall:unexpose",
		"blobstore", "blobstore:status", "blobstore:set", "blobstore:credentials", "blobstore:migrate",
		"region", "region:list", "region:link", "region:unlink",
		"pg:psql", "pg:dump", "pg:restore",
	}
	for _, name := range want {
		if commands[name] == nil {
			t.Errorf("missing registered command %s", name)
		}
	}
}

func TestHyphenAliasesRewriteToNestedColons(t *testing.T) {
	for alias, canonical := range hyphenAliases {
		if commands[alias] == nil {
			t.Errorf("missing hyphen alias %s", alias)
		}
		if commands[canonical] == nil {
			t.Errorf("missing canonical %s", canonical)
		}
		name, args, from := ResolveCommand(alias, []string{"arg"})
		if name != canonical || from != alias || !reflect.DeepEqual(args, []string{"arg"}) {
			t.Errorf("%s: got %q %q from=%q", alias, name, args, from)
		}
	}
	for _, name := range []string{
		"acme:disable-system-routes", "acme:enable-system-routes",
		"plugin:update-all", "runtime:allow-custom", "runtime:reserve",
	} {
		got, _, from := ResolveCommand(name, nil)
		if got != name || from != "" {
			t.Errorf("hyphenated verb %s rewritten to %q from=%q", name, got, from)
		}
		if _, ok := hyphenAliases[name]; ok {
			t.Errorf("hyphenated verb %s must not be a hyphen alias", name)
		}
	}
}

func TestResolveCommandRuntimeProfileAlias(t *testing.T) {
	name, args, from := ResolveCommand("runtime", []string{"create", "xlarge"})
	if name != "runtime:create" || from != "runtime create" || !reflect.DeepEqual(args, []string{"xlarge"}) {
		t.Fatalf("got %q %q from=%q", name, args, from)
	}
	name, args, from = ResolveCommand("route", []string{"add", "http", "--app", "admin", "example.com/admin"})
	if name != "route:add" || from != "route add" {
		t.Fatalf("route add got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("firewall", []string{"peer-add", "10.0.0.5"})
	if name != "firewall:peer:add" || from != "firewall peer-add" || strings.Join(args, " ") != "10.0.0.5" {
		t.Fatalf("firewall peer-add got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("firewall", []string{"peer", "add", "10.0.0.5"})
	if name != "firewall:peer:add" || from != "firewall peer add" || strings.Join(args, " ") != "10.0.0.5" {
		t.Fatalf("firewall peer add got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("firewall:peer", []string{"remove", "10.0.0.5"})
	if name != "firewall:peer:remove" || from != "firewall:peer remove" || strings.Join(args, " ") != "10.0.0.5" {
		t.Fatalf("firewall:peer remove got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("firewall:peer-add", []string{"10.0.0.5"})
	if name != "firewall:peer:add" || from != "firewall:peer-add" || strings.Join(args, " ") != "10.0.0.5" {
		t.Fatalf("firewall:peer-add got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("firewall", []string{"expose", "3001"})
	if name != "firewall:expose" || from != "firewall expose" {
		t.Fatalf("firewall expose got %q from=%q", name, from)
	}
	name, args, from = ResolveCommand("alert", []string{"add", "--metric", "disk_percent"})
	if name != "alert:add" || from != "alert add" {
		t.Fatalf("alert add got %q from=%q", name, from)
	}
	name, args, from = ResolveCommand("blobstore", []string{"set", "--backend=minio"})
	if name != "blobstore:set" || from != "blobstore set" || strings.Join(args, " ") != "--backend=minio" {
		t.Fatalf("blobstore set got %q from=%q args=%q", name, from, args)
	}
	name, args, from = ResolveCommand("blobstore", []string{"credentials", "--name=minio"})
	if name != "blobstore:credentials" || from != "blobstore credentials" {
		t.Fatalf("blobstore credentials got %q from=%q", name, from)
	}
}

func TestHostCommandUsageStartsWithColonName(t *testing.T) {
	for name, cmd := range commands {
		line := firstUsageLine(cmd.usage)
		prefix := "usage: flynn-host " + name
		if !strings.HasPrefix(line, prefix) {
			t.Errorf("%s usage starts %q, want prefix %q", name, line, prefix)
		}
	}
}

func firstUsageLine(usage string) string {
	for _, line := range strings.Split(usage, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "usage:") {
			return line
		}
	}
	return ""
}
