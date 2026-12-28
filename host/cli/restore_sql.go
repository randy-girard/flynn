package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// BUILD-16: the SQL `flynn-host bootstrap --from-backup` appends to the
// restored dump (and runs after the controller is up) quotes every value with
// sqlLiteral, never by putting it between quotes with Sprintf. Process and
// env keys in JSON paths are passed as ARRAY[...] elements, not spliced into
// a '{a,b}' path literal. The psql session runs with
// standard_conforming_strings on (the default, and what pg_dumpall sets), so
// a backslash in a literal is an ordinary character.

// sqlLiteral is s as a standard-conforming SQL string literal: in single
// quotes with every single quote doubled. Nothing else is special in such a
// literal (standard_conforming_strings is on), so a semicolon, comment,
// backslash, dollar sign or newline stays part of the value.
func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// sqlJSON is v marshalled to JSON as a SQL string literal (for a jsonb
// column or a ::jsonb cast).
func sqlJSON(v interface{}) string {
	data, _ := json.Marshal(v)
	return sqlLiteral(string(data))
}

// psqlConnectLine is the psql meta-command that switches to database db. psql
// reads a meta-command to the end of the line, so a name with a line break
// (or a NUL) is refused rather than quoted.
func psqlConnectLine(db string) (string, error) {
	if db == "" || strings.ContainsAny(db, "\n\r\x00") {
		return "", fmt.Errorf("invalid controller PGDATABASE %q", db)
	}
	return "\\connect " + sqlLiteral(db) + "\n", nil
}

// currentReleaseOf is the release of the live app named app.
func currentReleaseOf(app string) string {
	return "(SELECT release_id FROM apps WHERE name = " + sqlLiteral(app) + " AND deleted_at IS NULL)"
}

func artifactSetSQL(a *ct.Artifact) string {
	return "uri = " + sqlLiteral(a.URI) +
		", type = 'flynn', manifest = " + sqlJSON(&a.RawManifest) +
		", hashes = " + sqlJSON(a.Hashes) +
		", size = " + strconv.FormatInt(a.Size, 10) +
		", layer_url_template = " + sqlLiteral(a.LayerURLTemplate) +
		", meta = " + sqlJSON(a.Meta)
}

// restoreArtifactSQL points the first artifact of app's current release, which is its image, at
// the image this tarball ships. When another artifact of the backup is that image already (the
// cluster was rolled back, for example), the release gets that one: there cannot be two.
func restoreArtifactSQL(app string, artifact *ct.Artifact) string {
	image := "release_id = " + currentReleaseOf(app) + " AND index = 0 AND deleted_at IS NULL"
	shipped := "(SELECT artifact_id FROM artifacts WHERE type = 'flynn' AND uri = " + sqlLiteral(artifact.URI) + " AND deleted_at IS NULL)"
	return `
UPDATE release_artifacts SET artifact_id = ` + shipped + ` WHERE ` + image + ` AND EXISTS ` + shipped + `;
UPDATE artifacts SET ` + artifactSetSQL(artifact) + ` WHERE artifact_id = (
  SELECT artifact_id FROM release_artifacts WHERE ` + image + `
);`
}

// removeStaleRecordsSQL deletes the job and volume records of the clusters
// the backup came from (everything created before startedAt). The run
// request idempotency keys (EDGE-80) go with the jobs they name: a key that
// outlived its job would answer a resumed deployment with a job that no
// longer exists. A backup from before that table has none.
func removeStaleRecordsSQL(startedAt string) string {
	t := sqlLiteral(startedAt)
	return `
DO $flynn$ BEGIN
	IF to_regclass('job_run_keys') IS NOT NULL THEN
		EXECUTE 'DELETE FROM job_run_keys WHERE created_at < ' || quote_literal(` + t + `);
	END IF;
END $flynn$;
DELETE FROM events WHERE object_type IN ('job', 'volume') AND created_at < ` + t + `;
DELETE FROM job_volumes USING job_cache WHERE job_volumes.job_id = job_cache.job_id AND job_cache.created_at < ` + t + `;
DELETE FROM job_volumes USING volumes WHERE job_volumes.volume_id = volumes.volume_id AND volumes.created_at < ` + t + `;
DELETE FROM job_cache WHERE created_at < ` + t + `;
DELETE FROM volumes WHERE created_at < ` + t + `;`
}

// dropProcessSingletonSQL removes SINGLETON from the env of process proc in
// app's current release, when that process has an env.
func dropProcessSingletonSQL(proc, app string) string {
	p := sqlLiteral(proc)
	return `
UPDATE releases SET processes = jsonb_set(processes, ARRAY[` + p + `, 'env'], (processes #> ARRAY[` + p + `, 'env']) - 'SINGLETON')
WHERE release_id IN ` + currentReleaseOf(app) + ` AND processes->` + p + ` ? 'env';`
}

// formationScaleSQL sets process type typ to count in the formation of app's
// current release.
func formationScaleSQL(app, typ string, count int) string {
	return `
UPDATE formations SET processes = jsonb_set(processes, ARRAY[` + sqlLiteral(typ) + `], ` + sqlLiteral(strconv.Itoa(count)) + `)
WHERE release_id = ` + currentReleaseOf(app) + `;
`
}

// restoredEnvSQL sets env key to value on app's current release. SQL cannot do that: the env can
// be encrypted (CORE-69). The controller does it at its start, before the scheduler starts.
func restoredEnvSQL(app, key, value string) string {
	return "INSERT INTO restored_env (app, key, value) VALUES (" + sqlLiteral(app) + ", " + sqlLiteral(key) + ", " + sqlLiteral(value) + ");\n"
}
