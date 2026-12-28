package data

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/buildadmit"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/datastoreguard"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	"github.com/randy-girard/flynn/pkg/tlscert"
	router "github.com/randy-girard/flynn/router/types"
)

// secretsPool is a connection pool of a controller, with the statements that it prepares. An
// older controller has no appName.
func secretsPool(t *testing.T, dbname, appName string, prepare func(*pgx.Conn) error) *postgres.DB {
	t.Helper()
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams = map[string]string{}
	if appName != "" {
		cfg.RuntimeParams["application_name"] = appName
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{
		ConnConfig: cfg, AfterConnect: prepare, MaxConnections: postgres.MaxPoolConnections, AcquireTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { go pool.Close() })
	return postgres.New(pool, nil)
}

// secretsDB is a new database with the schema of this version.
func secretsDB(t *testing.T, dbname string) {
	t.Helper()
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	db := secretsPool(t, dbname, secretsAppName, nil)
	if err := MigrateDB(db); err != nil {
		t.Fatal(err)
	}
	db.Close()
}

// newController is a process of this version with these master keys.
func newController(t *testing.T, dbname string, keys secretbox.Wrapper) *postgres.DB {
	t.Helper()
	db := secretsPool(t, dbname, secretsAppName, PrepareStatements)
	if _, err := UseSecrets(db, keys, "web"); err != nil {
		t.Fatal(err)
	}
	return db
}

func newMasterKey(t *testing.T) *secretbox.MasterKey {
	t.Helper()
	k, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rewriteAll(t *testing.T, db *postgres.DB) {
	t.Helper()
	for {
		more, err := NewSecretsRepo(db).RewriteBatch(3)
		must(t, err)
		if !more {
			return
		}
	}
}

// secretsStatus is the status with a count of the values. The state is that of the quick one.
func secretsStatus(t *testing.T, db *postgres.DB) *ct.SecretsStatus {
	t.Helper()
	quick, err := NewSecretsRepo(db).Status()
	must(t, err)
	st, err := NewSecretsRepo(db).Count()
	must(t, err)
	if quick.State != st.State {
		t.Errorf("the state is %s without a look at the values, and %s with one", quick.State, st.State)
	}
	for _, table := range quick.Tables {
		if table.Count != nil {
			t.Error("the quick status counts the values")
		}
	}
	return st
}

func describe(st *ct.SecretsStatus) string {
	b, _ := json.MarshalIndent(st, "", " ")
	return string(b)
}

func execSQL(t *testing.T, db *postgres.DB, query string, args ...interface{}) {
	t.Helper()
	if err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// secretsFixture writes a secret, with marker in it, in each column that has one.
type secretsFixture struct {
	marker        string
	apps          *AppRepo
	releases      *ReleaseRepo
	resources     *ResourceRepo
	routes        *RouteRepo
	app           *ct.App
	first, second *ct.Release
	resource      *ct.Resource
	job           *ct.Job
	route         *router.Route
	cert          *ct.ManagedCertificate
	sink          *ct.Sink
	migration     *ct.DomainMigration
}

func secretCert(t *testing.T, domain string) *tlscert.Cert {
	t.Helper()
	c, err := tlscert.Generate([]string{domain})
	must(t, err)
	return c
}

func (f *secretsFixture) use(db *postgres.DB) {
	f.routes = NewRouteRepo(db)
	f.apps = NewAppRepo(db, "example.com", f.routes)
	artifacts := NewArtifactRepo(db)
	f.releases = NewReleaseRepo(db, artifacts, nil)
	f.resources = NewResourceRepo(db)
}

func newSecretsFixture(t *testing.T, db *postgres.DB) *secretsFixture {
	t.Helper()
	f := &secretsFixture{marker: "marker-" + random.String(12)}
	f.use(db)
	f.app = lifecycleApp(t, f.apps, nil)
	env := func(name string) map[string]string {
		return map[string]string{"SECRET": f.marker + "-" + name, "HTML": "<a&b>", "UNICODE": "schlüssel \u2028", "EMPTY": ""}
	}
	f.first = &ct.Release{AppID: f.app.ID, Env: env("first")}
	must(t, f.releases.Add(f.first))
	must(t, f.apps.SetRelease(f.app, f.first.ID))
	f.second = &ct.Release{AppID: f.app.ID, Env: env("second")}
	must(t, f.releases.Add(f.second))
	must(t, f.apps.SetRelease(f.app, f.second.ID))
	must(t, f.releases.Add(&ct.Release{AppID: f.app.ID})) // without an env

	provider := random.UUID()
	execSQL(t, db, `INSERT INTO providers (provider_id, name, url) VALUES ($1::uuid, $2, 'http://' || $2)`, provider, "p-"+random.String(8))
	f.resource = &ct.Resource{ProviderID: provider, ExternalID: "/x/" + random.String(8), Env: env("resource"), Apps: []string{f.app.ID}}
	must(t, f.resources.Add(f.resource))

	var err error
	f.job, err = NewJobRepo(db).CreateBuild(f.app, &ct.BuildRequest{Type: "slugbuilder", ReleaseID: f.first.ID, Env: env("build"),
		Artifact: &ct.Artifact{ID: random.UUID(), Type: "flynn", URI: "http://x"}}, buildadmit.Limits{Cluster: 100, Account: 100})
	must(t, err)

	domain := random.String(8) + ".example.com"
	c := secretCert(t, domain)
	f.route = router.HTTPRoute{Service: f.app.Name + "-web", DrainBackends: true, Domain: domain, Certificate: &router.Certificate{Cert: c.Cert, Key: c.PrivateKey}}.ToRoute()
	f.route.ParentRef = ct.RouteParentRefPrefix + f.app.ID
	must(t, f.routes.Add(f.route))

	managed := random.String(8) + ".example.com"
	m := secretCert(t, managed)
	r := router.HTTPRoute{Service: f.app.Name + "-web", DrainBackends: true, Domain: managed, ManagedCertificateDomain: &managed}.ToRoute()
	r.ParentRef = f.route.ParentRef
	must(t, f.routes.Add(r))
	certs := NewManagedCertificateRepo(db)
	f.cert, err = certs.GetByRouteID(r.ID)
	must(t, err)
	expires := time.Now().Add(24 * time.Hour)
	f.cert.Status, f.cert.Cert, f.cert.Key, f.cert.ExpiresAt = ct.ManagedCertificateStatusIssued, m.Cert, m.PrivateKey, &expires
	must(t, certs.Update(f.cert))

	must(t, NewACMEConfigRepo(db).Update(&ct.ACMEConfig{ContactEmail: "a@example.com", AccountKey: f.marker + "-acme"}))
	must(t, NewGitHubAppRepo(db).UpdateConfig(&ct.GitHubAppConfig{AppID: 7, PrivateKey: f.marker + "-gh\n", WebhookSecret: f.marker + "-hook", ClientSecret: f.marker + "-client"}))
	config := json.RawMessage(`{"url": "syslog://user:` + f.marker + `-sink@example.com"}`)
	f.sink = &ct.Sink{Kind: ct.SinkKindSyslog, AppID: f.app.ID, Config: &config}
	must(t, NewSinkRepo(db).Add(f.sink))
	f.migration = &ct.DomainMigration{OldDomain: "old.example.com", Domain: "new.example.com", OldTLSCert: &tlscert.Cert{Cert: "c", PrivateKey: f.marker + "-old"}}
	must(t, NewDomainMigrationRepo(db).Add(f.migration))
	f.migration.TLSCert = &tlscert.Cert{Cert: "c", PrivateKey: f.marker + "-new"}
	must(t, NewDomainMigrationRepo(db).SetTLSCert(f.migration))
	return f
}

// markers are what may be in no table when the secrets are sealed.
func (f *secretsFixture) markers() []string {
	keyLine := func(pem string) string { return strings.Split(pem, "\n")[2] }
	return []string{f.marker, keyLine(f.route.Certificate.Key), keyLine(f.cert.Key)}
}

// read is all that the repositories read, as JSON.
func (f *secretsFixture) read(t *testing.T, db *postgres.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	add := func(name string, v interface{}, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := json.Marshal(v)
		must(t, err)
		// Postgres sorts the keys of a clear value.
		var sorted interface{}
		must(t, json.Unmarshal(b, &sorted))
		b, err = json.Marshal(sorted)
		must(t, err)
		out[name] = string(b)
	}
	releases, apps, resources, routes := NewReleaseRepo(db, NewArtifactRepo(db), nil), NewAppRepo(db, "example.com", NewRouteRepo(db)), NewResourceRepo(db), NewRouteRepo(db)
	v, err := releases.Get(f.first.ID)
	add("release", v, err)
	v, err = releases.List()
	add("releases", v, err)
	rel, err := apps.GetRelease(f.app.ID)
	add("app release", rel, err)
	list, err := releases.AppListPage(f.app.ID, nil, "", 50)
	add("release page", list, err)
	env, err := AppReleaseEnv(db, f.app.Name)
	add("release env", env, err)
	res, err := resources.Get(f.resource.ID)
	add("resource", res, err)
	all, err := resources.AppList(f.app.ID)
	add("resources", all, err)
	refs, err := NewDatastoreRefSource(db).AppRefs()
	slices.SortFunc(refs, func(a, b datastoreguard.AppRef) int { return strings.Compare(a.ID, b.ID) })
	add("refs", refs, err)
	spec, err := NewJobRepo(db).GetBuildSpec(f.job.UUID)
	add("build", spec, err)
	route, err := routes.Get("http", f.route.ID)
	add("route", route, err)
	certs, err := NewManagedCertificateRepo(db).List()
	add("managed", certs, err)
	acme, err := NewACMEConfigRepo(db).Get()
	add("acme", acme, err)
	gh, err := NewGitHubAppRepo(db).GetConfig()
	add("github", gh, err)
	sinks, err := NewSinkRepo(db).List()
	add("sinks", sinks, err)
	dm, err := NewDomainMigrationRepo(db).Get(f.migration.ID)
	add("domain migration", dm, err)
	events, err := NewEventRepo(db).ListEvents(nil, nil, nil, nil, nil, 0)
	add("events", events, err)
	return out
}

// findText looks for one of the texts in every row of every table.
func findText(t *testing.T, db *postgres.DB, texts []string) (found []string) {
	t.Helper()
	rows, err := db.Query(`SELECT c.oid::regclass::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind = 'r'`)
	must(t, err)
	var tables []string
	for rows.Next() {
		var name string
		must(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	must(t, rows.Err())
	for _, table := range tables {
		for _, text := range texts {
			var n int
			must(t, db.QueryRow("SELECT count(*)::int FROM "+table+" x WHERE strpos(x::text, $1) > 0", text).Scan(&n))
			if n > 0 {
				found = append(found, table)
				break
			}
		}
	}
	slices.Sort(found)
	return found
}

// stored is every row with a secret, without the secret.
func storedRows(t *testing.T, db *postgres.DB) (out []string) {
	t.Helper()
	for _, table := range secretTables {
		row := "to_jsonb(x)"
		for _, c := range table.columns {
			row += " - '" + c.column + "'"
		}
		rows, err := db.Query("SELECT '" + table.name + " ' || (" + row + ")::text FROM " + table.name + " x ORDER BY " + table.key)
		must(t, err)
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			out = append(out, s)
		}
		must(t, rows.Err())
	}
	return out
}

func sameReads(t *testing.T, when string, want, got map[string]string) {
	t.Helper()
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s: %s is\n%.600s\nwant\n%.600s", when, name, got[name], w)
		}
	}
}

var secretTableNames = []string{"acme_config", "build_specs", "certificates", "domain_migrations", "events", "github_app_config", "managed_certificates", "releases", "resources", "sinks"}

func TestSecretsAreSealedEverywhereAndReadAsBefore(t *testing.T) {
	const dbname = "controllertest_secrets_all"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	if got := findText(t, db, f.markers()); !reflect.DeepEqual(got, secretTableNames) {
		t.Fatalf("the fixture has its secrets in %v, want %v", got, secretTableNames)
	}
	if st := secretsStatus(t, db); st.State != ct.SecretsOff {
		t.Fatalf("a new database is %s", st.State)
	}
	clear, rows := f.read(t, db), storedRows(t, db)

	must(t, secrets.Enable(key.ID()))
	if st := secretsStatus(t, db); st.State != ct.SecretsEnabling {
		t.Fatalf("after enable: %s", st.State)
	}
	sameReads(t, "before the rewrite", clear, f.read(t, db))
	rewriteAll(t, db)
	st := secretsStatus(t, db)
	if st.State != ct.SecretsOn || st.MasterKeyID != key.ID() {
		t.Fatalf("after the rewrite: %s", describe(st))
	}
	for _, table := range st.Tables {
		if table.Count.Values == 0 || table.Count.Remaining != 0 || table.Count.Clear != 0 || table.Failed != 0 || table.Progress != 1 || table.Bytes < 8192 {
			t.Errorf("%+v, %+v", table, table.Count)
		}
	}
	sameReads(t, "sealed", clear, f.read(t, db))
	if got := storedRows(t, db); !reflect.DeepEqual(got, rows) {
		t.Error("the rewrite changed another column, or made an event")
	}
	if got := findText(t, db, f.markers()); got != nil {
		t.Errorf("clear secrets in %v", got)
	}

	// The same with rows that are written while it is on.
	f2 := newSecretsFixture(t, db)
	if got := findText(t, db, f2.markers()); got != nil {
		t.Errorf("clear secrets of new rows in %v", got)
	}
	both := f2.read(t, db)

	must(t, secrets.Disable())
	if st := secretsStatus(t, db); st.State != ct.SecretsDisabling {
		t.Fatalf("after disable: %s", st.State)
	}
	sameReads(t, "before the rewrite back", both, f2.read(t, db))
	rewriteAll(t, db)
	if st := secretsStatus(t, db); st.State != ct.SecretsOff {
		t.Fatalf("after the rewrite back: %s", st.State)
	}
	plain := secretsPool(t, dbname, secretsAppName, PrepareStatements) // has no key at all
	sameReads(t, "clear again", both, f2.read(t, plain))
	if got := findText(t, db, []string{secretbox.Prefix}); got != nil {
		t.Errorf("sealed values left in %v", got)
	}
}

func isSecretError(err error) bool {
	var e *SecretError
	return errors.As(err, &e)
}

func TestASealedValueInAnotherRowIsAnErrorEverywhere(t *testing.T) {
	const dbname = "controllertest_secrets_moved"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	f := newSecretsFixture(t, db)
	rewriteAll(t, db)
	victim := &ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "victim"}}
	must(t, f.releases.Add(victim))

	execSQL(t, db, `UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE release_id = $2`, victim.ID, f.second.ID)
	execSQL(t, db, `UPDATE resources SET env = (SELECT env FROM releases WHERE release_id = $1)`, victim.ID)
	execSQL(t, db, `UPDATE github_app_config SET client_secret = webhook_secret`)
	execSQL(t, db, `UPDATE acme_config SET account_key = (SELECT private_key FROM github_app_config)`)
	execSQL(t, db, `UPDATE certificates SET key = (SELECT key FROM managed_certificates WHERE key <> '')`)
	execSQL(t, db, `UPDATE sinks SET config = (SELECT env FROM releases WHERE release_id = $1)`, victim.ID)
	execSQL(t, db, `UPDATE build_specs SET env = (SELECT env FROM releases WHERE release_id = $1)`, victim.ID)
	execSQL(t, db, `UPDATE domain_migrations SET tls_cert = old_tls_cert`)
	var event int64
	must(t, db.QueryRow(`SELECT max(event_id) FROM events WHERE object_type = 'release'`).Scan(&event))
	execSQL(t, db, `UPDATE events SET data = (SELECT data FROM events WHERE object_type = 'resource' LIMIT 1) WHERE event_id = $1`, event)

	before := map[string]error{}
	_, before["release"] = f.releases.Get(f.second.ID)
	_, before["releases"] = f.releases.List()
	_, before["app release"] = f.apps.GetRelease(f.app.ID)
	_, before["release env"] = AppReleaseEnv(db, f.app.Name)
	before["the next release"] = f.apps.SetRelease(&ct.App{ID: f.app.ID, ReleaseID: f.second.ID}, f.first.ID)
	_, before["resource"] = f.resources.Get(f.resource.ID)
	_, _, before["discoverd services"] = f.resources.DiscoverdServices(f.app.ID)
	_, before["refs"] = NewDatastoreRefSource(db).AppRefs()
	_, before["github"] = NewGitHubAppRepo(db).GetConfig()
	_, before["acme"] = NewACMEConfigRepo(db).Get()
	_, before["route"] = f.routes.Get("http", f.route.ID)
	_, before["sink"] = NewSinkRepo(db).Get(f.sink.ID)
	_, before["build"] = NewJobRepo(db).GetBuildSpec(f.job.UUID)
	_, before["domain migration"] = NewDomainMigrationRepo(db).Get(f.migration.ID)
	_, before["event"] = NewEventRepo(db).GetEvent(event)
	for name, err := range before {
		if !isSecretError(err) {
			t.Errorf("%s: %v, want a SecretError", name, err)
			continue
		}
		if strings.Contains(err.Error(), "victim") || strings.Contains(err.Error(), f.marker) {
			t.Errorf("%s: the error has the secret", name)
		}
	}

	// It is not written back either, and the keys stay.
	var envBefore, envAfter string
	must(t, db.QueryRow(`SELECT env::text FROM releases WHERE release_id = $1`, f.second.ID).Scan(&envBefore))
	must(t, NewSecretsRepo(db).Disable())
	rewriteAll(t, db)
	must(t, db.QueryRow(`SELECT env::text FROM releases WHERE release_id = $1`, f.second.ID).Scan(&envAfter))
	if envBefore != envAfter {
		t.Error("a value that does not open was written back")
	}
	st := secretsStatus(t, db)
	if st.State != ct.SecretsDisabling || st.Tables[0].Failed != 1 || st.Tables[0].Count.Remaining != 1 || !strings.Contains(st.Tables[0].Error, "cannot decrypt releases.env of row") {
		t.Errorf("state %s, %+v", st.State, st.Tables[0])
	}
	if v, err := f.releases.Get(victim.ID); err != nil || v.(*ct.Release).Env["A"] != "victim" {
		t.Errorf("a good row after the failure: %v", err)
	}
}

func TestSealedSecretsNeedTheirMasterKey(t *testing.T) {
	const dbname = "controllertest_secrets_key"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	f := newSecretsFixture(t, db)

	for name, keys := range map[string]secretbox.Keys{"none": nil, "another": {newMasterKey(t)}} {
		other := secretsPool(t, dbname, secretsAppName, PrepareStatements)
		_, err := UseSecrets(other, keys, "web")
		var missing *secretbox.MissingKeyError
		if !errors.As(err, &missing) || missing.ID != key.ID() {
			t.Errorf("%s: %v", name, err)
		}
		// Whoever goes on without it reads and writes nothing.
		o := &secretsFixture{}
		o.use(other)
		if _, err := o.releases.Get(f.first.ID); !isSecretError(err) {
			t.Errorf("%s: read: %v", name, err)
		}
		if err := o.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "b"}}); !isSecretError(err) {
			t.Errorf("%s: write: %v", name, err)
		}
	}
	if st := secretsStatus(t, db); len(st.Controllers) != 1 {
		t.Errorf("%d controllers, a process that did not start is one of them", len(st.Controllers))
	}
}

// These are the statements of the controller before CORE-69.
var oldStatements = map[string]string{
	"release_insert":     `INSERT INTO releases (release_id, app_id, env, processes, meta) VALUES ($1, $2, $3, $4, $5) RETURNING created_at`,
	"resource_update":    `UPDATE resources SET env = $2, external_id = $3, instance_port = $4 WHERE resource_id = $1 AND deleted_at IS NULL RETURNING created_at`,
	"certificate_insert": `INSERT INTO certificates (cert, key, cert_sha256) VALUES ($1, $2, $3) ON CONFLICT (cert_sha256) WHERE deleted_at IS NULL DO UPDATE SET cert_sha256 = $3 RETURNING id, created_at, updated_at`,
	"sink_insert":        `INSERT INTO sinks (sink_id, kind, config, app_id) VALUES ($1, $2, $3, $4) RETURNING created_at, updated_at`,
	"event_insert":       `INSERT INTO events (app_id, object_id, object_type, data) VALUES ($1, $2, $3, $4)`,
	"env":                `SELECT env FROM releases WHERE release_id = $1`,
}

func oldController(t *testing.T, dbname string) *postgres.DB {
	t.Helper()
	return secretsPool(t, dbname, "", func(conn *pgx.Conn) error {
		for name, sql := range oldStatements {
			if _, err := conn.Prepare(name, sql); err != nil {
				return err
			}
		}
		return nil
	})
}

// oldStart is what an older controller does first (postgres.Migrations).
func oldStart(db *postgres.DB) error {
	if err := db.Exec("CREATE TABLE IF NOT EXISTS schema_migrations (id bigint PRIMARY KEY)"); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.Exec("LOCK TABLE schema_migrations IN EXCLUSIVE MODE"); err != nil {
		return err
	}
	return tx.QueryRow("SELECT true FROM schema_migrations WHERE id = $1", 1).Scan(new(bool))
}

func TestAnOlderControllerBesideThisOne(t *testing.T) {
	const dbname = "controllertest_secrets_old"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	port := func(id string) (n *int) {
		must(t, db.QueryRow(`SELECT env_instance_port FROM resources WHERE resource_id = $1`, id).Scan(&n))
		return n
	}
	write := func(old *postgres.DB) (id string, errs map[string]error) {
		id, errs = random.UUID(), map[string]error{}
		env := map[string]string{"A": "old", "X_SERVICE_ALIAS": " served "}
		errs["releases"] = old.QueryRow("release_insert", id, f.app.ID, env, nil, nil).Scan(new(time.Time))
		errs["resources"] = old.QueryRow("resource_update", f.resource.ID, map[string]string{"FLYNN_INSTANCE_PORT": "3456"}, "x", nil).Scan(new(time.Time))
		errs["certificates"] = old.QueryRow("certificate_insert", "c", "k", []byte(id)).Scan(new(string), new(time.Time), new(time.Time))
		errs["sinks"] = old.QueryRow("sink_insert", random.UUID(), "syslog", []byte(`{"a": 1}`), nil).Scan(new(time.Time), new(time.Time))
		errs["events"] = old.Exec("event_insert", f.app.ID, id, "release", map[string]string{"a": "b"})
		return id, errs
	}

	// Before enable each of them reads what the other one writes, also after a rollback.
	old := oldController(t, dbname)
	must(t, oldStart(old))
	id, errs := write(old)
	for name, err := range errs {
		if err != nil {
			t.Errorf("an older controller cannot write %s before enable: %v", name, err)
		}
	}
	if v, err := f.releases.Get(id); err != nil || v.(*ct.Release).Env["A"] != "old" {
		t.Errorf("the release of the older controller: %v", err)
	}
	if p := port(f.resource.ID); p == nil || *p != 3456 {
		t.Errorf("the port of the older controller is %v", p)
	}
	var env map[string]string
	must(t, old.QueryRow("env", f.second.ID).Scan(&env))
	if !reflect.DeepEqual(env, f.second.Env) {
		t.Errorf("the older controller reads %v", env)
	}

	// It stops enable while it is there.
	err := secrets.Enable(key.ID())
	if err == nil || !strings.Contains(err.Error(), "older controller") {
		t.Fatalf("enable beside an older controller: %v", err)
	}
	if st := secretsStatus(t, db); st.State != ct.SecretsOff || st.OldControllers == 0 {
		t.Fatalf("%s with %d old connections", st.State, st.OldControllers)
	}
	old.Close()
	waitFor(t, func() bool { return secretsStatus(t, db).OldControllers == 0 })
	must(t, secrets.Enable(key.ID()))

	// A rollback after enable: it does not start, and writes nothing in clear text.
	for _, when := range []string{"while the values are rewritten", "when all are encrypted"} {
		old = oldController(t, dbname)
		if err := oldStart(old); err == nil || !strings.Contains(err.Error(), "too old") || !strings.Contains(err.Error(), "secrets:disable") {
			t.Errorf("%s: an older controller starts: %v", when, err)
		}
		_, errs = write(old)
		for name, err := range errs {
			if err == nil || !strings.Contains(err.Error(), "too old") {
				t.Errorf("%s: an older controller writes %s: %v", when, name, err)
			}
		}
		if err := old.QueryRow("env", f.second.ID).Scan(&env); when != "while the values are rewritten" && err == nil {
			t.Errorf("%s: an older controller reads an encrypted env as %v", when, env)
		}
		old.Close()
		rewriteAll(t, db)
	}

	// Disable makes the rollback possible again, but only when every value is clear.
	must(t, secrets.Disable())
	old = oldController(t, dbname)
	if err := oldStart(old); err == nil {
		t.Error("an older controller starts while values are still encrypted")
	}
	rewriteAll(t, db)
	must(t, oldStart(old))
	env = nil
	must(t, old.QueryRow("env", f.second.ID).Scan(&env))
	if !reflect.DeepEqual(env, f.second.Env) {
		t.Errorf("after disable the older controller reads %v", env)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// Two processes write while the form changes several times and both of them rewrite, each
// batch of three rows. Some batches end without a commit.
func TestSecretsChangeWhileControllersWrite(t *testing.T) {
	const dbname = "controllertest_secrets_busy"
	secretsDB(t, dbname)
	key, next := newMasterKey(t), newMasterKey(t)
	dbs := []*postgres.DB{newController(t, dbname, secretbox.Keys{key, next}), newController(t, dbname, secretbox.Keys{key, next})}
	f := newSecretsFixture(t, dbs[0])
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mtx sync.Mutex
	written := map[string]string{}
	for i, db := range dbs {
		w := &secretsFixture{}
		w.use(db)
		wg.Add(2)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				r := &ct.Release{AppID: f.app.ID, Env: map[string]string{"N": fmt.Sprint(i, "-", n)}}
				if err := w.releases.Add(r); err != nil {
					t.Errorf("write: %v", err)
					return
				}
				v, err := w.releases.Get(r.ID)
				if err != nil || v.(*ct.Release).Env["N"] != r.Env["N"] {
					t.Errorf("read back: %v", err)
					return
				}
				mtx.Lock()
				written[r.ID] = r.Env["N"]
				mtx.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := NewSecretsRepo(db).RewriteBatch(3); err != nil && err != errRewriteBusy {
					t.Errorf("rewrite: %v", err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	secrets := NewSecretsRepo(dbs[0])
	for _, change := range []func() error{
		func() error { return secrets.Enable(key.ID()) },
		secrets.Disable,
		func() error { return secrets.Enable(key.ID()) },
		func() error { return secrets.Rotate(next.ID(), true) },
		func() error { return secrets.Rotate(key.ID(), false) },
	} {
		must(t, change())
		time.Sleep(150 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	rewriteAll(t, dbs[1])
	st := secretsStatus(t, dbs[1])
	if st.State != ct.SecretsOn || st.MasterKeyID != key.ID() || len(st.Controllers) != 2 {
		t.Errorf("%s", describe(st))
	}
	if len(written) < 20 {
		t.Errorf("only %d releases were written", len(written))
	}
	for _, db := range dbs {
		list, err := NewReleaseRepo(db, NewArtifactRepo(db), nil).List()
		must(t, err)
		got := map[string]string{}
		for _, r := range list.([]*ct.Release) {
			if n, ok := r.Env["N"]; ok {
				got[r.ID] = n
			}
		}
		if !reflect.DeepEqual(got, written) {
			t.Errorf("%d releases are read, %d were written", len(got), len(written))
		}
	}
}

// A stopped rewrite goes on where it was, also in another process.
func TestTheRewriteStopsAndGoesOn(t *testing.T) {
	const dbname = "controllertest_secrets_stops"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	for i := 0; i < 10; i++ {
		must(t, f.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"I": fmt.Sprint(i)}}))
	}
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	clear := func(db *postgres.DB) int { return secretsStatus(t, db).Tables[0].Count.Clear }
	start := clear(db)
	if more, err := NewSecretsRepo(db).RewriteBatch(4); err != nil || !more {
		t.Fatal(more, err)
	}
	other := newController(t, dbname, secretbox.Keys{key})
	if n := clear(other); n < start-4 || n >= start {
		t.Fatalf("%d of %d values are clear after a batch of 4", n, start)
	}

	// Somebody has a row of the next batch: the batch does not wait, and nothing of it stays.
	n := clear(other)
	tx, err := db.Begin()
	must(t, err)
	must(t, tx.Exec("SELECT 1 FROM releases FOR UPDATE"))
	if _, err := NewSecretsRepo(other).RewriteBatch(4); err != errRewriteBusy {
		t.Fatalf("a batch with a locked row: %v", err)
	}
	// Another process has the lock of the rewrite: this one does nothing.
	must(t, tx.Rollback())
	tx, err = db.Begin()
	must(t, err)
	must(t, tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsRewriteLock).Scan(new(string)))
	if more, err := NewSecretsRepo(other).RewriteBatch(4); err != nil || more {
		t.Fatal(more, err)
	}
	must(t, tx.Rollback())
	if got := clear(other); got != n {
		t.Fatalf("%d clear values, want %d", got, n)
	}
	seen := map[string]bool{}
	last := map[string]float64{}
	for more := true; more; {
		st, err := NewSecretsRepo(db).Status()
		must(t, err)
		for _, table := range st.Tables {
			if table.Progress < last[table.Table] || table.Progress > 1 || st.Checking {
				t.Errorf("after %v: %s", last, describe(st))
			}
			last[table.Table] = table.Progress
		}
		seen[fmt.Sprint(last)] = true
		more, err = NewSecretsRepo(other).RewriteBatch(4)
		must(t, err)
	}
	for _, c := range []struct {
		table, position string
		want            float64
	}{
		{"releases", "", 0},
		{"releases", "80000000-0000-4000-8000-000000000000", 0.5},
		{"events", "", 0},
		{"events", "-5", 0}, // the first rows and the last ones were deleted since
		{"events", "999999999", 1},
		{"acme_config", "1", 0}, // the only row
	} {
		i := slices.IndexFunc(secretTables, func(t *secretTable) bool { return t.name == c.table })
		if got, err := secretTables[i].progress(db, c.position); err != nil || got-c.want > 0.001 || c.want-got > 0.001 {
			t.Errorf("%s at %q: %v, %v, want %v", c.table, c.position, got, err, c.want)
		}
	}
	// Ten tables, and those with more than one batch.
	if len(seen) < 14 {
		t.Errorf("the progress has only %d steps", len(seen))
	}
	if st := secretsStatus(t, db); st.State != ct.SecretsOn || st.Progress() != 1 {
		t.Fatalf("%s", describe(st))
	}
}

// The end of a rewrite does not trust the progress: a value that was left out is reported, the
// old key stays, and enable starts again.
func TestTheRewriteLooksAtEveryValueAtTheEnd(t *testing.T) {
	const dbname = "controllertest_secrets_left"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	must(t, secrets.Enable(key.ID()))
	execSQL(t, db, `UPDATE secrets_rewrites SET done = true`)
	rewriteAll(t, db)
	if st := secretsStatus(t, db); st.State != ct.SecretsEnabling || st.Tables[0].Failed == 0 || st.Tables[0].Error == "" {
		t.Fatal(describe(st))
	}
	must(t, secrets.Enable(key.ID()))
	rewriteAll(t, db)
	must(t, secrets.Rotate(key.ID(), true))
	execSQL(t, db, `UPDATE secrets_rewrites SET done = true`)
	rewriteAll(t, db)
	var keys int
	must(t, db.QueryRow(`SELECT count(*)::int FROM secrets_data_keys WHERE retired_at IS NULL`).Scan(&keys))
	if st := secretsStatus(t, db); st.State != ct.SecretsRotating || keys != 2 {
		t.Fatalf("%d data keys: %s", keys, describe(st))
	}
	must(t, secrets.Enable(key.ID()))
	rewriteAll(t, db)
	if st := secretsStatus(t, db); st.State != ct.SecretsOn {
		t.Fatal(describe(st))
	}
}

// The commands ask for the status every second while the values are rewritten, and give up when
// an answer takes long: it may not read the values (CORE-69, review 8).
func TestTheStatusReadsNoValue(t *testing.T) {
	const dbname = "controllertest_secrets_status"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	tx, err := db.Begin()
	must(t, err)
	defer tx.Rollback()
	must(t, tx.Exec("SET LOCAL session_replication_role = replica")) // no triggers: it is only the size that counts
	must(t, tx.Exec(`INSERT INTO events (object_id, object_type, data)
		SELECT 'x', 'release', jsonb_build_object('env', jsonb_build_object('A', repeat(md5(g::text), 8))) FROM generate_series(1, 200000) g`))
	must(t, tx.Commit())
	fastest := func(fn func() error) time.Duration {
		best := time.Hour
		for i := 0; i < 5; i++ {
			start := time.Now()
			must(t, fn())
			best = min(best, time.Since(start))
		}
		return best
	}
	r := NewSecretsRepo(db)
	for _, when := range []string{"off", "enabling"} {
		all := fastest(func() error { _, err := r.Count(); return err })
		status := fastest(func() error { _, err := r.Status(); return err })
		if status > all/4 {
			t.Errorf("%s: the status took %s, and one with a count %s", when, status, all)
		}
		if when == "off" {
			must(t, r.Enable(key.ID()))
			for i := 0; i < 15; i++ {
				_, err := r.RewriteBatch(1000)
				must(t, err)
			}
		}
	}
}

// The last look at every value takes long in a big database. Meanwhile the key can be changed,
// and then what it found counts for nothing.
func TestTheLastLookHoldsUpNothing(t *testing.T) {
	const dbname = "controllertest_secrets_look"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	must(t, secrets.Enable(key.ID()))
	// A change can come after the last batch and before the look: then there is nothing to look at.
	must(t, secrets.finish())
	if st := secretsStatus(t, db); st.State != ct.SecretsEnabling || st.Tables[0].Failed != 0 {
		t.Fatal(describe(st))
	}
	for {
		var left int
		must(t, db.QueryRow("SELECT count(*)::int FROM secrets_rewrites WHERE NOT done").Scan(&left))
		if left == 0 {
			break
		}
		_, err := secrets.RewriteBatch(100)
		must(t, err)
	}
	// One process looks, and the status says so.
	look, err := db.Begin()
	must(t, err)
	must(t, look.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsCheckLock).Scan(new(string)))
	if more, err := secrets.RewriteBatch(100); err != nil || more {
		t.Fatal(more, err)
	}
	if st := secretsStatus(t, db); st.State != ct.SecretsEnabling || !st.Checking || st.Progress() != 1 {
		t.Errorf("while a process looks: %s", describe(st))
	}
	must(t, look.Rollback())
	// The server has other databases, and the lock of one is not that of another.
	other := secretsPool(t, "postgres", secretsAppName, nil)
	elsewhere, err := other.Begin()
	must(t, err)
	must(t, elsewhere.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsCheckLock).Scan(new(string)))
	if st, err := secrets.Status(); err != nil || st.Checking {
		t.Errorf("a look in another database: %v, %v", st, err)
	}
	must(t, elsewhere.Rollback())

	// It stops at this table. A new connection would too, so they are all there before.
	var open []*postgres.DBTx
	for i := 0; i < 5; i++ {
		tx, err := db.Begin()
		must(t, err)
		open = append(open, tx)
	}
	for _, tx := range open {
		must(t, tx.Rollback())
	}
	tx, err := db.Begin()
	must(t, err)
	defer tx.Rollback()
	must(t, tx.Exec("LOCK TABLE sinks IN ACCESS EXCLUSIVE MODE"))
	end := make(chan error, 1)
	go func() {
		_, err := secrets.RewriteBatch(100)
		end <- err
	}()
	waits := func() bool {
		var n int
		must(t, db.QueryRow("SELECT count(*)::int FROM pg_stat_activity WHERE datname = $1 AND wait_event_type = 'Lock'", dbname).Scan(&n))
		return n == 1
	}
	waitFor(t, waits)
	var free bool
	must(t, db.QueryRow("SELECT pg_try_advisory_xact_lock($1)", secretsRewriteLock).Scan(&free))
	if !free {
		t.Fatal("the rewrite is locked while all values are read")
	}
	must(t, secrets.Rotate(key.ID(), true))
	must(t, tx.Rollback())
	must(t, <-end)
	var keys int
	must(t, db.QueryRow("SELECT count(*)::int FROM secrets_data_keys WHERE retired_at IS NULL").Scan(&keys))
	if keys != 2 {
		t.Fatalf("%d data keys are in use: the values still need the old one", keys)
	}
	for more := true; more; {
		must(t, db.QueryRow("SELECT count(*) > 0 FROM secrets_rewrites WHERE NOT done").Scan(&more))
		if more {
			_, err := secrets.RewriteBatch(100)
			must(t, err)
		}
	}

	// It waits for a change that is at work now, before it takes a data key away.
	tx, err = db.Begin()
	must(t, err)
	must(t, tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsRewriteLock).Scan(new(string)))
	go func() { end <- secrets.finish() }()
	waitFor(t, waits)
	must(t, tx.Rollback())
	must(t, <-end)
	if st := secretsStatus(t, db); st.State != ct.SecretsOn {
		t.Fatal(describe(st))
	}

	// Each controller asks every ten seconds if there is something to do. That reads no value.
	tx, err = db.Begin()
	must(t, err)
	must(t, tx.Exec("LOCK TABLE sinks IN ACCESS EXCLUSIVE MODE"))
	go func() {
		_, err := secrets.RewriteBatch(100)
		end <- err
	}()
	select {
	case err := <-end:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Error("the values are read while there is nothing to rewrite")
	}
	must(t, tx.Rollback())

	// A value that somebody put there past the triggers is found by a count, and only by that.
	tx, err = db.Begin()
	must(t, err)
	must(t, tx.Exec("SET LOCAL session_replication_role = replica"))
	must(t, tx.Exec(`UPDATE releases SET env = '{"A": "b"}'`))
	must(t, tx.Commit())
	quick, err := secrets.Status()
	must(t, err)
	counted, err := secrets.Count()
	must(t, err)
	if quick.State != ct.SecretsOn || counted.State != ct.SecretsEnabling || counted.Tables[0].Count.Clear == 0 {
		t.Errorf("a clear value: %s, and with a count %s", quick.State, describe(counted))
	}
}

// An event that cannot be read ends the streams with the error: whoever follows them (the
// router) connects again and reads the whole list, instead of missing a change.
func TestAnEventThatCannotBeReadEndsTheStream(t *testing.T) {
	const dbname = "controllertest_secrets_stream"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	f := newSecretsFixture(t, db)
	listener := NewEventListener(NewEventRepo(db))
	must(t, listener.Listen())
	sub, err := listener.Subscribe(nil, []string{"release"}, nil)
	must(t, err)
	must(t, f.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "b"}}))
	select {
	case e := <-sub.Events:
		if e == nil || !strings.Contains(string(e.Data), `"A"`) {
			t.Fatalf("the event is %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	execSQL(t, db, `INSERT INTO events (app_id, object_id, object_type, data) SELECT app_id, object_id, object_type, data FROM events WHERE object_type = 'release' LIMIT 1`)
	select {
	case e, ok := <-sub.Events:
		if ok || !isSecretError(sub.Err) {
			t.Fatalf("got %v and %v, want the end with a SecretError", e, sub.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream goes on without the event")
	}
	if !listener.IsClosed() {
		t.Error("the listener is open: the controller would not start another one")
	}
}

// A change waits for whoever is writing a secret, and gives up without a change.
func TestAChangeWaitsForTheWriters(t *testing.T) {
	defer func(d time.Duration) { secretsChangeWait = d }(secretsChangeWait)
	secretsChangeWait = 200 * time.Millisecond
	const dbname = "controllertest_secrets_wait"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	tx, err := db.Begin()
	must(t, err)
	if _, err := newSealer(tx); err != nil {
		t.Fatal(err)
	}
	if err := NewSecretsRepo(db).Enable(key.ID()); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("enable beside a writer: %v", err)
	}
	must(t, tx.Rollback())
	if st := secretsStatus(t, db); st.State != ct.SecretsOff {
		t.Fatal(st.State)
	}
	must(t, NewSecretsRepo(db).Enable(key.ID()))
}

func TestRotate(t *testing.T) {
	const dbname = "controllertest_secrets_rotate"
	secretsDB(t, dbname)
	key, next := newMasterKey(t), newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key, next})
	secrets := NewSecretsRepo(db)
	if err := secrets.Rotate(next.ID(), false); err == nil {
		t.Error("rotate without a key")
	}
	f := newSecretsFixture(t, db)
	must(t, secrets.Enable(key.ID()))
	rewriteAll(t, db)
	want := f.read(t, db)
	must(t, secrets.KeySaved(key.ID()))
	if st := secretsStatus(t, db); !st.KeySaved || st.SavedKeyID != key.ID() || !reflect.DeepEqual(st.KnownKeyIDs, []string{key.ID()}) {
		t.Errorf("after the key is saved: %s", describe(st))
	}
	if err := secrets.KeySaved(next.ID()); err == nil {
		t.Error("a key that is not in use is noted as saved")
	}
	if err := secrets.Enable(next.ID()); err == nil {
		t.Error("enable changes the master key")
	}

	// A host that joined while the key is rotated has only the old one.
	joined := newController(t, dbname, secretbox.Keys{key})
	if err := secrets.Rotate(next.ID(), false); err == nil || !strings.Contains(err.Error(), "does not have the secrets key "+next.ID()) {
		t.Fatalf("rotate to a key that a controller does not have: %v", err)
	}
	must(t, secretsOf(joined).leave())
	must(t, secrets.Rotate(next.ID(), false))
	st := secretsStatus(t, db)
	if st.State != ct.SecretsOn || st.MasterKeyID != next.ID() || st.KeySaved || st.SavedKeyID != key.ID() {
		t.Fatalf("after rotate: %s", describe(st))
	}
	if _, err := UseSecrets(secretsPool(t, dbname, secretsAppName, PrepareStatements), secretbox.Keys{key}, "web"); err == nil {
		t.Error("a controller starts with the old key only")
	}
	onlyNew := newController(t, dbname, secretbox.Keys{next})
	sameReads(t, "with the new master key", want, f.read(t, onlyNew))

	// With a new data key every value changes. The process that runs learns the key.
	old := st.DataKeyID
	must(t, NewSecretsRepo(onlyNew).Rotate(next.ID(), true))
	if st := secretsStatus(t, db); st.State != ct.SecretsRotating || st.DataKeyID == old {
		t.Fatalf("while the values are rotated: %s", describe(st))
	}
	must(t, f.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "b"}}))
	rewriteAll(t, onlyNew)
	if st := secretsStatus(t, db); st.State != ct.SecretsOn {
		t.Fatalf("after the rotation of the values: %s", describe(st))
	}
	want = f.read(t, onlyNew)
	sameReads(t, "with the new data key", want, f.read(t, db))
	if got := findText(t, db, []string{secretbox.SealedWith(old)}); got != nil {
		t.Errorf("values with the old data key in %v", got)
	}

	// No data key stays behind that only an old master key opens, also not a retired one.
	last := newMasterKey(t)
	for _, c := range []*postgres.DB{db, onlyNew} {
		must(t, secretsOf(c).leave())
	}
	must(t, NewSecretsRepo(newController(t, dbname, secretbox.Keys{next, last})).Rotate(last.ID(), false))
	var all, wrapped int
	must(t, db.QueryRow(`SELECT count(*)::int, count(*) FILTER (WHERE master_key_id = $1)::int FROM secrets_data_keys`, last.ID()).Scan(&all, &wrapped))
	if all != 2 || wrapped != 2 {
		t.Errorf("%d of %d data keys have the last master key", wrapped, all)
	}
}

// After secrets:disable, or a restore, an older master key can be gone. The data key that it
// opens is retired: no value needs it.
func TestRotateWithoutTheMasterKeyOfARetiredDataKey(t *testing.T) {
	const dbname = "controllertest_secrets_rotate_retired"
	secretsDB(t, dbname)
	gone, key, next := newMasterKey(t), newMasterKey(t), newMasterKey(t)
	first := newController(t, dbname, secretbox.Keys{gone})
	must(t, NewSecretsRepo(first).Enable(gone.ID()))
	rewriteAll(t, first)
	must(t, NewSecretsRepo(first).Disable())
	rewriteAll(t, first)
	must(t, secretsOf(first).leave())

	db := newController(t, dbname, secretbox.Keys{key, next})
	f := newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	if st := secretsStatus(t, db); st.State != ct.SecretsOff || !reflect.DeepEqual(st.KnownKeyIDs, []string{gone.ID()}) {
		t.Errorf("after disable: %s", describe(st))
	}
	must(t, secrets.Enable(key.ID()))
	rewriteAll(t, db)
	want := f.read(t, db)
	must(t, secrets.Rotate(next.ID(), false))
	if st := secretsStatus(t, db); st.MasterKeyID != next.ID() {
		t.Fatalf("after rotate: %s", describe(st))
	}
	onlyNew := newController(t, dbname, secretbox.Keys{next})
	sameReads(t, "with the new master key", want, f.read(t, onlyNew))
	must(t, secretsOf(onlyNew).leave())

	// One that values need is no such case.
	execSQL(t, db, "UPDATE secrets_data_keys SET master_key_id = $1 WHERE retired_at IS NULL", gone.ID())
	if err := secrets.Rotate(key.ID(), false); !isSecretError(err) || !strings.Contains(err.Error(), gone.ID()) {
		t.Errorf("rotate without the key of a data key in use: %v", err)
	}
}

// A backup needs the master key that opens the values in it, also while they are decrypted.
func TestBackupKey(t *testing.T) {
	const dbname = "controllertest_secrets_backup_key"
	secretsDB(t, dbname)
	key, other := newMasterKey(t), newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key, other})
	f := newSecretsFixture(t, db)
	secrets := NewSecretsRepo(db)
	check := func(when string, want *secretbox.MasterKey, saved bool) {
		t.Helper()
		got, err := secrets.BackupKey()
		must(t, err)
		if want == nil {
			if *got != (ct.SecretsBackupKey{}) {
				t.Errorf("%s: %+v, want no key", when, got)
			}
			return
		}
		if got.MasterKeyID != want.ID() || got.KeySaved != saved || got.File == nil {
			t.Fatalf("%s: %+v, want the key %s, saved %v", when, got, want.ID(), saved)
		}
		if id, err := secretbox.FileMasterKeyID(strings.NewReader(got.File.Header)); err != nil || id != want.ID() {
			t.Errorf("%s: the header names %q, %v", when, id, err)
		}
	}
	check("off", nil, false)
	must(t, secrets.Enable(key.ID()))
	check("enabling", key, false)
	rewriteAll(t, db)
	must(t, secrets.KeySaved(key.ID()))
	check("on", key, true)
	must(t, secrets.Disable())
	check("disabling", key, true)
	// Enabled again before the end: no value needs another key than the backup.
	must(t, secrets.Enable(other.ID()))
	check("enabled with another key", other, false)
	var keys int
	must(t, db.QueryRow("SELECT count(DISTINCT master_key_id)::int FROM secrets_data_keys WHERE retired_at IS NULL").Scan(&keys))
	if keys != 1 {
		t.Errorf("the values need %d master keys", keys)
	}
	rewriteAll(t, db)
	must(t, secrets.Disable())
	rewriteAll(t, db)
	check("disabled", nil, false)

	must(t, secrets.Enable(key.ID()))
	onlyOther := secretsPool(t, dbname, secretsAppName, PrepareStatements)
	if _, err := NewSecretsRepo(onlyOther).BackupKey(); !isSecretError(err) {
		t.Errorf("a process without the keys: %v", err)
	}

	// Who made a backup knows the key of its file. As a data key it would open the next values.
	known, err := secrets.BackupKey()
	must(t, err)
	header := strings.Split(strings.TrimSpace(known.File.Header), ":")
	execSQL(t, db, "INSERT INTO secrets_data_keys (key_id, master_key_id, wrapped) VALUES ($1, $2, $3)", header[3], header[2], header[4])
	execSQL(t, db, "UPDATE secrets_state SET key_id = $1", header[3])
	if err := f.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "b"}}); !isSecretError(err) {
		t.Errorf("a value is sealed with the key of a backup: %v", err)
	}
}

func TestWhatSQLLooksForInASealedEnv(t *testing.T) {
	const dbname = "controllertest_secrets_columns"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	columns := func() (aliases string, port *int) {
		var a *string
		must(t, db.QueryRow(`SELECT array_to_string(service_aliases, ',') FROM releases WHERE release_id = (SELECT release_id FROM apps WHERE app_id = $1)`, f.app.ID).Scan(&a))
		must(t, db.QueryRow(`SELECT env_instance_port FROM resources WHERE resource_id = $1`, f.resource.ID).Scan(&port))
		if a != nil {
			aliases = *a
		}
		return aliases, port
	}
	check := func(when, wantAliases string, wantPort int) {
		t.Helper()
		aliases, port := columns()
		if aliases != wantAliases || (port == nil) != (wantPort == 0) || port != nil && *port != wantPort {
			t.Errorf("%s: aliases %q and port %v, want %q and %d", when, aliases, port, wantAliases, wantPort)
		}
	}
	set := func(port string, aliases ...string) {
		t.Helper()
		env := map[string]string{"NOT_AN_ALIAS": "x"}
		for i, a := range aliases {
			env[fmt.Sprintf("N%d_SERVICE_ALIAS", i)] = a
		}
		r := &ct.Release{AppID: f.app.ID, Env: env}
		must(t, f.releases.Add(r))
		must(t, f.apps.SetRelease(f.app, r.ID))
		f.resource.Env = map[string]string{"FLYNN_INSTANCE_PORT": port}
		must(t, f.resources.Update(f.resource))
	}
	check("nothing", "", 0)
	set("3100", "b", " a ", "b", " ")
	check("clear", "a,b", 3100)
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	rewriteAll(t, db)
	check("after the rewrite", "a,b", 3100)
	set("3200", "d", " c ")
	check("sealed", "c,d", 3200)
	set("")
	check("sealed without them", "", 0)
	set("3300", "e")
	must(t, NewSecretsRepo(db).Disable())
	rewriteAll(t, db)
	check("clear again", "e", 3300)
}

// A clear value that looks like a sealed one, or that Postgres would refuse, is refused.
func TestSecretsThatCannotBeStored(t *testing.T) {
	const dbname = "controllertest_secrets_refused"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	for _, state := range []string{"off", "on"} {
		if err := NewACMEConfigRepo(db).Update(&ct.ACMEConfig{AccountKey: "flynn-enc:x"}); err == nil {
			t.Errorf("%s: a key that looks sealed is stored", state)
		}
		if err := NewACMEConfigRepo(db).Update(&ct.ACMEConfig{AccountKey: "a\x00b"}); err == nil {
			t.Errorf("%s: a key with a NUL is stored", state)
		}
		if err := f.releases.Add(&ct.Release{AppID: f.app.ID, Env: map[string]string{"A": "a\x00b"}}); err == nil {
			t.Errorf("%s: an env with a NUL is stored", state)
		}
		// This is no NUL: a backslash and four digits.
		r := &ct.Release{AppID: f.app.ID, Env: map[string]string{"A": `\u0000`, "B": "flynn-enc:x"}}
		must(t, f.releases.Add(r))
		if v, err := f.releases.Get(r.ID); err != nil || !reflect.DeepEqual(v.(*ct.Release).Env, r.Env) {
			t.Errorf("%s: %v", state, err)
		}
		must(t, NewSecretsRepo(db).Enable(key.ID()))
	}
	// An id in another form is the same row.
	r := &ct.Release{ID: strings.ToUpper(random.UUID()), AppID: f.app.ID, Env: map[string]string{"A": "b"}}
	must(t, f.releases.Add(r))
	if v, err := f.releases.Get(r.ID); err != nil || v.(*ct.Release).Env["A"] != "b" {
		t.Errorf("a release with an id in upper case: %v", err)
	}
	if spec, err := NewJobRepo(db).GetBuildSpec(strings.ToUpper(f.job.UUID)); err != nil || spec.Env["SECRET"] == "" {
		t.Errorf("a build with an id in upper case: %v", err)
	}
	// A JSON string that is not sealed is no env.
	execSQL(t, db, `UPDATE releases SET env = '"text"' WHERE release_id = $1`, f.first.ID)
	if _, err := f.releases.Get(f.first.ID); !isSecretError(err) {
		t.Errorf("an env that is a text: %v", err)
	}
}

// Migrations 122 and 123 in a database with rows, also a deleted release that an app still
// has: check_release_delete refuses other changes of it.
func TestMigrateSecretsKeepsTheRows(t *testing.T) {
	const dbname = "controllertest_secrets_migrate"
	must(t, pgtestutils.SetupPostgres(dbname))
	db := secretsPool(t, dbname, "", nil)
	var before postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 122 {
			before = append(before, m)
		}
	}
	must(t, before.Migrate(db))
	app, live, deleted, plain, resource, provider := random.UUID(), random.UUID(), random.UUID(), random.UUID(), random.UUID(), random.UUID()
	execSQL(t, db, `INSERT INTO apps (app_id, name) VALUES ($1, 'shop')`, app)
	execSQL(t, db, `INSERT INTO releases (release_id, app_id, env) VALUES ($1, $2, '{"R_SERVICE_ALIAS": " b ", "Q_SERVICE_ALIAS": "a", "SERVICE": "x"}')`, live, app)
	execSQL(t, db, `INSERT INTO releases (release_id, app_id, env) VALUES ($1, $2, '{"R_SERVICE_ALIAS": "c"}')`, deleted, app)
	execSQL(t, db, `INSERT INTO releases (release_id, app_id) VALUES ($1, $2)`, plain, app)
	execSQL(t, db, `UPDATE apps SET release_id = $1 WHERE app_id = $2`, deleted, app)
	execSQL(t, db, `ALTER TABLE releases DISABLE TRIGGER USER`)
	execSQL(t, db, `UPDATE releases SET deleted_at = now() WHERE release_id = $1`, deleted)
	execSQL(t, db, `ALTER TABLE releases ENABLE TRIGGER USER`)
	execSQL(t, db, `INSERT INTO providers (provider_id, name, url) VALUES ($1, 'p', 'http://p')`, provider)
	execSQL(t, db, `INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'e', '{"FLYNN_INSTANCE_PORT": " 3005 "}')`, resource, provider)
	execSQL(t, db, `UPDATE acme_config SET account_key = 'k'`)
	var updated, after time.Time
	must(t, db.QueryRow(`SELECT updated_at FROM acme_config`).Scan(&updated))

	must(t, MigrateDB(db))
	must(t, MigrateDB(db)) // the list of the migrations is a view by now
	for id, want := range map[string]string{live: "a,b", deleted: "c", plain: ""} {
		var got string
		must(t, db.QueryRow(`SELECT COALESCE(array_to_string(service_aliases, ','), '') FROM releases WHERE release_id = $1`, id).Scan(&got))
		if got != want {
			t.Errorf("aliases %q, want %q", got, want)
		}
	}
	var port int
	must(t, db.QueryRow(`SELECT env_instance_port FROM resources WHERE resource_id = $1`, resource).Scan(&port))
	if port != 3005 {
		t.Errorf("port %d", port)
	}
	must(t, db.QueryRow(`SELECT updated_at FROM acme_config`).Scan(&after))
	if !after.Equal(updated) {
		t.Error("the migration changed a time")
	}
	var last, n int
	must(t, db.QueryRow(`SELECT max(id)::int, count(*)::int FROM schema_migrations`).Scan(&last, &n))
	if last != (*migrations)[len(*migrations)-1].ID || n != len(*migrations) {
		t.Errorf("%d migrations up to %d", n, last)
	}
	// Both triggers work as before without the setting of the rewrite.
	if err := db.Exec(`UPDATE releases SET meta = '{}' WHERE release_id = $1`, deleted); err == nil {
		t.Error("a deleted release that an app has is changed")
	}
	execSQL(t, db, `UPDATE acme_config SET contact_email = 'a'`)
	must(t, db.QueryRow(`SELECT updated_at FROM acme_config`).Scan(&after))
	if !after.After(updated) {
		t.Error("updated_at does not follow a change")
	}
}

// The database refuses clear text in the columns that the Go code seals, and in no other one.
func TestTheTriggersAndTheCodeNameTheSameSecrets(t *testing.T) {
	const dbname = "controllertest_secrets_triggers"
	secretsDB(t, dbname)
	db := secretsPool(t, dbname, secretsAppName, nil)
	var want []string
	for _, table := range secretTables {
		for _, c := range table.columns {
			want = append(want, c.table+"."+c.column)
		}
	}
	slices.Sort(want)
	rows, err := db.Query(`SELECT c.relname || '.' || a.attname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY(t.tgattr) WHERE t.tgname = 'refuse_clear_secret'`)
	must(t, err)
	var got []string
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		got = append(got, s)
	}
	must(t, rows.Err())
	slices.Sort(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the triggers are on %v\nthe code has %v", got, want)
	}
	var def string
	must(t, db.QueryRow(`SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgname = 'refuse_clear_secret' AND tgrelid = 'events'::regclass`).Scan(&def))
	for typ := range secretEventTypes {
		if !strings.Contains(def, "'"+string(typ)+"'") {
			t.Errorf("the trigger does not have the event %s", typ)
		}
		def = strings.Replace(def, "'"+string(typ)+"'", "", 1)
	}
	if left := strings.Count(def, "'") - strings.Count(def, "'string'")*2 - strings.Count(def, "'events.data'")*2; left != 0 {
		t.Errorf("the trigger has other events: %s", def)
	}
}

// A host that joins while the master key is rotated: its controller has only the old key. It
// starts before the change, which then sees it, or it reads the keys after the change and says
// what is missing. It never runs with keys that are gone.
func TestAControllerThatStartsWhileTheKeyIsRotated(t *testing.T) {
	const dbname = "controllertest_secrets_join"
	secretsDB(t, dbname)
	key, next := newMasterKey(t), newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key, next})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	joining := secretsPool(t, dbname, secretsAppName, PrepareStatements)
	started := make(chan error, 1)
	must(t, NewSecretsRepo(db).change(func(tx *postgres.DBTx, s *Secrets, st *secretsState) error {
		must(t, checkControllers(tx, next.ID()))
		go func() {
			_, err := UseSecrets(joining, secretbox.Keys{key}, "web")
			started <- err
		}()
		select {
		case err := <-started:
			t.Errorf("the controller did not wait for the change: %v", err)
			started <- err
		case <-time.After(300 * time.Millisecond):
		}
		return rewrapDataKeys(tx, s, next.ID())
	}))
	var missing *secretbox.MissingKeyError
	if err := <-started; !errors.As(err, &missing) || missing.ID != next.ID() {
		t.Errorf("the controller starts without the new key: %v", err)
	}
	if st := secretsStatus(t, db); len(st.Controllers) != 1 {
		t.Error(describe(st))
	}
}
