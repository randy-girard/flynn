package data

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

const (
	// secretsReportInterval is how often a process says that it runs. One that did not for
	// secretsLiveTime is gone.
	secretsReportInterval = 10 * time.Second
	secretsLiveTime       = 40 * time.Second
	// A batch holds its rows for as long as it takes to write them. The pause leaves the
	// database to the apps.
	secretsRewriteBatch = 100
	secretsRewritePause = 50 * time.Millisecond
)

// secretsChangeWait is how long a change of the key waits for the transactions that write a
// secret now. The clients wait 10 or 15 seconds for the answer.
var secretsChangeWait = 8 * time.Second

// secretTable is a table whose rows are rewritten. filter leaves out the rows without a secret.
type secretTable struct {
	name, key, keyType, filter string
	columns                    []secretColumn
	json                       bool
}

var secretTables = []*secretTable{
	{name: "releases", key: "release_id", keyType: "uuid", json: true, columns: []secretColumn{secretReleaseEnv}},
	{name: "resources", key: "resource_id", keyType: "uuid", json: true, columns: []secretColumn{secretResourceEnv}},
	{name: "build_specs", key: "job_id", keyType: "uuid", json: true, columns: []secretColumn{secretBuildEnv}},
	{name: "certificates", key: "id", keyType: "uuid", columns: []secretColumn{secretCertificateKey}},
	{name: "managed_certificates", key: "id", keyType: "uuid", columns: []secretColumn{secretManagedKey}},
	{name: "acme_config", key: "id", keyType: "bigint", columns: []secretColumn{secretACMEAccountKey}},
	{name: "github_app_config", key: "id", keyType: "bigint", columns: []secretColumn{secretGitHubKey, secretGitHubWebhook, secretGitHubClient}},
	{name: "domain_migrations", key: "migration_id", keyType: "uuid", json: true, columns: []secretColumn{secretMigrationOldTLS, secretMigrationTLS}},
	{name: "sinks", key: "sink_id", keyType: "uuid", json: true, columns: []secretColumn{secretSinkConfig}},
	{name: "events", key: "event_id", keyType: "bigint", json: true, columns: []secretColumn{secretEventData}, filter: secretEventsFilter()},
}

func secretEventsFilter() string {
	var types []string
	for typ := range secretEventTypes {
		types = append(types, "'"+string(typ)+"'")
	}
	slices.Sort(types)
	return "object_type IN (" + strings.Join(types, ", ") + ")"
}

// text is the stored value of a column as text, NULL for no secret. A sealed one is the same
// text in both kinds of columns.
func (t *secretTable) text(c secretColumn) string {
	if t.json {
		return "CASE jsonb_typeof(" + c.column + ") WHEN 'string' THEN " + c.column + " #>> '{}' ELSE " + c.column + "::text END"
	}
	return "NULLIF(" + c.column + ", '')"
}

func (t *secretTable) where(cond ...string) string {
	if t.filter != "" {
		cond = append(cond, t.filter)
	}
	if len(cond) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(cond, " AND ")
}

// SecretsRepo changes how the secrets are stored.
type SecretsRepo struct{ db *postgres.DB }

func NewSecretsRepo(db *postgres.DB) *SecretsRepo { return &SecretsRepo{db} }

func secretsRefused(format string, args ...interface{}) error {
	return httphelper.PreconditionFailedErr(fmt.Sprintf(format, args...))
}

// secretsState is the row of secrets_state, with the master key of the data key.
type secretsState struct{ keyID, masterID, savedID string }

func selectSecretsState(q rowQueryer) (*secretsState, error) {
	st := &secretsState{}
	return st, q.QueryRow(`SELECT COALESCE(s.key_id, ''), COALESCE(k.master_key_id, ''), COALESCE(s.saved_key_id, '')
		FROM secrets_state s LEFT JOIN secrets_data_keys k ON k.key_id = s.key_id`).Scan(&st.keyID, &st.masterID, &st.savedID)
}

// change runs fn alone: no value is written, no batch runs and no controller starts meanwhile.
// What was written before is committed, and what comes later sees the change.
func (r *SecretsRepo) change(fn func(*postgres.DBTx, *Secrets, *secretsState) error) error {
	s := secretsOf(r.db)
	if s == nil {
		return &SecretError{Err: errNoSecretsKey}
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsRewriteLock).Scan(new(string)); err != nil {
		return err
	}
	// It does not queue: a writer that waits for another one would then wait for this too,
	// and this for them.
	for end := time.Now().Add(secretsChangeWait); ; time.Sleep(10 * time.Millisecond) {
		var ok bool
		if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", secretsWriteLock).Scan(&ok); err != nil {
			return err
		}
		if ok {
			break
		}
		if time.Now().After(end) {
			return httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: "the controller is busy writing: try again", Retry: true}
		}
	}
	// A controller that starts now reads the keys after this.
	if err := tx.Exec("LOCK TABLE secrets_controllers IN SHARE MODE"); err != nil {
		return err
	}
	st, err := selectSecretsState(tx)
	if err != nil {
		return err
	}
	if err := fn(tx, s, st); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// checkControllers refuses a change that a running controller could not follow.
func checkControllers(tx *postgres.DBTx, masterID string) error {
	old, err := oldSessions(tx)
	if err != nil {
		return err
	}
	if old > 0 {
		return secretsRefused("an older controller, which cannot read encrypted secrets, is connected to the database (%d connections): wait until its update is over, then try again", old)
	}
	list, err := listControllers(tx)
	if err != nil {
		return err
	}
	for _, c := range list {
		if !slices.Contains(c.MasterKeyIDs, masterID) {
			return secretsRefused("a running controller (%s) does not have the secrets key %s yet: try again when every host has it", c.Name, masterID)
		}
	}
	return nil
}

// oldSessions counts the connections of controllers from before CORE-69.
func oldSessions(q rowQueryer) (n int, err error) {
	err = q.QueryRow(`SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND usename = current_user
		AND application_name = '' AND backend_type = 'client backend' AND pid <> pg_backend_pid()`).Scan(&n)
	return n, err
}

func listControllers(q rowsQuerier) ([]*ct.SecretsController, error) {
	rows, err := q.Query(`SELECT name, array_to_string(master_key_ids, ','), error, seen_at FROM secrets_controllers
		WHERE seen_at > now() - $1::int * interval '1 second' ORDER BY name, instance`, int(secretsLiveTime/time.Second))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ct.SecretsController{}
	for rows.Next() {
		c := &ct.SecretsController{MasterKeyIDs: []string{}}
		var ids string
		if err := rows.Scan(&c.Name, &ids, &c.Error, &c.SeenAt); err != nil {
			return nil, err
		}
		if ids != "" {
			c.MasterKeyIDs = strings.Split(ids, ",")
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Enable encrypts the secrets with the master key: new ones from now on, and then the stored
// ones. It also starts again what is on already, for values that failed.
func (r *SecretsRepo) Enable(masterID string) error {
	if masterID == "" {
		return ct.ValidationError{Field: "master_key_id", Message: "is required"}
	}
	return r.change(func(tx *postgres.DBTx, s *Secrets, st *secretsState) error {
		if st.keyID != "" {
			if st.masterID != masterID {
				return secretsRefused("the secrets are encrypted with the key %s already: rotate it", st.masterID)
			}
			return restartRewrite(tx)
		}
		if err := checkControllers(tx, masterID); err != nil {
			return err
		}
		// Values can have an older data key while they are decrypted. One master key opens
		// all of them, so a backup needs only one.
		if err := rewrapDataKeys(tx, s, masterID); err != nil {
			return err
		}
		return useNewDataKey(tx, s, masterID)
	})
}

// Disable writes the secrets in clear text: new ones from now on, and then the stored ones.
func (r *SecretsRepo) Disable() error {
	return r.change(func(tx *postgres.DBTx, s *Secrets, st *secretsState) error {
		if err := tx.Exec("UPDATE secrets_state SET key_id = NULL"); err != nil {
			return err
		}
		return restartRewrite(tx)
	})
}

// Rotate encrypts the data keys with another master key. With data it also makes a new data
// key, and encrypts every value again.
func (r *SecretsRepo) Rotate(masterID string, data bool) error {
	if masterID == "" {
		return ct.ValidationError{Field: "master_key_id", Message: "is required"}
	}
	return r.change(func(tx *postgres.DBTx, s *Secrets, st *secretsState) error {
		if st.keyID == "" {
			return secretsRefused("the secrets are not encrypted: there is no key to rotate")
		}
		if err := checkControllers(tx, masterID); err != nil {
			return err
		}
		if err := rewrapDataKeys(tx, s, masterID); err != nil {
			return err
		}
		if !data {
			return nil
		}
		return useNewDataKey(tx, s, masterID)
	})
}

// rewrapDataKeys wraps every data key with the master key, also the retired ones. No value
// needs a retired one, so it stays as it is when its master key is gone.
func rewrapDataKeys(tx *postgres.DBTx, s *Secrets, masterID string) error {
	rows, err := tx.Query("SELECT key_id, master_key_id, wrapped, retired_at IS NOT NULL FROM secrets_data_keys WHERE master_key_id <> $1", masterID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type dataKey struct {
		storedDataKey
		retired bool
	}
	var keys []dataKey
	for rows.Next() {
		var k dataKey
		if err := rows.Scan(&k.id, &k.masterID, &k.wrapped, &k.retired); err != nil {
			return err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range keys {
		key, err := secretbox.UnwrapDataKey(s.master, k.id, k.masterID, k.wrapped)
		var missing *secretbox.MissingKeyError
		if k.retired && errors.As(err, &missing) {
			continue
		}
		if err != nil {
			return &SecretError{Err: err}
		}
		wrapped, err := key.Wrap(s.master, masterID)
		if err != nil {
			return &SecretError{Err: err}
		}
		if err := tx.Exec("UPDATE secrets_data_keys SET master_key_id = $2, wrapped = $3 WHERE key_id = $1", k.id, masterID, wrapped); err != nil {
			return err
		}
	}
	return nil
}

func useNewDataKey(tx *postgres.DBTx, s *Secrets, masterID string) error {
	key, err := secretbox.NewDataKey()
	if err != nil {
		return err
	}
	wrapped, err := key.Wrap(s.master, masterID)
	if err != nil {
		return &SecretError{Err: err}
	}
	if err := tx.Exec("INSERT INTO secrets_data_keys (key_id, master_key_id, wrapped) VALUES ($1, $2, $3)", key.ID(), masterID, wrapped); err != nil {
		return err
	}
	if err := tx.Exec("UPDATE secrets_state SET key_id = $1", key.ID()); err != nil {
		return err
	}
	return restartRewrite(tx)
}

func restartRewrite(tx *postgres.DBTx) error {
	if err := tx.Exec("DELETE FROM secrets_rewrites"); err != nil {
		return err
	}
	for _, t := range secretTables {
		if err := tx.Exec("INSERT INTO secrets_rewrites (table_name) VALUES ($1)", t.name); err != nil {
			return err
		}
	}
	return nil
}

// KeySaved notes that an admin has saved the master key outside of the cluster.
func (r *SecretsRepo) KeySaved(masterID string) error {
	st, err := selectSecretsState(r.db)
	if err != nil {
		return err
	}
	if st.keyID == "" || st.masterID != masterID {
		return secretsRefused("the secrets are not encrypted with the key %s", masterID)
	}
	return r.db.Exec("UPDATE secrets_state SET saved_key_id = $1", masterID)
}

// BackupKey makes the key for a cluster backup, with the master key that its values need. The
// backup has it in its first line, encrypted with that master key.
func (r *SecretsRepo) BackupKey() (*ct.SecretsBackupKey, error) {
	var masterID, savedID string
	err := r.db.QueryRow(`SELECT k.master_key_id, COALESCE(s.saved_key_id, '') FROM secrets_data_keys k, secrets_state s
		WHERE k.retired_at IS NULL LIMIT 1`).Scan(&masterID, &savedID)
	if err == pgx.ErrNoRows {
		return &ct.SecretsBackupKey{}, nil
	}
	if err != nil {
		return nil, err
	}
	s := secretsOf(r.db)
	if s == nil {
		return nil, &SecretError{Err: errNoSecretsKey}
	}
	key, err := secretbox.NewFileKey(s.master, masterID)
	if err != nil {
		return nil, &SecretError{Err: err}
	}
	return &ct.SecretsBackupKey{MasterKeyID: masterID, KeySaved: savedID == masterID, File: key}, nil
}

// wrongForm is true for a value that does not have the form that is written now.
func wrongForm(value, keyID string) string {
	if keyID == "" {
		return "left(" + value + ", 10) = '" + secretbox.Prefix + "'"
	}
	sealed := secretbox.SealedWith(keyID)
	return fmt.Sprintf("left(%s, %d) <> '%s'", value, len(sealed), sealed)
}

// count reads every value: it does not trust the progress of the rewrite.
func (t *secretTable) count(q rowQueryer, keyID string) (*ct.SecretsCount, error) {
	var all, clear, wrong []string
	for _, c := range t.columns {
		all = append(all, "count("+t.text(c)+")")
		clear = append(clear, "count(*) FILTER (WHERE left("+t.text(c)+", 10) <> '"+secretbox.Prefix+"')")
		wrong = append(wrong, "count(*) FILTER (WHERE "+wrongForm(t.text(c), keyID)+")")
	}
	out := &ct.SecretsCount{}
	err := q.QueryRow(fmt.Sprintf("SELECT (%s)::int, (%s)::int, (%s)::int FROM %s%s",
		strings.Join(all, " + "), strings.Join(clear, " + "), strings.Join(wrong, " + "), t.name, t.where())).Scan(&out.Values, &out.Clear, &out.Remaining)
	return out, err
}

// tableRewrite is a table and its row of secrets_rewrites. rewriting is false without one.
type tableRewrite struct {
	*ct.SecretsTable
	position        string
	rewriting, done bool
}

func listRewrites(q rowsQuerier) ([]*tableRewrite, error) {
	names := make([]string, len(secretTables))
	for i, t := range secretTables {
		names[i] = t.name
	}
	rows, err := q.Query(`SELECT t.name, pg_total_relation_size(t.name::regclass), r.table_name IS NOT NULL, COALESCE(r.position, ''),
		COALESCE(r.done, true), COALESCE(r.failed, 0), COALESCE(r.error, '')
		FROM unnest($1::text[]) WITH ORDINALITY t (name, n) LEFT JOIN secrets_rewrites r ON r.table_name = t.name ORDER BY t.n`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*tableRewrite
	for rows.Next() {
		t := &tableRewrite{SecretsTable: &ct.SecretsTable{}}
		if err := rows.Scan(&t.Table, &t.Bytes, &t.rewriting, &t.position, &t.done, &t.Failed, &t.Error); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// progress is how far a rewrite is that is at position, from 0 to 1. It reads no value.
func (t *secretTable) progress(q rowQueryer, position string) (n float64, err error) {
	if position == "" {
		return 0, nil
	}
	if t.keyType == "uuid" {
		// The keys are random, and the rewrite takes them in their order.
		n, err := strconv.ParseUint(strings.ReplaceAll(position, "-", "")[:12], 16, 64)
		return float64(n) / (1 << 48), err
	}
	// The index has the ends of the table.
	err = q.QueryRow(fmt.Sprintf("SELECT COALESCE(($1::text::bigint - min(%[1]s))::float8 / NULLIF(max(%[1]s) - min(%[1]s), 0), 0) FROM %[2]s", t.key, t.name), position).Scan(&n)
	return min(max(n, 0), 1), err // the row at position can be deleted since
}

// Status reads how the secrets are stored. It needs no key. The commands ask for it every
// second, so it reads no value.
func (r *SecretsRepo) Status() (*ct.SecretsStatus, error) { return r.status(false) }

// Count is Status with the number of the values in each form. It reads every value, which
// takes minutes in a big database.
func (r *SecretsRepo) Count() (*ct.SecretsStatus, error) { return r.status(true) }

func (r *SecretsRepo) status(count bool) (*ct.SecretsStatus, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	st, err := selectSecretsState(tx)
	if err != nil {
		return nil, err
	}
	out := &ct.SecretsStatus{MasterKeyID: st.masterID, DataKeyID: st.keyID, SavedKeyID: st.savedID,
		KeySaved: st.keyID != "" && st.savedID == st.masterID, KnownKeyIDs: []string{}}
	var keys int
	var known string
	if err := tx.QueryRow(`SELECT count(*) FILTER (WHERE retired_at IS NULL)::int, COALESCE(string_agg(DISTINCT master_key_id, ','), '')
		FROM secrets_data_keys`).Scan(&keys, &known); err != nil {
		return nil, err
	}
	if known != "" {
		out.KnownKeyIDs = strings.Split(known, ",")
	}
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND classid = 0 AND objid = $1::bigint::oid
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`, secretsCheckLock).Scan(&out.Checking); err != nil {
		return nil, err
	}
	rows, err := listRewrites(tx)
	if err != nil {
		return nil, err
	}
	rewriting, clear := false, 0
	for i, t := range secretTables {
		row := rows[i]
		rewriting = rewriting || row.rewriting
		row.Progress = 1
		if !row.done {
			if row.Progress, err = t.progress(tx, row.position); err != nil {
				return nil, err
			}
		}
		if count {
			if row.Count, err = t.count(tx, st.keyID); err != nil {
				return nil, err
			}
			clear += row.Count.Clear
		}
		out.Tables = append(out.Tables, row.SecretsTable)
	}
	switch {
	case st.keyID == "" && keys == 0:
		out.State = ct.SecretsOff
	case st.keyID == "":
		out.State = ct.SecretsDisabling
	case clear > 0:
		out.State = ct.SecretsEnabling
	case !rewriting:
		// The end of the rewrite looked at every value, and none in clear text can come later:
		// see refuse_clear_secret.
		out.State = ct.SecretsOn
	case keys > 1:
		out.State = ct.SecretsRotating
	default:
		out.State = ct.SecretsEnabling
	}
	if out.Controllers, err = listControllers(tx); err != nil {
		return nil, err
	}
	out.OldControllers, err = oldSessions(tx)
	return out, err
}

// usedSecrets selects the id, the name and the value of the secrets that Flynn reads for what
// runs now. Old releases, builds and events are not there: they stop nobody.
var usedSecrets = []struct {
	column secretColumn
	query  string
}{
	{secretReleaseEnv, `SELECT releases.release_id::text, apps.name, releases.env #>> '{}' FROM (
			SELECT app_id, release_id FROM apps WHERE deleted_at IS NULL
			UNION SELECT app_id, release_id FROM formations WHERE deleted_at IS NULL AND EXISTS (
				SELECT 1 FROM jsonb_each_text(CASE jsonb_typeof(processes) WHEN 'object' THEN processes ELSE '{}' END) p WHERE p.value <> '0')
		) used JOIN apps ON apps.app_id = used.app_id JOIN releases ON releases.release_id = used.release_id
		WHERE jsonb_typeof(releases.env) = 'string'`},
	{secretResourceEnv, `SELECT resource_id::text, COALESCE((SELECT string_agg(apps.name, ', ' ORDER BY apps.name) FROM app_resources a
			JOIN apps ON apps.app_id = a.app_id WHERE a.resource_id = resources.resource_id AND a.deleted_at IS NULL), ''), env #>> '{}'
		FROM resources WHERE deleted_at IS NULL AND jsonb_typeof(env) = 'string'`},
	{secretCertificateKey, `SELECT id::text, COALESCE((SELECT string_agg(DISTINCT domain, ', ') FROM (
			SELECT domain FROM http_routes JOIN route_certificates ON http_route_id = http_routes.id WHERE certificate_id = certificates.id AND http_routes.deleted_at IS NULL
			UNION SELECT domain FROM tcp_routes JOIN tcp_route_certificates ON tcp_route_id = tcp_routes.id WHERE certificate_id = certificates.id AND tcp_routes.deleted_at IS NULL
		) routes), ''), key FROM certificates WHERE deleted_at IS NULL AND key LIKE '` + secretbox.Prefix + `%'`},
	{secretManagedKey, `SELECT id::text, domain::text, key FROM managed_certificates WHERE deleted_at IS NULL AND key LIKE '` + secretbox.Prefix + `%'`},
	{secretSinkConfig, `SELECT sink_id::text, COALESCE(apps.name, ''), config #>> '{}' FROM sinks LEFT JOIN apps ON apps.app_id = sinks.app_id
		WHERE sinks.deleted_at IS NULL AND jsonb_typeof(config) = 'string'`},
	{secretACMEAccountKey, `SELECT id::text, '', account_key FROM acme_config WHERE account_key LIKE '` + secretbox.Prefix + `%'`},
	{secretGitHubKey, `SELECT id::text, '', private_key FROM github_app_config WHERE private_key LIKE '` + secretbox.Prefix + `%'`},
	{secretGitHubWebhook, `SELECT id::text, '', webhook_secret FROM github_app_config WHERE webhook_secret LIKE '` + secretbox.Prefix + `%'`},
	{secretGitHubClient, `SELECT id::text, '', client_secret FROM github_app_config WHERE client_secret LIKE '` + secretbox.Prefix + `%'`},
}

// Unreadable are the damaged values among usedSecrets (CORE-112). The lists of all apps go on
// without them, so somebody has to say that they are there.
func (r *SecretsRepo) Unreadable() ([]*ct.SecretsUnreadable, error) {
	secrets := secretsOf(r.db)
	var out []*ct.SecretsUnreadable
	look := func(col secretColumn, query string) error {
		rows, err := r.db.Query(query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name, stored string
			if err := rows.Scan(&id, &name, &stored); err != nil {
				return err
			}
			_, err := secrets.unseal(col, id, stored)
			var secret *SecretError
			if errors.As(err, &secret) && secret.Damaged {
				out = append(out, &ct.SecretsUnreadable{Secret: col.table + "." + col.column, Row: id, Name: name, Error: secret.Error()})
			} else if err != nil {
				return err
			}
		}
		return rows.Err()
	}
	for _, u := range usedSecrets {
		if err := look(u.column, u.query); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var errRewriteBusy = errors.New("another transaction has a row of the batch")

// RewriteBatch gives the next rows the form that is written now. It makes no event and changes
// no time of a row. more is false when nothing is left, or when another process does it.
// A batch is one transaction, and stores how far it is: whoever comes next goes on there.
func (r *SecretsRepo) RewriteBatch(size int) (more bool, err error) {
	tx, err := r.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ok bool
	if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", secretsRewriteLock).Scan(&ok); err != nil || !ok {
		return false, err
	}
	var name, position string
	names := make([]string, len(secretTables))
	for i, t := range secretTables {
		names[i] = t.name
	}
	err = tx.QueryRow("SELECT table_name, position FROM secrets_rewrites WHERE NOT done ORDER BY array_position($1::text[], table_name) LIMIT 1", names).Scan(&name, &position)
	if err == pgx.ErrNoRows {
		if err := tx.Rollback(); err != nil {
			return false, err
		}
		return false, r.finish()
	}
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(secretTables, func(t *secretTable) bool { return t.name == name })
	if i < 0 {
		return false, fmt.Errorf("the table %s has no secrets in this version", name)
	}
	if err := secretTables[i].rewrite(tx, position, size); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

type storedRow struct {
	key    string
	values []*string
}

func (t *secretTable) rewrite(tx *postgres.DBTx, position string, size int) error {
	w, err := newSealer(tx)
	if err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT set_config('flynn.secrets_rewrite', 'on', true)").Scan(new(string)); err != nil {
		return err
	}
	rows, err := t.next(tx, position, size)
	if err != nil {
		return err
	}
	secrets := secretsOf(tx)
	var failed int
	var problem string
	for _, row := range rows {
		position = row.key
		// All of a row at once: refuse_clear_secret looks at every column.
		var set []string
		args := []interface{}{rowKey(t, row.key)}
		for i, c := range t.columns {
			if row.values[i] == nil {
				continue
			}
			value, err := t.convert(secrets, w, c, row.key, *row.values[i])
			if err != nil {
				failed++
				problem = err.Error()
				continue
			}
			if value == nil {
				continue // it has the form already
			}
			args = append(args, value)
			set = append(set, fmt.Sprintf("%s = $%d", c.column, len(args)))
		}
		if set == nil {
			continue
		}
		if err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s WHERE %s = $1", t.name, strings.Join(set, ", "), t.key), args...); err != nil {
			return err
		}
	}
	return tx.Exec("UPDATE secrets_rewrites SET position = $2, done = $3, failed = failed + $4, error = CASE $5 WHEN '' THEN error ELSE $5 END WHERE table_name = $1",
		t.name, position, len(rows) < size, failed, problem)
}

// next locks the rows after position. It does not wait for one: whoever has it may wait for
// another row of this batch.
func (t *secretTable) next(tx *postgres.DBTx, position string, size int) ([]storedRow, error) {
	columns := t.key + "::text"
	for _, c := range t.columns {
		columns += ", " + t.text(c)
	}
	var where string
	if position == "" {
		where = t.where()
	} else {
		where = t.where(fmt.Sprintf("%s > $1::text::%s", t.key, t.keyType))
	}
	// With the name of the table it is the order of the key, and not of its text.
	query := fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s.%s LIMIT %d FOR NO KEY UPDATE NOWAIT", columns, t.name, where, t.name, t.key, size)
	var args []interface{}
	if position != "" {
		args = append(args, position)
	}
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, rewriteErr(err)
	}
	defer rows.Close()
	var out []storedRow
	for rows.Next() {
		row := storedRow{values: make([]*string, len(t.columns))}
		dest := []interface{}{&row.key}
		for i := range row.values {
			dest = append(dest, &row.values[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rewriteErr(rows.Err())
}

func rewriteErr(err error) error {
	if postgres.IsPostgresCode(err, "55P03") { // lock_not_available
		return errRewriteBusy
	}
	return err
}

// convert is the value in the form that is written now, nil when it has that already.
func (t *secretTable) convert(secrets *Secrets, w *sealer, c secretColumn, row, stored string) (interface{}, error) {
	clear := []byte(stored)
	if secretbox.IsSealed(stored) {
		if w.sealed() && strings.HasPrefix(stored, secretbox.SealedWith(w.key.ID())) {
			return nil, nil
		}
		var err error
		if clear, err = secrets.unseal(c, row, stored); err != nil {
			return nil, err
		}
	} else if !w.sealed() {
		return nil, nil
	}
	if t.json {
		return w.raw(c, row, clear)
	}
	return w.text(c, row, string(clear))
}

func rowKey(t *secretTable, key string) interface{} {
	if t.keyType == "uuid" {
		return key
	}
	var n int64
	fmt.Sscan(key, &n)
	return n
}

// rewriteEnd is what a rewrite that is over left behind. keys are the data keys in use: a change
// of the key always makes another one, or takes the one in use away.
type rewriteEnd struct {
	tables, done, failed int
	keyID, keys          string
}

func selectRewriteEnd(q rowQueryer) (e rewriteEnd, err error) {
	err = q.QueryRow(`SELECT (SELECT count(*) FROM secrets_rewrites)::int, (SELECT count(*) FROM secrets_rewrites WHERE done)::int,
		(SELECT count(*) FROM secrets_rewrites WHERE failed > 0)::int, COALESCE((SELECT key_id FROM secrets_state), ''),
		COALESCE((SELECT string_agg(key_id, ',' ORDER BY key_id) FROM secrets_data_keys WHERE retired_at IS NULL), '')`).
		Scan(&e.tables, &e.done, &e.failed, &e.keyID, &e.keys)
	return e, err
}

// finish ends a rewrite, whose rows in secrets_rewrites are all done: it looks at every value,
// and then retires the data keys that none of them needs. The look takes long in a big
// database, so it holds up no change of the key. After one it counts for nothing.
func (r *SecretsRepo) finish() error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ok bool
	if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", secretsCheckLock).Scan(&ok); err != nil || !ok {
		return err // another process looks
	}
	before, err := selectRewriteEnd(tx)
	if err != nil || before.tables == 0 || before.done < before.tables || before.failed > 0 {
		return err
	}
	var table string
	var left int
	for _, t := range secretTables {
		n, err := t.count(tx, before.keyID)
		if err != nil {
			return err
		}
		if n.Remaining > 0 {
			table, left = t.name, n.Remaining
			break
		}
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", secretsRewriteLock).Scan(new(string)); err != nil {
		return err
	}
	if after, err := selectRewriteEnd(tx); err != nil || after != before {
		return err
	}
	if left > 0 {
		if err := tx.Exec("UPDATE secrets_rewrites SET failed = $2, error = 'values were left in the old form: start again' WHERE table_name = $1", table, left); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := tx.Exec("UPDATE secrets_data_keys SET retired_at = now() WHERE retired_at IS NULL AND key_id <> $1", before.keyID); err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM secrets_rewrites"); err != nil {
		return err
	}
	return tx.Commit()
}

// SecretsKeyFile is where a job of the controller has the master keys. The host puts the file
// there, and changes it while the job runs. SECRETS_KEY_FILE is another place.
const SecretsKeyFile = "/run/flynn-secrets/keys"

// StartSecrets is UseSecrets with the key file, and runSecrets until stop. It fails when the
// database has encrypted secrets and the key is not in the file.
func StartSecrets(db *postgres.DB, name string, log log15.Logger) (stop func(), err error) {
	path := os.Getenv("SECRETS_KEY_FILE")
	if path == "" {
		path = SecretsKeyFile
	}
	if _, err := UseSecrets(db, secretbox.FileKeys{Path: path}, name); err != nil {
		return nil, err
	}
	stopCh, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runSecrets(db, stopCh, log.New("component", "secrets"))
	}()
	return func() {
		close(stopCh)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}, nil
}

// runSecrets keeps the process in the list of the controllers and rewrites the stored secrets
// when that is wanted, until stop. Each process of the controller runs it, one does the work.
func runSecrets(db *postgres.DB, stop <-chan struct{}, log log15.Logger) {
	s, r := secretsOf(db), NewSecretsRepo(db)
	defer s.leave()
	tick := time.NewTicker(secretsReportInterval)
	defer tick.Stop()
	for {
		if err := s.report(); err != nil {
			log.Error("cannot report the secrets keys of this controller", "err", err)
		}
		if err := db.Exec("DELETE FROM secrets_controllers WHERE seen_at < now() - interval '10 minutes'"); err != nil {
			log.Error("cannot forget the controllers that are gone", "err", err)
		}
		for next := time.Now().Add(secretsReportInterval); time.Now().Before(next); {
			more, err := r.RewriteBatch(secretsRewriteBatch)
			if err != nil && err != errRewriteBusy {
				log.Error("cannot rewrite the stored secrets, trying again", "err", err)
				break
			}
			if !more && err == nil {
				break
			}
			select {
			case <-stop:
				return
			case <-time.After(secretsRewritePause):
			}
		}
		select {
		case <-stop:
			return
		case <-tick.C:
		case <-s.wake:
		}
	}
}
