package data

import (
	"fmt"
	"strings"
)

// The transaction advisory locks of the stored secrets. Whoever writes a secret has the
// first one shared until it commits (secrets_write_key), and a change of the key takes it
// alone: so no value of the old form or key comes after the change. Whoever has the last one
// looks at every value at the end of a rewrite.
const (
	secretsWriteLock   int64 = 83420192
	secretsRewriteLock int64 = 83420193
	secretsCheckLock   int64 = 83420194
)

// secretsAppName is the application_name of the connections of a controller that reads
// sealed secrets. An older controller has none: see secrets_version_guard and oldSessions.
const secretsAppName = "flynn-controller/secrets-1"

// migrateSecrets makes the tables of the stored secrets (CORE-69) and what keeps an older
// controller, which knows nothing of them, from doing harm while values are sealed:
// it cannot start and it cannot write a secret in clear text. Both say why.
var migrateSecrets = append([]string{
	// The data keys, each encrypted with a master key that is not in the database. A
	// retired one sealed values before, and none now. It stays: it costs nothing, and a
	// value that needs it would be lost without it.
	`CREATE TABLE secrets_data_keys (
		key_id text PRIMARY KEY,
		master_key_id text NOT NULL,
		wrapped text NOT NULL,
		created_at timestamptz NOT NULL DEFAULT now(),
		retired_at timestamptz
	)`,
	// key_id seals what is written now. NULL: secrets are written in clear text.
	// saved_key_id is the master key that an admin has saved outside of the cluster.
	`CREATE TABLE secrets_state (
		id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
		key_id text REFERENCES secrets_data_keys (key_id),
		saved_key_id text
	)`,
	`INSERT INTO secrets_state (id) VALUES (1)`,
	// How far the rows of a table are rewritten to the form that is written now. It is empty
	// when every value has that form.
	`CREATE TABLE secrets_rewrites (
		table_name text PRIMARY KEY,
		position text NOT NULL DEFAULT '',
		done boolean NOT NULL DEFAULT false,
		failed integer NOT NULL DEFAULT 0,
		error text NOT NULL DEFAULT ''
	)`,
	// The processes that use the database now, with the master keys that they have.
	`CREATE TABLE secrets_controllers (
		instance uuid PRIMARY KEY,
		name text NOT NULL,
		master_key_ids text[] NOT NULL DEFAULT '{}',
		error text NOT NULL DEFAULT '',
		seen_at timestamptz NOT NULL DEFAULT now()
	)`,
	`CREATE FUNCTION secrets_write_key() RETURNS text AS $$
	BEGIN
		PERFORM pg_advisory_xact_lock_shared(` + fmt.Sprint(secretsWriteLock) + `);
		-- A statement of its own: it sees what was committed while this waited.
		RETURN (SELECT key_id FROM secrets_state);
	END;
	$$ LANGUAGE plpgsql`,
	`CREATE FUNCTION refuse_clear_secret() RETURNS TRIGGER AS $$
	BEGIN
		IF secrets_write_key() IS NOT NULL THEN
			RAISE EXCEPTION 'the secrets in this database are encrypted, and this version of Flynn is too old to write %: use the newer version, and run "flynn-host secrets:disable" there before a downgrade', TG_ARGV[0]
				USING ERRCODE = 'object_not_in_prerequisite_state';
		END IF;
		RETURN NULL;
	END;
	$$ LANGUAGE plpgsql`,
	// The first thing that a controller reads at its start is the list of the migrations. So
	// that is a view now, which refuses an older controller while values are sealed. (Row
	// security would do the same, and pg_dump of the owner refuses such a table.)
	`ALTER TABLE schema_migrations RENAME TO schema_versions`,
	`CREATE FUNCTION secrets_version_guard() RETURNS boolean AS $$
	BEGIN
		IF current_setting('application_name') = ''
		AND EXISTS (SELECT 1 FROM secrets_data_keys WHERE retired_at IS NULL) THEN
			RAISE EXCEPTION 'the secrets in this database are encrypted, and this version of Flynn is too old to read them: use the newer version, and run "flynn-host secrets:disable" there before a downgrade'
				USING ERRCODE = 'object_not_in_prerequisite_state';
		END IF;
		RETURN true;
	END;
	$$ LANGUAGE plpgsql STABLE`,
	`CREATE VIEW schema_migrations AS SELECT id FROM schema_versions WHERE secrets_version_guard()`,
	// The rewrite of a row changes only the form of a secret. So it does not change
	// updated_at, and it also rewrites a deleted release that an app still has.
	`CREATE OR REPLACE FUNCTION set_updated_at_column() RETURNS TRIGGER AS $$
	BEGIN
		IF current_setting('flynn.secrets_rewrite', true) = 'on' THEN
			RETURN NEW;
		END IF;
		NEW.updated_at = CURRENT_TIMESTAMP AT TIME ZONE 'UTC';
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql`,
	`CREATE OR REPLACE FUNCTION check_release_delete() RETURNS TRIGGER AS $$
	BEGIN
		IF current_setting('flynn.secrets_rewrite', true) = 'on' THEN
			RETURN NULL;
		END IF;
		IF NEW.deleted_at IS NOT NULL AND (SELECT COUNT(*) FROM apps WHERE release_id = NEW.release_id) != 0 THEN
			RAISE EXCEPTION 'cannot delete current app release' USING ERRCODE = 'check_violation';
		END IF;

		RETURN NULL;
	END;
	$$ LANGUAGE plpgsql`,
}, refuseClearSecretTriggers()...)

// refuseClearSecretTriggers refuse a secret in clear text while secrets are sealed. A
// sealed value is a string in a JSON column, where a secret never is one, and starts with
// secretbox.Prefix in a text column. A migration does not change: a new column needs a
// new one.
func refuseClearSecretTriggers() []string {
	clearJSON := func(column string) string { return "jsonb_typeof(NEW." + column + ") <> 'string'" }
	clearText := func(column string) string {
		return "(NEW." + column + " <> '' AND left(NEW." + column + ", 10) <> 'flynn-enc:')"
	}
	var out []string
	for _, t := range []struct{ table, columns, when string }{
		{"releases", "env", clearJSON("env")},
		{"resources", "env", clearJSON("env")},
		{"build_specs", "env", clearJSON("env")},
		{"certificates", "key", clearText("key")},
		{"managed_certificates", "key", clearText("key")},
		{"acme_config", "account_key", clearText("account_key")},
		{"github_app_config", "private_key, webhook_secret, client_secret", clearText("private_key") + " OR " + clearText("webhook_secret") + " OR " + clearText("client_secret")},
		{"domain_migrations", "old_tls_cert, tls_cert", clearJSON("old_tls_cert") + " OR " + clearJSON("tls_cert")},
		{"sinks", "config", clearJSON("config")},
		{"events", "data", `NEW.object_type IN ('app_deletion', 'app_release', 'domain_migration', 'managed_certificate', 'release', 'resource', 'resource_app_deletion', 'resource_deletion', 'route', 'route_deletion', 'sink', 'sink_deletion') AND ` + clearJSON("data")},
	} {
		out = append(out, fmt.Sprintf(`CREATE TRIGGER refuse_clear_secret AFTER INSERT OR UPDATE OF %s ON %s
			FOR EACH ROW WHEN (%s) EXECUTE PROCEDURE refuse_clear_secret('%s')`,
			t.columns, t.table, t.when, t.table+"."+strings.ReplaceAll(t.columns, ", ", "/")))
	}
	return out
}

// migrateSecretColumns gives a column to what SQL looks for in an env, which it cannot
// read when it is sealed: the services that an app serves for another one, and the
// instance port. Neither is a secret. An older controller writes an env in clear text and
// does not know the columns, so a trigger fills them from such an env.
var migrateSecretColumns = []string{
	`ALTER TABLE releases ADD COLUMN service_aliases text[]`,
	`CREATE FUNCTION release_env_aliases(env jsonb) RETURNS text[] AS $$
		SELECT array_agg(DISTINCT btrim(value) ORDER BY btrim(value)) FROM jsonb_each_text(CASE jsonb_typeof(env) WHEN 'object' THEN env ELSE '{}' END)
		WHERE right(key, 14) = '_SERVICE_ALIAS' AND btrim(value) <> ''
	$$ LANGUAGE sql IMMUTABLE`,
	`CREATE FUNCTION set_release_env_columns() RETURNS TRIGGER AS $$
	BEGIN
		NEW.service_aliases = release_env_aliases(NEW.env);
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql`,
	`ALTER TABLE resources ADD COLUMN env_instance_port integer`,
	`CREATE FUNCTION set_resource_env_columns() RETURNS TRIGGER AS $$
	BEGIN
		NEW.env_instance_port = ` + strings.ReplaceAll(instancePortFromEnvSQL, "env->>", "NEW.env->>") + `;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql`,
	`CREATE TRIGGER set_release_env_columns BEFORE INSERT OR UPDATE OF env ON releases
		FOR EACH ROW WHEN (jsonb_typeof(NEW.env) IS DISTINCT FROM 'string') EXECUTE PROCEDURE set_release_env_columns()`,
	`CREATE TRIGGER set_resource_env_columns BEFORE INSERT OR UPDATE OF env ON resources
		FOR EACH ROW WHEN (jsonb_typeof(NEW.env) IS DISTINCT FROM 'string') EXECUTE PROCEDURE set_resource_env_columns()`,
	// A deleted release that an app still has is updated too: see check_release_delete.
	`SELECT set_config('flynn.secrets_rewrite', 'on', true)`,
	`UPDATE releases SET service_aliases = release_env_aliases(env)
		WHERE jsonb_typeof(env) = 'object' AND release_env_aliases(env) IS NOT NULL`,
	`UPDATE resources SET env_instance_port = ` + instancePortFromEnvSQL + ` WHERE jsonb_typeof(env) = 'object'`,
	`SELECT set_config('flynn.secrets_rewrite', '', true)`,
}
