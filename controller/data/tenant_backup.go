package data

import (
	"errors"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// ErrTenantBackupLock is returned when a heartbeat or finish does not match
// the running attempt. The caller lost the lock.
var ErrTenantBackupLock = errors.New("tenant backup lock lost")

// TenantBackupRepo stores dump status. Object bytes stay in the blobstore.
type TenantBackupRepo struct {
	db *postgres.DB
}

func NewTenantBackupRepo(db *postgres.DB) *TenantBackupRepo {
	return &TenantBackupRepo{db: db}
}

const tenantBackupCols = `resource_id::text, attempt_state, attempt_started_at, attempt_finished_at, attempt_error, attempt_timestamp, heartbeat_at, last_success_at, last_success_timestamp, updated_at, restore_heartbeat_at, owners`

func scanTenantBackup(s postgres.Scanner) (*ct.TenantBackup, error) {
	b := &ct.TenantBackup{}
	return scanTenantBackupInto(s, b)
}

// scanTenantBackupInto scans tenantBackupCols and then more.
func scanTenantBackupInto(s postgres.Scanner, b *ct.TenantBackup, more ...interface{}) (*ct.TenantBackup, error) {
	err := s.Scan(append([]interface{}{
		&b.ResourceID, &b.AttemptState, &b.AttemptStartedAt, &b.AttemptFinishedAt,
		&b.AttemptError, &b.AttemptTimestamp, &b.HeartbeatAt, &b.LastSuccessAt,
		&b.LastSuccessTimestamp, &b.UpdatedAt, &b.RestoreHeartbeatAt, &b.Owners,
	}, more...)...)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

func mapBackupWriteErr(err error) error {
	if err == nil {
		return nil
	}
	if postgres.IsPostgresCode(err, postgres.ForeignKeyViolation) {
		return ErrNotFound
	}
	return err
}

// Begin takes the running lock unless a heartbeat newer than 2 minutes
// or a restore already holds it. The 2 minutes are server now(), not the caller's clock.
// A timestamp that is catalogued already is refused in the same way: it is
// part of the object keys.
// owner is the account in those keys. nil (an older plugin) is the one the
// resource has now.
func (r *TenantBackupRepo) Begin(resourceID, timestamp string, owner *string) (*ct.TenantBackup, bool, error) {
	row := r.db.QueryRow(`
		INSERT INTO tenant_backup_status (
			resource_id, attempt_state, attempt_started_at, attempt_finished_at,
			attempt_error, attempt_timestamp, heartbeat_at, updated_at, owners
		) VALUES ($1, 'running', now(), NULL, '', $2, now(), now(),
			ARRAY[COALESCE($3::text, (SELECT owner_account FROM resources WHERE resource_id = $1), '')])
		ON CONFLICT (resource_id) DO UPDATE SET
			attempt_state = 'running',
			attempt_started_at = now(),
			attempt_finished_at = NULL,
			attempt_error = '',
			attempt_timestamp = EXCLUDED.attempt_timestamp,
			heartbeat_at = now(),
			restore_token = '',
			restore_heartbeat_at = NULL,
			updated_at = now(),
			owners = CASE WHEN tenant_backup_status.owners @> EXCLUDED.owners THEN tenant_backup_status.owners
				ELSE tenant_backup_status.owners || EXCLUDED.owners END
		WHERE `+tenantBackupIdle+`
			AND NOT EXISTS (SELECT 1 FROM tenant_backup_dumps d WHERE d.resource_id = $1 AND d.dump_timestamp = $2)
		RETURNING `+tenantBackupCols,
		resourceID, timestamp, owner,
	)
	st, err := scanTenantBackup(row)
	if err == ErrNotFound {
		cur, getErr := r.Get(resourceID)
		if getErr != nil {
			return nil, false, mapBackupWriteErr(getErr)
		}
		return cur, false, nil
	}
	if err != nil {
		return nil, false, mapBackupWriteErr(err)
	}
	return st, true, nil
}

// tenantBackupIdle is a status row that no fresh backup or restore holds.
const tenantBackupIdle = `(tenant_backup_status.attempt_state IS DISTINCT FROM 'running'
			OR tenant_backup_status.heartbeat_at IS NULL
			OR tenant_backup_status.heartbeat_at < now() - interval '2 minutes')
			AND ` + tenantBackupNoRestore

// tenantBackupNoRestore is a status row that no fresh restore holds. Begin
// checks it, but not that of a controller from before the restore lock, so
// Heartbeat and Finish check it too.
const tenantBackupNoRestore = `(tenant_backup_status.restore_heartbeat_at IS NULL
			OR tenant_backup_status.restore_heartbeat_at < now() - interval '2 minutes')`

// BeginRestore takes the restore lock for token unless a backup or another
// restore holds the resource. The record of the last attempt stays as it is,
// except that a backup whose heartbeat stopped has failed: it must not finish
// with what it read during the restore.
// A resource that was never backed up gets a row without an attempt: its first
// backup must wait too when it shares an instance with the restored one.
func (r *TenantBackupRepo) BeginRestore(resourceID, token string) (bool, error) {
	var id string
	err := r.db.QueryRow(`
		INSERT INTO tenant_backup_status (resource_id, attempt_state, restore_token, restore_heartbeat_at)
		VALUES ($1, '', $2, now())
		ON CONFLICT (resource_id) DO UPDATE SET restore_token = $2, restore_heartbeat_at = now(),
			attempt_error = CASE WHEN tenant_backup_status.attempt_state = 'running' THEN 'the backup stopped answering and a restore took its place' ELSE tenant_backup_status.attempt_error END,
			attempt_finished_at = CASE WHEN tenant_backup_status.attempt_state = 'running' THEN now() ELSE tenant_backup_status.attempt_finished_at END,
			attempt_state = CASE WHEN tenant_backup_status.attempt_state = 'running' THEN 'failed' ELSE tenant_backup_status.attempt_state END
		WHERE `+tenantBackupIdle+`
		RETURNING resource_id::text`, resourceID, token).Scan(&id)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return err == nil, mapBackupWriteErr(err)
}

// HeartbeatRestore refreshes the restore lock token holds.
func (r *TenantBackupRepo) HeartbeatRestore(resourceID, token string) error {
	var id string
	err := r.db.QueryRow(`
		UPDATE tenant_backup_status SET restore_heartbeat_at = now()
		WHERE resource_id = $1 AND restore_token = $2
		RETURNING resource_id::text`, resourceID, token).Scan(&id)
	if err == pgx.ErrNoRows {
		return ErrTenantBackupLock
	}
	return err
}

// EndRestore releases the restore lock if token still holds it.
func (r *TenantBackupRepo) EndRestore(resourceID, token string) error {
	return r.db.Exec(`
		UPDATE tenant_backup_status SET restore_token = '', restore_heartbeat_at = NULL
		WHERE resource_id = $1 AND restore_token = $2`, resourceID, token)
}

// Heartbeat refreshes the lock for the running timestamp.
func (r *TenantBackupRepo) Heartbeat(resourceID, timestamp string) (*ct.TenantBackup, error) {
	row := r.db.QueryRow(`
		UPDATE tenant_backup_status
		SET heartbeat_at = now(), updated_at = now()
		WHERE resource_id = $1 AND attempt_state = 'running' AND attempt_timestamp = $2 AND `+tenantBackupNoRestore+`
		RETURNING `+tenantBackupCols,
		resourceID, timestamp,
	)
	st, err := scanTenantBackup(row)
	if err == ErrNotFound {
		return nil, ErrTenantBackupLock
	}
	return st, err
}

// Finish closes the running attempt. Success inserts the catalog rows in the
// same transaction and sets last_success. Failure leaves last_success as it was.
// owner is the account in the keys of the objects; nil (an older plugin) is
// the one the resource has now.
func (r *TenantBackupRepo) Finish(resourceID, timestamp, state, errMsg string, databases, notes []string, owner *string) (*ct.TenantBackup, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var row postgres.Scanner
	if state == "succeeded" {
		row = tx.QueryRow(`
			UPDATE tenant_backup_status SET
				attempt_state = 'succeeded',
				attempt_finished_at = now(),
				attempt_error = '',
				heartbeat_at = now(),
				last_success_at = now(),
				last_success_timestamp = $2,
				updated_at = now()
			WHERE resource_id = $1 AND attempt_state = 'running' AND attempt_timestamp = $2 AND `+tenantBackupNoRestore+`
			RETURNING `+tenantBackupCols,
			resourceID, timestamp,
		)
	} else {
		row = tx.QueryRow(`
			UPDATE tenant_backup_status SET
				attempt_state = 'failed',
				attempt_finished_at = now(),
				attempt_error = $3,
				heartbeat_at = now(),
				updated_at = now()
			WHERE resource_id = $1 AND attempt_state = 'running' AND attempt_timestamp = $2
			RETURNING `+tenantBackupCols,
			resourceID, timestamp, errMsg,
		)
	}
	st, err := scanTenantBackup(row)
	if err == ErrNotFound {
		return nil, ErrTenantBackupLock
	}
	if err != nil {
		return nil, err
	}
	if state == "succeeded" {
		if err := tx.Exec(`DELETE FROM tenant_backup_dumps WHERE resource_id = $1 AND dump_timestamp = $2`, resourceID, timestamp); err != nil {
			return nil, err
		}
		for _, db := range databases {
			if err := tx.Exec(`
				INSERT INTO tenant_backup_dumps (resource_id, dump_timestamp, database_name, owner_account, notes)
				SELECT resource_id, $2::text, $3::text, COALESCE($4::text, owner_account, ''), $5::text[] FROM resources WHERE resource_id = $1`, resourceID, timestamp, db, owner, notes); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return st, nil
}

// Fail records a refusal when no fresh running attempt holds the lock.
// A fresh running row is left alone. last_success is not cleared.
func (r *TenantBackupRepo) Fail(resourceID, errMsg string) error {
	var id string
	err := r.db.QueryRow(`
		INSERT INTO tenant_backup_status (
			resource_id, attempt_state, attempt_finished_at, attempt_error,
			attempt_timestamp, heartbeat_at, updated_at
		) VALUES ($1, 'failed', now(), $2, '', NULL, now())
		ON CONFLICT (resource_id) DO UPDATE SET
			attempt_state = 'failed',
			attempt_finished_at = now(),
			attempt_error = EXCLUDED.attempt_error,
			attempt_timestamp = '',
			heartbeat_at = NULL,
			updated_at = now()
		WHERE tenant_backup_status.attempt_state IS DISTINCT FROM 'running'
			OR tenant_backup_status.heartbeat_at IS NULL
			OR tenant_backup_status.heartbeat_at < now() - interval '2 minutes'
		RETURNING resource_id::text`,
		resourceID, errMsg,
	).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil
	}
	return mapBackupWriteErr(err)
}

// Get returns one status row.
func (r *TenantBackupRepo) Get(resourceID string) (*ct.TenantBackup, error) {
	return scanTenantBackup(r.db.QueryRow(`SELECT `+tenantBackupCols+` FROM tenant_backup_status WHERE resource_id = $1`, resourceID))
}

// Forget drops the status row of a deleted resource. It refuses with
// ErrTenantBackupLock while the resource exists, a backup of it is
// catalogued, or a backup or restore runs: the plugin deletes the objects
// first, and the catalog is what names them.
func (r *TenantBackupRepo) Forget(resourceID string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the row first. The DELETE then sees what a Finish that held it
	// catalogued.
	var id string
	err = tx.QueryRow(`SELECT resource_id::text FROM tenant_backup_status WHERE resource_id = $1 FOR UPDATE`, resourceID).Scan(&id)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	err = tx.QueryRow(`
		DELETE FROM tenant_backup_status
		WHERE resource_id = $1 AND `+tenantBackupIdle+`
			AND EXISTS (SELECT 1 FROM resources r WHERE r.resource_id = $1 AND r.deleted_at IS NOT NULL)
			AND NOT EXISTS (SELECT 1 FROM tenant_backup_dumps d WHERE d.resource_id = $1)
		RETURNING resource_id::text`, resourceID).Scan(&id)
	if err == pgx.ErrNoRows {
		return ErrTenantBackupLock
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// List returns every status row, with the provider and owner of its resource
// and when that was deleted.
func (r *TenantBackupRepo) List() ([]*ct.TenantBackup, error) {
	rows, err := r.db.Query(`
		SELECT ` + tenantBackupCols + `, provider, owner, deleted_at
		FROM tenant_backup_status JOIN (
			SELECT r.resource_id AS id, r.deleted_at, COALESCE(r.owner_account, '') AS owner, COALESCE(p.name, '') AS provider
			FROM resources r LEFT JOIN providers p ON p.provider_id = r.provider_id
		) res ON res.id = tenant_backup_status.resource_id
		ORDER BY resource_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ct.TenantBackup
	for rows.Next() {
		st := &ct.TenantBackup{}
		if _, err := scanTenantBackupInto(rows, st, &st.Provider, &st.OwnerAccount, &st.ResourceDeletedAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ListDumps groups catalog rows for one resource, newest timestamp first.
func (r *TenantBackupRepo) ListDumps(resourceID string) ([]ct.TenantBackupDump, error) {
	rows, err := r.db.Query(`
		SELECT dump_timestamp, database_name, owner_account, notes
		FROM tenant_backup_dumps
		WHERE resource_id = $1
		ORDER BY dump_timestamp DESC, database_name`, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ct.TenantBackupDump
	for rows.Next() {
		var ts, db string
		var owner *string
		var notes []string
		if err := rows.Scan(&ts, &db, &owner, &notes); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].Timestamp == ts {
			out[n-1].Databases = append(out[n-1].Databases, db)
			continue
		}
		out = append(out, ct.TenantBackupDump{Timestamp: ts, Databases: []string{db}, Notes: notes, OwnerAccount: owner})
	}
	return out, rows.Err()
}

// DeleteDump removes one timestamp from the catalog. Blob objects are deleted
// by the plugin before this row goes away.
func (r *TenantBackupRepo) DeleteDump(resourceID, timestamp string) error {
	return r.db.Exec(`DELETE FROM tenant_backup_dumps WHERE resource_id = $1 AND dump_timestamp = $2`, resourceID, timestamp)
}

// TouchHeartbeat sets heartbeat_at. Tests use it to age a lock without waiting.
func (r *TenantBackupRepo) TouchHeartbeat(resourceID string, at time.Time) error {
	return r.db.Exec(`UPDATE tenant_backup_status SET heartbeat_at = $2 WHERE resource_id = $1`, resourceID, at)
}
