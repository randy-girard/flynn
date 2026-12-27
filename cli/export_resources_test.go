package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flynn/go-docopt"
	cfg "github.com/randy-girard/flynn/cli/config"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/plugin"
	router "github.com/randy-girard/flynn/router/types"
)

const (
	e49PG       = "postgresql-cedar-21320"
	e49Redis    = "redis-estuary-54554"
	e49PGURL    = "postgres://u:secret@leader.postgresql-cedar-21320.discoverd:5432/db"
	e49RedisURL = "redis://:secret@leader.redis-estuary-54554.discoverd:6379"
)

// e49Catalog is the part of the plugin catalog export and import read: the
// pg and redis CLI specs (dump/restore actions as the plugins publish them)
// and the redis add-on type.
func e49Catalog() *plugin.Catalog {
	return &plugin.Catalog{
		Commands: []plugin.CLI{
			{
				Command:     "pg",
				App:         "postgres-plugin",
				ResourceEnv: "FLYNN_POSTGRES",
				Actions: []plugin.CLIAction{
					{Name: "dump", Args: []string{"/bin/flynn-postgres-api", "task", "dump", "${resource}"}, Scope: plugin.CLIScopeApp},
					{Name: "restore", Args: []string{"/bin/flynn-postgres-api", "task", "restore", "${resource}"}, Append: "<timestamp>", Scope: plugin.CLIScopeApp},
				},
			},
			{
				Command:     "redis",
				App:         "redis-plugin",
				ResourceEnv: "FLYNN_REDIS",
				Actions: []plugin.CLIAction{
					{
						Name:       "dump",
						Args:       []string{"/bin/dump-flynn-redis", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}"},
						Env:        map[string]string{"REDISCLI_AUTH": "${app.REDIS_PASSWORD}"},
						ReleaseEnv: true,
						StdoutFile: "--file",
						Scope:      plugin.CLIScopeApp,
					},
					{
						Name:      "restore",
						Args:      []string{"/bin/restore-flynn-redis", "-h", "${app.REDIS_HOST|leader.${resource}.discoverd}"},
						Env:       map[string]string{"APPLIANCE_KEY": "${resource.APPLIANCE_KEY}"},
						StdinFile: "--file",
						Scope:     plugin.CLIScopeApp,
					},
				},
			},
		},
		Addons: []plugin.AddonSpec{
			{
				Type:     "redis",
				Verbs:    []string{"create", "destroy", "attach", "detach"},
				Backend:  plugin.BackendResource,
				Provider: "redis",
				Env:      &plugin.AddonEnv{Prefix: "FLYNN_REDIS_", Conventional: "REDIS_URL"},
			},
		},
	}
}

func withCatalog(t *testing.T, cat *plugin.Catalog) {
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return cat, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
}

// fakeJob replaces the plugin dump/restore job runner.
func withExportRunJob(t *testing.T, fn func(runConfig) error) *[]runConfig {
	var calls []runConfig
	prev := exportRunJob
	exportRunJob = func(_ controller.Client, c runConfig) error {
		calls = append(calls, c)
		return fn(c)
	}
	t.Cleanup(func() { exportRunJob = prev })
	return &calls
}

// dbExportClient serves an app whose release carries plugin attachment env
// and whose resources are plugin Postgres and/or Redis, the shape seen live
// for an app after addons:create postgres and addons:create redis.
type dbExportClient struct {
	controller.Client
	env       map[string]string
	resources []*ct.Resource
	// addons are the app's plugin add-ons (flynn addons, backend plugin);
	// addonsErr is what listing them returns.
	addons    []*ct.PluginAddon
	addonsErr error
}

func (c dbExportClient) ListPluginAddons(string) ([]*ct.PluginAddon, error) {
	return c.addons, c.addonsErr
}

func (c dbExportClient) GetApp(name string) (*ct.App, error) {
	return &ct.App{ID: "app-id", Name: name}, nil
}

func (c dbExportClient) AppRouteList(string) ([]*router.Route, error) { return nil, nil }

func (c dbExportClient) GetAppRelease(name string) (*ct.Release, error) {
	switch name {
	case "demo", "app-id":
		env := make(map[string]string, len(c.env))
		for k, v := range c.env {
			env[k] = v
		}
		return &ct.Release{ID: "rel-1", Env: env}, nil
	case "blobstore":
		return &ct.Release{ID: "blob-rel"}, nil
	case "postgres":
		return &ct.Release{ID: "appliance-pg-rel"}, nil
	case e49PG, e49Redis:
		return &ct.Release{ID: "inst-rel-" + name}, nil
	}
	return nil, controller.ErrNotFound
}

func (c dbExportClient) GetFormation(string, string) (*ct.Formation, error) {
	return nil, controller.ErrNotFound
}

func (c dbExportClient) AppResourceList(string) ([]*ct.Resource, error) { return c.resources, nil }

func (c dbExportClient) GetProvider(id string) (*ct.Provider, error) {
	return &ct.Provider{ID: id, Name: strings.TrimPrefix(id, "prov-")}, nil
}

func pluginPGResource() *ct.Resource {
	return &ct.Resource{ID: "res-pg", ProviderID: "prov-postgres", Env: map[string]string{
		"FLYNN_POSTGRES":             e49PG,
		"FLYNN_POSTGRESQL_GREEN_URL": e49PGURL,
		"FLYNN_POSTGRES_ROLE":        "primary",
	}}
}

func pluginRedisResource() *ct.Resource {
	return &ct.Resource{ID: "res-redis", ProviderID: "prov-redis", Env: map[string]string{
		"FLYNN_REDIS":           e49Redis,
		"FLYNN_REDIS_AMBER_URL": e49RedisURL,
		"FLYNN_REDIS_ROLE":      "primary",
	}}
}

func pgAppEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":               e49PGURL,
		"FLYNN_POSTGRESQL_GREEN_URL": e49PGURL,
		"FLYNN_POSTGRES_ROLE":        "primary",
		"PORT":                       "8080",
	}
}

func redisAppEnv() map[string]string {
	return map[string]string{
		"REDIS_URL":             e49RedisURL,
		"FLYNN_REDIS_AMBER_URL": e49RedisURL,
		"FLYNN_REDIS_ROLE":      "primary",
		"PORT":                  "8080",
	}
}

func exportDBArgs(file string, skip bool) *docopt.Args {
	return &docopt.Args{
		String: map[string]string{"--file": file},
		Bool:   map[string]bool{"--quiet": true, "--skip-databases": skip},
	}
}

func tarFiles(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("export is not a complete tar: %s", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = data
	}
}

func readExportManifest(t *testing.T, files map[string][]byte) exportResourceManifest {
	t.Helper()
	raw, ok := files["demo/resources.json"]
	if !ok {
		t.Fatalf("export has no resources.json: %v", sortedNames(files))
	}
	var m exportResourceManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("resources.json: %s", err)
	}
	return m
}

func sortedNames(files map[string][]byte) []string {
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// EDGE-49: an app with a plugin Postgres and no FLYNN_POSTGRES used to export
// app.json, routes.json and release.json and exit 0.
func TestExportFailsWhenAttachedDatabaseCannotBeDumped(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	dir := t.TempDir()
	path := filepath.Join(dir, "app.tar")
	client := dbExportClient{env: pgAppEnv(), resources: []*ct.Resource{pluginPGResource()}}
	err := runExport(exportDBArgs(path, false), client)
	if err == nil {
		t.Fatalf("export of an app with a plugin Postgres it cannot dump succeeded: %v", sortedNames(tarFiles(t, path)))
	}
	for _, want := range []string{e49PG, "provider postgres", "flynn -a demo pg:dump " + e49PG, "--skip-databases"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Fatalf("failed export left %s (stat err %v)", path, serr)
	}
	assertNoExportTemp(t, dir)
}

// The built-in appliance (FLYNN_POSTGRES and PG* on the app release) keeps
// the postgres.dump it always had, and its resource counts as exported.
func TestExportPlanKeepsLegacyPostgresDump(t *testing.T) {
	env := map[string]string{
		"FLYNN_POSTGRES": "postgres", "PGHOST": "leader.postgres.discoverd", "PGUSER": "u",
		"PGPASSWORD": "p", "PGDATABASE": "db", "DATABASE_URL": "postgres://u:p@leader.postgres.discoverd/db",
	}
	res := &ct.Resource{ID: "res-legacy", ProviderID: "prov-postgres", Env: map[string]string{}}
	for k, v := range env {
		res.Env[k] = v
	}
	client := dbExportClient{env: env, resources: []*ct.Resource{res}}
	release, _ := client.GetAppRelease("demo")
	plan, err := planExport(client, "demo", release, exportOptions{})
	if err != nil {
		t.Fatalf("plan: %s", err)
	}
	if plan.legacyPG == nil || plan.legacyPG.Release != "appliance-pg-rel" {
		t.Fatalf("legacy pg config = %+v", plan.legacyPG)
	}
	if len(plan.manifest.Resources) != 1 || plan.manifest.Resources[0].Data != "postgres.dump" || len(plan.pluginDumps) != 0 {
		t.Fatalf("manifest = %+v", plan.manifest)
	}
	if got := strings.Join(plan.manifest.Resources[0].EnvKeys, ","); got != "DATABASE_URL,FLYNN_POSTGRES,PGDATABASE,PGHOST,PGPASSWORD,PGUSER" {
		t.Fatalf("env_keys = %s", got)
	}
}

func TestExportFailsWhenCatalogIsUnavailable(t *testing.T) {
	withExportApp(t, "demo")
	// TestMain's catalog stub fails, like a cluster whose plugin apps cannot be read.
	client := dbExportClient{env: redisAppEnv(), resources: []*ct.Resource{pluginRedisResource()}}
	err := exportApp(client, io.Discard, nil, exportOptions{})
	if err == nil || !strings.Contains(err.Error(), e49Redis) || !strings.Contains(err.Error(), "provider redis") {
		t.Fatalf("err = %v, want a failure naming %s and its provider", err, e49Redis)
	}
}

// emptyAppClient has an app that nobody has pushed to. The real client returns an empty
// release beside the error, and asks for all formations when it gets no release ID.
type emptyAppClient struct{ dbExportClient }

func (emptyAppClient) GetAppRelease(string) (*ct.Release, error) {
	return &ct.Release{}, controller.ErrNotFound
}

func (emptyAppClient) GetFormation(string, string) (*ct.Formation, error) {
	return nil, errors.New("json: cannot unmarshal array into Go value of type types.Formation")
}

func TestExportOfAnAppWithoutARelease(t *testing.T) {
	withExportApp(t, "empty")
	withCatalog(t, e49Catalog())
	path := filepath.Join(t.TempDir(), "app.tar")
	if err := runExport(exportDBArgs(path, false), emptyAppClient{}); err != nil {
		t.Fatal(err)
	}
	files := tarFiles(t, path)
	if _, ok := files["empty/app.json"]; !ok || len(files) != 2 {
		t.Errorf("files %v", len(files))
	}
}

type emptyAddonClient struct{ emptyAppClient }

func (emptyAddonClient) ListPluginAddons(string) ([]*ct.PluginAddon, error) {
	return []*ct.PluginAddon{{Type: "scheduler"}}, nil
}

// Its plugin add-ons were left out without a word.
func TestExportOfAnAppWithoutAReleaseNamesItsAddons(t *testing.T) {
	withExportApp(t, "empty")
	var logs, out bytes.Buffer
	withLogOutput(t, &logs)
	if err := exportApp(emptyAddonClient{}, io.Discard, nil, exportOptions{}); err == nil || !strings.Contains(err.Error(), "scheduler") {
		t.Fatalf("error %v", err)
	}
	if err := exportApp(emptyAddonClient{}, &out, nil, exportOptions{SkipAddons: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "empty/"+exportAddonsEntry) || !strings.Contains(logs.String(), "scheduler") {
		t.Errorf("the export does not say what it leaves out: %s", logs.String())
	}
}

func TestExportSkipDatabasesWarnsAndRecordsSkipped(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	path := filepath.Join(t.TempDir(), "app.tar")
	client := dbExportClient{env: pgAppEnv(), resources: []*ct.Resource{pluginPGResource()}}
	var logs bytes.Buffer
	withLogOutput(t, &logs)
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatalf("export --skip-databases: %s", err)
	}
	files := tarFiles(t, path)
	m := readExportManifest(t, files)
	if len(m.DatabasesSkipped) != 1 || m.DatabasesSkipped[0] != e49PG {
		t.Fatalf("databases-skipped = %v", m.DatabasesSkipped)
	}
	if len(m.Resources) != 1 || !m.Resources[0].Skipped || m.Resources[0].Data != "" || m.Resources[0].Provider != "postgres" {
		t.Fatalf("resources = %+v", m.Resources)
	}
	keys := strings.Join(m.Resources[0].EnvKeys, ",")
	if keys != "DATABASE_URL,FLYNN_POSTGRESQL_GREEN_URL,FLYNN_POSTGRES_ROLE" {
		t.Fatalf("env_keys = %s", keys)
	}
	if _, ok := files["demo/postgres.dump"]; ok {
		t.Fatal("skipped database has a dump")
	}
	if !strings.Contains(logs.String(), "WARNING") || !strings.Contains(logs.String(), e49PG) {
		t.Fatalf("no warning naming the skipped resource: %q", logs.String())
	}
}

func TestExportIncludesPluginRedisDump(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	calls := withExportRunJob(t, func(c runConfig) error {
		_, err := c.Stdout.Write([]byte("REDIS0011-fake-rdb"))
		return err
	})
	path := filepath.Join(t.TempDir(), "app.tar")
	client := dbExportClient{env: redisAppEnv(), resources: []*ct.Resource{pluginRedisResource()}}
	if err := runExport(exportDBArgs(path, false), client); err != nil {
		t.Fatalf("export: %s", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("dump jobs = %d, want 1", len(*calls))
	}
	c := (*calls)[0]
	// NEW-44: the controller runs the dump in the resource's release.
	if c.App != "demo" || c.Release != "" || c.Plugin == nil || c.Plugin.Resource != e49Redis || c.Plugin.API || len(c.Args) == 0 || c.Args[0] != "/bin/dump-flynn-redis" {
		t.Fatalf("dump job = app %q release %q plugin %+v args %v", c.App, c.Release, c.Plugin, c.Args)
	}
	if c.Exit {
		t.Fatal("dump job would exit the CLI when it finishes")
	}
	files := tarFiles(t, path)
	entry := "resources/" + e49Redis + ".dump"
	if got := string(files["demo/"+entry]); got != "REDIS0011-fake-rdb" {
		t.Fatalf("%s = %q (entries %v)", entry, got, sortedNames(files))
	}
	m := readExportManifest(t, files)
	if len(m.Resources) != 1 || m.Resources[0].Data != entry || m.Resources[0].Skipped || len(m.DatabasesSkipped) != 0 {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestExportFailsWhenPluginDumpFails(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stderr, "redis-cli produced an empty dump\n")
		return RunExitError(1)
	})
	client := dbExportClient{env: redisAppEnv(), resources: []*ct.Resource{pluginRedisResource()}}
	err := exportApp(client, io.Discard, nil, exportOptions{})
	if err == nil || !strings.Contains(err.Error(), e49Redis) || !strings.Contains(err.Error(), "empty dump") {
		t.Fatalf("err = %v, want the dump failure for %s", err, e49Redis)
	}
}

func withLogOutput(t *testing.T, w io.Writer) {
	t.Helper()
	prev := exportLogf
	exportLogf = func(format string, args ...interface{}) {
		io.WriteString(w, strings.TrimSpace(fmt.Sprintf(format, args...))+"\n")
	}
	t.Cleanup(func() { exportLogf = prev })
}

// importClient records what apps:import creates.
type importClient struct {
	controller.Client
	app        *ct.App
	release    *ct.Release
	provisions []*ct.ResourceReq
	resources  []*ct.Resource
	newRes     *ct.Resource
	queue      []*ct.Resource // the resources of the next provisions

	deleted   []string
	deleteErr error

	owner                  string // of an app that names none
	sentOwner, sentCreator string
}

func (c *importClient) DeleteResource(provider, id string) (*ct.Resource, error) {
	c.deleted = append(c.deleted, provider+"/"+id)
	return nil, c.deleteErr
}

func (c *importClient) CreateApp(app *ct.App) error {
	app.ID = "new-app-id"
	c.sentOwner, c.sentCreator = app.OwnerAccount, app.CreatedBy
	if app.OwnerAccount == "" {
		app.OwnerAccount = c.owner
	}
	c.app = app
	return nil
}

func (c *importClient) GetApp(string) (*ct.App, error) {
	cp := *c.app
	return &cp, nil
}

func (c *importClient) UpdateAppMeta(app *ct.App) error {
	c.app.Meta = app.Meta
	return nil
}

func (c *importClient) CreateRelease(appID string, r *ct.Release) error {
	r.ID = "new-rel"
	cp := *r
	cp.Env = make(map[string]string, len(r.Env))
	for k, v := range r.Env {
		cp.Env[k] = v
	}
	c.release = &cp
	return nil
}

func (c *importClient) SetAppRelease(string, string) error { return nil }

func (c *importClient) ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error) {
	c.provisions = append(c.provisions, req)
	if len(c.queue) > 0 {
		c.newRes, c.queue = c.queue[0], c.queue[1:]
	}
	c.resources = append(c.resources, c.newRes)
	return c.newRes, nil
}

func (c *importClient) AppResourceList(string) ([]*ct.Resource, error) { return c.resources, nil }

func (c *importClient) ListDBRuntimes() (*dbruntime.Catalog, error) {
	return &dbruntime.Catalog{}, nil
}

func (c *importClient) GetAppRelease(name string) (*ct.Release, error) {
	if c.newRes != nil && name == c.newRes.Env["FLYNN_REDIS"] {
		return &ct.Release{ID: "inst-rel-" + name, Env: map[string]string{"APPLIANCE_KEY": "new-appliance-key"}}, nil
	}
	return nil, controller.ErrNotFound
}

type tarEntry struct {
	name string
	data []byte
}

func writeTestArchive(t *testing.T, entries ...tarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.tar")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: "e49-src/" + e.name, Mode: 0600, Size: int64(len(e.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func jsonEntry(t *testing.T, name string, v interface{}) tarEntry {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return tarEntry{name, data}
}

func importArgs(file string, keep bool) *docopt.Args {
	return &docopt.Args{
		String: map[string]string{"--file": file, "--name": "e49-copy", "--jobs": "4"},
		Bool:   map[string]bool{"--quiet": true, "--keep-database-env": keep},
	}
}

// sourceEnv is the release env of the live EDGE-49 source app plus one plain
// setting and one non-database URL that import must keep.
func sourceEnv() map[string]string {
	env := map[string]string{"API_URL": "https://api.example.com/v1"}
	for k, v := range pgAppEnv() {
		env[k] = v
	}
	for k, v := range redisAppEnv() {
		env[k] = v
	}
	return env
}

func sourceApp() *ct.App {
	return &ct.App{ID: "src-id", Name: "e49-src", Meta: map[string]string{
		metaAddonAttachments: `{"GREEN":{"addon":"` + e49PG + `","resource_id":"res-pg","env_key":"FLYNN_POSTGRESQL_GREEN_URL"}}`,
		"other":              "kept",
	}}
}

// An archive names the account and the creator of the source app. A user may
// not create an app for them, and on another cluster they are nobody, so the
// import does not send them (CORE-30-F1).
func TestImportDoesNotSendTheOwnerOfTheSource(t *testing.T) {
	prev := clusterConf
	t.Cleanup(func() { clusterConf = prev })
	src := sourceApp()
	src.OwnerAccount, src.CreatedBy = "user:source", "source"
	owned := writeTestArchive(t, jsonEntry(t, "app.json", src))
	unowned := writeTestArchive(t, jsonEntry(t, "app.json", sourceApp()))
	for _, tc := range []struct {
		name, archive, flag, context string
		given                        string // by the controller, to an app with no owner
		want                         string
		warns                        bool
	}{
		{"a user", owned, "", "", "user:me", "", false},
		{"the cluster key", owned, "", "", "", "", true},
		{"the cluster key, no owner in the archive", unowned, "", "", "", "", false},
		{"--owner", owned, "org:acme", "user:ctx", "", "org:acme", false},
		{"the account of flynn context", owned, "", "user:ctx", "", "user:ctx", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterConf = &cfg.Cluster{Context: tc.context}
			log := captureExportLog(t)
			args := importArgs(tc.archive, false)
			args.String["--owner"] = tc.flag
			client := &importClient{owner: tc.given}
			if err := runImport(args, client); err != nil {
				t.Fatal(err)
			}
			if client.sentOwner != tc.want || client.sentCreator != "" {
				t.Errorf("sent owner %q, creator %q; want owner %q", client.sentOwner, client.sentCreator, tc.want)
			}
			want := ""
			if tc.warns {
				want = "WARNING: e49-src belonged to the account user:source, and e49-copy belongs to no account. To give it one, import with --owner or run flynn apps:transfer.\n"
			}
			if log.String() != want {
				t.Errorf("printed %q, want %q", log.String(), want)
			}
		})
	}
	t.Run("an owner that cannot be found", func(t *testing.T) {
		clusterConf = &cfg.Cluster{}
		args := importArgs(owned, false)
		args.String["--owner"] = "nobody"
		client := &importClient{}
		if err := runImport(args, client); err == nil || client.app != nil {
			t.Errorf("error %v, app %v", err, client.app)
		}
	})
}

func envKeys(env map[string]string) string {
	var keys []string
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// EDGE-49: an archive made by the old export (no resources.json) carries the
// source app's DATABASE_URL, and the old import copied it, so the copy wrote
// into the source database.
func TestImportDropsSourceDatabaseEnv(t *testing.T) {
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: sourceEnv()}),
	)
	client := &importClient{}
	if err := runImport(importArgs(path, false), client); err != nil {
		t.Fatalf("import: %s", err)
	}
	if client.release == nil {
		t.Fatal("no release created")
	}
	if got := envKeys(client.release.Env); got != "API_URL,PORT" {
		t.Fatalf("imported env keys = %s, want API_URL,PORT (the source app's database env must not be copied)", got)
	}
	if _, ok := client.app.Meta[metaAddonAttachments]; ok {
		t.Fatal("imported app kept the source app's add-on attachment records")
	}
	if client.app.Meta["other"] != "kept" {
		t.Fatalf("app meta = %v", client.app.Meta)
	}
	if len(client.provisions) != 0 {
		t.Fatalf("provisioned %d resources", len(client.provisions))
	}
}

func TestImportKeepDatabaseEnvFlagKeepsSourceEnv(t *testing.T) {
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: sourceEnv()}),
	)
	client := &importClient{}
	if err := runImport(importArgs(path, true), client); err != nil {
		t.Fatalf("import: %s", err)
	}
	if got, want := envKeys(client.release.Env), envKeys(sourceEnv()); got != want {
		t.Fatalf("imported env keys = %s, want %s", got, want)
	}
}

// With resources.json the export names the env each resource owns, so an
// unrelated database URL the user set by hand stays.
func TestImportManifestDropsOnlyResourceEnv(t *testing.T) {
	env := pgAppEnv()
	env["EXTERNAL_DATABASE_URL"] = "postgres://u:p@db.example.com/x"
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: env}),
		jsonEntry(t, "resources.json", exportResourceManifest{
			Resources: []exportResource{{
				Name: e49PG, Provider: "postgres", ID: "res-pg", Skipped: true,
				EnvKeys: []string{"DATABASE_URL", "FLYNN_POSTGRESQL_GREEN_URL", "FLYNN_POSTGRES_ROLE"},
			}},
			DatabasesSkipped: []string{e49PG},
		}),
	)
	client := &importClient{}
	if err := runImport(importArgs(path, false), client); err != nil {
		t.Fatalf("import: %s", err)
	}
	if got := envKeys(client.release.Env); got != "EXTERNAL_DATABASE_URL,PORT" {
		t.Fatalf("imported env keys = %s", got)
	}
}

func TestImportRestoresPluginRedisDumpIntoNewResource(t *testing.T) {
	withCatalog(t, e49Catalog())
	prevDelay := importRestoreRetryDelay
	importRestoreRetryDelay = time.Millisecond
	t.Cleanup(func() { importRestoreRetryDelay = prevDelay })
	prevApp := flagApp
	t.Cleanup(func() { flagApp = prevApp })

	const newName = "redis-harbor-11111"
	const newURL = "redis://:newsecret@leader.redis-harbor-11111.discoverd:6379"
	entry := "resources/" + e49Redis + ".dump"
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: redisAppEnv()}),
		jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{{
			Name: e49Redis, Provider: "redis", ID: "res-redis", Data: entry,
			EnvKeys: []string{"FLYNN_REDIS_AMBER_URL", "FLYNN_REDIS_ROLE", "REDIS_URL"},
		}}}),
		tarEntry{entry, []byte("REDIS0011-fake-rdb")},
	)
	client := &importClient{newRes: &ct.Resource{ID: "new-res", ProviderID: "prov-redis", Apps: []string{"new-app-id"}, Env: map[string]string{
		"FLYNN_REDIS":          newName,
		"FLYNN_REDIS_BLUE_URL": newURL,
		"REDIS_URL":            newURL,
	}}}
	attempts := 0
	var stdin []string
	calls := withExportRunJob(t, func(c runConfig) error {
		attempts++
		data, _ := io.ReadAll(c.Stdin)
		stdin = append(stdin, string(data))
		if attempts == 1 {
			io.WriteString(c.Stderr, "curl: (6) Could not resolve host\n")
			return RunExitError(6)
		}
		return nil
	})
	if err := runImport(importArgs(path, false), client); err != nil {
		t.Fatalf("import: %s", err)
	}
	if len(client.provisions) != 1 || client.provisions[0].ProviderID != "redis" || strings.Join(client.provisions[0].Apps, ",") != "new-app-id" {
		t.Fatalf("provisions = %+v", client.provisions)
	}
	if len(*calls) != 2 {
		t.Fatalf("restore attempts = %d, want 2 (one retry while the new instance starts)", len(*calls))
	}
	c := (*calls)[1]
	if c.App != "e49-copy" || len(c.Args) == 0 || c.Args[0] != "/bin/restore-flynn-redis" || c.Env["APPLIANCE_KEY"] != "new-appliance-key" || c.Exit {
		t.Fatalf("restore job = app %q args %v env keys %s exit %v", c.App, c.Args, envKeys(c.Env), c.Exit)
	}
	for i, s := range stdin {
		if s != "REDIS0011-fake-rdb" {
			t.Fatalf("restore attempt %d read %q", i+1, s)
		}
	}
	if got := client.release.Env["REDIS_URL"]; got != newURL {
		t.Fatalf("REDIS_URL = %q, want the new resource's URL", got)
	}
	for k, v := range client.release.Env {
		if v == e49RedisURL {
			t.Fatalf("%s still points at the source Redis", k)
		}
	}
	if _, ok := client.release.Env["FLYNN_REDIS_AMBER_URL"]; ok {
		t.Fatal("source attachment key copied")
	}
	if flagApp != prevApp {
		t.Fatalf("flagApp left at %q", flagApp)
	}
}

func TestImportFailsWhenRestoreNeverSucceeds(t *testing.T) {
	withCatalog(t, e49Catalog())
	prevDelay, prevTimeout := importRestoreRetryDelay, importRestoreTimeout
	importRestoreRetryDelay, importRestoreTimeout = time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { importRestoreRetryDelay, importRestoreTimeout = prevDelay, prevTimeout })
	prevApp := flagApp
	t.Cleanup(func() { flagApp = prevApp })

	entry := "resources/" + e49Redis + ".dump"
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: redisAppEnv()}),
		jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{{
			Name: e49Redis, Provider: "redis", Data: entry, EnvKeys: []string{"REDIS_URL"},
		}}}),
		tarEntry{entry, []byte("REDIS0011-fake-rdb")},
	)
	client := &importClient{newRes: &ct.Resource{ID: "new-res", ProviderID: "prov-redis", Env: map[string]string{"FLYNN_REDIS": "redis-harbor-11111"}}}
	withExportRunJob(t, func(c runConfig) error { return errors.New("connection refused") })
	err := runImport(importArgs(path, false), client)
	if err == nil || !strings.Contains(err.Error(), "redis-harbor-11111") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v, want the restore failure naming the new resource", err)
	}
	if client.release != nil {
		t.Fatal("release created after a failed restore")
	}
}

func TestDatabaseEnvKeyHeuristic(t *testing.T) {
	drop := map[string]string{
		"DATABASE_URL":                  "postgres://x",
		"REDIS_URL":                     "redis://x",
		"FLYNN_POSTGRES":                "postgres",
		"FLYNN_MYSQL":                   "mysql",
		"FLYNN_REDIS":                   "redis-x",
		"FLYNN_POSTGRESQL_GREEN_URL":    "postgres://x",
		"FLYNN_MONGODB_RED_URL":         "mongodb://x",
		"PGHOST":                        "leader.postgres.discoverd",
		"PGPASSWORD":                    "p",
		"MYSQL_PWD":                     "p",
		"ANALYTICS_URL":                 "postgresql://x",
		"PG_WILLOW_ACMAOS_DATABASE_URL": "postgres://x",
		"CACHE_URL":                     "rediss://x",
	}
	for k, v := range drop {
		if !databaseEnvKey(k, v) {
			t.Errorf("%s=%s kept", k, v)
		}
	}
	keep := map[string]string{
		"PORT":       "8080",
		"API_URL":    "https://api.example.com",
		"SECRET_KEY": "postgres://not-a-url-key",
		"SLUG_URL":   "http://blobstore.discoverd/x",
	}
	for k, v := range keep {
		if databaseEnvKey(k, v) {
			t.Errorf("%s=%s dropped", k, v)
		}
	}
}

// EDGE-83: a plugin add-on (scheduler) is not a controller resource. An app
// that has one used to export and import with exit 0, and the copy had no
// add-on and no scheduled jobs.
func TestExportFailsWhenAppHasPluginAddon(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	dir := t.TempDir()
	path := filepath.Join(dir, "app.tar")
	client := dbExportClient{env: map[string]string{}, addons: []*ct.PluginAddon{{Type: "scheduler", Name: "scheduler"}}}
	err := runExport(exportDBArgs(path, false), client)
	if err == nil {
		t.Fatalf("export of an app with a scheduler add-on succeeded: %v", sortedNames(tarFiles(t, path)))
	}
	for _, want := range []string{"scheduler", "--skip-addons"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Fatalf("failed export left %s (stat err %v)", path, serr)
	}
	// --skip-databases is about data, not add-ons
	if err := runExport(exportDBArgs(path, true), client); err == nil {
		t.Fatal("--skip-databases let an app with a plugin add-on export")
	}
}

func TestExportSkipAddonsWarnsAndRecordsSkipped(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	logs := captureExportLog(t)
	path := filepath.Join(t.TempDir(), "app.tar")
	client := dbExportClient{env: map[string]string{}, addons: []*ct.PluginAddon{{Type: "scheduler", Name: "scheduler"}}}
	args := exportDBArgs(path, false)
	args.Bool["--skip-addons"] = true
	if err := runExport(args, client); err != nil {
		t.Fatal(err)
	}
	files := tarFiles(t, path)
	var m exportAddonManifest
	if err := json.Unmarshal(files["demo/addons.json"], &m); err != nil {
		t.Fatalf("addons.json: %v (%v)", err, sortedNames(files))
	}
	if len(m.AddonsSkipped) != 1 || m.AddonsSkipped[0] != "scheduler" {
		t.Fatalf("addons-skipped = %v, want [scheduler]", m.AddonsSkipped)
	}
	// An import from before EDGE-83 takes a resources.json for the full
	// list of the app's database env keys; one written only for add-ons
	// would make it keep a hand-set DATABASE_URL.
	if _, ok := files["demo/resources.json"]; ok {
		t.Fatal("an app without resources got a resources.json")
	}
	if !strings.Contains(logs.String(), "scheduler") || !strings.Contains(logs.String(), "WARNING") {
		t.Fatalf("no warning for the skipped add-on: %q", logs.String())
	}
}

// The export fails closed when the add-ons cannot be listed, and an app
// without add-ons exports as before (a controller without the add-on API
// answers 404).
func TestExportPluginAddonListErrors(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	path := filepath.Join(t.TempDir(), "app.tar")
	err := runExport(exportDBArgs(path, false), dbExportClient{env: map[string]string{}, addonsErr: errors.New("boom")})
	if err == nil || !strings.Contains(err.Error(), "add-ons") {
		t.Fatalf("err = %v, want a failure to list add-ons", err)
	}
	if err := runExport(exportDBArgs(path, false), dbExportClient{env: map[string]string{}, addonsErr: controller.ErrNotFound}); err != nil {
		t.Fatalf("a controller without the add-on API failed the export: %v", err)
	}
	for _, n := range []string{"demo/resources.json", "demo/addons.json"} {
		if _, ok := tarFiles(t, path)[n]; ok {
			t.Fatalf("an app without resources or add-ons got %s", n)
		}
	}
	// one add-on plugin that is down fails the list for every app:
	// --skip-addons exports anyway and says so
	logs := captureExportLog(t)
	args := exportDBArgs(path, false)
	args.Bool["--skip-addons"] = true
	if err := runExport(args, dbExportClient{env: map[string]string{}, addonsErr: errors.New("boom")}); err != nil {
		t.Fatalf("--skip-addons did not export when the add-ons could not be listed: %v", err)
	}
	if !strings.Contains(logs.String(), "could not list") {
		t.Fatalf("no warning: %q", logs.String())
	}
	if !strings.Contains(err.Error(), "--skip-addons") {
		t.Fatalf("the list error does not name --skip-addons: %v", err)
	}
}

// Import says which add-ons the copy does not have.
func TestImportWarnsAboutSkippedAddons(t *testing.T) {
	logs := captureExportLog(t)
	warnSkippedAddons(&exportAddonManifest{AddonsSkipped: []string{"scheduler"}}, "copy")
	if !strings.Contains(logs.String(), "scheduler") || !strings.Contains(logs.String(), "copy") {
		t.Fatalf("log = %q", logs.String())
	}
}

// captureExportLog collects what export and import log.
func captureExportLog(t *testing.T) *strings.Builder {
	t.Helper()
	var b strings.Builder
	prev := exportLogf
	exportLogf = func(format string, args ...interface{}) {
		fmt.Fprintf(&b, format+"\n", args...)
	}
	t.Cleanup(func() { exportLogf = prev })
	return &b
}

const (
	frobOld    = "frobdb-harbor-48291"
	frobOldURL = "frob://u:old@leader.frobdb-harbor-48291.discoverd:7654/db"
)

// frobCatalog has the plugin of an engine that flynn has no rules for. Its dump
// is a stream.
func frobCatalog() *plugin.Catalog {
	return &plugin.Catalog{
		Commands: []plugin.CLI{{
			Command: "frobdb", App: "frobdb-plugin", ResourceEnv: "FLYNN_FROBDB",
			Actions: []plugin.CLIAction{
				{Name: "dump", Args: []string{"/bin/dump"}, StdoutFile: "--file", Scope: plugin.CLIScopeApp},
				{Name: "restore", Args: []string{"/bin/restore"}, StdinFile: "--file", Scope: plugin.CLIScopeApp},
			},
		}},
		Addons: []plugin.AddonSpec{{
			Type: "frobdb", Provider: "frobdb", Backend: plugin.BackendResource, Verbs: []string{"create"},
			Env: &plugin.AddonEnv{Prefix: "FLYNN_FROBDB_", Conventional: "FROBDB_URL", Client: []string{"FLYNN_FROBDB_LEADER"}},
		}},
	}
}

// The export names every variable of an engine from a manifest, so the import
// drops them. Without the names it fails, also with --skip-databases: the copy
// would use the database of the source app.
func TestExportOfAnEngineFromAManifest(t *testing.T) {
	withExportApp(t, "demo")
	client := dbExportClient{
		// The app has the name of the leader from before a promote.
		env: map[string]string{"FROBDB_URL": frobOldURL, "FLYNN_FROBDB_AMBER_URL": frobOldURL, "FLYNN_FROBDB_LEADER": frobOld, "FLYNN_FROBDB_OWN": "kept", "PORT": "8080"},
		resources: []*ct.Resource{{ID: "res-frob", ProviderID: "prov-frobdb", Env: map[string]string{
			"FLYNN_FROBDB": frobOld, "FLYNN_FROBDB_AMBER_URL": frobOldURL,
		}}},
	}
	withCatalog(t, frobCatalog())
	path := filepath.Join(t.TempDir(), "app.tar")
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatal(err)
	}
	m := readExportManifest(t, tarFiles(t, path))
	if len(m.Resources) != 1 || strings.Join(m.Resources[0].EnvKeys, ",") != "FLYNN_FROBDB_AMBER_URL,FLYNN_FROBDB_LEADER,FROBDB_URL" {
		t.Errorf("resources = %+v", m.Resources)
	}

	fetchPluginCatalog = func() (*plugin.Catalog, error) { return nil, errors.New("controller is down") }
	err := runExport(exportDBArgs(filepath.Join(t.TempDir(), "app.tar"), true), client)
	if err == nil || !strings.Contains(err.Error(), "to export res-frob: controller is down") {
		t.Errorf("without the catalog: %v", err)
	}
}

func TestImportRestoresAnEngineFromAManifest(t *testing.T) {
	withCatalog(t, frobCatalog())
	prevApp := flagApp
	t.Cleanup(func() { flagApp = prevApp })
	const newURL = "frob://u:new@leader.frobdb-ridge-11111.discoverd:7654/db"
	entry := "resources/" + frobOld + ".dump"
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: map[string]string{"FROBDB_URL": frobOldURL, "PORT": "8080"}}),
		jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{{Name: frobOld, Provider: "frobdb", Data: entry, EnvKeys: []string{"FROBDB_URL"}}}}),
		tarEntry{entry, []byte("frob-dump")},
	)
	client := &importClient{newRes: &ct.Resource{ID: "new-res", ProviderID: "prov-frobdb", Apps: []string{"new-app-id"}, Env: map[string]string{
		"FLYNN_FROBDB": "frobdb-ridge-11111", "FLYNN_FROBDB_BLUE_URL": newURL, "FROBDB_URL": newURL,
	}}}
	withExportRunJob(t, func(runConfig) error { return nil })
	if err := runImport(importArgs(path, false), client); err != nil {
		t.Fatal(err)
	}
	env := client.release.Env
	if env["FROBDB_URL"] != newURL || env["FLYNN_FROBDB_BLUE_URL"] != newURL || env["PORT"] != "8080" {
		t.Errorf("env %v", env)
	}
}

// namesApp has two Redis resources: one attached as ANALYTICS and as SESSIONS,
// and one with a color and REDIS_URL.
func namesApp() dbExportClient {
	const cacheURL = "redis://:secret@leader.redis-canyon-22222.discoverd:6379"
	return dbExportClient{
		env: map[string]string{
			"ANALYTICS_URL": e49RedisURL, "SESSIONS_URL": e49RedisURL, "FLYNN_REDIS_ROLE": "primary",
			"FLYNN_REDIS_MAGENTA_URL": cacheURL, "REDIS_URL": cacheURL, "PORT": "8080",
		},
		resources: []*ct.Resource{
			{ID: "res-1", ProviderID: "prov-redis", Env: map[string]string{"FLYNN_REDIS": e49Redis, "ANALYTICS_URL": e49RedisURL, "FLYNN_REDIS_ROLE": "primary"}},
			{ID: "res-2", ProviderID: "prov-redis", Env: map[string]string{"FLYNN_REDIS": "redis-canyon-22222", "FLYNN_REDIS_MAGENTA_URL": cacheURL}},
		},
	}
}

// EDGE-82: an app reads its databases by the names of their attachments, so
// the copy gets the same names, and REDIS_URL stays with the resource that had
// it. The first restored resource took it before.
func TestImportKeepsAttachmentNames(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, e49Catalog())
	withExportRunJob(t, func(c runConfig) error {
		if c.Stdout != nil {
			io.WriteString(c.Stdout, "dump")
		}
		return nil
	})
	path := filepath.Join(t.TempDir(), "app.tar")
	if err := runExport(exportDBArgs(path, false), namesApp()); err != nil {
		t.Fatal(err)
	}
	m := readExportManifest(t, tarFiles(t, path))
	if len(m.Resources) != 2 {
		t.Fatalf("resources = %+v", m.Resources)
	}
	for i, want := range []string{"ANALYTICS_URL,SESSIONS_URL ", "FLYNN_REDIS_MAGENTA_URL REDIS_URL"} {
		if got := fmt.Sprint(strings.Join(m.Resources[i].Attachments, ","), " ", m.Resources[i].ConventionalURL); got != want {
			t.Errorf("resource %d: attachments %q, want %q", i, got, want)
		}
	}

	const url1, url2 = "redis://:n1@leader.redis-one-1.discoverd:6379", "redis://:n2@leader.redis-two-2.discoverd:6379"
	for _, tc := range []struct {
		name    string
		archive func(m *exportResourceManifest)
		want    map[string]string
		as      []string
	}{
		{"names", func(*exportResourceManifest) {}, map[string]string{
			"ANALYTICS_URL": url1, "SESSIONS_URL": url1, "FLYNN_REDIS_MAGENTA_URL": url2, "REDIS_URL": url2, "PORT": "8080",
		}, []string{"ANALYTICS", "FLYNN_REDIS_MAGENTA"}},
		// an archive of an older CLI
		{"no names", func(m *exportResourceManifest) {
			for i := range m.Resources {
				m.Resources[i].Attachments, m.Resources[i].ConventionalURL = nil, ""
			}
		}, map[string]string{
			"FLYNN_REDIS_BLUE_URL": url1, "REDIS_URL": url1, "FLYNN_REDIS_GREEN_URL": url2, "PORT": "8080",
		}, []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := m
			m.Resources = append([]exportResource{}, m.Resources...)
			tc.archive(&m)
			var entries []tarEntry
			for _, r := range m.Resources {
				entries = append(entries, tarEntry{r.Data, []byte("dump")})
			}
			client := &importClient{queue: []*ct.Resource{
				{ID: "new-1", ProviderID: "prov-redis", Env: map[string]string{"FLYNN_REDIS": "redis-one-1", "FLYNN_REDIS_BLUE_URL": url1, "REDIS_URL": url1}},
				{ID: "new-2", ProviderID: "prov-redis", Env: map[string]string{"FLYNN_REDIS": "redis-two-2", "FLYNN_REDIS_GREEN_URL": url2, "REDIS_URL": url2}},
			}}
			archive := writeTestArchive(t, append(entries,
				jsonEntry(t, "app.json", sourceApp()),
				jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: namesApp().env}),
				jsonEntry(t, "resources.json", m),
			)...)
			if err := runImport(importArgs(archive, false), client); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(client.release.Env, tc.want) {
				t.Errorf("env = %v\nwant  %v", client.release.Env, tc.want)
			}
			for i, want := range tc.as {
				var config struct{ As string }
				if err := json.Unmarshal(*client.provisions[i].Config, &config); err != nil || config.As != want {
					t.Errorf("provision %d with as %q (%v), want %q", i, config.As, err, want)
				}
			}
			var stored map[string]addonAttachment
			if err := json.Unmarshal([]byte(client.app.Meta[metaAddonAttachments]), &stored); err != nil {
				t.Fatal(err)
			}
			var recorded []string
			for _, rec := range stored {
				recorded = append(recorded, rec.EnvKey+"="+rec.Addon)
			}
			sort.Strings(recorded)
			want := []string{"ANALYTICS_URL=redis-one-1", "FLYNN_REDIS_MAGENTA_URL=redis-two-2", "SESSIONS_URL=redis-one-1"}
			if tc.as[0] == "" {
				want = []string{"FLYNN_REDIS_BLUE_URL=redis-one-1", "FLYNN_REDIS_GREEN_URL=redis-two-2"}
			}
			if !reflect.DeepEqual(recorded, want) {
				t.Errorf("recorded attachments = %v, want %v", recorded, want)
			}
		})
	}
}

// What another resource of the archive had is not free for one without a name,
// also when its data was left out: the app would read the wrong database.
func TestRestoredAttachmentWithoutAName(t *testing.T) {
	const url = "redis://:n1@leader.redis-one-1.discoverd:6379"
	resource := map[string]string{"FLYNN_REDIS": "redis-one-1", "FLYNN_REDIS_BLUE_URL": url, "REDIS_URL": url}
	for _, tc := range []struct {
		name  string
		r     exportResource
		other exportResource
		blue  bool
		alias bool
	}{
		{"an older archive", exportResource{}, exportResource{Name: "b"}, true, true},
		{"the other one had REDIS_URL", exportResource{}, exportResource{Name: "b", ConventionalURL: "REDIS_URL", Skipped: true}, true, false},
		{"the other one had the color", exportResource{}, exportResource{Name: "b", Attachments: []string{"FLYNN_REDIS_BLUE_URL"}}, false, true},
		{"it had only REDIS_URL", exportResource{Name: "a", ConventionalURL: "REDIS_URL"}, exportResource{Name: "b", Attachments: []string{"B_URL"}}, true, true},
	} {
		envs := restoredAttachments(nil, map[string]string{"PORT": "1"}, resource, tc.r, []exportResource{tc.r, tc.other})
		if len(envs) != 1 {
			t.Fatalf("%s: %v", tc.name, envs)
		}
		want := 1
		if tc.alias {
			want++
		}
		if env := envs[0]; (env["FLYNN_REDIS_BLUE_URL"] == url) != tc.blue || (env["REDIS_URL"] == url) != tc.alias || len(env) != want {
			t.Errorf("%s: %v", tc.name, env)
		}
	}
	taken := restoredAttachments(nil, map[string]string{"REDIS_URL": "redis://own"}, resource, exportResource{}, nil)[0]
	if taken["REDIS_URL"] != "" {
		t.Errorf("REDIS_URL of the release is replaced: %v", taken)
	}
}

// After a promote two resources can have one instance and one URL. Only one of
// them can keep the name.
func TestExportGivesANameToOneResource(t *testing.T) {
	named := map[string]bool{}
	release := map[string]string{"ANALYTICS_URL": e49RedisURL, "REDIS_URL": e49RedisURL}
	var a, b exportResource
	for _, r := range []*exportResource{&a, &b} {
		if err := r.setNames(release, map[string]string{"FLYNN_REDIS": e49Redis, "REDIS_URL": e49RedisURL}, named); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(a.Attachments, ",") != "ANALYTICS_URL" || a.ConventionalURL != "REDIS_URL" || len(b.Attachments) != 0 || b.ConventionalURL != "" {
		t.Errorf("names %+v and %+v", a, b)
	}
}

// streamCatalog is a plugin of today: pg has the actions export and import.
func streamCatalog() *plugin.Catalog {
	cat := e49Catalog()
	pg := &cat.Commands[0]
	pg.JobToken = true
	pg.Actions = append(pg.Actions,
		plugin.CLIAction{Name: "export", Args: []string{"/bin/flynn-postgres-api", "task", "export", "${resource}"},
			Env: map[string]string{"DATABASE_URL": "${app.DATABASE_URL}"}, StdoutFile: "<file>", Scope: plugin.CLIScopeApp},
		plugin.CLIAction{Name: "import", Args: []string{"/bin/flynn-postgres-api", "task", "import", "${resource}"},
			Env: map[string]string{"DATABASE_URL": "${app.DATABASE_URL}", "TMPDIR": "/data"}, StdinFile: "<file>", Data: true, Scope: plugin.CLIScopeApp},
	)
	cat.Addons = append(cat.Addons, plugin.AddonSpec{
		Type: "postgres", Verbs: []string{"create", "destroy", "attach", "detach"}, Backend: plugin.BackendResource, Provider: "postgres", App: pg.App,
		Env: &plugin.AddonEnv{Prefix: "FLYNN_POSTGRESQL_", Conventional: "DATABASE_URL"},
	})
	return cat
}

// EDGE-82: the export failed for every app with a plugin Postgres.
func TestExportIncludesPluginPostgresDump(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, streamCatalog())
	calls := withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "every database")
		return nil
	})
	path := filepath.Join(t.TempDir(), "app.tar")
	env := pgAppEnv()
	delete(env, "DATABASE_URL")
	client := dbExportClient{env: env, resources: []*ct.Resource{pluginPGResource()}}
	if err := runExport(exportDBArgs(path, false), client); err != nil {
		t.Fatal(err)
	}
	files := tarFiles(t, path)
	m := readExportManifest(t, files)
	entry := "resources/" + e49PG + ".export"
	if len(m.Resources) != 1 || m.Resources[0].Data != entry || m.Resources[0].Skipped || string(files["demo/"+entry]) != "every database" {
		t.Errorf("resources %+v, entry %q", m.Resources, files["demo/"+entry])
	}
	if len(*calls) != 1 {
		t.Fatalf("%d jobs", len(*calls))
	}
	// The job has the login of the app and runs in the app.
	c := (*calls)[0]
	if c.App != "demo" || strings.Join(c.Args, " ") != "/bin/flynn-postgres-api task export "+e49PG || c.Env["DATABASE_URL"] != e49PGURL || c.Plugin == nil || !c.Plugin.API || c.Data {
		t.Errorf("job %+v", c)
	}
}

// One of the two actions is not enough: an export that no import can read is
// not a copy.
func TestExportNeedsBothActions(t *testing.T) {
	for _, drop := range []string{"export", "import"} {
		cat := streamCatalog()
		pg := &cat.Commands[0]
		pg.Actions = slices.DeleteFunc(pg.Actions, func(a plugin.CLIAction) bool { return a.Name == drop })
		dump, hint := pluginDumpFor(cat, nil, pluginPGResource(), "postgres", "demo", e49PG)
		if dump != nil || !strings.Contains(hint, "flynn -a demo pg:dump "+e49PG) {
			t.Errorf("without %s: %+v, %q", drop, dump, hint)
		}
		// An action of that name that streams nothing is another one.
		cat = streamCatalog()
		for i := range cat.Commands[0].Actions {
			if a := &cat.Commands[0].Actions[i]; a.Name == drop {
				a.StdoutFile, a.StdinFile = "", ""
			}
		}
		if dump, _ := pluginDumpFor(cat, nil, pluginPGResource(), "postgres", "demo", e49PG); dump != nil {
			t.Errorf("%s has no file: %+v", drop, dump)
		}
	}
}

// After a promote two resources of the app are on one instance (NEW-65). It is
// exported once, and the import makes one resource that has the names of both.
func TestExportCopiesAnInstanceOnce(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, streamCatalog())
	fails := false
	calls := withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "every database")
		if fails {
			return RunExitError(1)
		}
		return nil
	})
	env := pgAppEnv()
	env["ANALYTICS_URL"] = e49PGURL
	second := pluginPGResource()
	second.ID, second.Env = "res-pg2", map[string]string{"FLYNN_POSTGRES": e49PG, "ANALYTICS_URL": e49PGURL, "FLYNN_POSTGRES_ROLE": "primary"}
	client := dbExportClient{env: env, resources: []*ct.Resource{pluginPGResource(), second}}
	path := filepath.Join(t.TempDir(), "app.tar")
	if err := runExport(exportDBArgs(path, false), client); err != nil {
		t.Fatal(err)
	}
	m := readExportManifest(t, tarFiles(t, path))
	if len(*calls) != 1 || len(m.Resources) != 1 {
		t.Fatalf("%d jobs, resources %+v", len(*calls), m.Resources)
	}
	r := m.Resources[0]
	if got := strings.Join(r.EnvKeys, ","); got != "ANALYTICS_URL,DATABASE_URL,FLYNN_POSTGRESQL_GREEN_URL,FLYNN_POSTGRES_ROLE" {
		t.Errorf("env_keys %s", got)
	}
	if got := slices.Sorted(slices.Values(r.Attachments)); strings.Join(got, ",") != "ANALYTICS_URL,FLYNN_POSTGRESQL_GREEN_URL" || r.ConventionalURL != "DATABASE_URL" {
		t.Errorf("names %v, %s", got, r.ConventionalURL)
	}
	// DATABASE_URL can lead to the second one.
	env["ANALYTICS_URL"] = strings.Replace(e49PGURL, "://", "://other", 1)
	second.Env["ANALYTICS_URL"] = env["ANALYTICS_URL"]
	client.resources = []*ct.Resource{second, pluginPGResource()}
	if err := runExport(exportDBArgs(path, false), client); err != nil {
		t.Fatal(err)
	}
	m = readExportManifest(t, tarFiles(t, path))
	if len(m.Resources) != 1 || m.Resources[0].ConventionalURL != "DATABASE_URL" || len(m.Resources[0].Attachments) != 2 {
		t.Errorf("resources %+v", m.Resources)
	}
	fails = true
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatal(err)
	}
	if m := readExportManifest(t, tarFiles(t, path)); strings.Join(m.DatabasesSkipped, ",") != e49PG || len(m.Resources) != 1 {
		t.Errorf("manifest %+v", m)
	}
}

func TestImportRestoresPluginPostgresIntoNewResource(t *testing.T) {
	path, newClient := pgArchive(t)
	const newName, newURL = newPGName, newPGURL

	withCatalog(t, streamCatalog())
	client := newClient()
	calls := withExportRunJob(t, func(c runConfig) error {
		if data, err := io.ReadAll(c.Stdin); err != nil || string(data) != "every database" {
			t.Errorf("stdin %q, %v", data, err)
		}
		return nil
	})
	if err := runImport(importArgs(path, false), client); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 {
		t.Fatalf("%d jobs", len(*calls))
	}
	c := (*calls)[0]
	if c.App != "e49-copy" || strings.Join(c.Args, " ") != "/bin/flynn-postgres-api task import "+newName || c.Env["DATABASE_URL"] != newURL || !c.Data || c.Plugin == nil || !c.Plugin.API {
		t.Errorf("job %+v", c)
	}
	if env := client.release.Env; env["DATABASE_URL"] != newURL || env["FLYNN_POSTGRESQL_GREEN_URL"] != newURL || env["PORT"] != "8080" {
		t.Errorf("env %v", env)
	}

	// The import waits for the instance itself. A second run would find the
	// data of the first one.
	failed := withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stderr, "shop: disk full")
		return RunExitError(1)
	})
	client = newClient()
	err := runImport(importArgs(path, false), client)
	if err == nil || !strings.Contains(err.Error(), "disk full") || !strings.Contains(err.Error(), newName) || len(*failed) != 1 || client.release != nil {
		t.Errorf("error %v after %d jobs, release %v", err, len(*failed), client.release)
	}

	// A plugin from before the action does not get the stream as a dump. Nor
	// is a resource made that would stay empty.
	old := streamCatalog()
	old.Commands[0].Actions = e49Catalog().Commands[0].Actions
	old.Commands[0].Actions[1].StdinFile = "--file"
	withCatalog(t, old)
	client = newClient()
	none := withExportRunJob(t, func(runConfig) error { return nil })
	for _, made := range []int{0, 1} {
		err = runImport(importArgs(path, false), client)
		if err == nil || !strings.Contains(err.Error(), "plugin:update") || len(*none) != 0 || len(client.provisions) != made {
			t.Errorf("an old plugin: %v after %d jobs, %d resources", err, len(*none), len(client.provisions))
		}
		// An older controller does not say which plugin has the add-on.
		old.Addons[1].App = ""
	}
}

// A copy of a follower would not follow anything.
func TestExportLeavesOutAFollower(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, streamCatalog())
	calls := withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "every database")
		return nil
	})
	const url = "postgres://ro_1:secret@leader.postgresql-fern-33333.discoverd:5432/db"
	env := pgAppEnv()
	env["READ_URL"] = url
	client := dbExportClient{env: env, resources: []*ct.Resource{pluginPGResource(), {ID: "res-ro", ProviderID: "prov-postgres", Env: map[string]string{
		"FLYNN_POSTGRES": "postgresql-fern-33333", "READ_URL": url, "FLYNN_POSTGRES_ROLE": "Follower", "FLYNN_POSTGRES_LEADER": e49PG,
	}}}}
	err := runExport(exportDBArgs(filepath.Join(t.TempDir(), "app.tar"), false), client)
	if err == nil || !strings.Contains(err.Error(), "postgresql-fern-33333 (provider postgres): it is a follower") || strings.Contains(err.Error(), e49PG+" (") || len(*calls) != 0 {
		t.Errorf("error %v after %d jobs", err, len(*calls))
	}
	path := filepath.Join(t.TempDir(), "app.tar")
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatal(err)
	}
	m := readExportManifest(t, tarFiles(t, path))
	if len(m.Resources) != 2 || m.Resources[0].Skipped || !m.Resources[1].Skipped || strings.Join(m.DatabasesSkipped, ",") != "postgresql-fern-33333" || len(*calls) != 1 {
		t.Errorf("manifest %+v after %d jobs", m, len(*calls))
	}
}

// noBlobstoreClient fails after the plan of an export.
type noBlobstoreClient struct{ dbExportClient }

func (c noBlobstoreClient) GetAppRelease(name string) (*ct.Release, error) {
	if name == "blobstore" {
		return nil, errors.New("the controller is down")
	}
	return c.dbExportClient.GetAppRelease(name)
}

// The plugin finds out in the job that it cannot export a resource, for example
// because of a table that the login of the app cannot read. --skip-databases is
// the way to export the app without it.
func TestExportSkipsWhatAPluginCannotExport(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, streamCatalog())
	calls := withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "a part")
		io.WriteString(c.Stderr, "permission denied for table orders")
		return RunExitError(1)
	})
	client := dbExportClient{env: pgAppEnv(), resources: []*ct.Resource{pluginPGResource()}}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	dir := t.TempDir()
	path := filepath.Join(dir, "app.tar")
	err := runExport(exportDBArgs(path, false), client)
	if err == nil || !strings.Contains(err.Error(), "permission denied for table orders") || !strings.Contains(err.Error(), "--skip-databases") {
		t.Errorf("error %v", err)
	}
	assertNoExportTemp(t, dir)

	log := captureExportLog(t)
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatal(err)
	}
	files := tarFiles(t, path)
	m := readExportManifest(t, files)
	if len(m.Resources) != 1 || !m.Resources[0].Skipped || m.Resources[0].Data != "" || strings.Join(m.DatabasesSkipped, ",") != e49PG || !strings.Contains(m.Resources[0].Hint, "permission denied") {
		t.Errorf("manifest %+v", m)
	}
	for name := range files {
		if strings.HasPrefix(name, "demo/resources/") {
			t.Errorf("the archive has %s", name)
		}
	}
	if !strings.Contains(log.String(), "WARNING: --skip-databases") || !strings.Contains(log.String(), "permission denied for table orders") || len(*calls) != 2 {
		t.Errorf("printed %q after %d jobs", log.String(), len(*calls))
	}
	// The last line, after the lines of the layers.
	if !strings.HasSuffix(log.String(), "\nWARNING: THIS EXPORT IS NOT COMPLETE. It has no data of "+e49PG+". Do not delete the app or its databases because of it.\n") {
		t.Errorf("printed %q", log.String())
	}

	// The notice names every resource, and an export that fails has none.
	const fern = "postgres://u:secret@leader.postgresql-fern-33333.discoverd:5432/db"
	two := dbExportClient{env: pgAppEnv(), resources: []*ct.Resource{pluginPGResource(), {ID: "res-2", ProviderID: "prov-postgres", Env: map[string]string{
		"FLYNN_POSTGRES": "postgresql-fern-33333", "FERN_URL": fern, "FLYNN_POSTGRES_ROLE": "primary",
	}}}}
	two.env["FERN_URL"] = fern
	log.Reset()
	if err := runExport(exportDBArgs(path, true), two); err != nil || !strings.HasSuffix(log.String(), " It has no data of "+e49PG+", postgresql-fern-33333. Do not delete the app or its databases because of it.\n") {
		t.Errorf("error %v, printed %q", err, log.String())
	}
	log.Reset()
	if err := runExport(exportDBArgs(path, true), noBlobstoreClient{two}); err == nil || !strings.Contains(log.String(), "WARNING: --skip-databases") || strings.Contains(log.String(), "NOT COMPLETE") {
		t.Errorf("error %v, printed %q", err, log.String())
	}

	// What can be exported is, also with the flag.
	withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "every database")
		return nil
	})
	if err := runExport(exportDBArgs(path, true), client); err != nil {
		t.Fatal(err)
	}
	files = tarFiles(t, path)
	if m := readExportManifest(t, files); len(m.DatabasesSkipped) != 0 || string(files["demo/"+m.Resources[0].Data]) != "every database" {
		t.Errorf("manifest %+v", m)
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("dumps are left in the temporary directory: %v, %v", left, err)
	}

	// Redis was never left out for a dump that failed.
	withExportRunJob(t, func(runConfig) error { return RunExitError(1) })
	redis := dbExportClient{env: redisAppEnv(), resources: []*ct.Resource{pluginRedisResource()}}
	if err := runExport(exportDBArgs(filepath.Join(t.TempDir(), "app.tar"), true), redis); err == nil || strings.Contains(err.Error(), "--skip-databases") {
		t.Errorf("a redis dump that fails: %v", err)
	}
}

// What the plugin leaves out without failing is only in the output of its job.
func TestExportAndImportShowTheWarningsOfThePlugin(t *testing.T) {
	withExportApp(t, "demo")
	withCatalog(t, streamCatalog())
	withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stdout, "every database")
		io.WriteString(c.Stderr, "connecting\nWARNING: the users alice are not in it\n\nWARNING: nor is bo\x1b[2J\u009bb")
		return nil
	})
	const want = "WARNING: %s: the users alice are not in it\nWARNING: %s: nor is bo?[2J?b\n"
	path := filepath.Join(t.TempDir(), "app.tar")
	for _, skip := range []bool{false, true} {
		log := captureExportLog(t)
		if err := runExport(exportDBArgs(path, skip), dbExportClient{env: pgAppEnv(), resources: []*ct.Resource{pluginPGResource()}}); err != nil {
			t.Fatal(err)
		}
		if got := log.String(); got != fmt.Sprintf(want, e49PG, e49PG) {
			t.Errorf("--skip-databases %v: printed %q", skip, got)
		}
	}
	archive, newClient := pgArchive(t)
	log := captureExportLog(t)
	if err := runImport(importArgs(archive, false), newClient()); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); !strings.Contains(got, fmt.Sprintf(want, newPGName, newPGName)) || strings.Contains(got, "connecting") {
		t.Errorf("printed %q", got)
	}
}

// A database that does not load does not take the app with it.
func TestImportWithoutWhatCannotBeLoaded(t *testing.T) {
	withCatalog(t, streamCatalog())
	withExportRunJob(t, func(c runConfig) error {
		io.WriteString(c.Stderr, "type extensions.citext does not exist\n\x1b[2J")
		return RunExitError(1)
	})
	archive, newClient := pgArchive(t)
	client := newClient()
	err := runImport(importArgs(archive, false), client)
	if err == nil || strings.Contains(err.Error(), "\x1b") || !strings.Contains(err.Error(), "citext") || !strings.Contains(err.Error(), "flynn -a e49-copy apps:destroy") || !strings.Contains(err.Error(), "--skip-databases") || len(client.deleted) != 0 {
		t.Errorf("error %v, deleted %v", err, client.deleted)
	}
	if client.app.Meta[metaAddonAttachments] != "" {
		t.Errorf("a failed copy is attached: %v", client.app.Meta)
	}

	args := importArgs(archive, false)
	args.Bool["--skip-databases"] = true
	for _, deleteErr := range []error{nil, errors.New("the provider is down")} {
		client = newClient()
		client.deleteErr = deleteErr
		log := captureExportLog(t)
		if err := runImport(args, client); err != nil {
			t.Fatal(err)
		}
		if strings.Join(client.deleted, ",") != "postgres/new-res" {
			t.Errorf("the resource with a part of the data stays: %v", client.deleted)
		}
		if env := client.release.Env; env["DATABASE_URL"] != "" || env["FLYNN_POSTGRESQL_GREEN_URL"] != "" || env["PORT"] != "8080" || client.app.Meta[metaAddonAttachments] != "" {
			t.Errorf("env %v, meta %v", env, client.app.Meta)
		}
		got := log.String()
		if !strings.Contains(got, "WARNING: --skip-databases: e49-copy does not have the data of "+e49PG+" (provider postgres)") || !strings.Contains(got, "citext") {
			t.Errorf("printed %q", got)
		}
		if strings.Contains(got, "addons:destroy "+newPGName) != (deleteErr != nil) {
			t.Errorf("deleting it gives %v: printed %q", deleteErr, got)
		}
	}
}

// builtinImportClient cannot run the job that restores a built-in database.
type builtinImportClient struct{ *importClient }

func (c builtinImportClient) GetAppRelease(string) (*ct.Release, error) {
	return &ct.Release{ID: "appliance-rel"}, nil
}

func (c builtinImportClient) GetRelease(string) (*ct.Release, error) {
	return &ct.Release{ID: "appliance-rel"}, nil
}

func (c builtinImportClient) RunJobAttached(string, *ct.NewJob) (httpclient.ReadWriteCloser, error) {
	return nil, errors.New("no host has room for the job")
}

func TestImportWithoutABuiltinDatabase(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"postgres": {"FLYNN_POSTGRES": "postgres", "PGHOST": "h", "PGUSER": "u", "PGPASSWORD": "p", "PGDATABASE": "d"},
		"mysql":    {"FLYNN_MYSQL": "mariadb", "MYSQL_HOST": "h", "MYSQL_USER": "u", "MYSQL_PWD": "p", "MYSQL_DATABASE": "d"},
	} {
		archive := writeTestArchive(t,
			jsonEntry(t, "app.json", sourceApp()),
			jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: map[string]string{"PORT": "8080"}}),
			tarEntry{name + ".dump", []byte("a dump")},
		)
		args := importArgs(archive, false)
		args.String["--jobs"] = "1"
		for _, skip := range []bool{false, true} {
			args.Bool["--skip-databases"] = skip
			client := builtinImportClient{&importClient{newRes: &ct.Resource{ID: "new-res", Env: env}}}
			log := captureExportLog(t)
			err := runImport(args, client)
			if !skip {
				if err == nil || !strings.Contains(err.Error(), "no host has room") || !strings.Contains(err.Error(), "--skip-databases") || len(client.deleted) != 0 {
					t.Errorf("%s: error %v, deleted %v", name, err, client.deleted)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(client.release.Env) != 1 || strings.Join(client.deleted, ",") != name+"/new-res" || !strings.Contains(log.String(), "no host has room") {
				t.Errorf("%s: env %v, deleted %v, printed %q", name, client.release.Env, client.deleted, log)
			}
		}
	}
}

// The env of a database that did not load had taken the place of what was there.
func TestImportWithoutABuiltinDatabaseKeepsTheOtherEnv(t *testing.T) {
	const url = "postgres://u:p@source/d"
	archive := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: map[string]string{"DATABASE_URL": url}}),
		tarEntry{"mysql.dump", []byte("a dump")},
	)
	args := importArgs(archive, true)
	args.Bool["--skip-databases"] = true
	client := builtinImportClient{&importClient{newRes: &ct.Resource{ID: "new-res", Env: map[string]string{"DATABASE_URL": "mysql://new", "FLYNN_MYSQL": "mariadb", "MYSQL_HOST": "h", "MYSQL_USER": "u", "MYSQL_PWD": "p", "MYSQL_DATABASE": "d"}}}}
	captureExportLog(t)
	if err := runImport(args, client); err != nil {
		t.Fatal(err)
	}
	if len(client.release.Env) != 1 || client.release.Env["DATABASE_URL"] != url {
		t.Errorf("env %v", client.release.Env)
	}
}

// Anyone can have made an archive. Its names do not move the cursor of the terminal, nor
// do they look like a line of the import.
func TestImportPrintsNoControlCharacterOfAnArchive(t *testing.T) {
	const evil = "x\x1b[2J\nWARNING: forged"
	prevApp := flagApp
	t.Cleanup(func() { flagApp = prevApp })
	app := sourceApp()
	app.Name, app.OwnerAccount = "app"+evil, "owner"+evil
	archive := func(r exportResource) string {
		skipped := exportResource{Name: "skipped" + evil, Provider: "frob" + evil, Skipped: true}
		return writeTestArchive(t,
			jsonEntry(t, "app.json", app),
			jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: map[string]string{"KEY" + evil: e49PGURL, "FLYNN_POSTGRES_" + evil: "x"}}),
			jsonEntry(t, exportAddonsEntry, exportAddonManifest{AddonsSkipped: []string{"addon" + evil}}),
			jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{r, skipped}}),
			tarEntry{"resources/pg.export", []byte("every database")},
			tarEntry{"resources/odd" + evil + ".export", []byte("every database")},
		)
	}
	here := exportResource{Name: "pg" + evil, Provider: "postgres", Data: "resources/pg.export", EnvKeys: []string{"KEY" + evil}}
	other, lost, odd := here, here, here
	odd.Data = "resources/odd" + evil + ".export"
	other.Provider += evil
	lost.Data += evil
	for _, tc := range []struct {
		name string
		r    exportResource
		job  error
		flag string
		want string // in the output, with or without an error
	}{
		{"restored", here, nil, "", "Restoring pgx?[2J?WARNING: forged into"},
		{"restored from an odd path", odd, nil, "", "Restoring pgx?[2J?WARNING: forged into"},
		{"not loaded", here, RunExitError(1), "", "error restoring pgx?"},
		{"not loaded, left out", here, RunExitError(1), "--skip-databases", "error restoring pgx?"},
		{"no plugin", other, nil, "", "provisions postgresx?"},
		{"no plugin, left out", other, nil, "--skip-databases", "provisions postgresx?"},
		{"no dump", lost, nil, "", "resources/pg.exportx?"},
		{"env kept", lost, nil, "--keep-database-env", "not restoring resources/pg.exportx?"},
	} {
		withCatalog(t, streamCatalog())
		withExportRunJob(t, func(runConfig) error { return tc.job })
		client := &importClient{newRes: &ct.Resource{ID: "new-res", ProviderID: "prov-postgres", Apps: []string{"new-app-id"}, Env: map[string]string{"FLYNN_POSTGRES": newPGName, "DATABASE_URL": newPGURL}}}
		args := importArgs(archive(tc.r), false)
		args.Bool[tc.flag] = true
		log := captureExportLog(t)
		err := runImport(args, client)
		got := fmt.Sprintf("%s\n%v", log, err)
		if (err != nil) != (tc.flag == "" && !strings.HasPrefix(tc.name, "restored")) || !strings.Contains(got, tc.want) || strings.Contains(got, "\x1b") || strings.Contains(got, "\nWARNING: forged") {
			t.Errorf("%s: printed %q", tc.name, got)
		}
	}

	manifest, err := json.Marshal(ct.ImageManifest{Rootfs: []*ct.ImageRootfs{{Layers: []*ct.ImageLayer{{ID: "layer" + evil}}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := writeTestArchive(t, jsonEntry(t, "app.json", sourceApp()), jsonEntry(t, "release.json", &ct.Release{ID: "rel-1"}),
		jsonEntry(t, "artifacts.json", []*ct.Artifact{{Type: ct.ArtifactTypeFlynn, Meta: map[string]string{"blobstore": "true"}, RawManifest: manifest}}))
	err = runImport(importArgs(path, false), builtinImportClient{&importClient{}})
	if err == nil || !strings.HasSuffix(err.Error(), "missing layer in export: layerx?[2J?WARNING: forged") {
		t.Errorf("no layer: %q", err)
	}
}

// What this cluster can never load is known before anything is made.
func TestImportChecksThePluginsFirst(t *testing.T) {
	archive, newClient := pgArchive(t)
	withExportRunJob(t, func(runConfig) error { t.Error("a job ran"); return nil })
	old := streamCatalog()
	old.Commands[0].Actions = e49Catalog().Commands[0].Actions
	for _, tc := range []struct {
		cat  *plugin.Catalog
		want string
	}{{old, "plugin:update"}, {e49Catalog(), "no installed plugin"}} {
		withCatalog(t, tc.cat)
		client := newClient()
		err := runImport(importArgs(archive, false), client)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--skip-databases") || client.app != nil {
			t.Errorf("error %v, app %+v", err, client.app)
		}
		args := importArgs(archive, false)
		args.Bool["--skip-databases"] = true
		log := captureExportLog(t)
		if err := runImport(args, client); err != nil {
			t.Error(err)
		}
		if len(client.provisions) != 0 || client.release == nil || client.release.Env["DATABASE_URL"] != "" || !strings.Contains(log.String(), tc.want) {
			t.Errorf("%d resources, release %+v, printed %q", len(client.provisions), client.release, log)
		}
		// It keeps the databases of the source and restores nothing.
		if err := runImport(importArgs(archive, true), newClient()); err != nil {
			t.Errorf("--keep-database-env: %v", err)
		}
	}
}

func TestImportOfAnArchiveWithoutItsDump(t *testing.T) {
	withCatalog(t, streamCatalog())
	archive := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1"}),
		jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{{Name: e49PG, Provider: "postgres", Data: "resources/" + e49PG + ".export"}}}),
	)
	client := &importClient{}
	if err := runImport(importArgs(archive, false), client); err == nil || !strings.Contains(err.Error(), "does not contain it") || client.app != nil {
		t.Errorf("error %v, app %+v", err, client.app)
	}
}

const (
	newPGName = "postgresql-ridge-11111"
	newPGURL  = "postgres://n:new@leader.postgresql-ridge-11111.discoverd:5432/newdb"
)

// pgArchive is an export of an app with a plugin Postgres, and a cluster to import it.
func pgArchive(t *testing.T) (string, func() *importClient) {
	prevApp := flagApp
	t.Cleanup(func() { flagApp = prevApp })
	entry := "resources/" + e49PG + ".export"
	path := writeTestArchive(t,
		jsonEntry(t, "app.json", sourceApp()),
		jsonEntry(t, "release.json", &ct.Release{ID: "rel-1", Env: pgAppEnv()}),
		jsonEntry(t, "resources.json", exportResourceManifest{Resources: []exportResource{{
			Name: e49PG, Provider: "postgres", Data: entry, EnvKeys: []string{"DATABASE_URL", "FLYNN_POSTGRESQL_GREEN_URL", "FLYNN_POSTGRES_ROLE"},
			Attachments: []string{"FLYNN_POSTGRESQL_GREEN_URL"}, ConventionalURL: "DATABASE_URL",
		}}}),
		tarEntry{entry, []byte("every database")},
	)
	return path, func() *importClient {
		return &importClient{newRes: &ct.Resource{ID: "new-res", ProviderID: "prov-postgres", Apps: []string{"new-app-id"}, Env: map[string]string{
			"FLYNN_POSTGRES": newPGName, "FLYNN_POSTGRESQL_GREEN_URL": newPGURL,
		}}}
	}
}
