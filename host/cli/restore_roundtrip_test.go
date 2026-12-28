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
	if err := db.Exec(`WITH job AS (INSERT INTO job_cache (cluster_id, app_id, release_id, state) SELECT 'host1-' || app_id, app_id, release_id, 'up' FROM apps RETURNING job_id),
		vol AS (INSERT INTO volumes (host_id, type, state) SELECT 'host1', 'data', 'created' FROM job RETURNING volume_id),
		output AS (INSERT INTO job_output (job_id, body, plain_bytes) SELECT job_id, '', 0 FROM job)
		INSERT INTO job_volumes (job_id, volume_id) SELECT job_id, volume_id FROM job, vol`); err != nil {
		t.Fatal(err)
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
	pgTool(t, connect+dump+connect+controllerdata.RestoredEnvTable+
		restoredEnvSQL("postgres", "SINGLETON", "true")+
		dropProcessSingletonSQL("postgres", "postgres")+
		formationScaleSQL("postgres", "postgres", 1)+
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
	pgTool(t, removeStaleRecordsSQL(time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)), "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", dst)
	if n := strings.TrimSpace(pgTool(t, "SELECT (SELECT count(*) FROM job_cache) + (SELECT count(*) FROM volumes)", "psql", "-XtA", dst)); n != "0" {
		t.Errorf("%s old jobs and volumes are left", n)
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

// CORE-109: an error here stops the restore. Before, the app stayed on the image of the backup.
func TestARestoreUsesTheImageOfTheTarball(t *testing.T) {
	const dbname = "hostcli_restore_images"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	db, err := controllerDB(t, dbname, nil)
	if err != nil {
		t.Fatal(err)
	}
	apps, artifacts := controllerdata.NewAppRepo(db, "example.com", nil), controllerdata.NewArtifactRepo(db)
	releases := controllerdata.NewReleaseRepo(db, artifacts, nil)
	image := func(uri string) *ct.Artifact {
		return &ct.Artifact{Type: ct.ArtifactTypeFlynn, URI: uri, RawManifest: []byte(`{"id": "` + uri + `"}`), Size: 1, LayerURLTemplate: "http://layers"}
	}
	release := func(app *ct.App, uris ...string) string {
		r := &ct.Release{AppID: app.ID}
		for _, uri := range uris {
			a := image(uri)
			if err := artifacts.Add(a); err != nil {
				t.Fatal(err)
			}
			r.ArtifactIDs = append(r.ArtifactIDs, a.ID)
		}
		if err := releases.Add(r); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	for name, x := range map[string]struct {
		other   []string // the images of a release that is not the current one
		current []string
		want    []string
	}{
		"plain":                          {nil, []string{"old"}, []string{"new"}},
		"same version":                   {nil, []string{"new"}, []string{"new"}},
		"another release has the image":  {[]string{"new"}, []string{"old"}, []string{"new"}},
		"more than one image":            {nil, []string{"old", "extra"}, []string{"new", "extra"}},
		"more than one, and another has": {[]string{"new"}, []string{"old", "extra"}, []string{"new", "extra"}},
	} {
		t.Run(name, func(t *testing.T) {
			app := &ct.App{Name: strings.NewReplacer(" ", "-", ",", "").Replace(name), Meta: map[string]string{"flynn-system-app": "true"}}
			if err := apps.Add(app); err != nil {
				t.Fatal(err)
			}
			uris := func(in []string) (out []string) {
				for _, uri := range in {
					out = append(out, "http://"+app.Name+"/"+uri)
				}
				return out
			}
			if x.other != nil {
				release(app, uris(x.other)...)
			}
			current := release(app, uris(x.current)...)
			if err := apps.SetRelease(app, current); err != nil {
				t.Fatal(err)
			}
			fromTarball := image(uris([]string{"new"})[0])
			fromTarball.RawManifest = []byte(`{"id": "from the tarball"}`)
			pgTool(t, restoreArtifactSQL(app.Name, fromTarball), "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", dbname)

			got, err := releases.Get(current)
			if err != nil {
				t.Fatal(err)
			}
			var gotURIs []string
			for i, id := range got.(*ct.Release).ArtifactIDs {
				a, err := artifacts.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				gotURIs = append(gotURIs, a.(*ct.Artifact).URI)
				if tarball := strings.Contains(string(a.(*ct.Artifact).RawManifest), "from the tarball"); tarball != (i == 0) {
					t.Errorf("image %d has the manifest %s", i, a.(*ct.Artifact).RawManifest)
				}
			}
			if want := uris(x.want); strings.Join(gotURIs, " ") != strings.Join(want, " ") {
				t.Errorf("the app has the images %v, want %v", gotURIs, want)
			}
		})
	}
}
