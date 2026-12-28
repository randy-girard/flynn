package cli

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx"
	controllerdata "github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/secretbox"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// controllerDB connects to dbname like a controller, with keys when they are not nil.
func controllerDB(t *testing.T, dbname string, keys secretbox.Keys) (*postgres.DB, error) {
	t.Helper()
	open := func(prepare func(*pgx.Conn) error) *postgres.DB {
		cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
		if err != nil {
			t.Fatal(err)
		}
		cfg.RuntimeParams = map[string]string{"application_name": controllerdata.Conf().AppName}
		pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, AfterConnect: prepare, MaxConnections: 5, AcquireTimeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return postgres.New(pool, nil)
	}
	db := open(nil)
	if err := controllerdata.MigrateDB(db); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open(controllerdata.PrepareStatements)
	t.Cleanup(db.Close)
	_, err := controllerdata.UseSecrets(db, keys, "web")
	return db, err
}

func pgTool(t *testing.T, stdin string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, &stderr)
	}
	return string(out)
}

// CORE-69: a dump of the controller goes through the real pg_dump and psql with the SQL that the
// restore adds, and the controller starts on it. The env is encrypted before, or after.
func TestRestoreOfTheStoredSecrets(t *testing.T) {
	for name, encrypted := range map[string]bool{"in clear text": false, "encrypted": true} {
		t.Run(name, func(t *testing.T) { testRestoreOfTheStoredSecrets(t, encrypted) })
	}
}

func testRestoreOfTheStoredSecrets(t *testing.T, encrypted bool) {
	const src, dst = "hostcli_restore_src", "hostcli_restore_dst"
	key := testSecretsKey(t)
	if err := pgtestutils.SetupPostgres(src); err != nil {
		t.Fatal(err)
	}
	db, err := controllerDB(t, src, secretbox.Keys{key})
	if err != nil {
		t.Fatal(err)
	}
	repo := controllerdata.NewSecretsRepo(db)
	if encrypted {
		if err := repo.Enable(key.ID()); err != nil {
			t.Fatal(err)
		}
	}
	apps, releases := controllerdata.NewAppRepo(db, "example.com", nil), controllerdata.NewReleaseRepo(db, controllerdata.NewArtifactRepo(db), nil)
	ids := map[string]string{}
	for name, env := range map[string]map[string]string{
		"discoverd": {"DISCOVERD_AUTH_KEY": "stored-secret-1", "DISCOVERD_PEERS": "10.0.0.1:1111"},
		"postgres":  {"PGPASSWORD": "stored-secret-2", "SINGLETON": "false"},
	} {
		app := &ct.App{Name: name, Meta: map[string]string{"flynn-system-app": "true"}}
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
		release := &ct.Release{AppID: app.ID, Env: env, Processes: map[string]ct.ProcessType{name: {Env: map[string]string{"SINGLETON": "false", "KEEP": "1"}}}}
		if err := releases.Add(release); err != nil {
			t.Fatal(err)
		}
		if err := apps.SetRelease(app, release.ID); err != nil {
			t.Fatal(err)
		}
		ids[name] = release.ID
	}
	dump := pgTool(t, "", "pg_dump", src)
	if got := strings.Contains(dump, "stored-secret-"); got == encrypted {
		t.Fatalf("secrets in clear text in the dump: %v", got)
	}

	if err := pgtestutils.SetupPostgres(dst); err != nil {
		t.Fatal(err)
	}
	connect, err := psqlConnectLine(dst)
	if err != nil {
		t.Fatal(err)
	}
	// The restore itself does not stop on an error of psql, so the test must.
	pgTool(t, connect+dump+connect+controllerdata.RestoredEnvTable+
		restoredEnvSQL("postgres", "SINGLETON", "true")+
		dropProcessSingletonSQL("postgres", "postgres")+
		restoredEnvSQL("discoverd", "DISCOVERD_PEERS", nasty),
		"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "postgres")

	if encrypted {
		if _, err := controllerDB(t, dst, secretbox.Keys{testSecretsKey(t)}); err == nil || !strings.Contains(err.Error(), key.ID()) {
			t.Errorf("a controller with another key starts: %v", err)
		}
	}
	if db, err = controllerDB(t, dst, secretbox.Keys{key}); err != nil {
		t.Fatal(err)
	}
	if err := controllerdata.ApplyRestoredEnv(db); err != nil {
		t.Fatal(err)
	}
	// The bootstrap turns it on, also when it was on before.
	repo = controllerdata.NewSecretsRepo(db)
	if err := repo.Enable(key.ID()); err != nil {
		t.Fatal(err)
	}
	for more := true; more; {
		if more, err = repo.RewriteBatch(10); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := repo.Status(); err != nil || st.State != ct.SecretsOn || st.MasterKeyID != key.ID() {
		t.Errorf("after the restore: %+v, %v", st, err)
	}
	releases = controllerdata.NewReleaseRepo(db, controllerdata.NewArtifactRepo(db), nil)
	for name, want := range map[string]map[string]string{
		"discoverd": {"DISCOVERD_AUTH_KEY": "stored-secret-1", "DISCOVERD_PEERS": nasty},
		"postgres":  {"PGPASSWORD": "stored-secret-2", "SINGLETON": "true"},
	} {
		got, err := releases.Get(ids[name])
		if err != nil {
			t.Fatal(err)
		}
		if env := got.(*ct.Release).Env; mustJSONString(env) != mustJSONString(want) {
			t.Errorf("env of %s: %v, want %v", name, env, want)
		}
		if _, ok := got.(*ct.Release).Processes[name].Env["SINGLETON"]; ok != (name == "discoverd") {
			t.Errorf("processes of %s: %v", name, got.(*ct.Release).Processes)
		}
	}
	if dump := pgTool(t, "", "pg_dump", dst); strings.Contains(dump, "stored-secret-") {
		t.Error("a secret is in clear text after the restore")
	}
}
