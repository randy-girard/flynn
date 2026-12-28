package data

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/tcprouteport"
)

// RouterMigrationStart is the ID of the migration that starts the router
// migrations, and is used when restoring cluster backups to determine
// whether or not the restore should import the legacy router database
// into the controller (and thus perform the migrations that would otherwise
// be performed by migration 36 onwards)
const RouterMigrationStart = 36

var migrations *postgres.Migrations

func init() {
	migrations = postgres.NewMigrations()
	migrations.Add(1,
		`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`,

		`CREATE TABLE artifacts (
    artifact_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    type text NOT NULL,
    uri text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
)`,
		`CREATE UNIQUE INDEX ON artifacts (type, uri) WHERE deleted_at IS NULL`,

		`CREATE TABLE releases (
    release_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    artifact_id uuid REFERENCES artifacts (artifact_id),
    meta jsonb,
    env jsonb,
    processes jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
)`,

		`CREATE TYPE deployment_strategy AS ENUM ('all-at-once', 'one-by-one', 'postgres')`,

		`CREATE TABLE apps (
    app_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    name text NOT NULL,
    release_id uuid REFERENCES releases (release_id),
	meta jsonb,
	strategy deployment_strategy NOT NULL DEFAULT 'all-at-once',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
)`,
		`CREATE UNIQUE INDEX ON apps (name) WHERE deleted_at IS NULL`,

		`CREATE SEQUENCE event_ids`,
		`CREATE TYPE event_type AS ENUM ('app_deletion', 'app', 'app_release', 'deployment', 'job', 'scale', 'release', 'artifact', 'provider', 'resource', 'resource_deletion', 'key', 'key_deletion', 'route', 'route_deletion', 'domain_migration')`,
		`CREATE TABLE events (
    event_id    bigint         PRIMARY KEY DEFAULT nextval('event_ids'),
    app_id      uuid           REFERENCES apps (app_id),
    object_type event_type NOT NULL,
    object_id   text           NOT NULL,
    unique_id   text,
    data        jsonb,
    created_at  timestamptz    NOT NULL DEFAULT now()
)`,

		`CREATE INDEX ON events (object_type)`,
		`CREATE UNIQUE INDEX ON events (unique_id)`,
		`CREATE FUNCTION notify_event() RETURNS TRIGGER AS $$
    BEGIN
  IF NEW.app_id IS NOT NULL THEN
    PERFORM pg_notify('events', NEW.event_id || ':' || NEW.app_id);
  ELSE
		PERFORM pg_notify('events', NEW.event_id::text);
  END IF;
	RETURN NULL;
    END;
$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER notify_event
    AFTER INSERT ON events
    FOR EACH ROW EXECUTE PROCEDURE notify_event()`,

		`CREATE TABLE formations (
    app_id uuid NOT NULL REFERENCES apps (app_id),
    release_id uuid NOT NULL REFERENCES releases (release_id),
    processes jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    PRIMARY KEY (app_id, release_id)
)`,

		`CREATE FUNCTION notify_formation() RETURNS TRIGGER AS $$
    BEGIN
        PERFORM pg_notify('formations', NEW.app_id || ':' || NEW.release_id);
        RETURN NULL;
    END;
$$ LANGUAGE plpgsql`,

		`CREATE TRIGGER notify_formation
    AFTER INSERT OR UPDATE ON formations
    FOR EACH ROW EXECUTE PROCEDURE notify_formation()`,

		`CREATE TABLE providers (
    provider_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    name text NOT NULL UNIQUE,
    url text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
)`,

		`CREATE TABLE resources (
    resource_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    provider_id uuid NOT NULL REFERENCES providers (provider_id),
    external_id text NOT NULL,
    env jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    UNIQUE (provider_id, external_id)
)`,

		`CREATE TABLE app_resources (
    app_id uuid NOT NULL REFERENCES apps (app_id),
    resource_id uuid NOT NULL REFERENCES resources (resource_id),
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    PRIMARY KEY (app_id, resource_id)
)`,
		`CREATE INDEX ON app_resources (resource_id)`,

		`CREATE TYPE job_state AS ENUM ('starting', 'up', 'down', 'crashed', 'failed')`,
		`CREATE TABLE job_cache (
    job_id text PRIMARY KEY,
    app_id uuid NOT NULL REFERENCES apps (app_id),
    release_id uuid NOT NULL REFERENCES releases (release_id),
    process_type text,
    state job_state NOT NULL,
    meta jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
)`,
		`CREATE FUNCTION check_job_state() RETURNS TRIGGER AS $$
    BEGIN
        IF NEW.state < OLD.state THEN
	    RAISE EXCEPTION 'invalid job state transition: % -> %', OLD.state, NEW.state USING ERRCODE = 'check_violation';
        ELSE
	    RETURN NEW;
        END IF;
    END;
$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER job_state_trigger
    AFTER UPDATE ON job_cache
    FOR EACH ROW EXECUTE PROCEDURE check_job_state()`,

		`CREATE SEQUENCE name_ids MAXVALUE 4294967295`,
		`CREATE TABLE deployments (
    deployment_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
    app_id uuid NOT NULL,
    old_release_id uuid REFERENCES releases (release_id),
    new_release_id uuid NOT NULL REFERENCES releases (release_id),
    strategy deployment_strategy NOT NULL,
    processes jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz)`,

		`CREATE UNIQUE INDEX isolate_deploys ON deployments (app_id)
    WHERE finished_at is NULL`,

		`CREATE TABLE domain_migrations (
			migration_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			old_domain text NOT NULL,
			domain text NOT NULL,
			old_tls_cert jsonb,
			tls_cert jsonb,
			created_at timestamptz NOT NULL DEFAULT now(),
			finished_at timestamptz)`,
	)
	migrations.Add(2,
		`CREATE TABLE que_jobs (
    priority     smallint    NOT NULL DEFAULT 100,
    run_at       timestamptz NOT NULL DEFAULT now(),
    job_id       bigserial   NOT NULL,
    job_class    text        NOT NULL,
    args         json        NOT NULL DEFAULT '[]'::json,
    error_count  integer     NOT NULL DEFAULT 0,
    last_error   text,
    queue        text        NOT NULL DEFAULT '',
    locked_until timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT que_jobs_pkey PRIMARY KEY (queue, priority, run_at, job_id))`,
		`COMMENT ON TABLE que_jobs IS '3'`,
	)
	migrations.Add(3,
		`ALTER TABLE apps ADD COLUMN deploy_timeout integer NOT NULL DEFAULT 30`,
		`UPDATE apps SET deploy_timeout = 120 WHERE name = 'controller'`,
		`UPDATE apps SET deploy_timeout = 120 WHERE name = 'postgres'`,
	)
	migrations.Add(4,
		`CREATE TABLE deployment_strategies (name text PRIMARY KEY)`,
		`INSERT INTO deployment_strategies (name) VALUES
			('all-at-once'), ('one-by-one'), ('postgres')`,
		`ALTER TABLE apps ALTER COLUMN strategy TYPE text`,
		`ALTER TABLE apps ALTER COLUMN strategy SET DEFAULT 'all-at-once'`,
		`ALTER TABLE apps ADD CONSTRAINT apps_strategy_fkey FOREIGN KEY (strategy) REFERENCES deployment_strategies (name)`,
		`ALTER TABLE deployments ALTER COLUMN strategy TYPE text`,
		`ALTER TABLE deployments ADD CONSTRAINT deployments_strategy_fkey FOREIGN KEY (strategy) REFERENCES deployment_strategies (name)`,
		`DROP TYPE deployment_strategy`,

		`CREATE TABLE event_types (name text PRIMARY KEY)`,
		`INSERT INTO event_types (name) VALUES
			('app_deletion'), ('app'), ('app_release'), ('deployment'),
			('job'),('scale'), ('release'), ('artifact'), ('provider'),
			('resource'), ('resource_deletion'), ('key'), ('key_deletion'),
			('route'), ('route_deletion'), ('domain_migration')`,
		`ALTER TABLE events ALTER COLUMN object_type TYPE text`,
		`ALTER TABLE events ADD CONSTRAINT events_object_type_fkey FOREIGN KEY (object_type) REFERENCES event_types (name)`,
		`DROP TYPE event_type`,
	)
	migrations.Add(5,
		`ALTER TABLE deployments ADD COLUMN deploy_timeout integer NOT NULL DEFAULT 30`,
	)
	migrations.Add(6,
		`INSERT INTO deployment_strategies (name) VALUES ('discoverd-meta')`,
	)
	migrations.Add(7,
		`ALTER TABLE job_cache ADD COLUMN exit_status integer`,
		`ALTER TABLE job_cache ADD COLUMN host_error text`,
	)
	migrations.Add(8,
		`CREATE TABLE job_states (name text PRIMARY KEY)`,
		`INSERT INTO job_states (name) VALUES ('starting'), ('up'), ('down'), ('crashed'), ('failed')`,
		`ALTER TABLE job_cache ALTER COLUMN state TYPE text`,
		`ALTER TABLE job_cache ADD CONSTRAINT job_state_fkey FOREIGN KEY (state) REFERENCES job_states (name)`,
		`DROP TRIGGER job_state_trigger ON job_cache`,
		`DROP TYPE job_state`,
	)
	migrations.Add(9,
		`INSERT INTO job_states (name) VALUES ('pending')`,
		`ALTER TABLE job_cache ADD COLUMN run_at timestamptz`,
		`ALTER TABLE job_cache ADD COLUMN restarts integer`,
		`ALTER TABLE job_cache RENAME COLUMN job_id TO cluster_id`,
		`ALTER TABLE job_cache ALTER COLUMN cluster_id TYPE text`,
		`ALTER TABLE job_cache DROP CONSTRAINT job_cache_pkey`,
		`ALTER TABLE job_cache ADD COLUMN job_id uuid PRIMARY KEY DEFAULT uuid_generate_v4()`,
		`ALTER TABLE job_cache ADD COLUMN host_id text`,
		`UPDATE job_cache SET host_id = s.split[1], job_id = s.split[2]::uuid FROM (SELECT cluster_id, regexp_matches(cluster_id, '([^-]+)-(.*)') AS split FROM job_cache) AS s WHERE job_cache.cluster_id = s.cluster_id`,
	)
	migrations.Add(10,
		`ALTER TABLE formations ADD COLUMN tags jsonb`,
	)
	migrations.Add(11,
		`INSERT INTO deployment_strategies VALUES ('sirenia')`,
		`UPDATE apps SET strategy = 'sirenia' WHERE name = 'postgres'`,
		`DELETE FROM deployment_strategies WHERE name = 'postgres'`,
	)
	migrations.Add(12,
		`INSERT INTO event_types (name) VALUES ('resource_app_deletion')`,
	)
	migrations.Add(13,
		// define a function to merge two JSON objects, taken from:
		// https://gist.github.com/inindev/2219dff96851928c2282
		`CREATE OR REPLACE FUNCTION public.jsonb_merge(data jsonb, merge_data jsonb)
		RETURNS jsonb
		IMMUTABLE
		LANGUAGE sql
		AS $$
		    SELECT json_object_agg(key, value)::jsonb
		    FROM (
			WITH to_merge AS (
			    SELECT * FROM jsonb_each(merge_data)
			)
			SELECT *
			FROM jsonb_each(data)
			WHERE key NOT IN (SELECT key FROM to_merge)
			UNION ALL
			SELECT * FROM to_merge
		    ) t;
		$$`,
		`UPDATE apps SET meta = jsonb_merge(meta, '{"flynn-system-critical":"true"}') WHERE name IN ('discoverd', 'flannel', 'postgres', 'controller')`,
	)
	migrations.Add(14,
		`CREATE TABLE backup_statuses (name text PRIMARY KEY)`,
		`INSERT INTO backup_statuses (name) VALUES
			('running'), ('complete'), ('error')`,
		`CREATE TABLE backups (
			backup_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			status text NOT NULL REFERENCES backup_statuses (name),
			sha512 text,
			size bigint,
			error text,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			completed_at timestamptz,
			deleted_at timestamptz
		)`,
		`INSERT INTO event_types (name) VALUES ('cluster_backup')`,
	)
	migrations.Add(15,
		`ALTER TABLE artifacts ADD COLUMN meta jsonb`,
		`CREATE TABLE release_artifacts (
			release_id uuid NOT NULL REFERENCES releases (release_id),
			artifact_id uuid NOT NULL REFERENCES artifacts (artifact_id),
			created_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz,
			PRIMARY KEY (release_id, artifact_id))`,

		// add a check to ensure releases only have a single "docker"
		// artifact, and that artifact is added first
		`CREATE FUNCTION check_release_artifacts() RETURNS TRIGGER AS $$
			BEGIN
			    IF (
			      SELECT COUNT(*)
			      FROM release_artifacts r
			      INNER JOIN artifacts a ON r.artifact_id = a.artifact_id
			      WHERE r.release_id = NEW.release_id AND a.type = 'docker'
			    ) != 1 THEN
			      RAISE EXCEPTION 'must have exactly one artifact of type "docker"' USING ERRCODE = 'check_violation';
			    END IF;

			    RETURN NULL;
			END;
			$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER release_artifacts_trigger
			AFTER INSERT ON release_artifacts
			FOR EACH ROW EXECUTE PROCEDURE check_release_artifacts()`,
		`INSERT INTO release_artifacts (release_id, artifact_id) (SELECT release_id, artifact_id FROM releases WHERE artifact_id IS NOT NULL)`,

		// set "git=true" for releases with SLUG_URL set
		`UPDATE releases SET meta = jsonb_merge(CASE WHEN meta = 'null' THEN '{}' ELSE meta END, '{"git":"true"}') WHERE env ? 'SLUG_URL'`,

		// create file artifacts for any releases with SLUG_URL set,
		// taking care not to create duplicate artifacts
		`DO $$
		DECLARE
			release RECORD;
			artifact uuid;
		BEGIN
			FOR release IN SELECT * FROM releases WHERE env ? 'SLUG_URL' LOOP
				SELECT INTO artifact artifact_id FROM artifacts WHERE type = 'file' AND uri = release.env->>'SLUG_URL';

				IF NOT FOUND THEN
					INSERT INTO artifacts (type, uri, meta)
					VALUES ('file', release.env->>'SLUG_URL', '{"blobstore":"true"}')
					RETURNING artifact_id INTO artifact;
				END IF;

				INSERT INTO release_artifacts (release_id, artifact_id) VALUES(release.release_id, artifact);
			END LOOP;
		END $$`,
		`ALTER TABLE releases DROP COLUMN artifact_id`,
	)
	migrations.Add(16,
		// set "blobstore=true" for artifacts stored in the blobstore
		`UPDATE artifacts SET meta = jsonb_merge(CASE WHEN meta = 'null' THEN '{}' ELSE meta END, '{"blobstore":"true"}') WHERE uri LIKE 'http://blobstore.discoverd/%'`,

		`INSERT INTO event_types (name) VALUES ('release_deletion')`,

		// add a trigger to prevent current app releases from being deleted
		`CREATE FUNCTION check_release_delete() RETURNS TRIGGER AS $$
			BEGIN
				IF NEW.deleted_at IS NOT NULL AND (SELECT COUNT(*) FROM apps WHERE release_id = NEW.release_id) != 0 THEN
					RAISE EXCEPTION 'cannot delete current app release' USING ERRCODE = 'check_violation';
				END IF;

				RETURN NULL;
			END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER check_release_delete AFTER UPDATE ON releases FOR EACH ROW EXECUTE PROCEDURE check_release_delete()`,
	)
	migrations.Add(17,
		// add an "index" column to release_artifacts which is set
		// explicitly to the array index of release.ArtifactIDs
		`ALTER TABLE release_artifacts ADD COLUMN index integer`,
		`CREATE UNIQUE INDEX ON release_artifacts (release_id, index) WHERE deleted_at IS NULL`,
		`DO $$
		DECLARE
			row RECORD;
			release uuid;
			i int;
		BEGIN
			FOR release IN SELECT DISTINCT(release_id) FROM release_artifacts LOOP
				i := 0;
				FOR row IN SELECT * FROM release_artifacts WHERE release_id = release ORDER BY created_at ASC LOOP
					UPDATE release_artifacts SET index = i WHERE release_id = release AND artifact_id = row.artifact_id;
					i := i + 1;
				END LOOP;
			END LOOP;
		END $$`,
		`ALTER TABLE release_artifacts ALTER COLUMN index SET NOT NULL`,
	)
	migrations.Add(18,
		`INSERT INTO event_types (name) VALUES ('app_garbage_collection')`,
	)
	migrations.AddSteps(19,
		migrateProcessArgs,
	)
	migrations.Add(20,
		// update Redis app service name to match the app name
		`UPDATE releases
		SET processes = r.processes
		FROM (
			SELECT r.release_id AS id, jsonb_set(r.processes, '{redis,service}', ('"' || a.name || '"')::jsonb, true) AS processes
			FROM releases r
			INNER JOIN apps a USING (release_id)
			WHERE a.meta->>'flynn-system-app' = 'true' AND a.name LIKE 'redis-%'
		) r
		WHERE release_id = r.id`,
	)
	migrations.Add(21,
		`INSERT INTO job_states (name) VALUES ('stopping')`,
	)
	migrations.Add(22,
		`DROP TRIGGER notify_formation ON formations`,
		`DROP FUNCTION notify_formation()`,
	)
	migrations.Add(23,
		`ALTER TABLE job_cache ADD COLUMN args jsonb`,
	)
	migrations.Add(24,
		`UPDATE apps SET meta = jsonb_merge(CASE WHEN meta = 'null' THEN '{}' ELSE meta END, '{"gc.max_inactive_slug_releases":"10"}') WHERE meta->>'gc.max_inactive_slug_releases' IS NULL`,
	)
	migrations.AddSteps(25,
		migrateProcessData,
	)
	migrations.Add(26,
		`DROP TRIGGER release_artifacts_trigger ON release_artifacts`,
		`DROP FUNCTION check_release_artifacts()`,
		`ALTER TABLE artifacts ADD COLUMN manifest jsonb`,
		`ALTER TABLE artifacts ADD COLUMN hashes jsonb`,
		`ALTER TABLE artifacts ADD COLUMN size integer`,
		`ALTER TABLE artifacts ADD COLUMN layer_url_template text`,
		`CREATE FUNCTION check_artifact_manifest() RETURNS TRIGGER AS $$
			BEGIN
				IF NEW.type = 'flynn' AND NEW.manifest IS NULL THEN
					RAISE EXCEPTION 'flynn artifacts must have a manifest' USING ERRCODE = 'check_violation';
				END IF;

				RETURN NULL;
			END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER check_artifact_manifest AFTER INSERT ON artifacts FOR EACH ROW EXECUTE PROCEDURE check_artifact_manifest()`,
	)
	migrations.Add(27,
		// Add an "app_id" column to releases to associate them
		// with apps directly (rather than indirectly through
		// formations).
		`ALTER TABLE releases ADD COLUMN app_id uuid REFERENCES apps (app_id)`,
		`DO $$
		DECLARE
			release uuid;
		BEGIN
			FOR release IN SELECT release_id FROM releases LOOP
				UPDATE releases
				SET app_id = app.app_id
				FROM (
					SELECT app_id
					FROM apps
					WHERE release_id = release
				) AS app
				WHERE release_id = release;

				UPDATE releases
				SET app_id = formation.app_id
				FROM (
					SELECT app_id
					FROM formations
					WHERE release_id = release
					ORDER BY created_at DESC
					LIMIT 1
				) AS formation
				WHERE release_id = release;
			END LOOP;
		END $$`,
		`UPDATE releases SET deleted_at = now() WHERE app_id IS NULL`,
		`CREATE INDEX ON releases (app_id) WHERE deleted_at IS NULL`,
		`ALTER TABLE releases ADD CHECK (app_id IS NOT NULL OR deleted_at IS NOT NULL)`,
	)
	migrations.Add(28,
		`CREATE TABLE sink_kinds (name text PRIMARY KEY)`,
		`INSERT INTO sink_kinds (name) VALUES ('syslog')`,
		`INSERT INTO event_types (name) VALUES ('sink'), ('sink_deletion')`,
		`CREATE TABLE sinks (
			sink_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			kind text NOT NULL REFERENCES sink_kinds,
			config jsonb NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz
		)`,
	)
	migrations.Add(29,
		`ALTER TABLE deployments ADD COLUMN tags jsonb`,
	)
	migrations.Add(30,
		`INSERT INTO event_types (name) VALUES ('scale_request')`,
		`CREATE TABLE scale_request_states (name text PRIMARY KEY)`,
		`INSERT INTO scale_request_states (name) VALUES ('pending'), ('cancelled'), ('complete')`,
		`CREATE TABLE scale_requests (
			scale_request_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			app_id           uuid NOT NULL REFERENCES apps (app_id),
			release_id       uuid NOT NULL REFERENCES releases (release_id),
			state            text NOT NULL REFERENCES scale_request_states (name),
			old_processes    jsonb,
			new_processes    jsonb,
			old_tags         jsonb,
			new_tags         jsonb,
			created_at       timestamptz NOT NULL DEFAULT now(),
			updated_at       timestamptz NOT NULL DEFAULT now()
		)`,
	)
	migrations.Add(31,
		`CREATE TABLE volume_types (name text PRIMARY KEY)`,
		`INSERT INTO volume_types (name) VALUES ('data'), ('squashfs'), ('ext2')`,
		`CREATE TABLE volume_states (name text PRIMARY KEY)`,
		`INSERT INTO volume_states (name) VALUES ('pending'), ('created'), ('destroyed')`,
		`INSERT INTO event_types (name) VALUES ('volume')`,
		`CREATE TABLE volumes (
			volume_id         uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			host_id           text NOT NULL,
			type              text NOT NULL REFERENCES volume_types,
			state             text NOT NULL REFERENCES volume_states,
			app_id            uuid,
			release_id        uuid,
			job_id            uuid,
			job_type          text,
			path              text,
			delete_on_stop    boolean NOT NULL DEFAULT FALSE,
			meta              jsonb,
			created_at        timestamptz NOT NULL DEFAULT now(),
			updated_at        timestamptz NOT NULL DEFAULT now(),
			decommissioned_at timestamptz
		)`,
		`CREATE TABLE job_volumes (
			job_id     uuid        NOT NULL REFERENCES job_cache (job_id),
			volume_id  uuid        NOT NULL REFERENCES volumes (volume_id),
			index      integer     NOT NULL DEFAULT 0,
			PRIMARY KEY (job_id, volume_id)
		)`,
		`INSERT INTO job_states (name) VALUES ('blocked')`,
	)
	migrations.Add(32,
		`INSERT INTO deployment_strategies (name) VALUES ('one-down-one-up')`,
	)
	migrations.Add(33,
		`ALTER TABLE events ADD COLUMN op text`,
	)
	migrations.Add(34,
		`INSERT INTO event_types (name) VALUES ('scale_request_cancelation')`,
	)
	migrations.Add(35,
		`INSERT INTO deployment_strategies (name) VALUES ('in-batches')`,
		`ALTER TABLE deployments ADD COLUMN deploy_batch_size integer`,
	)
	// migrations 36 through 44 were imported from the router package when
	// merging the router database into the controller, and were kept
	// intact rather than just importing the schema in one migration so
	// that we can continue to restore backups from older clusters which
	// may have only run a subset of these migrations
	migrations.Add(36,
		`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`,
		`CREATE FUNCTION set_updated_at_column() RETURNS TRIGGER AS $$
	BEGIN
		NEW.updated_at = CURRENT_TIMESTAMP AT TIME ZONE 'UTC';
		RETURN NEW;
	END;
$$ language 'plpgsql'`,

		// tcp routes

		`
CREATE TABLE tcp_routes (
	id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
	parent_ref varchar(255) NOT NULL,
	service varchar(255) NOT NULL CHECK (service <> ''),
	port integer NOT NULL CHECK (port > 0 AND port < 65535),
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	deleted_at timestamptz
)`,
		`
CREATE UNIQUE INDEX tcp_routes_port_key ON tcp_routes
USING btree (port) WHERE deleted_at IS NULL`,
		`
CREATE TRIGGER set_updated_at_tcp_routes
	BEFORE UPDATE ON tcp_routes FOR EACH ROW
	EXECUTE PROCEDURE set_updated_at_column()`,
		`
CREATE OR REPLACE FUNCTION notify_tcp_route_update() RETURNS TRIGGER AS $$
BEGIN
	PERFORM pg_notify('tcp_routes', NEW.id::varchar);
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER notify_tcp_route_update
	AFTER INSERT OR UPDATE OR DELETE ON tcp_routes
	FOR EACH ROW EXECUTE PROCEDURE notify_tcp_route_update()`,

		// http routes

		`
CREATE TABLE http_routes (
	id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
	parent_ref varchar(255) NOT NULL,
	service varchar(255) NOT NULL CHECK (service <> ''),
	domain varchar(255) NOT NULL CHECK (domain <> ''),
	sticky bool NOT NULL DEFAULT FALSE,
	tls_cert text,
	tls_key text,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	deleted_at timestamptz
)`,
		`
CREATE UNIQUE INDEX http_routes_domain_key ON http_routes
	USING btree (domain) WHERE deleted_at IS NULL`,
		`
CREATE TRIGGER set_updated_at_http_routes
	BEFORE UPDATE ON http_routes FOR EACH ROW
	EXECUTE PROCEDURE set_updated_at_column()`,
		`
CREATE OR REPLACE FUNCTION notify_http_route_update() RETURNS TRIGGER AS $$
BEGIN
	PERFORM pg_notify('http_routes', NEW.id::varchar);
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER notify_http_route_update
	AFTER INSERT OR UPDATE OR DELETE ON http_routes
	FOR EACH ROW EXECUTE PROCEDURE notify_http_route_update()`,
	)
	migrations.Add(37,
		`ALTER TABLE http_routes ADD COLUMN path text NOT NULL DEFAULT '/'`,
		`DROP INDEX http_routes_domain_key`,
		`CREATE UNIQUE INDEX http_routes_domain_path_key ON http_routes
		 USING btree (domain, path) WHERE deleted_at IS NULL`,
		`
CREATE OR REPLACE FUNCTION check_http_route_update() RETURNS TRIGGER AS $$
DECLARE
	default_route RECORD;
	dependent_routes int;
BEGIN
    -- If NEW.deleted_at is NOT NULL then we are processing a delete
	-- We also catch entire row deletions here but they shouldn't occur.
    IF NEW IS NULL OR NEW.deleted_at IS NOT NULL THEN
		-- If we are removing a default route ensure no dependent routes left
		IF OLD.path = '/' THEN
			SELECT count(*) INTO dependent_routes FROM http_routes
			WHERE domain = OLD.domain AND path <> '/' AND deleted_at IS NULL;
			IF dependent_routes > 0 THEN
				RAISE EXCEPTION 'default route for % has dependent routes', OLD.domain;
			END IF;
		END IF;
		RETURN NEW;
	END IF;

	-- If no path supplied then override it to '/', the default path
	IF NEW.path = '' OR NULL THEN
		NEW.path := '/';
	END IF;

	-- If path isn't terminated by a slash then add it
	IF substring(NEW.path from '.$') != '/' THEN
		NEW.path := NEW.path || '/';
	END IF;

	-- Validate the path
	IF NEW.path !~* '^\/(.*\/)?$' THEN
		RAISE EXCEPTION 'path % is not valid', NEW.path;
	END IF;

	-- If path not the default then validate that a default route exists
	IF NEW.path <> '/' THEN
		SELECT INTO default_route FROM http_routes
		WHERE domain = NEW.domain AND path = '/' AND deleted_at IS NULL;
		IF NOT FOUND THEN
			RAISE EXCEPTION 'default route for domain % not found', NEW.domain;
		END IF;
	END IF;
	RETURN NEW;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER check_http_route_update
	BEFORE INSERT OR UPDATE OR DELETE ON http_routes
	FOR EACH ROW
	EXECUTE PROCEDURE check_http_route_update()`,
	)
	migrations.Add(38,
		// Ensure the default is set on the path column. We set this above, but
		// releases v20151214.1, v20151214.0, v20151213.1, and v20151213.0
		// didn't have the default specified, so this will fix any databases
		// from those versions that have the broken release and have already run
		// migration 2.
		`ALTER TABLE http_routes ALTER COLUMN path SET DEFAULT '/'`,
	)
	migrations.Add(39,
		`ALTER TABLE tcp_routes ADD COLUMN leader boolean NOT NULL DEFAULT FALSE`,
		`ALTER TABLE http_routes ADD COLUMN leader boolean NOT NULL DEFAULT FALSE`,
	)
	migrations.Add(40,
		`CREATE EXTENSION IF NOT EXISTS "pgcrypto"`,
		`CREATE TABLE certificates (
			id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			cert text NOT NULL,
			key text NOT NULL,
			cert_sha256 bytea NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz
		)`,
		`CREATE UNIQUE INDEX ON certificates (cert_sha256) WHERE deleted_at IS NULL`,
		`CREATE TABLE route_certificates (
			http_route_id uuid NOT NULL REFERENCES http_routes (id) ON DELETE CASCADE,
			certificate_id uuid NOT NULL REFERENCES certificates (id) ON DELETE RESTRICT,
			PRIMARY KEY (http_route_id, certificate_id)
		)`,
		// Create certificate for http_routes with tls_key set,
		// taking care not to create duplicates
		`DO $$
		DECLARE
			http_route RECORD;
			cert RECORD;
			certdigest bytea;
		BEGIN
			FOR http_route IN SELECT * FROM http_routes WHERE tls_key IS NOT NULL LOOP
				SELECT INTO certdigest digest(regexp_replace(regexp_replace(http_route.tls_cert, E'^[ \\n]+', '', ''), E'[ \\n]+$', '', ''), 'sha256');
				SELECT INTO cert * FROM certificates WHERE cert_sha256 = certdigest;

				IF NOT FOUND THEN
					INSERT INTO certificates (cert, key, cert_sha256)
					VALUES (http_route.tls_cert, http_route.tls_key, certdigest)
					RETURNING * INTO cert;
				END IF;

				INSERT INTO route_certificates (http_route_id, certificate_id) VALUES(http_route.id, cert.id);
			END LOOP;
		END $$`,
		`ALTER TABLE http_routes DROP COLUMN tls_cert`,
		`ALTER TABLE http_routes DROP COLUMN tls_key`,
		`
CREATE OR REPLACE FUNCTION notify_route_certificates_update() RETURNS TRIGGER AS $$
BEGIN
	IF (TG_OP = 'DELETE') THEN
		PERFORM pg_notify('http_routes', OLD.http_route_id::varchar);
	ELSIF (TG_OP = 'UPDATE') THEN
		PERFORM pg_notify('http_routes', OLD.http_route_id::varchar);
		PERFORM pg_notify('http_routes', NEW.http_route_id::varchar);
	ELSIF (TG_OP = 'INSERT') THEN
		PERFORM pg_notify('http_routes', NEW.http_route_id::varchar);
	END IF;
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER notify_route_certificates_update
	AFTER INSERT OR UPDATE OR DELETE ON route_certificates
	FOR EACH ROW EXECUTE PROCEDURE notify_route_certificates_update()`,
	)
	migrations.Add(41,
		`ALTER TABLE tcp_routes ADD COLUMN drain_backends boolean NOT NULL DEFAULT TRUE`,
		`ALTER TABLE http_routes ADD COLUMN drain_backends boolean NOT NULL DEFAULT TRUE`,
		`UPDATE http_routes SET drain_backends = false WHERE service = 'controller'`,
	)
	migrations.Add(42,
		`ALTER TABLE http_routes ADD COLUMN port integer NOT NULL DEFAULT 0 CHECK (port > -1 AND port < 65535)`,
	)
	migrations.Add(43,
		`DROP INDEX http_routes_domain_path_key`,
		`CREATE UNIQUE INDEX http_routes_domain_port_path_key ON http_routes
		USING btree (domain, port, path) WHERE deleted_at IS NULL`,
	)
	migrations.Add(44,
		`UPDATE http_routes r1 SET drain_backends = true WHERE (SELECT count(*) FROM http_routes r2 WHERE r2.service = r1.service AND drain_backends = true AND deleted_at IS NULL) > 0`,
		`UPDATE tcp_routes r1 SET drain_backends = true WHERE (SELECT count(*) FROM tcp_routes r2 WHERE r2.service = r1.service AND drain_backends = true AND deleted_at IS NULL) > 0`,
		`
CREATE OR REPLACE FUNCTION check_http_route_drain_backends() RETURNS TRIGGER AS $$
DECLARE
	drain_routes int;
BEGIN
	IF NEW IS NULL OR NEW.deleted_at IS NOT NULL THEN
		RETURN NEW;
	END IF;

	SELECT count(*) INTO drain_routes FROM http_routes
	WHERE service = NEW.service AND deleted_at IS NULL AND drain_backends <> NEW.drain_backends;
	IF drain_routes > 0 THEN
		RAISE EXCEPTION 'cannot create route with drain_backends mismatch, other routes for service % exist with drain_backends toggled', NEW.service;
	END IF;

	RETURN NEW;
END;
$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER check_http_route_drain_backends
	BEFORE INSERT OR UPDATE OR DELETE ON http_routes
	FOR EACH ROW
	EXECUTE PROCEDURE check_http_route_drain_backends()`,
		`
CREATE OR REPLACE FUNCTION check_tcp_route_drain_backends() RETURNS TRIGGER AS $$
DECLARE
	drain_routes int;
BEGIN
	IF NEW IS NULL OR NEW.deleted_at IS NOT NULL THEN
		RETURN NEW;
	END IF;

	SELECT count(*) INTO drain_routes FROM tcp_routes
	WHERE service = NEW.service AND deleted_at IS NULL AND drain_backends <> NEW.drain_backends;
	IF drain_routes > 0 THEN
		RAISE EXCEPTION 'cannot create route with drain_backends mismatch, other routes for service % exist with drain_backends toggled', NEW.service;
	END IF;

	RETURN NEW;
END;
$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER check_http_route_drain_backends
	BEFORE INSERT OR UPDATE OR DELETE ON tcp_routes
	FOR EACH ROW
	EXECUTE PROCEDURE check_http_route_drain_backends()`,
	)
	migrations.Add(45,
		`
CREATE FUNCTION set_tcp_route_port() RETURNS TRIGGER AS $$
  BEGIN
    IF NEW.port = 0 THEN
      SELECT INTO NEW.port * FROM generate_series(3000, 3500) AS port WHERE port NOT IN (SELECT port FROM tcp_routes) LIMIT 1;
    END IF;

    RETURN NEW;
  END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER set_tcp_route_port
  BEFORE INSERT ON tcp_routes
  FOR EACH ROW EXECUTE PROCEDURE set_tcp_route_port()`,
	)
	migrations.Add(46,
		`
		CREATE OR REPLACE FUNCTION jsonb_array_to_text_array(jsonb)
			RETURNS text[] LANGUAGE sql IMMUTABLE AS
		'SELECT ARRAY(SELECT jsonb_array_elements_text($1))';

		CREATE FUNCTION match_label_expression(jsonb, jsonb) RETURNS boolean AS $$
		BEGIN
			CASE ($1->>'op')::integer
				WHEN 0 /* OP_IN */
					THEN IF ARRAY[$2->>($1->>'key'::text)] <@ jsonb_array_to_text_array($1->'values')
						THEN
							RETURN TRUE;
						ELSE
							RETURN FALSE;
					END IF;
				WHEN 1 /* OP_NOT_IN */
					THEN IF ARRAY[$2->>($1->>'key'::text)] <@ jsonb_array_to_text_array($1->'values')
						THEN
							RETURN FALSE;
						ELSE
							RETURN TRUE;
					END IF;
				WHEN 2 /* OP_EXISTS */
					THEN IF $2->($1->>'key'::text) IS NOT NULL
						THEN
							RETURN TRUE;
						ELSE
							RETURN FALSE;
					END IF;
				WHEN 3 /* OP_NOT_EXISTS */
					THEN IF $2->($1->>'key'::text) IS NULL
						THEN
							RETURN TRUE;
						ELSE
							RETURN FALSE;
					END IF;
				ELSE
					RAISE EXCEPTION 'Invalid label expression --> %', $1->>'op';
				END CASE;
		END;
		$$ LANGUAGE plpgsql;

		CREATE FUNCTION match_label_filter(jsonb, jsonb) RETURNS boolean AS $$
		DECLARE
			exp jsonb;
		BEGIN
			FOR exp IN SELECT * FROM jsonb_array_elements($1)
			LOOP
				IF NOT match_label_expression(exp, $2) THEN
					RETURN FALSE;
				END IF;
			END LOOP;
			RETURN TRUE;
		END;
		$$ LANGUAGE plpgsql;

		CREATE FUNCTION match_label_filters(jsonb, jsonb) RETURNS boolean AS $$
		DECLARE
			f jsonb;
		BEGIN
			IF (SELECT COUNT(*) FROM jsonb_array_elements($1)) = 0
			THEN
				RETURN TRUE;
			END IF;

			FOR f IN SELECT * FROM jsonb_array_elements($1)
			LOOP
				IF match_label_filter(f, $2) THEN
					RETURN TRUE;
				END IF;
			END LOOP;
			RETURN FALSE;
		END;
		$$ LANGUAGE plpgsql;
		`,
	)
	migrations.Add(47,
		// Add a "type" column to deployments to distinguish between code and
		// config releases (code releases are when the artifacts have changed, all
		// the rest are config releases)
		`CREATE TABLE release_types (name text PRIMARY KEY)`,
		`INSERT INTO release_types (name) VALUES ('code'), ('config')`,
		`ALTER TABLE deployments ADD COLUMN type text REFERENCES release_types (name)`,
		`
		UPDATE deployments AS target
				SET type = CASE WHEN d.old_artifact_ids = d.new_artifact_ids THEN 'config' ELSE 'code' END
		FROM (SELECT
				d.deployment_id,
				ARRAY(
					SELECT a.artifact_id
					FROM release_artifacts a
					WHERE a.release_id = old_r.release_id AND a.deleted_at IS NULL
					ORDER BY a.index
				) AS old_artifact_ids, old_r.env, old_r.processes, old_r.meta, old_r.created_at,
				ARRAY(
					SELECT a.artifact_id
					FROM release_artifacts a
					WHERE a.release_id = new_r.release_id AND a.deleted_at IS NULL
					ORDER BY a.index
				) AS new_artifact_ids
			FROM deployments d
			LEFT OUTER JOIN releases old_r
				ON d.old_release_id = old_r.release_id
			LEFT OUTER JOIN releases new_r
				ON d.new_release_id = new_r.release_id
			) AS d
			WHERE target.deployment_id = d.deployment_id;
		`,
		`ALTER TABLE deployments ALTER COLUMN type SET NOT NULL`,
	)
	migrations.Add(48, `
CREATE FUNCTION deployment_status(deployment_id uuid) RETURNS text AS $$
  SELECT data->>'status' FROM events WHERE object_type = 'deployment' AND object_id::uuid = deployment_id ORDER BY created_at DESC LIMIT 1;
$$ LANGUAGE SQL;
	`)
	migrations.Add(49, `
ALTER TABLE http_routes ADD COLUMN disable_keep_alives boolean NOT NULL DEFAULT false;
	`)
	migrations.Add(50,
		`INSERT INTO event_types (name) VALUES ('managed_certificate')`,
		`CREATE TABLE managed_certificate_statuses (name text PRIMARY KEY)`,
		`INSERT INTO managed_certificate_statuses (name) VALUES
			('pending'), ('issued'), ('failed'), ('renewing')`,
		`CREATE TABLE managed_certificates (
			id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			domain varchar(255) NOT NULL CHECK (domain <> ''),
			route_id uuid NOT NULL REFERENCES http_routes (id) ON DELETE CASCADE,
			status text NOT NULL REFERENCES managed_certificate_statuses (name) DEFAULT 'pending',
			cert text,
			key text,
			cert_sha256 bytea,
			expires_at timestamptz,
			last_error text,
			last_error_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz
		)`,
		`CREATE UNIQUE INDEX managed_certificates_domain_key ON managed_certificates
			USING btree (domain) WHERE deleted_at IS NULL`,
		`CREATE INDEX managed_certificates_route_id_idx ON managed_certificates (route_id)`,
		`CREATE TRIGGER set_updated_at_managed_certificates
			BEFORE UPDATE ON managed_certificates FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		`ALTER TABLE http_routes ADD COLUMN managed_certificate_domain varchar(255)`,
	)
	migrations.Add(51,
		// Add ACME/Let's Encrypt global configuration table
		`CREATE TABLE acme_config (
			id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			enabled boolean NOT NULL DEFAULT false,
			contact_email varchar(255),
			directory_url varchar(512),
			terms_of_service_agreed boolean NOT NULL DEFAULT false,
			account_key text,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE TRIGGER set_updated_at_acme_config
			BEFORE UPDATE ON acme_config FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		// Insert default row (ACME disabled by default)
		`INSERT INTO acme_config (id, enabled) VALUES (1, false)`,
	)
	migrations.Add(52,
		`ALTER TABLE sinks ADD COLUMN app_id uuid REFERENCES apps (app_id)`,
		`CREATE INDEX sinks_app_id_idx ON sinks (app_id) WHERE deleted_at IS NULL`,
	)
	migrations.Add(53,
		`INSERT INTO sink_kinds (name) VALUES ('otel')`,
	)
	migrations.Add(54,
		`CREATE TABLE runtime_profiles (
			profile_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			name text NOT NULL,
			memory bigint NOT NULL CHECK (memory > 0),
			cpu bigint NOT NULL CHECK (cpu > 0),
			builtin boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz
		)`,
		`CREATE UNIQUE INDEX runtime_profiles_name_key ON runtime_profiles (name) WHERE deleted_at IS NULL`,
		`CREATE TABLE runtime_settings (
			id integer PRIMARY KEY,
			allow_custom_limits boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`INSERT INTO runtime_settings (id, allow_custom_limits) VALUES (1, false)`,
		`INSERT INTO runtime_profiles (name, memory, cpu, builtin) VALUES
			('small', 536870912, 500, true),
			('medium', 1073741824, 1000, true),
			('large', 2147483648, 2000, true)`,
	)
	migrations.Add(55,
		`UPDATE runtime_profiles SET memory = 536870912, cpu = 500, updated_at = now()
			WHERE name = 'small' AND builtin AND deleted_at IS NULL`,
	)
	migrations.Add(56,
		`INSERT INTO event_types (name) VALUES ('runtime_profile'), ('runtime_settings')`,
	)
	migrations.Add(57,
		`ALTER TABLE tcp_routes ADD COLUMN domain varchar(255) NOT NULL DEFAULT ''`,
		`ALTER TABLE tcp_routes ADD COLUMN tls_mode varchar(32) NOT NULL DEFAULT ''`,
		`ALTER TABLE tcp_routes ADD COLUMN managed_certificate_domain varchar(255)`,
		`ALTER TABLE tcp_routes ADD CONSTRAINT tcp_routes_tls_mode_check CHECK (tls_mode IN ('', 'passthrough', 'terminate'))`,
		`
CREATE TABLE tcp_route_certificates (
	tcp_route_id uuid NOT NULL REFERENCES tcp_routes (id) ON DELETE CASCADE,
	certificate_id uuid NOT NULL REFERENCES certificates (id) ON DELETE RESTRICT,
	PRIMARY KEY (tcp_route_id, certificate_id)
)`,
		`
CREATE OR REPLACE FUNCTION notify_tcp_route_certificates_update() RETURNS TRIGGER AS $$
BEGIN
	IF (TG_OP = 'DELETE') THEN
		PERFORM pg_notify('tcp_routes', OLD.tcp_route_id::varchar);
	ELSIF (TG_OP = 'UPDATE') THEN
		PERFORM pg_notify('tcp_routes', OLD.tcp_route_id::varchar);
		PERFORM pg_notify('tcp_routes', NEW.tcp_route_id::varchar);
	ELSIF (TG_OP = 'INSERT') THEN
		PERFORM pg_notify('tcp_routes', NEW.tcp_route_id::varchar);
	END IF;
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE TRIGGER notify_tcp_route_certificates_update
	AFTER INSERT OR UPDATE OR DELETE ON tcp_route_certificates
	FOR EACH ROW EXECUTE PROCEDURE notify_tcp_route_certificates_update()`,
	)
	migrations.Add(58,
		`CREATE TABLE github_app_config (
			id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			app_id bigint NOT NULL DEFAULT 0,
			slug text,
			private_key text,
			webhook_secret text,
			client_id text,
			client_secret text,
			api_url text,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE TRIGGER set_updated_at_github_app_config
			BEFORE UPDATE ON github_app_config FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		`INSERT INTO github_app_config (id) VALUES (1)`,
		`CREATE TABLE github_repo_connections (
			connection_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			app_id uuid NOT NULL REFERENCES apps (app_id),
			installation_id bigint NOT NULL,
			account_login text NOT NULL DEFAULT '',
			owner text NOT NULL,
			repo text NOT NULL,
			branch text NOT NULL,
			auto_deploy boolean NOT NULL DEFAULT false,
			wait_for_checks boolean NOT NULL DEFAULT false,
			pending_sha text,
			last_deploy_sha text,
			last_deploy_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			deleted_at timestamptz
		)`,
		`CREATE UNIQUE INDEX github_repo_connections_app_id_key ON github_repo_connections (app_id) WHERE deleted_at IS NULL`,
		`CREATE INDEX github_repo_connections_repo_idx ON github_repo_connections (owner, repo) WHERE deleted_at IS NULL`,
		`CREATE TRIGGER set_updated_at_github_repo_connections
			BEFORE UPDATE ON github_repo_connections FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
	)
	migrations.Add(59,
		`INSERT INTO event_types (name) VALUES ('crash_loop')`,
	)
	migrations.Add(60,
		`INSERT INTO event_types (name) VALUES ('scheduler')`,
	)
	migrations.Add(61,
		`ALTER TABLE runtime_settings ADD COLUMN max_processes integer NOT NULL DEFAULT 10`,
		`ALTER TABLE runtime_settings ADD CONSTRAINT runtime_settings_max_processes_check CHECK (max_processes >= 1)`,
	)
	migrations.Add(62,
		`ALTER TABLE runtime_settings ADD COLUMN reserve_resources boolean NOT NULL DEFAULT false`,
	)
	migrations.Add(63,
		`ALTER TABLE runtime_profiles ADD COLUMN reserve_resources boolean NOT NULL DEFAULT false`,
	)
	migrations.Add(64,
		`INSERT INTO event_types (name) VALUES ('runtime')`,
	)
	migrations.Add(65,
		`ALTER TABLE runtime_settings ADD COLUMN blob_gc_keep integer NOT NULL DEFAULT 10`,
		`ALTER TABLE runtime_settings ADD CONSTRAINT runtime_settings_blob_gc_keep_check CHECK (blob_gc_keep >= 0)`,
		`ALTER TABLE runtime_settings ADD COLUMN blob_gc_max_age text NOT NULL DEFAULT ''`,
	)
	migrations.Add(66,
		`CREATE TABLE users (
			id uuid PRIMARY KEY,
			handle text NOT NULL UNIQUE,
			email text NOT NULL UNIQUE,
			password_hash text NOT NULL,
			cluster_admin boolean NOT NULL DEFAULT false,
			disabled boolean NOT NULL DEFAULT false,
			suspended boolean NOT NULL DEFAULT false,
			email_verified boolean NOT NULL DEFAULT true,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE TRIGGER set_updated_at_users
			BEFORE UPDATE ON users FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		`CREATE TABLE handles (
			handle text PRIMARY KEY,
			account text NOT NULL UNIQUE,
			kind text NOT NULL CHECK (kind IN ('user', 'org', 'enterprise_account'))
		)`,
		`ALTER TABLE apps ADD COLUMN owner_account text`,
		`ALTER TABLE apps ADD COLUMN created_by uuid REFERENCES users (id)`,
		`CREATE INDEX apps_owner_account_idx ON apps (owner_account) WHERE deleted_at IS NULL`,
		`CREATE TABLE account_collaborators (
			account text NOT NULL,
			user_id uuid NOT NULL REFERENCES users (id),
			role text NOT NULL CHECK (role IN ('view', 'deploy', 'manage', 'admin')),
			PRIMARY KEY (account, user_id)
		)`,
		`CREATE TABLE app_collaborators (
			app_id uuid NOT NULL REFERENCES apps (app_id),
			user_id uuid NOT NULL REFERENCES users (id),
			role text NOT NULL CHECK (role IN ('view', 'deploy', 'manage', 'admin')),
			PRIMARY KEY (app_id, user_id)
		)`,
		`CREATE TABLE memberships (
			user_id uuid NOT NULL REFERENCES users (id),
			subject text NOT NULL,
			role text NOT NULL,
			PRIMARY KEY (user_id, subject)
		)`,
		`CREATE TABLE personal_access_tokens (
			id uuid PRIMARY KEY,
			user_id uuid NOT NULL REFERENCES users (id),
			name text NOT NULL,
			scopes text NOT NULL DEFAULT '',
			token_hash text NOT NULL UNIQUE,
			expires_at timestamptz,
			revoked_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE TABLE account_quotas (
			account text PRIMARY KEY,
			max_apps integer,
			max_processes integer,
			max_memory_mb integer,
			max_resources integer,
			max_collaborators integer
		)`,
		`CREATE TABLE account_state (
			account text PRIMARY KEY,
			suspended boolean NOT NULL DEFAULT false,
			suspended_at timestamptz
		)`,
		`CREATE TABLE verified_domains (
			hostname text PRIMARY KEY,
			owner_account text NOT NULL,
			token text NOT NULL,
			verified_at timestamptz
		)`,
		`CREATE TABLE core_audit (
			id bigserial PRIMARY KEY,
			at timestamptz NOT NULL DEFAULT now(),
			actor text NOT NULL,
			action text NOT NULL,
			account text,
			app_id uuid,
			data jsonb NOT NULL DEFAULT '{}'::jsonb
		)`,
		`ALTER TABLE resources ADD COLUMN owner_account text`,
		`ALTER TABLE providers ADD COLUMN tenant_safe boolean NOT NULL DEFAULT false`,
		`CREATE TABLE cluster_settings (
			id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			tenancy_mode text NOT NULL DEFAULT 'self_hosted',
			signup_enabled boolean NOT NULL DEFAULT false,
			CONSTRAINT cluster_settings_mode_check CHECK (tenancy_mode IN ('self_hosted', 'hosted'))
		)`,
		`INSERT INTO cluster_settings (id) VALUES (1)`,
	)
	migrations.Add(67,
		`CREATE TABLE db_runtimes (
			runtime_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
			engine text NOT NULL,
			name text NOT NULL,
			cpu bigint NOT NULL CHECK (cpu > 0),
			memory bigint NOT NULL CHECK (memory > 0),
			disk bigint NOT NULL CHECK (disk > 0),
			builtin boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE UNIQUE INDEX db_runtimes_engine_name_key ON db_runtimes (engine, name)`,
		`CREATE TRIGGER set_updated_at_db_runtimes
			BEFORE UPDATE ON db_runtimes FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		`CREATE TABLE db_runtime_settings (
			id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			allow_custom_sizes boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
		`CREATE TRIGGER set_updated_at_db_runtime_settings
			BEFORE UPDATE ON db_runtime_settings FOR EACH ROW
			EXECUTE PROCEDURE set_updated_at_column()`,
		`INSERT INTO db_runtime_settings (id, allow_custom_sizes) VALUES (1, false)`,
	)
	migrations.Add(68,
		`ALTER TABLE resources ADD COLUMN owner_app text`,
		`UPDATE resources r SET owner_app = (
			SELECT a.app_id::text FROM app_resources a
			WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
			ORDER BY a.created_at ASC LIMIT 1
		) WHERE owner_app IS NULL`,
	)
	migrations.Add(69,
		`ALTER TABLE deployments ADD COLUMN started_at timestamptz`,
		`UPDATE deployments SET started_at = created_at WHERE finished_at IS NULL`,
		`DROP INDEX isolate_deploys`,
		`CREATE UNIQUE INDEX isolate_deploys ON deployments (app_id)
    WHERE finished_at IS NULL AND started_at IS NOT NULL`,
	)
	migrations.Add(70,
		`CREATE TABLE oauth_codes (
			code text PRIMARY KEY,
			client_id text NOT NULL DEFAULT '',
			redirect_uri text NOT NULL,
			code_challenge text NOT NULL DEFAULT '',
			user_id uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			expires_at timestamptz NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			nonce text,
			scopes text
		)`,
		`CREATE INDEX oauth_codes_expires_idx ON oauth_codes (expires_at)`,
		`CREATE TABLE oauth_refresh_tokens (
			token text PRIMARY KEY,
			user_id uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			client_id text NOT NULL DEFAULT '',
			created_at timestamptz NOT NULL DEFAULT now(),
			expires_at timestamptz NOT NULL
		)`,
		`CREATE INDEX oauth_refresh_tokens_expires_idx ON oauth_refresh_tokens (expires_at)`,
		`CREATE TABLE oauth_sessions (
			token text PRIMARY KEY,
			user_id uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
			created_at timestamptz NOT NULL DEFAULT now(),
			expires_at timestamptz NOT NULL
		)`,
		`CREATE INDEX oauth_sessions_expires_idx ON oauth_sessions (expires_at)`,
	)
	migrations.Add(71,
		`ALTER TABLE runtime_settings ADD COLUMN max_restarts integer NOT NULL DEFAULT 0`,
		`ALTER TABLE runtime_settings ADD CONSTRAINT runtime_settings_max_restarts_check CHECK (max_restarts >= 0)`,
	)
	migrations.Add(72,
		`CREATE TABLE cluster_policy (
			id integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			policy jsonb NOT NULL DEFAULT '{}'::jsonb,
			updated_at timestamptz NOT NULL DEFAULT now()
		)`,
	)
	migrations.Add(73,
		`CREATE INDEX core_audit_at_idx ON core_audit (at)`,
	)
	// Periodic job restarts are on by default (24h) so existing clusters get
	// the memory-bloat protection after upgrade. "off" disables them.
	migrations.Add(74,
		`ALTER TABLE runtime_settings ADD COLUMN job_restart_interval text NOT NULL DEFAULT '24h'`,
		`INSERT INTO event_types (name) VALUES ('job_restart')`,
	)
	// Off by default: replacing the only instance of a process type causes
	// downtime, so the cluster owner opts in to it.
	migrations.Add(75,
		`ALTER TABLE runtime_settings ADD COLUMN single_instance_restart boolean NOT NULL DEFAULT false`,
	)
	// Placement: named runtimes and hosts share tag maps. User scale tags
	// default off so tenants cannot pin jobs unless an admin allows it.
	migrations.Add(76,
		`ALTER TABLE runtime_profiles ADD COLUMN tags jsonb NOT NULL DEFAULT '{}'::jsonb`,
		`ALTER TABLE db_runtimes ADD COLUMN tags jsonb NOT NULL DEFAULT '{}'::jsonb`,
		`ALTER TABLE runtime_settings ADD COLUMN allow_user_scale boolean NOT NULL DEFAULT true`,
		`ALTER TABLE runtime_settings ADD COLUMN allow_user_scale_tags boolean NOT NULL DEFAULT false`,
	)
	// Dedicated is a per-runtime flag, not the runtime name. Existing
	// rows named "dedicated" were the previous convention.
	migrations.Add(77,
		`ALTER TABLE db_runtimes ADD COLUMN dedicated boolean NOT NULL DEFAULT false`,
		`UPDATE db_runtimes SET dedicated = true WHERE name = 'dedicated'`,
	)
	// App hostnames (<app>.<app domain>) can differ from the domain Flynn
	// itself is served on. Empty means use DEFAULT_ROUTE_DOMAIN.
	migrations.Add(78,
		`ALTER TABLE cluster_settings ADD COLUMN app_domain text NOT NULL DEFAULT ''`,
	)
	// NULL max_processes is unlimited. Existing rows stay at 10. 0 is not a
	// sentinel and is rejected by the check.
	migrations.Add(79,
		`ALTER TABLE runtime_settings DROP CONSTRAINT runtime_settings_max_processes_check`,
		`ALTER TABLE runtime_settings ALTER COLUMN max_processes DROP NOT NULL`,
		`ALTER TABLE runtime_settings ADD CONSTRAINT runtime_settings_max_processes_check CHECK (max_processes IS NULL OR max_processes >= 1)`,
	)
	// Gzipped stdout for one-shot build/release/postdeploy jobs, and the
	// git-push transcript for a release. Kept off job_cache and releases so
	// job list and release list do not load the blob, and off the blobstore
	// so slug GC cannot delete it. Any controller reads the same rows.
	migrations.Add(80,
		`CREATE TABLE job_output (
    job_id uuid PRIMARY KEY REFERENCES job_cache (job_id) ON DELETE CASCADE,
    body bytea NOT NULL,
    plain_bytes integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
)`,
		`CREATE TABLE release_output (
    release_id uuid PRIMARY KEY REFERENCES releases (release_id) ON DELETE CASCADE,
    body bytea NOT NULL,
    plain_bytes integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
)`,
	)
	// Keyset for GET /apps. The admin scan orders by created_at, app_id.
	// One account orders by owner_account, then the same keyset.
	// apps_owner_account_idx stays for owner equality lookups.
	migrations.Add(81,
		`CREATE INDEX apps_list_keyset_idx ON apps (created_at DESC, app_id DESC) WHERE deleted_at IS NULL`,
		`CREATE INDEX apps_owner_list_idx ON apps (owner_account, created_at DESC, app_id DESC) WHERE deleted_at IS NULL`,
	)
	// Keyset for GET /routes and GET /active-jobs. Route pages order by
	// created_at, id. Active-job pages order by created_at, job_id. The
	// unpaged active-job list stays on updated_at, which moves on every write.
	migrations.Add(82,
		`CREATE INDEX http_routes_list_keyset_idx ON http_routes (created_at DESC, id DESC) WHERE deleted_at IS NULL`,
		`CREATE INDEX tcp_routes_list_keyset_idx ON tcp_routes (created_at DESC, id DESC) WHERE deleted_at IS NULL`,
		`CREATE INDEX job_cache_active_keyset_idx ON job_cache (created_at DESC, job_id DESC) WHERE state IN ('pending', 'starting', 'up', 'stopping')`,
	)
	// Compile caps are cluster settings for hosted and self-hosted alike.
	// Account stays strictly below cluster so one owner cannot fill every slot.
	// The build spec stays off job_cache: it can hold an SSH key and a cache URL.
	migrations.Add(83,
		`ALTER TABLE runtime_settings ADD COLUMN build_cluster_limit integer NOT NULL DEFAULT 8`,
		`ALTER TABLE runtime_settings ADD COLUMN build_account_limit integer NOT NULL DEFAULT 3`,
		`ALTER TABLE runtime_settings ADD CONSTRAINT runtime_settings_build_limits_check CHECK (build_cluster_limit >= 2 AND build_account_limit >= 1 AND build_account_limit < build_cluster_limit)`,
		`CREATE TABLE build_specs (
    job_id uuid PRIMARY KEY REFERENCES job_cache (job_id) ON DELETE CASCADE,
    env jsonb NOT NULL DEFAULT '{}'::jsonb,
    artifact text NOT NULL,
    resources text NOT NULL DEFAULT '{}',
    args text NOT NULL DEFAULT '[]',
    app_name text NOT NULL DEFAULT '',
    timeout_seconds integer NOT NULL DEFAULT 900
)`,
		`CREATE INDEX job_cache_inflight_builds_idx ON job_cache (app_id) WHERE state IN ('pending', 'blocked', 'starting', 'up') AND (lower(process_type) = 'slugbuilder' OR lower(process_type) = 'dockerbuilder' OR lower(process_type) LIKE 'slugbuilder-%' OR lower(process_type) LIKE 'dockerbuilder-%')`,
	)
	// Tenant dump catalog. Bytes live in the blobstore. These rows are how
	// production:check and restore know a primary has a current dump, including
	// when the blobstore backend is postgres and the write was refused.
	// The stale lock is server now() minus 2 minutes, not a client timestamp.
	migrations.Add(84,
		`CREATE TABLE tenant_backup_status (
    resource_id uuid PRIMARY KEY REFERENCES resources (resource_id) ON DELETE CASCADE,
    attempt_state text NOT NULL,
    attempt_started_at timestamptz,
    attempt_finished_at timestamptz,
    attempt_error text NOT NULL DEFAULT '',
    attempt_timestamp text NOT NULL DEFAULT '',
    heartbeat_at timestamptz,
    last_success_at timestamptz,
    last_success_timestamp text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tenant_backup_status_state_check CHECK (attempt_state IN ('running', 'succeeded', 'failed'))
)`,
		`CREATE TABLE tenant_backup_dumps (
    resource_id uuid NOT NULL REFERENCES resources (resource_id) ON DELETE CASCADE,
    dump_timestamp text NOT NULL,
    database_name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (resource_id, dump_timestamp, database_name)
)`,
	)
	// Postgres continuous availability. manual is the default. A cluster that
	// is already hosted at migrate time becomes system once. tenancy:mode
	// does not rewrite the column after that.
	migrations.Add(85,
		`ALTER TABLE cluster_settings ADD COLUMN postgres_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_pg_availability_check CHECK (postgres_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET postgres_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
	)
	// MySQL and Redis continuous availability. Same default as Postgres:
	// manual, then system only where tenancy is already hosted. Later
	// tenancy changes do not rewrite these columns.
	migrations.Add(86,
		`ALTER TABLE cluster_settings ADD COLUMN mysql_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_mysql_availability_check CHECK (mysql_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET mysql_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
		`ALTER TABLE cluster_settings ADD COLUMN redis_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_redis_availability_check CHECK (redis_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET redis_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
	)
	// MongoDB, Kafka, and ClickHouse continuous availability. Same default
	// as Postgres: manual, then system only where tenancy is already hosted.
	// Later tenancy changes do not rewrite these columns. The grow path does
	// not read tenancy_mode.
	migrations.Add(87,
		`ALTER TABLE cluster_settings ADD COLUMN mongodb_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_mongodb_availability_check CHECK (mongodb_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET mongodb_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
		`ALTER TABLE cluster_settings ADD COLUMN kafka_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_kafka_availability_check CHECK (kafka_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET kafka_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
		`ALTER TABLE cluster_settings ADD COLUMN clickhouse_continuous_availability text NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_clickhouse_availability_check CHECK (clickhouse_continuous_availability IN ('system', 'manual'))`,
		`UPDATE cluster_settings SET clickhouse_continuous_availability = 'system' WHERE tenancy_mode = 'hosted'`,
	)

	// One in-flight HTTP cap per app, stored on every live HTTP route of that
	// parent_ref. The check is deferred so one transaction can change every
	// route together. A row trigger would see siblings before they update.
	migrations.Add(88,
		`ALTER TABLE http_routes ADD COLUMN max_concurrent_requests integer NOT NULL DEFAULT 512 CHECK (max_concurrent_requests >= 1 AND max_concurrent_requests <= 1000000)`,
		`
CREATE OR REPLACE FUNCTION check_http_route_concurrency() RETURNS trigger AS $$
BEGIN
	IF NEW.deleted_at IS NOT NULL OR NEW.parent_ref IS NULL OR NEW.parent_ref = '' THEN
		RETURN NULL;
	END IF;
	IF EXISTS (
		SELECT 1 FROM http_routes
		WHERE parent_ref = NEW.parent_ref
			AND deleted_at IS NULL
			AND id <> NEW.id
			AND max_concurrent_requests <> NEW.max_concurrent_requests
	) THEN
		RAISE EXCEPTION 'max_concurrent_requests must match other HTTP routes for %', NEW.parent_ref;
	END IF;
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`,
		`
CREATE CONSTRAINT TRIGGER http_route_concurrency_check
	AFTER INSERT OR UPDATE ON http_routes
	DEFERRABLE INITIALLY DEFERRED
	FOR EACH ROW EXECUTE PROCEDURE check_http_route_concurrency()`,
	)

	// TCP route ports after the 3000–3500 pre-bind is full. The trigger from
	// migration 45 stays BEFORE INSERT. Assignment runs only when port is 0.
	// Live rows only, matching tcp_routes_port_key (deleted_at IS NULL).
	// Existing 3000–3500 rows are not updated. The router pre-bind is unchanged.
	migrations.AddSteps(89, func(tx *postgres.DBTx) error {
		stmt := fmt.Sprintf(`
CREATE OR REPLACE FUNCTION set_tcp_route_port() RETURNS TRIGGER AS $fn$
BEGIN
  IF NEW.port <> 0 THEN
    RETURN NEW;
  END IF;
  PERFORM pg_advisory_xact_lock(%d);
  SELECT gs.port INTO NEW.port
  FROM generate_series(%d, %d) AS gs(port)
  WHERE NOT EXISTS (
    SELECT 1 FROM tcp_routes AS t
    WHERE t.port = gs.port AND t.deleted_at IS NULL
  )
  ORDER BY gs.port
  LIMIT 1;
  IF NEW.port IS NULL THEN
    RAISE EXCEPTION '%s';
  END IF;
  RETURN NEW;
END;
$fn$ LANGUAGE plpgsql`, tcprouteport.AllocLock, tcprouteport.MinPort, tcprouteport.MaxPort, tcprouteport.ErrExhausted.Error())
		return tx.Exec(stmt)
	})

	// This cluster's region name, and links to other clusters. A region is a
	// separate install, not a placement tag. 78 added app_domain and is left
	// unchanged. A backup from before this column restores as US. The link
	// table has no cluster key.
	migrations.Add(90,
		`ALTER TABLE cluster_settings ADD COLUMN region text NOT NULL DEFAULT 'US'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_region_check CHECK (region ~ '^[A-Za-z][A-Za-z0-9-]{0,31}$')`,
		`CREATE TABLE cluster_region_links (
			region text PRIMARY KEY,
			domain text NOT NULL,
			controller_url text NOT NULL,
			dashboard_url text NOT NULL,
			tls_pin text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT cluster_region_links_region_check CHECK (region ~ '^[A-Za-z][A-Za-z0-9-]{0,31}$'),
			CONSTRAINT cluster_region_links_tls_pin_check CHECK (tls_pin <> '')
		)`,
	)

	// Workload placement. mixed is today's scheduler. split places by the
	// host tag flynn-role. 90 added region and is left unchanged. A backup
	// from before this column restores as mixed. Turning split on does not
	// rewrite formations or move volumes.
	migrations.Add(91,
		`ALTER TABLE cluster_settings ADD COLUMN workload_placement text NOT NULL DEFAULT 'mixed'`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_workload_placement_check CHECK (workload_placement IN ('mixed', 'split'))`,
	)

	// Personal access tokens keep only the user scope. Before 92 a user could
	// mint a token with cluster:admin, *, or a service scope and the
	// controller trusted it. Admin now comes from users.cluster_admin.
	migrations.Add(92,
		`UPDATE personal_access_tokens
		SET scopes = CASE WHEN 'user' = ANY (regexp_split_to_array(scopes, '[ ,]+')) THEN 'user' ELSE '' END
		WHERE scopes <> '' AND scopes <> 'user'`,
	)

	// Custom domains must be proved again. Before 93 POST
	// /domains/verify/:hostname/check trusted TXT records in the request
	// body, so a tenant could mark any name (even "com") verified. Claims
	// and tokens stay; the owner re-runs the check against real DNS.
	migrations.Add(93,
		`UPDATE verified_domains SET verified_at = NULL WHERE verified_at IS NOT NULL`,
	)

	// Before 94 PATCH /users/:id stored its whole body, new password
	// included, in core_audit. Keep only whether a password was set. Backups
	// and copies taken before this migration still hold the old rows.
	migrations.Add(94,
		`UPDATE core_audit SET data = (data - 'password') || '{"password_changed": true}'::jsonb
		WHERE action = 'user.update' AND jsonb_typeof(data->'password') = 'string'`,
		`UPDATE core_audit SET data = data - 'password' WHERE action = 'user.update' AND data ? 'password'`,
	)

	// A password change revokes the user's credentials (CORE-31). Login
	// tokens are signed, not stored, so the user row records when the
	// password changed and expandToken refuses tokens signed before it.
	migrations.Add(95,
		`ALTER TABLE users ADD COLUMN tokens_valid_after timestamptz`,
	)

	// A tenant's GET /resources reads only the accounts it administers
	// (CORE-34), by owner_account.
	migrations.Add(96,
		`CREATE INDEX resources_owner_account_idx ON resources (owner_account) WHERE deleted_at IS NULL`,
	)

	// Instance ports are allocated atomically (CORE-39): each live resource
	// holds its port in instance_port, unique over live rows. Existing
	// duplicates keep the oldest holder (migrateInstancePorts).
	migrations.Add(97, migrateInstancePorts...)

	// Personal access tokens have a maximum lifetime (CORE-50). Before 98 a
	// token with no expires_at never expired. Live tokens with no expiry, or
	// one further out than the built-in 365-day maximum, now expire 365 days
	// after the upgrade.
	migrations.Add(98,
		`UPDATE personal_access_tokens SET expires_at = now() + interval '365 days'
		WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now() + interval '365 days')`,
	)

	// A custom-domain claim holds its hostname for a while (CORE-55). Before
	// 99 any account could overwrite an unverified claim and its token.
	// claimed_at starts the hold; existing claims start it at the upgrade.
	migrations.Add(99,
		`ALTER TABLE verified_domains ADD COLUMN claimed_at timestamptz NOT NULL DEFAULT now()`,
		`CREATE INDEX verified_domains_owner_account_idx ON verified_domains (owner_account)`,
	)

	// A verified domain is looked up again once its last TXT check is older
	// than a day (CORE-56). Before 100 verified_at stayed set forever, even
	// after the domain expired or changed hands. Verified rows start from
	// their verified_at.
	migrations.Add(100,
		`ALTER TABLE verified_domains ADD COLUMN checked_at timestamptz`,
		`UPDATE verified_domains SET checked_at = verified_at WHERE verified_at IS NOT NULL`,
	)

	// One build per app at a time (EDGE-09). gitreceive holds the lease from
	// before it downloads the repo cache until after it uploads it, and
	// flynn-receiver holds it for a GitHub or preview deploy. A holder that
	// stops renewing loses it at expires_at.
	migrations.Add(101,
		`CREATE TABLE app_build_locks (
			app_id uuid PRIMARY KEY REFERENCES apps (app_id) ON DELETE CASCADE,
			holder text NOT NULL,
			description text NOT NULL DEFAULT '',
			acquired_at timestamptz NOT NULL DEFAULT now(),
			expires_at timestamptz NOT NULL
		)`,
	)

	// Leases not owned by one app (EDGE-40), keyed by a namespaced name
	// such as "pipeline:shop": gitreceive holds a pipeline's lease around a
	// push to its preview remote, whose repo cache is the pipeline's, not
	// any one app's. Same expiry rules as app_build_locks.
	migrations.Add(102,
		`CREATE TABLE build_locks (
			lock_key text PRIMARY KEY,
			holder text NOT NULL,
			description text NOT NULL DEFAULT '',
			acquired_at timestamptz NOT NULL DEFAULT now(),
			expires_at timestamptz NOT NULL
		)`,
	)

	// Volume capacity in bytes, the ZFS refquota the host gave the volume
	// (NEW-28). 0 means unknown: rows from before 103 until the scheduler
	// re-persists them from the host listing, and legacy host volumes that
	// were created without a size (uncapped).
	migrations.Add(103,
		`ALTER TABLE volumes ADD COLUMN size bigint NOT NULL DEFAULT 0`,
	)

	// Refresh tokens, authorization codes and /oauth/authorize session
	// tokens are stored as the hex SHA-256 of the secret (CORE-31-F2), as
	// personal access tokens already are. Before 104 the columns held the
	// secrets, so a database dump or cluster backup gave working 30-day
	// refresh tokens and 12-hour browser sessions for every user.
	//
	// The old rows are deleted, not hashed in place, so a token that was
	// already copied into an earlier dump or backup stops working here:
	// every user signs in once more.
	//
	// The columns are renamed first. A controller process of the old release
	// that is still running then fails on the missing column instead of
	// writing a new clear-text row, and the deletes that follow run with
	// each table locked, in the order UpdateUserRevokingCredentials takes
	// them, so no such row can slip in behind them. The cost is that the
	// previous release cannot sign users in against this schema: a rollback
	// past this migration needs the cluster key or a personal access token
	// until the cluster is upgraded again.
	migrations.Add(104,
		`ALTER TABLE oauth_codes RENAME COLUMN code TO code_hash`,
		`ALTER TABLE oauth_refresh_tokens RENAME COLUMN token TO token_hash`,
		`ALTER TABLE oauth_sessions RENAME COLUMN token TO token_hash`,
		`DELETE FROM oauth_codes`,
		`DELETE FROM oauth_refresh_tokens`,
		`DELETE FROM oauth_sessions`,
	)

	// Idempotency keys of detached run requests (EDGE-80). A request that
	// carries a key claims it before the job goes to a host; a repeat is
	// answered with the stored job and starts nothing. request_hash ties
	// the key to the request it was first used for. started_at is set once
	// the host accepted the job.
	migrations.Add(105,
		`CREATE TABLE job_run_keys (
			app_id uuid NOT NULL,
			run_key text NOT NULL,
			job_id text NOT NULL,
			host_id text NOT NULL,
			request_hash text NOT NULL,
			job text NOT NULL,
			started_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT now(),
			PRIMARY KEY (app_id, run_key)
		)`,
		`CREATE INDEX job_run_keys_created_at_idx ON job_run_keys (created_at)`,
	)

	// GitHub deploys used to store the clone URL with its access token in the
	// release meta, where every reader of the app sees it (PLAT-01). A GitHub
	// App token is dead after an hour, but taffy could also be run with a
	// personal access token in the URL. The taffy job had the URL as well, in
	// its meta and its arguments, and events have copies of both: a release is
	// also in app_release (twice) and in app_deletion (a list).
	migrations.Add(106,
		`UPDATE job_cache SET meta = jsonb_set(meta, '{clone_url}', to_jsonb(regexp_replace(meta->>'clone_url', '^(https?://)[^/?#]*@', '\1', 'i')))
		WHERE meta->>'clone_url' ~* '^https?://[^/?#]*@'`,
		`UPDATE job_cache SET args = regexp_replace(args::text, '("((-m|--meta=)?clone_url=)?https?://)([^/?#"\\]|\\.)*@', '\1', 'gi')::jsonb
		WHERE app_id IN (SELECT app_id FROM apps WHERE name = 'taffy') AND args::text ~* '"((-m|--meta=)?clone_url=)?https?://([^/?#"\\]|\\.)*@'`,
		// In the text of a jsonb value a quote inside a string has a backslash,
		// so this only matches the key.
		`UPDATE events SET data = regexp_replace(data::text, '("clone_url": "https?://)([^/?#"\\]|\\.)*@', '\1', 'gi')::jsonb
		WHERE object_type IN ('release', 'app_release', 'app_deletion', 'job') AND data::text ~* '"clone_url": "https?://([^/?#"\\]|\\.)*@'`,
		`UPDATE events SET data = jsonb_set(data, '{args}', regexp_replace(data->>'args', '("((-m|--meta=)?clone_url=)?https?://)([^/?#"\\]|\\.)*@', '\1', 'gi')::jsonb)
		WHERE object_type = 'job' AND app_id IN (SELECT app_id FROM apps WHERE name = 'taffy') AND data->>'args' ~* '"((-m|--meta=)?clone_url=)?https?://([^/?#"\\]|\\.)*@'`,
		// The commit that waits for its checks used to stay after its deploy.
		`UPDATE github_repo_connections SET pending_sha = NULL
		WHERE pending_sha = last_deploy_sha OR NOT auto_deploy OR NOT wait_for_checks`,
		// It refuses every update of a deleted release that an app still has. Last,
		// because nobody can write a release from here to the end.
		`ALTER TABLE releases DISABLE TRIGGER check_release_delete`,
		`UPDATE releases SET meta = jsonb_set(meta, '{clone_url}', to_jsonb(regexp_replace(meta->>'clone_url', '^(https?://)[^/?#]*@', '\1', 'i')))
		WHERE meta->>'clone_url' ~* '^https?://[^/?#]*@'`,
		`ALTER TABLE releases ENABLE TRIGGER check_release_delete`,
	)

	// The lock of a tenant restore (NEW-108). It has its own columns so that a
	// restore, or one that dies, never changes the record of the last backup
	// attempt. Like the backup lock it is stale after 2 minutes.
	migrations.Add(107,
		`ALTER TABLE tenant_backup_status ADD COLUMN restore_token text NOT NULL DEFAULT '', ADD COLUMN restore_heartbeat_at timestamptz`,
	)

	// The account a dump was stored under, which is part of its object keys.
	// A transfer moves the resource to another account and not the objects.
	// For dumps from before this the current owner is the best guess. NULL is
	// "not recorded": an older controller that still runs beside this one
	// does not set it. An empty string is a resource without an account.
	migrations.Add(108,
		`ALTER TABLE tenant_backup_dumps ADD COLUMN owner_account text`,
		`UPDATE tenant_backup_dumps d SET owner_account = COALESCE(r.owner_account, '') FROM resources r WHERE r.resource_id = d.resource_id`,
	)

	// The accounts that backups of a resource began under: the objects of an
	// attempt that never finished are under one of them, and no dump row says
	// so.
	migrations.Add(109,
		`ALTER TABLE tenant_backup_status ADD COLUMN owners text[] NOT NULL DEFAULT '{}'`,
		`UPDATE tenant_backup_status s SET owners = ARRAY[COALESCE(r.owner_account, '')] FROM resources r WHERE r.resource_id = s.resource_id`,
	)

	// The row of a resource that was never backed up, while a restore of another
	// resource of the same instance holds it (NEW-129).
	migrations.Add(110,
		`ALTER TABLE tenant_backup_status DROP CONSTRAINT tenant_backup_status_state_check`,
		`ALTER TABLE tenant_backup_status ADD CONSTRAINT tenant_backup_status_state_check CHECK (attempt_state IN ('', 'running', 'succeeded', 'failed'))`,
	)

	// A plugin that was uninstalled can be installed again with the name and the
	// URL of its deleted provider (NEW-191).
	migrations.Add(111,
		`ALTER TABLE providers DROP CONSTRAINT providers_name_key, DROP CONSTRAINT providers_url_key`,
		`CREATE UNIQUE INDEX providers_name_key ON providers (name) WHERE deleted_at IS NULL`,
		`CREATE UNIQUE INDEX providers_url_key ON providers (url) WHERE deleted_at IS NULL`,
		`INSERT INTO event_types (name) VALUES ('provider_deletion')`,
	)

	// The failed password sign-ins, counted by all controller processes
	// together (CORE-31-F1). See LoginLimitRepo. An older controller that
	// still runs beside this one counts in its memory only.
	migrations.Add(112,
		`CREATE TABLE login_limits (key text PRIMARY KEY, until timestamptz NOT NULL)`,
		`CREATE INDEX login_limits_until_idx ON login_limits (until)`,
	)

	// serviceNamesLock (NEW-190, NEW-199). former_names are the names that an app of
	// the system had before. An upgrade and a switchover of a database rename it, and
	// no tenant may get the name in between. release_services has what
	// Release.ServiceNames lists for each release that can run, so that nobody has to
	// read the releases under the lock: the service with a dash at the end, so that
	// "<app>-" finds "<app>" and "<app>-*", and no more of it than the longest name of
	// an app with the dash. The triggers also see an older controller that still runs.
	migrations.Add(113,
		`ALTER TABLE apps ADD COLUMN former_names text[] NOT NULL DEFAULT '{}'`,
		`UPDATE apps SET former_names = ARRAY[regexp_replace(name, '-retired1(-[0-9]+)?$', '')]
			WHERE deleted_at IS NULL AND meta->>'flynn-system-app' = 'true' AND name ~ '.-retired1(-[0-9]+)?$'`,
		// Tenants can get the names of an app that is no longer of the system.
		`CREATE FUNCTION set_former_names() RETURNS TRIGGER AS $$
			BEGIN
				IF NEW.meta->>'flynn-system-app' IS DISTINCT FROM 'true' THEN
					NEW.former_names = '{}';
				ELSIF NEW.name <> OLD.name AND OLD.meta->>'flynn-system-app' = 'true' THEN
					NEW.former_names = array_append(array_remove(NEW.former_names, OLD.name), OLD.name);
				END IF;
				RETURN NEW;
			END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER set_former_names BEFORE UPDATE OF name, meta ON apps
			FOR EACH ROW EXECUTE PROCEDURE set_former_names()`,
		`CREATE INDEX apps_former_names_idx ON apps USING gin (former_names) WHERE deleted_at IS NULL AND former_names <> '{}'`,
		`CREATE TABLE release_services (
			app_id     uuid NOT NULL,
			service    text COLLATE "C" NOT NULL,
			release_id uuid NOT NULL REFERENCES releases (release_id) ON DELETE CASCADE,
			PRIMARY KEY (release_id, service)
		)`,
		`CREATE INDEX release_services_app_idx ON release_services (app_id, service)`,
		`CREATE FUNCTION release_service_prefixes(processes jsonb) RETURNS SETOF text AS $$
			SELECT DISTINCT left((s #>> '{}') || '-', 101) FROM (
				SELECT jsonb_path_query(processes, '$.*.service') AS s
				UNION ALL
				SELECT jsonb_path_query(processes, '$.*.ports[*].service.name')
			) names WHERE jsonb_typeof(s) = 'string' AND s #>> '{}' <> ''
		$$ LANGUAGE sql IMMUTABLE`,
		`CREATE FUNCTION set_release_services() RETURNS TRIGGER AS $$
			BEGIN
				IF TG_OP = 'UPDATE' THEN
					DELETE FROM public.release_services WHERE release_id = OLD.release_id;
				END IF;
				IF NEW.deleted_at IS NULL AND NEW.app_id IS NOT NULL THEN
					INSERT INTO public.release_services (app_id, service, release_id)
					SELECT NEW.app_id, service, NEW.release_id FROM public.release_service_prefixes(NEW.processes) service;
				END IF;
				RETURN NULL;
			END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER set_release_services AFTER INSERT OR UPDATE OF processes, app_id, deleted_at ON releases
			FOR EACH ROW EXECUTE PROCEDURE set_release_services()`,
		`INSERT INTO release_services (app_id, service, release_id)
			SELECT r.app_id, service, r.release_id FROM releases r, release_service_prefixes(r.processes) service
			WHERE r.deleted_at IS NULL AND r.app_id IS NOT NULL`,
		`ANALYZE release_services`,
	)

	// A blocked job is active too (NEW-220). The new predicate also covers the query of
	// a controller that is older than this.
	migrations.Add(114,
		`DROP INDEX job_cache_active_keyset_idx`,
		`CREATE INDEX job_cache_active_keyset_idx ON job_cache (created_at DESC, job_id DESC) WHERE state IN ('pending', 'blocked', 'starting', 'up', 'stopping')`,
	)
	// An owner that a client wrote with its user id in upper case matched no user
	// (CORE-81). The ids that the dashboard gives are no UUIDs and keep their case.
	// The routes of an app were found by reading all routes (CORE-80).
	migrations.Add(115,
		`UPDATE apps SET owner_account = lower(owner_account) WHERE owner_account ~* '^user:[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' AND owner_account <> lower(owner_account)`,
		`UPDATE resources SET owner_account = lower(owner_account) WHERE owner_account ~* '^user:[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' AND owner_account <> lower(owner_account)`,
		`UPDATE verified_domains SET owner_account = lower(owner_account) WHERE owner_account ~* '^user:[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' AND owner_account <> lower(owner_account)`,
		`CREATE INDEX http_routes_parent_ref_idx ON http_routes (parent_ref) WHERE deleted_at IS NULL`,
		`CREATE INDEX tcp_routes_parent_ref_idx ON tcp_routes (parent_ref) WHERE deleted_at IS NULL`,
	)

	// A new app looks for the routes that lead to its name while all others wait
	// (NEW-242): see lockNamesRefusingRoutes.
	migrations.Add(116,
		`CREATE INDEX http_routes_service_idx ON http_routes ((left(service, 100) || '-') COLLATE "C") WHERE deleted_at IS NULL`,
		`CREATE INDEX tcp_routes_service_idx ON tcp_routes ((left(service, 100) || '-') COLLATE "C") WHERE deleted_at IS NULL`,
	)

	// One-offs that a controller process has admitted and the scheduler has not
	// recorded yet (CORE-28-F2): see TenancyRepo.HoldOneOff.
	migrations.Add(117,
		`CREATE TABLE one_off_holds (
			job_id uuid PRIMARY KEY,
			account text NOT NULL,
			memory_mb bigint NOT NULL,
			expires_at timestamptz NOT NULL
		)`,
		`CREATE INDEX one_off_holds_account_idx ON one_off_holds (account)`,
	)
	// The checks of a changed route: check_http_route_concurrency and
	// check_http_route_drain_backends read all routes without these.
	migrations.Add(118,
		`CREATE INDEX http_routes_exact_service_idx ON http_routes (service) WHERE deleted_at IS NULL`,
		// The last transfer of an app: see tenancyLeftoverQueries.
		`CREATE INDEX core_audit_transfer_idx ON core_audit (app_id, id) WHERE action = 'app.transfer'`,
	)
	// The worker that runs a deployment, and when it last said so: see ClaimDeployment.
	migrations.Add(119,
		`ALTER TABLE deployments ADD COLUMN claimed_by text, ADD COLUMN claimed_at timestamptz`,
	)
	// Whether processes and tags are those of the app at the start of the deployment: see
	// SetDeploymentCounts.
	migrations.Add(120,
		`ALTER TABLE deployments ADD COLUMN counted boolean NOT NULL DEFAULT false`,
	)
	// What a backup does not have (DATA-119). Every row of one timestamp has the same.
	migrations.Add(121,
		`ALTER TABLE tenant_backup_dumps ADD COLUMN notes text[] NOT NULL DEFAULT '{}'`,
	)
	// The stored secrets can be encrypted (CORE-69).
	migrations.Add(122, migrateSecrets...)
	migrations.Add(123, migrateSecretColumns...)
	// Old events are deleted (CORE-96), and deployment_status finds the ones of its deployment.
	migrations.Add(124,
		`ALTER TABLE cluster_settings ADD COLUMN event_retention_days integer NOT NULL DEFAULT 90`,
		`ALTER TABLE cluster_settings ADD CONSTRAINT cluster_settings_event_retention_check CHECK (event_retention_days >= 0)`,
		`CREATE INDEX events_deployment_idx ON events ((object_id::uuid), created_at DESC) WHERE object_type = 'deployment'`,
	)
	// When a host last said that a job waits for image layers (CORE-101).
	migrations.Add(126,
		`ALTER TABLE job_cache ADD COLUMN layers_at timestamptz`,
	)
	// Users read the events of their app, and do not read those of all others for it (CORE-89).
	migrations.Add(127,
		`CREATE INDEX events_app_idx ON events (app_id, event_id)`,
	)
	// The log sink that a user of an app made (CORE-90). The sinks of a deleted app stayed. A
	// deleted sink has no config: that has a secret. (It is NULL, because the trigger of migration
	// 122 refuses each other value that is not encrypted.)
	migrations.Add(128,
		`INSERT INTO sink_kinds (name) VALUES ('app_syslog')`,
		`UPDATE sinks SET deleted_at = now() FROM apps
		 WHERE apps.app_id = sinks.app_id AND apps.deleted_at IS NOT NULL AND sinks.deleted_at IS NULL`,
		`ALTER TABLE sinks ALTER COLUMN config DROP NOT NULL`,
		`UPDATE sinks SET config = NULL WHERE deleted_at IS NOT NULL`,
		`ALTER TABLE sinks ADD CONSTRAINT sinks_config_check CHECK (config IS NOT NULL OR deleted_at IS NOT NULL)`,
	)
}

func MigrateDB(db *postgres.DB) error {
	return migrations.Migrate(db)
}

// migrateProcessArgs sets ProcessType.Args from Entrypoint / Cmd for every
// release, and also prepends an explicit entrypoint for system and slug apps
// (they will no longer use the Dockerfile Entrypoint as they have some args
// like `scheduler` for the controller scheduler and `start web` for slugs).
func migrateProcessArgs(tx *postgres.DBTx) error {
	type Release struct {
		ID      string
		AppName *string
		AppMeta map[string]string
		Meta    map[string]string

		// use map[string]interface{} for process types so we can
		// just update Args and leave other fields untouched
		Processes map[string]map[string]interface{}
	}

	// get all the releases with the associated app name if set
	var releases []Release
	rows, err := tx.Query("SELECT r.release_id, r.meta, r.processes, a.name, a.meta FROM releases r LEFT JOIN apps a ON a.release_id = r.release_id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var release Release
		if err := rows.Scan(&release.ID, &release.Meta, &release.Processes, &release.AppName, &release.AppMeta); err != nil {
			return err
		}
		releases = append(releases, release)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, release := range releases {
		for typ, proc := range release.Processes {
			// if the release is for a system app which has a Cmd,
			// explicitly set the Entrypoint
			var cmd []interface{}
			if v, ok := proc["cmd"]; ok {
				cmd = v.([]interface{})
			}
			if release.AppName != nil && ct.SystemAppMeta(release.AppMeta) && len(cmd) > 0 {
				switch *release.AppName {
				case "postgres":
					proc["entrypoint"] = []interface{}{"/bin/start-flynn-postgres"}
				case "controller":
					proc["entrypoint"] = []interface{}{"/bin/start-flynn-controller"}
				case "redis":
					proc["entrypoint"] = []interface{}{"/bin/start-flynn-redis"}
				case "mariadb":
					proc["entrypoint"] = []interface{}{"/bin/start-flynn-mariadb"}
				case "mongodb":
					proc["entrypoint"] = []interface{}{"/bin/start-flynn-mongodb"}
				case "router":
					proc["entrypoint"] = []interface{}{"/bin/flynn-router"}
				case "logaggregator":
					proc["entrypoint"] = []interface{}{"/bin/logaggregator"}
				default:
					if strings.HasPrefix(*release.AppName, "redis-") {
						proc["entrypoint"] = []interface{}{"/bin/start-flynn-redis"}
					} else {
						panic(fmt.Sprintf("migration failed to set entrypoint for system app %s", *release.AppName))
					}
				}
			}

			// git releases use the slugrunner which need an Entrypoint
			if release.Meta["git"] == "true" {
				proc["entrypoint"] = []interface{}{"/runner/init"}
			}

			// construct Args by appending Cmd to Entrypoint
			var args []interface{}
			if v, ok := proc["entrypoint"]; ok {
				args = v.([]interface{})
			}
			proc["args"] = append(args, cmd...)
			release.Processes[typ] = proc
		}

		// save the processes back to the db
		if err := tx.Exec("UPDATE releases SET processes = $1 WHERE release_id = $2", release.Processes, release.ID); err != nil {
			return err
		}
	}
	return nil
}

// migrateProcessData populates ProcessType.Volumes if ProcessType.Data is set
func migrateProcessData(tx *postgres.DBTx) error {
	type Release struct {
		ID string

		// use map[string]interface{} for process types so we can just
		// update Volumes and Data and leave other fields untouched
		Processes map[string]map[string]interface{}
	}

	var releases []Release
	rows, err := tx.Query("SELECT release_id, processes FROM releases")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var release Release
		if err := rows.Scan(&release.ID, &release.Processes); err != nil {
			return err
		}
		releases = append(releases, release)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, release := range releases {
		for typ, proc := range release.Processes {
			v, ok := proc["data"]
			if !ok {
				continue
			}
			data, ok := v.(bool)
			if !ok || !data {
				continue
			}
			proc["volumes"] = []struct {
				Path string `json:"path"`
			}{
				{Path: "/data"},
			}
			delete(proc, "data")
			release.Processes[typ] = proc
		}

		// save the processes back to the db
		if err := tx.Exec("UPDATE releases SET processes = $1 WHERE release_id = $2", release.Processes, release.ID); err != nil {
			return err
		}
	}
	return nil
}
