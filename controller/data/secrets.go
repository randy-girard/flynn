package data

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// This file is the one place that reads and writes the stored secrets (CORE-69): the
// columns below. Each value is clear or sealed (pkg/secretbox), both can be read, and
// secrets_state says how to write one. SecretsRepo changes that and rewrites the rows.
//
// A value that cannot be decrypted is a SecretError. It is never an empty value.

type secretColumn struct{ table, column string }

var (
	secretReleaseEnv      = secretColumn{"releases", "env"}
	secretResourceEnv     = secretColumn{"resources", "env"}
	secretBuildEnv        = secretColumn{"build_specs", "env"}
	secretCertificateKey  = secretColumn{"certificates", "key"}
	secretManagedKey      = secretColumn{"managed_certificates", "key"}
	secretACMEAccountKey  = secretColumn{"acme_config", "account_key"}
	secretGitHubKey       = secretColumn{"github_app_config", "private_key"}
	secretGitHubWebhook   = secretColumn{"github_app_config", "webhook_secret"}
	secretGitHubClient    = secretColumn{"github_app_config", "client_secret"}
	secretMigrationOldTLS = secretColumn{"domain_migrations", "old_tls_cert"}
	secretMigrationTLS    = secretColumn{"domain_migrations", "tls_cert"}
	secretSinkConfig      = secretColumn{"sinks", "config"}
	secretEventData       = secretColumn{"events", "data"}
)

// configRow is the id of the only row of acme_config and github_app_config.
const configRow = "1"

// secretEventTypes are the events with a release, a resource, a route, a certificate, a
// sink or a domain migration in their data. The trigger of migration 122 has the same list.
var secretEventTypes = map[ct.EventType]bool{
	ct.EventTypeAppDeletion:         true,
	ct.EventTypeAppRelease:          true,
	ct.EventTypeDomainMigration:     true,
	ct.EventTypeManagedCertificate:  true,
	ct.EventTypeRelease:             true,
	ct.EventTypeResource:            true,
	ct.EventTypeResourceAppDeletion: true,
	ct.EventTypeResourceDeletion:    true,
	ct.EventTypeRoute:               true,
	ct.EventTypeRouteDeletion:       true,
	ct.EventTypeSink:                true,
	ct.EventTypeSinkDeletion:        true,
}

// SecretError is a stored secret that cannot be read or written. It names the row and the
// key and has no secret. Damaged says that this one value is the reason, so that the values of
// other rows can be read, and this one never can.
type SecretError struct {
	Err     error
	Damaged bool
}

func (e *SecretError) Error() string { return "stored secret: " + e.Err.Error() }
func (e *SecretError) Unwrap() error { return e.Err }

// Secrets are the data keys of one database. A nil *Secrets has none: it reads clear
// values, and writes them while nothing is sealed.
type Secrets struct {
	db       *postgres.DB
	master   secretbox.Wrapper
	instance string
	name     string

	// wake starts the next round of runSecrets at once.
	wake chan struct{}

	mtx  sync.Mutex
	keys map[string]*secretbox.DataKey
}

// UseSecrets gives the master keys to db. name is how the process is called in the status.
// It fails when the database has sealed values that these keys do not open.
func UseSecrets(db *postgres.DB, master secretbox.Wrapper, name string) (*Secrets, error) {
	s := &Secrets{db: db, master: master, instance: random.UUID(), name: name, wake: make(chan struct{}, 1), keys: map[string]*secretbox.DataKey{}}
	// First this: a change of the master key that does not see this process is over before
	// the keys are read (see SecretsRepo.change).
	if err := s.report(); err != nil {
		return nil, err
	}
	if err := s.load(db.Query); err != nil {
		s.leave()
		return nil, err
	}
	db.Value = s
	return s, nil
}

// report says that this process runs, and which master keys it has.
func (s *Secrets) report() error {
	ids, err := s.master.MasterKeyIDs()
	var problem string
	if err != nil {
		problem = err.Error()
	}
	if ids == nil {
		ids = []string{}
	}
	return s.db.Exec(`INSERT INTO secrets_controllers (instance, name, master_key_ids, error) VALUES ($1, $2, $3::text[], $4)
		ON CONFLICT (instance) DO UPDATE SET master_key_ids = excluded.master_key_ids, error = excluded.error, seen_at = now()`,
		s.instance, s.name, ids, problem)
}

// leave says that this process ends, so no change of a key waits for it.
func (s *Secrets) leave() error {
	return s.db.Exec("DELETE FROM secrets_controllers WHERE instance = $1", s.instance)
}

// secretsOf is the Secrets of a database or of a transaction.
func secretsOf(q interface{}) *Secrets {
	switch q := q.(type) {
	case *postgres.DB:
		if q != nil {
			s, _ := q.Value.(*Secrets)
			return s
		}
	case *postgres.DBTx:
		return secretsOf(q.DB())
	}
	return nil
}

type storedDataKey struct{ id, masterID, wrapped string }

func scanDataKey(rows *pgx.Rows) (k storedDataKey, err error) {
	return k, rows.Scan(&k.id, &k.masterID, &k.wrapped)
}

const dataKeysQuery = `SELECT key_id, master_key_id, wrapped FROM secrets_data_keys WHERE retired_at IS NULL`

// load reads the data keys that values can need. query must not wait for a connection that
// the caller has.
func (s *Secrets) load(query func(string, ...interface{}) (*pgx.Rows, error)) error {
	rows, err := query(dataKeysQuery)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := s.loadRow(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Secrets) loadRow(rows *pgx.Rows) error {
	k, err := scanDataKey(rows)
	if err != nil {
		return err
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.keys[k.id] != nil {
		return nil
	}
	key, err := secretbox.UnwrapDataKey(s.master, k.id, k.masterID, k.wrapped)
	if err != nil {
		return &SecretError{Err: err}
	}
	s.keys[k.id] = key
	return nil
}

func (s *Secrets) cached(id string) *secretbox.DataKey {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.keys[id]
}

var errNoSecretsKey = errors.New("this process has no secrets key, and the secrets in the database are encrypted")

// key is the data key to open a value with. Another controller can have made it since the
// last load. The caller may be reading rows, so this takes no connection of the pool.
func (s *Secrets) key(id string) (*secretbox.DataKey, error) {
	if s == nil {
		return nil, errNoSecretsKey
	}
	if k := s.cached(id); k != nil {
		return k, nil
	}
	err := s.db.QueryOutsidePool(`SELECT key_id, master_key_id, wrapped FROM secrets_data_keys`, func(rows *pgx.Rows) error {
		k, err := scanDataKey(rows)
		if err != nil || k.id != id {
			return err
		}
		key, err := secretbox.UnwrapDataKey(s.master, k.id, k.masterID, k.wrapped)
		if err != nil {
			return err
		}
		s.mtx.Lock()
		defer s.mtx.Unlock()
		s.keys[k.id] = key
		return nil
	})
	if err != nil {
		return nil, err
	}
	if k := s.cached(id); k != nil {
		return k, nil
	}
	return nil, noDataKeyError(id)
}

type noDataKeyError string

func (e noDataKeyError) Error() string {
	return fmt.Sprintf("the data key %s is not in the database", string(e))
}

func place(col secretColumn, row string) secretbox.Place {
	// Postgres takes a UUID in several forms, and gives it back in one.
	row = strings.NewReplacer("-", "", "{", "", "}", "").Replace(strings.ToLower(row))
	return secretbox.Place{Table: col.table, Column: col.column, Row: row}
}

func (s *Secrets) unseal(col secretColumn, row, sealed string) ([]byte, error) {
	id, err := secretbox.KeyID(sealed)
	if err != nil {
		return nil, &SecretError{Err: fmt.Errorf("cannot decrypt %s: %w", place(col, row), err), Damaged: err != secretbox.ErrNewerFormat}
	}
	key, err := s.key(id)
	if err != nil {
		var gone noDataKeyError
		return nil, &SecretError{Err: fmt.Errorf("cannot decrypt %s: %w", place(col, row), err), Damaged: errors.As(err, &gone)}
	}
	clear, err := key.Open(place(col, row), sealed)
	if err != nil {
		return nil, &SecretError{Err: err, Damaged: true}
	}
	return clear, nil
}

// openText is the clear text of a text column.
func (s *Secrets) openText(col secretColumn, row, stored string) (string, error) {
	if !secretbox.IsSealed(stored) {
		return stored, nil
	}
	clear, err := s.unseal(col, row, stored)
	return string(clear), err
}

// openRaw is the clear JSON of a JSON column, nil for NULL.
func (s *Secrets) openRaw(col secretColumn, row string, stored []byte) ([]byte, error) {
	if !isSealedJSON(stored) {
		return stored, nil
	}
	var sealed string
	if err := json.Unmarshal(stored, &sealed); err != nil {
		return nil, &SecretError{Err: fmt.Errorf("cannot decrypt %s: the value is not complete", place(col, row)), Damaged: true}
	}
	return s.unseal(col, row, sealed)
}

// isSealedJSON: a secret of a JSON column is an object or null, so a string is a sealed one.
func isSealedJSON(stored []byte) bool { return bytes.HasPrefix(bytes.TrimSpace(stored), []byte{'"'}) }

// openJSON decodes the clear JSON of a JSON column into v, which stays as it is for NULL.
func (s *Secrets) openJSON(col secretColumn, row string, stored []byte, v interface{}) error {
	clear, err := s.openRaw(col, row, stored)
	if err != nil || clear == nil {
		return err
	}
	if err := json.Unmarshal(clear, v); err != nil {
		// The text of err can have a part of the value.
		return &SecretError{Err: fmt.Errorf("cannot read %s: the value has the wrong form", place(col, row)), Damaged: true}
	}
	return nil
}

// secretReader opens the secrets of the rows of a query: *Secrets, or *marker.
type secretReader interface {
	openText(col secretColumn, row, stored string) (string, error)
	openJSON(col secretColumn, row string, stored []byte, v interface{}) error
	// unreadable is why the last row cannot be read, empty when it can.
	unreadable() string
}

func (s *Secrets) unreadable() string { return "" }

// marker is for a list whose reader keeps what it has of a row that cannot be read (CORE-112).
// A damaged value stays empty and is no error, so whoever uses a marker must put unreadable in
// the row. All other errors are the ones of *Secrets.
type marker struct {
	*Secrets
	reason string
}

// newSecretReader is a marker when mark is set.
func newSecretReader(q interface{}, mark bool) secretReader {
	if mark {
		return &marker{Secrets: secretsOf(q)}
	}
	return secretsOf(q)
}

func (m *marker) note(err error) error {
	var secret *SecretError
	if errors.As(err, &secret) && secret.Damaged {
		m.reason = secret.Error()
		return nil
	}
	return err
}

func (m *marker) openText(col secretColumn, row, stored string) (string, error) {
	text, err := m.Secrets.openText(col, row, stored)
	return text, m.note(err)
}

func (m *marker) openJSON(col secretColumn, row string, stored []byte, v interface{}) error {
	return m.note(m.Secrets.openJSON(col, row, stored, v))
}

func (m *marker) unreadable() string {
	reason := m.reason
	m.reason = ""
	return reason
}

// sealer writes the secrets of one transaction.
type sealer struct{ key *secretbox.DataKey }

// newSealer asks how to write a secret. That holds until tx ends: a change of the key waits
// for tx. So tx must be the transaction that writes.
func newSealer(tx *postgres.DBTx) (*sealer, error) {
	var id *string
	if err := tx.QueryRow("secrets_write_key").Scan(&id); err != nil {
		return nil, err
	}
	if id == nil {
		return &sealer{}, nil
	}
	s := secretsOf(tx)
	if s == nil {
		return nil, &SecretError{Err: errNoSecretsKey}
	}
	if s.cached(*id) == nil {
		if err := s.load(tx.Query); err != nil {
			return nil, err
		}
	}
	key := s.cached(*id)
	if key == nil {
		return nil, &SecretError{Err: fmt.Errorf("the data key %s is not in the database", *id)}
	}
	return &sealer{key: key}, nil
}

// sealed is false while secrets are written in clear text.
func (w *sealer) sealed() bool { return w.key != nil }

// json is v as the argument for a JSON column.
func (w *sealer) json(col secretColumn, row string, v interface{}) (interface{}, error) {
	if !w.sealed() {
		return v, nil
	}
	clear, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return w.raw(col, row, clear)
}

// raw is clear, which is JSON, as the argument for a JSON column.
func (w *sealer) raw(col secretColumn, row string, clear []byte) (interface{}, error) {
	if !w.sealed() {
		return string(clear), nil
	}
	if hasJSONNul(clear) {
		return nil, errSecretNul(col) // as Postgres does for a clear one
	}
	sealed, err := w.key.Seal(place(col, row), clear)
	if err != nil {
		return nil, err
	}
	return `"` + sealed + `"`, nil
}

// sealOne is newSealer and json for a transaction that writes one secret.
func sealOne(tx *postgres.DBTx, col secretColumn, row string, v interface{}) (interface{}, error) {
	w, err := newSealer(tx)
	if err != nil {
		return nil, err
	}
	return w.json(col, row, v)
}

// text is v as the argument for a text column. An empty text is no secret.
func (w *sealer) text(col secretColumn, row, v string) (string, error) {
	if secretbox.IsSealed(v) {
		return "", ct.ValidationError{Field: col.column, Message: fmt.Sprintf("may not start with %q", secretbox.Prefix)}
	}
	if v == "" || !w.sealed() {
		return v, nil
	}
	if strings.ContainsRune(v, 0) {
		return "", errSecretNul(col)
	}
	return w.key.Seal(place(col, row), []byte(v))
}

func errSecretNul(col secretColumn) error {
	return ct.ValidationError{Field: col.column, Message: "may not have a NUL character"}
}

// hasJSONNul finds the escape of a NUL character, which jsonb does not take.
func hasJSONNul(b []byte) bool {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == '\\' {
			if bytes.HasPrefix(b[i:], []byte(`\u0000`)) {
				return true
			}
			i++
		}
	}
	return false
}
