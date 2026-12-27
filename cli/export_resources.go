package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/backup"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/resname"
)

// An app export must never leave out a database without saying so. Every
// resource attached to the app is either dumped into the archive or makes
// the export fail, unless --skip-databases is passed, which warns and records
// the resource in resources.json. Import then never copies a resource's
// connection env from the archive: the copy gets a new resource holding the
// restored data, or no connection at all.

type exportOptions struct {
	// SkipDatabases exports without the data of attached resources that
	// the export cannot dump, instead of failing.
	SkipDatabases bool
	// SkipAddons exports an app that has plugin add-ons (scheduler),
	// which the export cannot carry, instead of failing.
	SkipAddons bool
}

// exportResourceManifest is resources.json in an app export.
type exportResourceManifest struct {
	Resources []exportResource `json:"resources"`
	// DatabasesSkipped names the resources whose data is not in the
	// archive because the export ran with --skip-databases.
	DatabasesSkipped []string `json:"databases-skipped,omitempty"`
}

// exportAddonManifest is addons.json in an app export: the plugin add-ons
// the app had (flynn addons with backend plugin, such as scheduler) that
// are not in the archive because the export ran with --skip-addons. Import
// does not create them. It is its own entry, not part of resources.json: an
// older import reads a resources.json as the full list of the app's
// database env keys, and ignores an entry it does not know.
type exportAddonManifest struct {
	AddonsSkipped []string `json:"addons-skipped"`
}

type exportResource struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	ID       string `json:"id,omitempty"`
	// EnvKeys are the release env keys that belong to this resource's
	// attachment. Import drops them.
	EnvKeys []string `json:"env_keys,omitempty"`
	// Attachments are the names among EnvKeys under which the app reads the
	// resource (ANALYTICS_URL, FLYNN_POSTGRESQL_AMBER_URL), and
	// ConventionalURL is DATABASE_URL or REDIS_URL if it had that one too.
	// The import gives them to the new resource (EDGE-82). An older archive
	// has neither.
	Attachments     []string `json:"attachments,omitempty"`
	ConventionalURL string   `json:"conventional_url,omitempty"`
	// Data is the archive entry holding the resource's data, relative to
	// the app directory (postgres.dump, mysql.dump, resources/<name>.dump).
	Data    string `json:"data,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	// Hint is how to back up a resource the export cannot include.
	Hint string `json:"hint,omitempty"`
}

const (
	exportManifestEntry = "resources.json"
	exportAddonsEntry   = "addons.json"
	exportPostgresEntry = "postgres.dump"
	exportMysqlEntry    = "mysql.dump"
	exportResourceDir   = "resources/"
)

// The CLI of a plugin says with two actions that an export can include its
// resources (EDGE-82): export writes everything in the resource to stdout
// (stdout_file), and import loads that from stdin (stdin_file) into a new
// resource. import waits until the instance answers, and runs once. They are not
// in the usage of the plugin: only apps:export and apps:import run them. An entry
// of the archive that ends with exportStreamSuffix is what export wrote.
const (
	exportAction       = "export"
	importAction       = "import"
	exportStreamSuffix = ".export"
	// pluginWarning starts a line on stderr that the user must see.
	pluginWarning = "WARNING: "
)

// exportPluginDumpProviders are the providers without these actions whose dump
// streams the whole dataset to stdout and whose restore takes that stream back,
// so trying it again while the new instance starts is safe. A dump of the others
// goes to the cluster blobstore or has one database of several.
var exportPluginDumpProviders = map[string]bool{"redis": true}

var (
	// exportRunJob runs plugin dump and restore jobs. Tests replace it.
	exportRunJob            = runJob
	exportLogf              = log.Printf
	importRestoreTimeout    = 5 * time.Minute
	importRestoreRetryDelay = 5 * time.Second
)

type pluginResourceDump struct {
	spec   *plugin.CLI
	action *plugin.CLIAction
	name   string
	entry  string
	// file is what the action wrote, when it ran before the archive is written.
	file *os.File
}

// exportPlan is decided before anything is written, so an export that would
// leave out a database fails before it downloads layers.
type exportPlan struct {
	addons      exportAddonManifest
	manifest    exportResourceManifest
	legacyPG    *runConfig
	legacyMySQL *runConfig
	pluginDumps []pluginResourceDump
}

func planExport(client controller.Client, appName string, release *ct.Release, opts exportOptions) (*exportPlan, error) {
	plan := &exportPlan{}
	// The built-in appliances (FLYNN_POSTGRES / FLYNN_MYSQL on the app
	// release) keep the dump they always had.
	if release.Env["FLYNN_POSTGRES"] != "" {
		if config, err := getPgRunConfig(client, appName, release); err == nil {
			plan.legacyPG = config
		}
	}
	if release.Env["FLYNN_MYSQL"] != "" {
		if config, err := getMysqlRunConfig(client, appName, release); err == nil {
			plan.legacyMySQL = config
		}
	}

	// A plugin add-on (scheduler and its jobs) is not a controller
	// resource and the export has no way to carry it, so it gets the same
	// rule as a database: fail, or leave it out by name (EDGE-83). This
	// comes first: it needs no catalog and downloads nothing.
	if err := planExportAddons(client, appName, plan, opts); err != nil {
		return nil, err
	}

	resources, err := client.AppResourceList(appName)
	if err != nil {
		return nil, fmt.Errorf("error listing the app's resources: %s", err)
	}
	var (
		cat       *plugin.Catalog
		catErr    error
		catLoaded bool
		providers = map[string]string{}
		named     = map[string]bool{}
		missing   []exportResource
	)
	for _, res := range resources {
		if res == nil {
			continue
		}
		provider, ok := providers[res.ProviderID]
		if !ok {
			p, err := client.GetProvider(res.ProviderID)
			if err != nil {
				return nil, fmt.Errorf("error getting provider of resource %s: %s", resourceDisplayName(res), err)
			}
			provider = p.Name
			providers[res.ProviderID] = provider
		}
		envKeys, err := attachmentEnvKeys(release.Env, res.Env)
		if err != nil {
			return nil, fmt.Errorf("error reading the plugin catalog to export %s: %s", resourceDisplayName(res), err)
		}
		entry := exportResource{
			Name:     resourceDisplayName(res),
			Provider: provider,
			ID:       res.ID,
			EnvKeys:  envKeys,
		}
		if err := entry.setNames(release.Env, res.Env, named); err != nil {
			return nil, fmt.Errorf("error reading the plugin catalog to export %s: %s", entry.Name, err)
		}
		switch {
		case plan.legacyPG != nil && sameIdentity(res.Env, release.Env, "FLYNN_POSTGRES"):
			entry.Data = exportPostgresEntry
		case plan.legacyMySQL != nil && sameIdentity(res.Env, release.Env, "FLYNN_MYSQL"):
			entry.Data = exportMysqlEntry
		default:
			if !catLoaded {
				cat, catErr = clusterPluginCatalog()
				catLoaded = true
			}
			dump, hint := pluginDumpFor(cat, catErr, res, provider, appName, entry.Name)
			if dump != nil {
				entry.Data = dump.entry
				if plan.manifest.merge(entry) {
					continue
				}
				plan.pluginDumps = append(plan.pluginDumps, *dump)
			} else {
				entry.Hint = hint
				missing = append(missing, entry)
			}
		}
		plan.manifest.Resources = append(plan.manifest.Resources, entry)
	}

	if len(missing) == 0 {
		return plan, nil
	}
	if !opts.SkipDatabases {
		var b strings.Builder
		fmt.Fprintf(&b, "the export cannot include the data of %d resource(s) attached to %s:", len(missing), appName)
		for _, m := range missing {
			fmt.Fprintf(&b, "\n  %s (provider %s): %s", m.Name, m.Provider, m.Hint)
		}
		b.WriteString("\nBack the data up that way, then rerun with --skip-databases to export without it.")
		return nil, fmt.Errorf("%s", b.String())
	}
	for i := range plan.manifest.Resources {
		if r := &plan.manifest.Resources[i]; r.Data == "" {
			plan.manifest.skip(r)
		}
	}
	return plan, nil
}

// merge adds r to the resource with the same data, if there is one: after a promote
// two resources of an app are on one instance (NEW-65). The import then makes one
// resource with the names of both.
func (m *exportResourceManifest) merge(r exportResource) bool {
	for i := range m.Resources {
		have := &m.Resources[i]
		if have.Data != r.Data {
			continue
		}
		for _, k := range r.EnvKeys {
			if !slices.Contains(have.EnvKeys, k) {
				have.EnvKeys = append(have.EnvKeys, k)
			}
		}
		sort.Strings(have.EnvKeys)
		// Each name is in one of them (setNames).
		have.Attachments = append(have.Attachments, r.Attachments...)
		if have.ConventionalURL == "" {
			have.ConventionalURL = r.ConventionalURL
		}
		return true
	}
	return false
}

// skip leaves out the data of r for the reason in its Hint.
func (m *exportResourceManifest) skip(r *exportResource) {
	r.Data, r.Skipped = "", true
	m.DatabasesSkipped = append(m.DatabasesSkipped, r.Name)
	exportLogf("WARNING: --skip-databases: the export does not include the data of %s (provider %s): %s", r.Name, r.Provider, r.Hint)
}

// runExportActions runs the export actions before the archive says which
// resources it has: with --skip-databases one that fails is left out. Only the
// plugin can tell, in the job, that the login of the app cannot read a table, or
// that a new resource could not have a database of that name.
func (p *exportPlan) runExportActions(client controller.Client, bar backup.ProgressBar) {
	var dumps []pluginResourceDump
	for _, d := range p.pluginDumps {
		if d.action.Name == exportAction {
			f, err := takePluginDump(client, d, bar)
			if err != nil {
				for i := range p.manifest.Resources {
					if r := &p.manifest.Resources[i]; r.Data == d.entry {
						r.Hint = err.Error()
						p.manifest.skip(r)
					}
				}
				continue
			}
			d.file = f
		}
		dumps = append(dumps, d)
	}
	p.pluginDumps = dumps
}

// close removes the files of runExportActions.
func (p *exportPlan) close() {
	for _, d := range p.pluginDumps {
		if d.file != nil {
			d.file.Close()
			os.Remove(d.file.Name())
		}
	}
}

func planExportAddons(client controller.Client, appName string, plan *exportPlan, opts exportOptions) error {
	addons, err := client.ListPluginAddons(appName)
	if err != nil {
		// a controller from before plugin add-ons has none
		if errors.Is(err, controller.ErrNotFound) {
			return nil
		}
		// The controller asks every installed add-on plugin, so one that
		// is down fails the list. --skip-addons exports anyway.
		if opts.SkipAddons {
			exportLogf("WARNING: --skip-addons: could not list the app's plugin add-ons (%s); none are in the export, and it does not say which the app had.", err)
			return nil
		}
		return fmt.Errorf("error listing the app's plugin add-ons: %s\nAn add-on plugin that is down fails this list. Rerun with --skip-addons to export without add-ons.", err)
	}
	var names []string
	for _, a := range addons {
		if a == nil {
			continue
		}
		name := a.Name
		if name == "" {
			name = a.Type
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	if !opts.SkipAddons {
		return fmt.Errorf("the export cannot include %d plugin add-on(s) of %s: %s.\nAn add-on and what it holds are not in an export, and the import does not create them. Save what you need to set up again on the copy with the add-on's own commands (for the scheduler: `flynn -a %s scheduler:list`), then rerun with --skip-addons to export without them.",
			len(names), appName, strings.Join(names, ", "), appName)
	}
	plan.addons.AddonsSkipped = names
	for _, n := range names {
		exportLogf("WARNING: --skip-addons: the export does not include the plugin add-on %s or what it holds; an app imported from it will not have it.", n)
	}
	return nil
}

// warnSkippedAddons tells an import which add-ons the source app had that
// the new app does not.
func warnSkippedAddons(addons *exportAddonManifest, appName string) {
	if addons == nil {
		return
	}
	for _, n := range addons.AddonsSkipped {
		n = printableName(n)
		exportLogf("WARNING: the export does not include the plugin add-on %s (left out with --skip-addons); %s does not have it. Add it with `flynn -a %s addons:create %s` and set it up again; the export holds none of its settings.", n, appName, appName, n)
	}
}

func sameIdentity(resourceEnv, releaseEnv map[string]string, key string) bool {
	v := strings.TrimSpace(resourceEnv[key])
	return v != "" && v == strings.TrimSpace(releaseEnv[key])
}

// attachmentEnvKeys are the release env keys addons:destroy would unset for
// this resource.
func attachmentEnvKeys(releaseEnv, resourceEnv map[string]string) ([]string, error) {
	engines, err := enginesOf(resourceEnv)
	if err != nil {
		return nil, err
	}
	unset := engines.UnsetAttachment(releaseEnv, resourceEnv)
	keys := make([]string, 0, len(unset))
	for k := range unset {
		if _, ok := releaseEnv[k]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// setNames records the names of the resource in the release. named are those
// of the resources before it: after a promote two of them can have one URL.
func (r *exportResource) setNames(releaseEnv, resourceEnv map[string]string, named map[string]bool) error {
	engines, err := enginesOf(resourceEnv)
	if err != nil {
		return err
	}
	names, conventional := engines.AttachmentNames(releaseEnv, resourceEnv)
	for _, name := range names {
		if !named[name] {
			named[name] = true
			r.Attachments = append(r.Attachments, name)
		}
	}
	if conventional != "" && !named[conventional] {
		named[conventional] = true
		r.ConventionalURL = conventional
	}
	return nil
}

func pluginCLIForResource(cat *plugin.Catalog, res *ct.Resource) *plugin.CLI {
	if cat == nil {
		return nil
	}
	for i := range cat.Commands {
		if pluginResourceMatches(&cat.Commands[i], res) {
			return &cat.Commands[i]
		}
	}
	return nil
}

// streamActions are the export and import actions of a plugin, or nil if it does
// not have both.
func streamActions(spec *plugin.CLI) (export, load *plugin.CLIAction) {
	export, load = pluginAction(spec, exportAction), pluginAction(spec, importAction)
	if export == nil || export.StdoutFile == "" || load == nil || load.StdinFile == "" {
		return nil, nil
	}
	return export, load
}

func pluginAction(spec *plugin.CLI, name string) *plugin.CLIAction {
	if spec == nil {
		return nil
	}
	return spec.MatchScopedAction(map[string]bool{name: true}, plugin.CLIScopeApp, plugin.CLIScopeAccount)
}

// pluginDumpFor is the dump export runs for a plugin resource, or nil and
// how to back the resource up by hand.
func pluginDumpFor(cat *plugin.Catalog, catErr error, res *ct.Resource, provider, appName, name string) (*pluginResourceDump, string) {
	if catErr != nil {
		return nil, fmt.Sprintf("the plugin catalog could not be read (%s), so the export cannot dump it", catErr)
	}
	spec := pluginCLIForResource(cat, res)
	if spec == nil {
		return nil, "no installed plugin CLI publishes a dump for this provider"
	}
	if export, _ := streamActions(spec); export != nil {
		if role := res.Env[spec.ResourceEnv+"_ROLE"]; strings.EqualFold(role, "follower") {
			return nil, fmt.Sprintf("it is a follower, and a copy of it would not follow anything. Add a follower to the imported app with flynn addons:create %s --follow <the new resource>", provider)
		}
		return &pluginResourceDump{spec: spec, action: export, name: name, entry: exportResourceDir + name + exportStreamSuffix}, ""
	}
	dump := pluginAction(spec, "dump")
	if dump == nil || len(dump.Args) == 0 {
		return nil, fmt.Sprintf("flynn %s has no dump command", spec.Command)
	}
	restore := pluginAction(spec, "restore")
	if exportPluginDumpProviders[provider] && dump.StdoutFile != "" && restore != nil && restore.StdinFile != "" {
		return &pluginResourceDump{spec: spec, action: dump, name: name, entry: exportResourceDir + name + ".dump"}, ""
	}
	if dump.StdoutFile != "" {
		return nil, fmt.Sprintf("dump it with flynn -a %s %s:dump %s %s <file> and restore that file into the imported app's new resource", appName, spec.Command, name, dump.StdoutFile)
	}
	return nil, fmt.Sprintf("dump it with flynn -a %s %s:dump %s (the dump is stored in the cluster blobstore, not in this export)", appName, spec.Command, name)
}

func pluginJobArgs(name string) *docopt.Args {
	return &docopt.Args{String: map[string]string{"<name>": name}, Bool: map[string]bool{}}
}

// takePluginDump runs the plugin's dump job and returns its stdout as a file. The
// caller removes it.
func takePluginDump(client controller.Client, d pluginResourceDump, bar backup.ProgressBar) (f *os.File, err error) {
	config, err := pluginJobConfig(client, d.spec, d.action, pluginJobArgs(d.name))
	if err != nil {
		return nil, fmt.Errorf("error dumping %s: %s", d.name, err)
	}
	f, err = ioutil.TempFile("", "flynn-export-resource-")
	if err != nil {
		return nil, fmt.Errorf("error creating temp file: %s", err)
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
			f = nil
		}
	}()

	var stderr bytes.Buffer
	config.ReleaseEnv = d.action.ReleaseEnv
	config.Data = d.action.Data
	config.Exit = false
	config.Stdin = strings.NewReader("")
	config.Stdout = f
	if bar != nil {
		config.Stdout = io.MultiWriter(f, bar)
	}
	config.Stderr = &stderr
	if err := exportRunJob(client, *config); err != nil {
		return f, fmt.Errorf("error dumping %s with the %s action of flynn %s: %s%s", d.name, d.action.Name, d.spec.Command, err, stderrDetail(&stderr))
	}
	logPluginWarnings(d.name, &stderr)
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return f, fmt.Errorf("error getting size of the %s dump: %s", d.name, err)
	}
	if size == 0 {
		return f, fmt.Errorf("error dumping %s: the %s action of flynn %s wrote nothing%s", d.name, d.action.Name, d.spec.Command, stderrDetail(&stderr))
	}
	return f, nil
}

// writePluginDump writes the dump of a resource to its entry.
func writePluginDump(client controller.Client, tw *backup.TarWriter, d pluginResourceDump, bar backup.ProgressBar) error {
	f := d.file
	if f == nil {
		var err error
		if f, err = takePluginDump(client, d, bar); err != nil {
			if d.action.Name == exportAction {
				err = fmt.Errorf("%s\nRerun with --skip-databases to export without what cannot be dumped.", err)
			}
			return err
		}
		defer f.Close()
		defer os.Remove(f.Name())
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("error getting size of the %s dump: %s", d.name, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking the %s dump: %s", d.name, err)
	}
	if err := tw.WriteHeader(d.entry, int(size)); err != nil {
		return fmt.Errorf("error writing header for %s: %s", d.entry, err)
	}
	if _, err := io.Copy(tw, f); err != nil {
		return fmt.Errorf("error writing %s: %s", d.entry, err)
	}
	return nil
}

// logPluginWarnings shows what a job that worked says about the resource name: what
// the plugin left out.
func logPluginWarnings(name string, stderr *bytes.Buffer) {
	for _, line := range strings.Split(stderr.String(), "\n") {
		if text, ok := strings.CutPrefix(strings.TrimSpace(line), pluginWarning); ok {
			exportLogf("WARNING: %s: %s", name, printable(text))
		}
	}
}

// printable replaces what a terminal takes as a command: the output of a job can have
// the names that a tenant gave to what is in a database.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return '?'
		}
		return r
	}, s)
}

// printableName is printable for a name from an archive: anyone can have made one, and
// a name has no lines.
func printableName(s string) string {
	return strings.NewReplacer("\n", "?", "\t", "?").Replace(printable(s))
}

// makePrintable changes the names in m that an import prints. No name that an export
// writes changes. Data stays: it is the path in the archive.
func (m *exportResourceManifest) makePrintable() {
	for i := range m.Resources {
		r := &m.Resources[i]
		r.Name, r.Provider = printableName(r.Name), printableName(r.Provider)
	}
}

func stderrDetail(b *bytes.Buffer) string {
	s := printable(strings.TrimSpace(b.String()))
	if s == "" {
		return ""
	}
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return ": " + s
}

// databaseEnvKey reports whether an env var from an archive with no
// resources.json (an export made before EDGE-49) is a database connection,
// so import must not copy it.
func databaseEnvKey(k, v string) bool {
	switch k {
	case "FLYNN_POSTGRES", "FLYNN_MYSQL", "FLYNN_REDIS", "FLYNN_MONGO", "FLYNN_MONGODB", "FLYNN_KAFKA", "FLYNN_CLICKHOUSE",
		"DATABASE_URL", "POSTGRES_URL", "REDIS_URL", "MYSQL_URL", "MONGODB_URL", "MONGO_URL", "KAFKA_URL", "CLICKHOUSE_URL",
		"PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE",
		"MYSQL_HOST", "MYSQL_PORT", "MYSQL_USER", "MYSQL_PWD", "MYSQL_PASSWORD", "MYSQL_DATABASE",
		"REDIS_HOST", "REDIS_PORT", "REDIS_PASSWORD":
		return true
	}
	for _, p := range []string{"FLYNN_POSTGRESQL_", "FLYNN_POSTGRES_", "FLYNN_REDIS_", "FLYNN_MYSQL_", "FLYNN_MONGODB_", "FLYNN_MONGO_", "FLYNN_KAFKA_", "FLYNN_CLICKHOUSE_"} {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	if !strings.HasSuffix(k, "_URL") {
		return false
	}
	scheme := strings.ToLower(v)
	if i := strings.Index(scheme, "://"); i > 0 {
		scheme = scheme[:i]
	} else {
		return false
	}
	switch scheme {
	case "postgres", "postgresql", "mysql", "mysql2", "mariadb", "redis", "rediss", "mongodb", "mongodb+srv", "clickhouse", "kafka":
		return true
	}
	return false
}

// importDropDatabaseEnv removes the source app's database connection env from
// the imported release. With a manifest the export named each resource's
// keys; an older archive falls back to databaseEnvKey.
func importDropDatabaseEnv(env map[string]string, manifest *exportResourceManifest) []string {
	drop := map[string]bool{}
	if manifest != nil {
		for _, r := range manifest.Resources {
			for _, k := range r.EnvKeys {
				drop[k] = true
			}
		}
	} else {
		for k, v := range env {
			if databaseEnvKey(k, v) {
				drop[k] = true
			}
		}
	}
	var dropped []string
	for k := range drop {
		if _, ok := env[k]; ok {
			delete(env, k)
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return dropped
}

// restoredAttachments are the env of the attachments that give the new app the
// copy of r, one for each name that the source app had for it. all are the
// resources of the archive.
func restoredAttachments(engines resname.Engines, releaseEnv, resourceEnv map[string]string, r exportResource, all []exportResource) []map[string]string {
	var envs []map[string]string
	for _, name := range r.Attachments {
		envs = append(envs, engines.MergeAttachment(releaseEnv, resourceEnv, strings.TrimSuffix(name, "_URL"), r.ConventionalURL != ""))
	}
	if len(envs) > 0 {
		return envs
	}
	// The attachment gets a color, and the conventional URL if that is free.
	// What another resource had is not, also when its data was left out.
	taken := map[string]string{}
	for _, other := range all {
		for _, name := range append(other.Attachments, other.ConventionalURL) {
			taken[name] = other.Name
		}
	}
	delete(taken, r.ConventionalURL)
	maps.Copy(taken, releaseEnv)
	return append(envs, engines.MergeAttachment(taken, resourceEnv, "", true))
}

// cannotRestore says why this cluster can restore no resource like r, or is nil. It
// is known before anything is made.
func cannotRestore(cat *plugin.Catalog, catErr error, r exportResource) error {
	if catErr != nil {
		return fmt.Errorf("error reading the plugin catalog to restore %s: %s", r.Name, catErr)
	}
	addon := cat.AddonByProvider(r.Provider)
	if addon == nil || addon.Backend != plugin.BackendResource {
		return fmt.Errorf("cannot restore %s: no installed plugin provisions %s resources", r.Name, r.Provider)
	}
	if !strings.HasSuffix(r.Data, exportStreamSuffix) || addon.App == "" {
		return nil
	}
	for i := range cat.Commands {
		if _, load := streamActions(&cat.Commands[i]); cat.Commands[i].App == addon.App && load == nil {
			return noImport(r)
		}
	}
	return nil
}

func noImport(r exportResource) error {
	return fmt.Errorf("cannot restore %s: the installed %s plugin has no import for it. Import again after an operator has run flynn-host plugin:update %s", r.Name, r.Provider, r.Provider)
}

// checkRestores returns the resources of an archive that this cluster cannot
// restore, by their data. dumps are the files of the archive.
func checkRestores(resources []exportResource, dumps map[string]*os.File) map[string]error {
	var (
		cat    *plugin.Catalog
		catErr error
		failed map[string]error
	)
	for _, r := range resources {
		if !strings.HasPrefix(r.Data, exportResourceDir) {
			continue
		}
		if cat == nil && catErr == nil {
			cat, catErr = clusterPluginCatalog()
		}
		err := cannotRestore(cat, catErr, r)
		if dumps[r.Data] == nil {
			err = fmt.Errorf("export lists %s for %s, but the archive does not contain it", printableName(r.Data), r.Name)
		}
		if err != nil {
			if failed == nil {
				failed = map[string]error{}
			}
			failed[r.Data] = err
		}
	}
	return failed
}

// importFailure is what an import does about a database that did not load.
type importFailure struct {
	client controller.Client
	app    string
	// skip is --skip-databases.
	skip bool
}

// leaveOut returns the error of the import, or nil when it goes on without the
// data of name. res is the new resource, if one was made: it is deleted, because it
// can have a part of the data.
func (f importFailure) leaveOut(name, provider string, res *ct.Resource, err error) error {
	if !f.skip {
		return fmt.Errorf("%s\nThe new app %s is not complete. Delete it with flynn -a %s apps:destroy before you import again. --skip-databases imports the app without the data that does not load.", err, f.app, f.app)
	}
	exportLogf("WARNING: --skip-databases: %s does not have the data of %s (provider %s): %s", f.app, name, provider, err)
	if res == nil {
		return nil
	}
	if _, err := f.client.DeleteResource(provider, res.ID); err != nil {
		newName := resourceDisplayName(res)
		exportLogf("WARNING: %s, which can have a part of the data, could not be deleted: %s. Delete it with flynn -a %s addons:destroy %s", newName, err, f.app, newName)
	}
	return nil
}

// restorePluginResource provisions a new resource from the same provider on
// the imported app and restores the archived dump into it. It returns the
// resource, also with an error if one was made, and the attachment env for the
// new release.
func restorePluginResource(client controller.Client, app *ct.App, releaseEnv map[string]string, r exportResource, all []exportResource, dump *os.File) (map[string]string, *ct.Resource, error) {
	cat, err := clusterPluginCatalog()
	if err := cannotRestore(cat, err, r); err != nil {
		return nil, nil, err
	}
	addon := cat.AddonByProvider(r.Provider)
	rtCat, err := databaseRuntimeCatalog(client)
	if err != nil {
		return nil, nil, fmt.Errorf("error restoring %s: %w", r.Name, err)
	}
	var in plugin.CreateInput
	if len(r.Attachments) > 0 {
		in.As = strings.TrimSuffix(r.Attachments[0], "_URL")
	}
	raw, err := addon.ProvisionConfig(in, rtCat)
	if err != nil {
		return nil, nil, fmt.Errorf("error building the %s config to restore %s: %s", addon.Type, r.Name, err)
	}
	msg := json.RawMessage(raw)
	res, err := client.ProvisionResource(&ct.ResourceReq{ProviderID: addon.Provider, Apps: []string{app.ID}, Config: &msg})
	if err != nil {
		return nil, nil, fmt.Errorf("error provisioning a %s resource to restore %s: %s", addon.Type, r.Name, err)
	}
	if err := fillPluginResource(client, cat, addon, res, r, dump); err != nil {
		return nil, res, err
	}
	merged := map[string]string{}
	for _, env := range restoredAttachments(cat.Engines(), releaseEnv, res.Env, r, all) {
		attach := make(map[string]*string, len(env))
		for k, v := range env {
			merged[k] = v
			attach[k] = &v
		}
		if err := recordAddonAttachment(client, addon, res, attach); err != nil {
			return nil, res, fmt.Errorf("error recording the %s attachment: %s", resourceDisplayName(res), err)
		}
	}
	return merged, res, nil
}

// fillPluginResource restores the dump into the new resource res.
func fillPluginResource(client controller.Client, cat *plugin.Catalog, addon *plugin.AddonSpec, res *ct.Resource, r exportResource, dump *os.File) error {
	newName := resourceDisplayName(res)
	spec := pluginCLIForResource(cat, res)
	if strings.HasSuffix(r.Data, exportStreamSuffix) {
		_, load := streamActions(spec)
		if load == nil {
			return noImport(r)
		}
		exportLogf("Restoring %s into the new %s resource %s when it has started.", r.Name, addon.Type, newName)
		if err := runPluginRestore(client, spec, load, newName, dump); err != nil {
			return fmt.Errorf("error restoring %s into %s: %s", r.Name, newName, err)
		}
		return nil
	}
	restore := pluginAction(spec, "restore")
	if restore == nil || restore.StdinFile == "" {
		return fmt.Errorf("cannot restore %s into %s: the %s plugin has no restore command that reads a dump", r.Name, newName, r.Provider)
	}
	exportLogf("Restoring %s into the new %s resource %s.", r.Name, addon.Type, newName)
	deadline := time.Now().Add(importRestoreTimeout)
	for attempt := 1; ; attempt++ {
		err := runPluginRestore(client, spec, restore, newName, dump)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("error restoring %s into %s after %d attempts: %s", r.Name, newName, attempt, err)
		}
		if attempt == 1 {
			exportLogf("Waiting for %s to start before restoring (%s).", newName, err)
		}
		time.Sleep(importRestoreRetryDelay)
	}
}

func runPluginRestore(client controller.Client, spec *plugin.CLI, action *plugin.CLIAction, name string, dump *os.File) error {
	if _, err := dump.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking the dump: %s", err)
	}
	config, err := pluginJobConfig(client, spec, action, pluginJobArgs(name))
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	config.ReleaseEnv = action.ReleaseEnv
	config.Data = action.Data
	config.Exit = false
	config.Stdin = dump
	config.Stdout = ioutil.Discard
	config.Stderr = &stderr
	if err := exportRunJob(client, *config); err != nil {
		return fmt.Errorf("%s%s", err, stderrDetail(&stderr))
	}
	logPluginWarnings(name, &stderr)
	return nil
}
