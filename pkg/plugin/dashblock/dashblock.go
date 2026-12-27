// Package dashblock is the dashboard.resource block of a flynn-plugin.json: what
// the web dashboard says and offers on the pages of a datastore. plugin:install
// checks a manifest with it. The dashboard checks an installed plugin with it once
// more, because the plugin may come from an older or another installer.
//
// The package needs the standard library only, so the dashboard can use it
// without the controller client.
package dashblock

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Resource is the block. The dashboard has no list of engines of its own to
// extend. The type name, its aliases and the names of the attachment URLs are
// not repeated here: they come from `addon`, and the title comes from
// `dashboard.card` (see Names).
//
// All of it is plain text for a page. The order of the fields is the order in
// which the dashboard sends them.
type Resource struct {
	// Noun follows the title: "database" gives "Delete Postgres database".
	Noun        string `json:"noun"`
	Description string `json:"description"`
	// Sizes describes the runtimes of this engine on the cluster page.
	Sizes    string   `json:"sizes,omitempty"`
	Env      Env      `json:"env"`
	Commands Commands `json:"commands"`
	// Sections are the pages the dashboard draws from the plugin's JSON API:
	// databases, users, followers, topics, groups. The dashboard ignores a
	// name it does not know. Backup, scale and slow queries have their own block.
	Sections []string `json:"sections,omitempty"`
	// CreateDatabases: one server holds many databases, and a user may add one.
	CreateDatabases bool `json:"create_databases,omitempty"`
	// UserRoles are what a new database user can be, the default first.
	UserRoles []UserRole `json:"user_roles,omitempty"`
	// AttachExisting offers an instance of another app under Attach existing.
	AttachExisting bool         `json:"attach_existing,omitempty"`
	Backup         *Backup      `json:"backup,omitempty"`
	Scale          *Scale       `json:"scale,omitempty"`
	SlowQueries    *SlowQueries `json:"slow_queries,omitempty"`
	Metrics        *Metrics     `json:"metrics,omitempty"`
}

// UserRole is a role in the database of the resource.
type UserRole struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Env names variables of a provision response.
type Env struct {
	// Instance names hold the name of the instance, the current name first.
	Instance []string `json:"instance"`
	Database string   `json:"database,omitempty"`
	User     string   `json:"user,omitempty"`
	Host     string   `json:"host,omitempty"`
	// Client names are copied to the app with the URL (certificates, SASL).
	Client []string `json:"client,omitempty"`
	// LegacyPrefix is what stood in place of the FLYNN_ prefix before, when it
	// is not that prefix without FLYNN_ (MONGO_ for FLYNN_MONGODB_).
	LegacyPrefix string `json:"legacy_prefix,omitempty"`
	// Overview limits the URL names on the Overview page. Empty shows all.
	Overview []string `json:"overview,omitempty"`
}

// Commands are the words after `flynn -a <app>`. A last word
// {instance} is replaced with the name of the instance.
type Commands struct {
	Connect string `json:"connect"`
	Dump    string `json:"dump,omitempty"`
	Restore string `json:"restore,omitempty"`
	Backups string `json:"backups,omitempty"`
}

// Backup adds the Backup page.
type Backup struct {
	// Scheduled backups are listed and restored by time. Otherwise a dump is a
	// file the user downloads and uploads.
	Scheduled bool   `json:"scheduled,omitempty"`
	File      string `json:"file"`
	Note      string `json:"note,omitempty"`
}

// Scale replaces the Followers page with a node count.
type Scale struct {
	// Field is the key of the count in the JSON body.
	Field string `json:"field"`
	Noun  string `json:"noun"`
	// Path is below the plugin's dashboard base_url. A part {instance} is the
	// name of the instance.
	Path string `json:"path"`
	// CountKey is the metric with the current count.
	CountKey string `json:"count_key"`
}

// SlowQueries adds the page for /dashboard/api/diagnostics.
type SlowQueries struct {
	Title string `json:"title"`
	Empty string `json:"empty,omitempty"`
	// Source is where the rows come from: "From <source> on <instance>".
	Source string `json:"source,omitempty"`
	// Otherwise ends that sentence with where they come from without it.
	Otherwise string `json:"otherwise,omitempty"`
}

// Metrics is about the series the plugin posts.
type Metrics struct {
	Empty string `json:"empty,omitempty"`
	// Overview is the order of the values on the Overview page.
	Overview []string `json:"overview,omitempty"`
	// Alert is the series a new alert starts with.
	Alert string `json:"alert,omitempty"`
	// Alerts are the series that an alert can watch.
	Alerts []AlertMetric `json:"alerts,omitempty"`
}

// AlertMetric is one series in the alert catalog.
type AlertMetric struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Unit        string `json:"unit,omitempty"`
	Description string `json:"description,omitempty"`
}

const (
	maxText = 500
	maxList = 64
)

var (
	slug        = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	envName     = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	flynnName   = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9_]*$`)
	flynnPrefix = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9_]*_$`)
	envPrefix   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_$`)
	urlName     = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_URL$`)
	// The value of such a variable is not for a page: an address has the password in it.
	secretName = regexp.MustCompile(`PASS|SECRET|TOKEN|CREDENTIAL|APIKEY|(^|_)(URL|URI|DSN|KEY|CERT|AUTH)(_|$)`)
	// A user copies the command into a shell, so nothing a shell acts on.
	command   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._:/-]*( \{instance\})?$`)
	fileName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	metricKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	roleName  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	// The path goes behind /api/plugin-ui/<plugin> with the user's session.
	pluginPath = regexp.MustCompile(`^(/([A-Za-z0-9_-]+|\{instance\}))+$`)
)

// plain is one line of text that a user can see. Characters that hide or reorder text are out.
func plain(s string) bool {
	return len(s) <= maxText && strings.ContainsFunc(s, visible) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// visible is false for spaces, for marks without a letter, and for the letters and the
// sign that look like a space (Hangul fillers, the Braille blank).
func visible(r rune) bool {
	return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) && !strings.ContainsRune("\u115f\u1160\u2800\u3164\uffa0", r)
}

// shown is the name of a variable whose value stands on a page.
func shown(name string) bool { return envName.MatchString(name) && !secretName.MatchString(name) }

// Names are what the dashboard takes for the block from the rest of the manifest.
type Names struct {
	Name  string // name of the plugin
	Title string // dashboard.card.title
	// Type, Provider and Aliases of addon: what else the datastore is called.
	Type, Provider string
	Aliases        []string
	// Prefix and Conventional of addon.env.
	Prefix, Conventional string
}

// Prefixes start every variable name that is the datastore's own.
func (r *Resource) Prefixes(prefix string) []string {
	out := []string{prefix}
	for _, name := range r.Env.Instance {
		out = append(out, name+"_")
	}
	return out
}

// Check says what is wrong with the block or with one of the names. What it
// cannot tell is whether another plugin has the same names.
func (r *Resource) Check(n Names) error {
	var err error
	// around is a field outside of the block.
	around := func(field, value string, required bool, ok func(string) bool, want string) {
		if err != nil || (value == "" && !required) {
			return
		}
		if value == "" {
			err = fmt.Errorf("%s is required", field)
		} else if !ok(value) {
			err = fmt.Errorf("%s must be %s", field, want)
		}
	}
	check := func(field, value string, required bool, ok func(string) bool, want string) {
		around("dashboard.resource."+field, value, required, ok, want)
	}
	line := fmt.Sprintf("one line of at most %d bytes that can be seen", maxText)
	text := func(field, value string, required bool) { check(field, value, required, plain, line) }
	short := func(field string, n int) {
		if err == nil && n > maxList {
			err = fmt.Errorf("%s has more than %d entries", field, maxList)
		}
	}

	const word = "lower-case letters, digits and - when the plugin has a dashboard.resource"
	around("name", n.Name, true, slug.MatchString, word)
	around("addon.type", n.Type, false, slug.MatchString, word)
	around("addon.provider", n.Provider, false, slug.MatchString, word)
	for _, alias := range n.Aliases {
		around("addon.aliases", alias, true, slug.MatchString, word)
	}
	// The dashboard has the type and the provider in the same list.
	short("addon.aliases with addon.type and addon.provider", len(n.Aliases)+min(1, len(n.Type))+min(1, len(n.Provider)))
	around("dashboard.card.title", n.Title, false, plain, line)
	around("addon.env.prefix", n.Prefix, true, flynnPrefix.MatchString, "a prefix such as FLYNN_FOO_")
	around("addon.env.conventional", n.Conventional, true, urlName.MatchString, "a name that ends with _URL")

	short("dashboard.resource.env.instance", len(r.Env.Instance))
	short("dashboard.resource.env.client", len(r.Env.Client))
	short("dashboard.resource.env.overview", len(r.Env.Overview))
	short("dashboard.resource.sections", len(r.Sections))
	short("dashboard.resource.user_roles", len(r.UserRoles))
	if m := r.Metrics; m != nil {
		short("dashboard.resource.metrics.overview", len(m.Overview))
		short("dashboard.resource.metrics.alerts", len(m.Alerts))
	}
	text("noun", r.Noun, true)
	text("description", r.Description, true)
	text("sizes", r.Sizes, false)

	if err == nil && len(r.Env.Instance) == 0 {
		return fmt.Errorf("dashboard.resource.env.instance is required")
	}
	for _, name := range r.Env.Instance {
		check("env.instance", name, true, flynnName.MatchString, "FLYNN_ names")
	}
	const value = "the name of a variable without an address or a secret, because the pages show its value"
	check("env.database", r.Env.Database, false, shown, value)
	check("env.user", r.Env.User, false, shown, value)
	check("env.host", r.Env.Host, false, shown, value)
	own := r.Prefixes(n.Prefix)
	for _, name := range r.Env.Client {
		check("env.client", name, true, func(s string) bool {
			for _, p := range own {
				if strings.HasPrefix(s, p) && envName.MatchString(s) {
					return true
				}
			}
			return false
		}, "names that start with "+strings.Join(own, " or "))
	}
	check("env.legacy_prefix", r.Env.LegacyPrefix, false, envPrefix.MatchString, "a prefix such as FOO_")
	for _, name := range r.Env.Overview {
		check("env.overview", name, true, urlName.MatchString, "names that end with _URL")
	}

	const words = "words after `flynn -a <app>`, with {instance} last or not at all"
	check("commands.connect", r.Commands.Connect, true, command.MatchString, words)
	check("commands.dump", r.Commands.Dump, false, command.MatchString, words)
	check("commands.restore", r.Commands.Restore, false, command.MatchString, words)
	check("commands.backups", r.Commands.Backups, false, command.MatchString, words)
	for _, s := range r.Sections {
		check("sections", s, true, slug.MatchString, "names such as users")
	}
	for _, role := range r.UserRoles {
		check("user_roles name", role.Name, true, roleName.MatchString, "a name such as readWrite")
		text("user_roles description", role.Description, false)
	}
	if b := r.Backup; b != nil {
		check("backup.file", b.File, true, fileName.MatchString, "a file name")
		text("backup.note", b.Note, false)
	}
	const key = "lower-case letters, digits and _"
	if s := r.Scale; s != nil {
		check("scale.field", s.Field, true, metricKey.MatchString, key)
		text("scale.noun", s.Noun, true)
		check("scale.path", s.Path, true, pluginPath.MatchString, "a path such as /clusters/{instance}/scale")
		check("scale.count_key", s.CountKey, true, metricKey.MatchString, key)
	}
	if s := r.SlowQueries; s != nil {
		text("slow_queries.title", s.Title, true)
		text("slow_queries.empty", s.Empty, false)
		text("slow_queries.source", s.Source, false)
		text("slow_queries.otherwise", s.Otherwise, false)
	}
	if m := r.Metrics; m != nil {
		text("metrics.empty", m.Empty, false)
		for _, k := range m.Overview {
			check("metrics.overview", k, true, metricKey.MatchString, key)
		}
		check("metrics.alert", m.Alert, false, metricKey.MatchString, key)
		for _, a := range m.Alerts {
			check("metrics.alerts key", a.Key, true, metricKey.MatchString, key)
			text("metrics.alerts label", a.Label, true)
			text("metrics.alerts unit", a.Unit, false)
			text("metrics.alerts description", a.Description, false)
		}
	}
	return err
}
