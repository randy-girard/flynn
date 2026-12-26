package plugin

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// DashboardResource is what the dashboard says and offers on the pages of a
// datastore: names, commands, tabs and metrics. The dashboard has no list of
// engines of its own to extend. The type name, its aliases and the names of
// the attachment URLs are not repeated here: they come from `addon`, and the
// title comes from `dashboard.card`.
//
// All of it is plain text for a page. The dashboard checks it again
// (internal/engine/check.go there), because the plugin may come from an older
// flynn. A block that passes here must pass there: the dashboard ignores one that
// does not, and only its log says so. What only the dashboard can check is
// whether another plugin has the same names.
type DashboardResource struct {
	// Noun follows the title: "database" gives "Delete Postgres database".
	Noun        string `json:"noun"`
	Description string `json:"description"`
	// Sizes describes the runtimes of this engine on the cluster page.
	Sizes    string                    `json:"sizes,omitempty"`
	Env      DashboardResourceEnv      `json:"env"`
	Commands DashboardResourceCommands `json:"commands"`
	// Sections are the pages the dashboard draws from the plugin's JSON API:
	// databases, users, followers, topics, groups. The dashboard ignores a
	// name it does not know. Backup, scale and slow queries have their own block.
	Sections []string `json:"sections,omitempty"`
	// CreateDatabases: one server holds many databases, and a user may add one.
	CreateDatabases bool `json:"create_databases,omitempty"`
	// UserRoles are what a new database user can be, the default first.
	UserRoles []DashboardUserRole `json:"user_roles,omitempty"`
	// AttachExisting offers an instance of another app under Attach existing.
	AttachExisting bool                  `json:"attach_existing,omitempty"`
	Backup         *DashboardBackup      `json:"backup,omitempty"`
	Scale          *DashboardScale       `json:"scale,omitempty"`
	SlowQueries    *DashboardSlowQueries `json:"slow_queries,omitempty"`
	Metrics        *DashboardMetrics     `json:"metrics,omitempty"`
}

// DashboardUserRole is a role in the database of the resource.
type DashboardUserRole struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// DashboardResourceEnv names variables of a provision response.
type DashboardResourceEnv struct {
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

// DashboardResourceCommands are the words after `flynn -a <app>`. A last word
// {instance} is replaced with the name of the instance.
type DashboardResourceCommands struct {
	Connect string `json:"connect"`
	Dump    string `json:"dump,omitempty"`
	Restore string `json:"restore,omitempty"`
	Backups string `json:"backups,omitempty"`
}

// DashboardBackup adds the Backup page.
type DashboardBackup struct {
	// Scheduled backups are listed and restored by time. Otherwise a dump is a
	// file the user downloads and uploads.
	Scheduled bool   `json:"scheduled,omitempty"`
	File      string `json:"file"`
	Note      string `json:"note,omitempty"`
}

// DashboardScale replaces the Followers page with a node count.
type DashboardScale struct {
	// Field is the key of the count in the JSON body.
	Field string `json:"field"`
	Noun  string `json:"noun"`
	// Path is below the plugin's dashboard base_url. A part {instance} is the
	// name of the instance.
	Path string `json:"path"`
	// CountKey is the metric with the current count.
	CountKey string `json:"count_key"`
}

// DashboardSlowQueries adds the page for /dashboard/api/diagnostics.
type DashboardSlowQueries struct {
	Title string `json:"title"`
	Empty string `json:"empty,omitempty"`
	// Source is where the rows come from: "From <source> on <instance>".
	Source string `json:"source,omitempty"`
	// Otherwise ends that sentence with where they come from without it.
	Otherwise string `json:"otherwise,omitempty"`
}

// DashboardMetrics is about the series the plugin posts.
type DashboardMetrics struct {
	Empty string `json:"empty,omitempty"`
	// Overview is the order of the values on the Overview page.
	Overview []string `json:"overview,omitempty"`
	// Alert is the series a new alert starts with.
	Alert string `json:"alert,omitempty"`
	// Alerts are the series that an alert can watch.
	Alerts []DashboardAlertMetric `json:"alerts,omitempty"`
}

// DashboardAlertMetric is one series in the alert catalog.
type DashboardAlertMetric struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Unit        string `json:"unit,omitempty"`
	Description string `json:"description,omitempty"`
}

const (
	maxDashboardText = 500
	maxDashboardList = 64
)

var (
	dashboardEnvName      = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	dashboardFlynnEnvName = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9_]*$`)
	dashboardEnvPrefix    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_$`)
	dashboardURLName      = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_URL$`)
	dashboardFlynnPrefix  = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9_]*_$`)
	// The value of such a variable is not for a page: an address has the password in it.
	dashboardSecretName = regexp.MustCompile(`PASS|SECRET|TOKEN|CREDENTIAL|APIKEY|(^|_)(URL|URI|DSN|KEY|CERT|AUTH)(_|$)`)
	// A user copies the command into a shell, so nothing a shell acts on.
	dashboardCommand = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._:/-]*( \{instance\})?$`)
	dashboardFile    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	dashboardKey     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	dashboardRole    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	dashboardSection = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	dashboardPath    = regexp.MustCompile(`^(/([A-Za-z0-9_-]+|\{instance\}))+$`)
)

// dashboardText is one line. Characters that hide or reorder text are out.
func dashboardText(s string) bool {
	return len(s) <= maxDashboardText && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// validate checks the block, and the names that the dashboard takes for it from
// the rest of the manifest: the plugin's name, the title of the card and addon.
func (r *DashboardResource) validate(name, title string, addon *AddonSpec) error {
	if r == nil {
		return nil
	}
	if addon == nil || addon.Env == nil || addon.Env.Prefix == "" {
		return fmt.Errorf("%s: dashboard.resource needs addon.env.prefix", ManifestName)
	}
	var err error
	// around is a field outside of the block.
	around := func(field, value string, required bool, ok func(string) bool, want string) {
		if err != nil || (value == "" && !required) {
			return
		}
		if value == "" {
			err = fmt.Errorf("%s: %s is required", ManifestName, field)
		} else if !ok(value) {
			err = fmt.Errorf("%s: %s must be %s", ManifestName, field, want)
		}
	}
	check := func(field, value string, required bool, ok func(string) bool, want string) {
		around("dashboard.resource."+field, value, required, ok, want)
	}
	text := func(field, value string, required bool) {
		check(field, value, required, dashboardText, fmt.Sprintf("one line of at most %d bytes", maxDashboardText))
	}
	const slug = "lower-case letters, digits and - when the plugin has a dashboard.resource"
	around("name", strings.ToLower(strings.TrimSpace(name)), true, dashboardSection.MatchString, slug)
	around("addon.type", addon.Type, false, dashboardSection.MatchString, slug)
	around("addon.provider", addon.Provider, false, dashboardSection.MatchString, slug)
	for _, alias := range addon.Aliases {
		around("addon.aliases", alias, true, dashboardSection.MatchString, slug)
	}
	// The dashboard counts the type and the provider too.
	if err == nil && len(addon.Aliases) > maxDashboardList-2 {
		err = fmt.Errorf("%s: addon.aliases has more than %d entries", ManifestName, maxDashboardList-2)
	}
	around("dashboard.card.title", title, false, dashboardText, fmt.Sprintf("one line of at most %d bytes", maxDashboardText))
	around("addon.env.prefix", addon.Env.Prefix, true, dashboardFlynnPrefix.MatchString, "a prefix such as FLYNN_FOO_")
	around("addon.env.conventional", addon.Env.Conventional, true, dashboardURLName.MatchString, "a name that ends with _URL")
	short := func(field string, n int) {
		if err == nil && n > maxDashboardList {
			err = fmt.Errorf("%s: dashboard.resource.%s has more than %d entries", ManifestName, field, maxDashboardList)
		}
	}
	short("env.instance", len(r.Env.Instance))
	short("env.client", len(r.Env.Client))
	short("env.overview", len(r.Env.Overview))
	short("sections", len(r.Sections))
	short("user_roles", len(r.UserRoles))
	if m := r.Metrics; m != nil {
		short("metrics.overview", len(m.Overview))
		short("metrics.alerts", len(m.Alerts))
	}
	text("noun", r.Noun, true)
	text("description", r.Description, true)
	text("sizes", r.Sizes, false)

	if err == nil && len(r.Env.Instance) == 0 {
		return fmt.Errorf("%s: dashboard.resource.env.instance is required", ManifestName)
	}
	own := []string{addon.Env.Prefix}
	for _, name := range r.Env.Instance {
		check("env.instance", name, true, dashboardFlynnEnvName.MatchString, "FLYNN_ names")
		own = append(own, name+"_")
	}
	const shown = "the name of a variable without an address or a secret, because the pages show its value"
	isShown := func(s string) bool { return dashboardEnvName.MatchString(s) && !dashboardSecretName.MatchString(s) }
	check("env.database", r.Env.Database, false, isShown, shown)
	check("env.user", r.Env.User, false, isShown, shown)
	check("env.host", r.Env.Host, false, isShown, shown)
	for _, name := range r.Env.Client {
		check("env.client", name, true, func(s string) bool {
			for _, p := range own {
				if strings.HasPrefix(s, p) && dashboardEnvName.MatchString(s) {
					return true
				}
			}
			return false
		}, "names that start with "+strings.Join(own, " or "))
	}
	check("env.legacy_prefix", r.Env.LegacyPrefix, false, dashboardEnvPrefix.MatchString, "a prefix such as FOO_")
	for _, name := range r.Env.Overview {
		check("env.overview", name, true, dashboardURLName.MatchString, "names that end with _URL")
	}

	const command = "words after `flynn -a <app>`, with {instance} last or not at all"
	check("commands.connect", r.Commands.Connect, true, dashboardCommand.MatchString, command)
	check("commands.dump", r.Commands.Dump, false, dashboardCommand.MatchString, command)
	check("commands.restore", r.Commands.Restore, false, dashboardCommand.MatchString, command)
	check("commands.backups", r.Commands.Backups, false, dashboardCommand.MatchString, command)
	for _, s := range r.Sections {
		check("sections", s, true, dashboardSection.MatchString, "names such as users")
	}
	for _, role := range r.UserRoles {
		check("user_roles name", role.Name, true, dashboardRole.MatchString, "a name such as readWrite")
		text("user_roles description", role.Description, false)
	}
	if b := r.Backup; b != nil {
		check("backup.file", b.File, true, dashboardFile.MatchString, "a file name")
		text("backup.note", b.Note, false)
	}
	const key = "lower-case letters, digits and _"
	if s := r.Scale; s != nil {
		check("scale.field", s.Field, true, dashboardKey.MatchString, key)
		text("scale.noun", s.Noun, true)
		check("scale.path", s.Path, true, dashboardPath.MatchString, "a path such as /clusters/{instance}/scale")
		check("scale.count_key", s.CountKey, true, dashboardKey.MatchString, key)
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
			check("metrics.overview", k, true, dashboardKey.MatchString, key)
		}
		check("metrics.alert", m.Alert, false, dashboardKey.MatchString, key)
		for _, a := range m.Alerts {
			check("metrics.alerts key", a.Key, true, dashboardKey.MatchString, key)
			text("metrics.alerts label", a.Label, true)
			text("metrics.alerts unit", a.Unit, false)
			text("metrics.alerts description", a.Description, false)
		}
	}
	return err
}
