package data

import (
	"errors"
	"fmt"
	"os"
	"slices"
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
// secret now.
var secretsChangeWait = 30 * time.Second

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
		return &SecretError{errNoSecretsKey}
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
			return &SecretError{err}
		}
		wrapped, err := key.Wrap(s.master, masterID)
		if err != nil {
			return &SecretError{err}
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
		return &SecretError{err}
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
		return nil, &SecretError{errNoSecretsKey}
	}
	key, err := secretbox.NewFileKey(s.master, masterID)
	if err != nil {
		return nil, &SecretError{err}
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
func (t *secretTable) count(q rowQueryer, keyID string) (*ct.SecretsTable, error) {
	var all, clear, wrong []string
	for _, c := range t.columns {
		all = append(all, "count("+t.text(c)+")")
		clear = append(clear, "count(*) FILTER (WHERE left("+t.text(c)+", 10) <> '"+secretbox.Prefix+"')")
		wrong = append(wrong, "count(*) FILTER (WHERE "+wrongForm(t.text(c), keyID)+")")
	}
	out := &ct.SecretsTable{Table: t.name}
	err := q.QueryRow(fmt.Sprintf("SELECT (%s)::int, (%s)::int, (%s)::int FROM %s%s",
		strings.Join(all, " + "), strings.Join(clear, " + "), strings.Join(wrong, " + "), t.name, t.where())).Scan(&out.Values, &out.Clear, &out.Remaining)
	return out, err
}

// Status reads how the secrets are stored. It needs no key.
func (r *SecretsRepo) Status() (*ct.SecretsStatus, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	st, err := selectSecretsState(tx)
	if err != nil {
		return nil, err
	}
	out := &ct.SecretsStatus{MasterKeyID: st.masterID, DataKeyID: st.keyID, KeySaved: st.keyID != "" && st.savedID == st.masterID}
	var keys int
	if err := tx.QueryRow("SELECT count(*)::int FROM secrets_data_keys WHERE retired_at IS NULL").Scan(&keys); err != nil {
		return nil, err
	}
	var clear int
	for _, t := range secretTables {
		row, err := t.count(tx, st.keyID)
		if err != nil {
			return nil, err
		}
		clear += row.Clear
		err = tx.QueryRow("SELECT failed, error FROM secrets_rewrites WHERE table_name = $1", t.name).Scan(&row.Failed, &row.Error)
		if err != nil && err != pgx.ErrNoRows {
			return nil, err
		}
		out.Tables = append(out.Tables, row)
	}
	switch {
	case st.keyID == "" && keys == 0:
		out.State = ct.SecretsOff
	case st.keyID == "":
		out.State = ct.SecretsDisabling
	case clear > 0:
		out.State = ct.SecretsEnabling
	case keys > 1:
		out.State = ct.SecretsRotating
	default:
		out.State = ct.SecretsOn
	}
	if out.Controllers, err = listControllers(tx); err != nil {
		return nil, err
	}
	out.OldControllers, err = oldSessions(tx)
	return out, err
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
		return false, r.finish(tx)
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

// finish ends a rewrite, whose rows in secrets_rewrites are all done: it looks at every value,
// and then retires the data keys that none of them needs.
func (r *SecretsRepo) finish(tx *postgres.DBTx) error {
	var tables, failed int
	if err := tx.QueryRow("SELECT count(*)::int, count(*) FILTER (WHERE failed > 0)::int FROM secrets_rewrites").Scan(&tables, &failed); err != nil {
		return err
	}
	if tables == 0 || failed > 0 {
		return nil
	}
	st, err := selectSecretsState(tx)
	if err != nil {
		return err
	}
	for _, t := range secretTables {
		n, err := t.count(tx, st.keyID)
		if err != nil {
			return err
		}
		if n.Remaining > 0 {
			if err := tx.Exec("UPDATE secrets_rewrites SET failed = $2, error = 'values were left in the old form: start again' WHERE table_name = $1", t.name, n.Remaining); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	if err := tx.Exec("UPDATE secrets_data_keys SET retired_at = now() WHERE retired_at IS NULL AND key_id <> $1", st.keyID); err != nil {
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
