package data

import (
	"reflect"
	"strings"
	"sync"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

func TestApplyRestoredEnv(t *testing.T) {
	const dbname = "controllertest_restored_env"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, ApplyRestoredEnv(db)) // every start that is no restore

	f := newSecretsFixture(t, db)
	apps := NewAppRepo(db, "example.com", nil)
	add := func(name string, env map[string]string) *ct.Release {
		t.Helper()
		app := &ct.App{Name: name, Meta: map[string]string{"flynn-system-app": "true"}}
		must(t, apps.Add(app))
		r := &ct.Release{AppID: app.ID, Env: env}
		must(t, f.releases.Add(r))
		must(t, apps.SetRelease(app, r.ID))
		return r
	}
	discoverd := add("discoverd", map[string]string{"A": "discoverd-secret", "DISCOVERD_PEERS": "old", "X_SERVICE_ALIAS": "other"})
	pg := add("postgres", nil)
	shop := add("shop", map[string]string{"A": "b"})
	gone := add("gone", map[string]string{"A": "b"})
	execSQL(t, db, "UPDATE apps SET deleted_at = now() WHERE name = 'gone'")

	must(t, apps.Add(&ct.App{Name: "empty", Meta: map[string]string{"flynn-system-app": "true"}})) // it has no release

	restore := func(rows ...[3]string) {
		t.Helper()
		execSQL(t, db, "CREATE TABLE IF NOT EXISTS restored_env (left_from_the_backup int)")
		execScript(t, db, RestoredEnvTable)
		for _, r := range rows {
			execSQL(t, db, "INSERT INTO restored_env (app, key, value) VALUES ($1, $2, $3)", r[0], r[1], r[2])
		}
	}
	check := func(when string, r *ct.Release, want map[string]string) {
		t.Helper()
		got, err := f.releases.Get(r.ID)
		must(t, err)
		if env := got.(*ct.Release).Env; !reflect.DeepEqual(env, want) {
			t.Errorf("%s: env %v, want %v", when, env, want)
		}
	}
	for _, state := range []string{ct.SecretsOff, ct.SecretsOn} {
		if state == ct.SecretsOn {
			must(t, NewSecretsRepo(db).Enable(key.ID()))
			rewriteAll(t, db)
		}
		nasty := "it's; -- \\ \"" + state
		restore([3]string{"discoverd", "DISCOVERD_PEERS", "first"}, [3]string{"discoverd", "DISCOVERD_PEERS", nasty},
			[3]string{"postgres", "SINGLETON", state}, [3]string{"gone", "A", "changed"}, [3]string{"unknown", "A", "changed"}, [3]string{"empty", "A", "changed"})
		// The web job and the worker start at the same time.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := ApplyRestoredEnv(db); err != nil {
					t.Errorf("%s: %v", state, err)
				}
			}()
		}
		wg.Wait()
		check(state, discoverd, map[string]string{"A": "discoverd-secret", "DISCOVERD_PEERS": nasty, "X_SERVICE_ALIAS": "other"})
		check(state, pg, map[string]string{"SINGLETON": state})
		check(state, shop, map[string]string{"A": "b"})
		check(state, gone, map[string]string{"A": "b"})
		var alias string
		must(t, db.QueryRow("SELECT array_to_string(service_aliases, ',') FROM releases WHERE release_id = $1", discoverd.ID).Scan(&alias))
		if alias != "other" {
			t.Errorf("%s: aliases %q", state, alias)
		}
		if st := secretsStatus(t, db); st.State != state {
			t.Errorf("after the change: %s", describe(st))
		}
		var tables int
		must(t, db.QueryRow("SELECT count(*)::int FROM pg_tables WHERE tablename = 'restored_env'").Scan(&tables))
		if tables != 0 {
			t.Errorf("%s: the table is there still", state)
		}
	}

	// An env that cannot be read stops the start, and nothing is lost.
	restore([3]string{"discoverd", "DISCOVERD_PEERS", "last"}, [3]string{"postgres", "SINGLETON", "last"})
	execSQL(t, db, "UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE release_id = $2", shop.ID, discoverd.ID)
	if err := ApplyRestoredEnv(db); !isSecretError(err) || !strings.Contains(err.Error(), "releases.env") {
		t.Errorf("an env that cannot be read: %v", err)
	}
	check("after the error", pg, map[string]string{"SINGLETON": ct.SecretsOn})
	var left int
	must(t, db.QueryRow("SELECT count(*)::int FROM restored_env").Scan(&left))
	if left != 2 {
		t.Errorf("%d changes are left, want 2", left)
	}
}

// execScript runs more than one statement, like psql.
func execScript(t *testing.T, db *postgres.DB, script string) {
	t.Helper()
	conn, err := db.ConnPool.Acquire()
	must(t, err)
	defer db.ConnPool.Release(conn)
	_, err = conn.Exec(script)
	must(t, err)
}

// The restore runs as the superuser, and the controller must drop the table.
func TestRestoredEnvBelongsToTheController(t *testing.T) {
	const dbname, role = "controllertest_restored_env_owner", "controllertest restored env"
	secretsDB(t, dbname)
	db := secretsPool(t, dbname, secretsAppName, nil)
	execSQL(t, db, `CREATE ROLE "`+role+`"`)
	defer execSQL(t, db, `DROP ROLE "`+role+`"`)
	defer execSQL(t, db, `REASSIGN OWNED BY "`+role+`" TO CURRENT_USER`)
	execSQL(t, db, `ALTER TABLE releases OWNER TO "`+role+`"`)
	execScript(t, db, RestoredEnvTable)
	var owner string
	must(t, db.QueryRow("SELECT tableowner FROM pg_tables WHERE tablename = 'restored_env'").Scan(&owner))
	if owner != role {
		t.Errorf("the table belongs to %q", owner)
	}
}
