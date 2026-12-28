package data

import (
	"github.com/randy-girard/flynn/pkg/postgres"
)

// RestoredEnvTable makes the table with the env vars that a restore changes. The restore runs
// SQL, which cannot read or write an encrypted env, so ApplyRestoredEnv changes the releases
// when the controller starts (CORE-69).
const RestoredEnvTable = `
DROP TABLE IF EXISTS restored_env;
CREATE TABLE restored_env (id serial PRIMARY KEY, app text NOT NULL, key text NOT NULL, value text NOT NULL);
DO $flynn$ BEGIN
	EXECUTE format('ALTER TABLE restored_env OWNER TO %I', (SELECT tableowner FROM pg_tables WHERE schemaname = 'public' AND tablename = 'releases'));
END $flynn$;
`

// ApplyRestoredEnv sets the env vars in restored_env on the current release of their apps, and
// drops the table. The release keeps its id: jobs of it run already. The controller does this
// before it answers, so nobody reads the old values.
func ApplyRestoredEnv(db *postgres.DB) error {
	// Asked first, so that not every start gives an error in the log of Postgres.
	var found bool
	if err := db.QueryRow("SELECT to_regclass('restored_env') IS NOT NULL").Scan(&found); err != nil || !found {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.Exec("LOCK TABLE restored_env"); postgres.IsPostgresCode(err, "42P01") {
		return nil // another controller did it
	} else if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT a.release_id, e.key, e.value FROM restored_env e
		JOIN apps a ON a.name = e.app AND a.deleted_at IS NULL WHERE a.release_id IS NOT NULL ORDER BY e.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	changes := map[string]map[string]string{}
	for rows.Next() {
		var id, key, value string
		if err := rows.Scan(&id, &key, &value); err != nil {
			return err
		}
		if changes[id] == nil {
			changes[id] = map[string]string{}
		}
		changes[id][key] = value
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, change := range changes {
		var stored []byte
		if err := tx.QueryRow("SELECT env FROM releases WHERE release_id = $1 FOR UPDATE", id).Scan(&stored); err != nil {
			return err
		}
		env := map[string]string{}
		if err := secretsOf(tx).openJSON(secretReleaseEnv, id, stored, &env); err != nil {
			return err
		}
		if env == nil { // a JSON null
			env = map[string]string{}
		}
		for key, value := range change {
			env[key] = value
		}
		sealed, err := sealOne(tx, secretReleaseEnv, id, env)
		if err != nil {
			return err
		}
		if err := tx.Exec("UPDATE releases SET env = $2, service_aliases = $3 WHERE release_id = $1", id, sealed, serviceAliases(env)); err != nil {
			return err
		}
	}
	if err := tx.Exec("DROP TABLE restored_env"); err != nil {
		return err
	}
	return tx.Commit()
}
