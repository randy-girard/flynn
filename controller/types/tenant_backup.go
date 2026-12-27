package types

import "time"

// TenantBackup is the latest attempt for one Postgres primary. LastSuccessAt
// stays put when a later attempt fails. Dump bytes are not stored here.
type TenantBackup struct {
	ResourceID           string     `json:"resource_id"`
	AttemptState         string     `json:"attempt_state,omitempty"`
	AttemptStartedAt     *time.Time `json:"attempt_started_at,omitempty"`
	AttemptFinishedAt    *time.Time `json:"attempt_finished_at,omitempty"`
	AttemptError         string     `json:"attempt_error,omitempty"`
	AttemptTimestamp     string     `json:"attempt_timestamp,omitempty"`
	HeartbeatAt          *time.Time `json:"heartbeat_at,omitempty"`
	LastSuccessAt        *time.Time `json:"last_success_at,omitempty"`
	LastSuccessTimestamp string     `json:"last_success_timestamp,omitempty"`
	UpdatedAt            *time.Time `json:"updated_at,omitempty"`
	// RestoreHeartbeatAt is set while a restore holds the lock.
	RestoreHeartbeatAt *time.Time `json:"restore_heartbeat_at,omitempty"`
	// Owners are the accounts that backups of the resource began under. A
	// transfer does not move the objects, and an attempt that never finished
	// has no dump that tells their account.
	Owners []string `json:"owners,omitempty"`
	// Provider (its name), OwnerAccount and ResourceDeletedAt describe the
	// resource. Only the list sets them.
	Provider          string     `json:"provider,omitempty"`
	OwnerAccount      string     `json:"owner_account,omitempty"`
	ResourceDeletedAt *time.Time `json:"resource_deleted_at,omitempty"`
}

// TenantBackupDump is one timestamp this job stored, with the databases in it.
type TenantBackupDump struct {
	Timestamp string   `json:"timestamp"`
	Databases []string `json:"databases"`
	// Notes say what the backup does not have, for the app's users.
	Notes []string `json:"notes,omitempty"`
	// OwnerAccount owned the resource when the dump was stored. It is part of
	// the object keys, and a transfer does not move the objects. Nil is not
	// recorded.
	OwnerAccount *string `json:"owner_account,omitempty"`
}

// TenantBackupBegin is the result of taking the running lock.
type TenantBackupBegin struct {
	Started bool         `json:"started"`
	Status  TenantBackup `json:"status"`
}
