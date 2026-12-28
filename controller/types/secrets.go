package types

import (
	"time"

	"github.com/randy-girard/flynn/pkg/secretbox"
)

// The states of the stored secrets (CORE-69).
const (
	SecretsOff       = "off"       // clear text
	SecretsEnabling  = "enabling"  // new values are encrypted, the stored ones follow
	SecretsOn        = "on"        // everything is encrypted
	SecretsRotating  = "rotating"  // as on, and the stored values get a new data key
	SecretsDisabling = "disabling" // new values are in clear text, the stored ones follow
)

// SecretsStatus is how the controller stores the secrets of its database. It has no key.
type SecretsStatus struct {
	State string `json:"state"`
	// MasterKeyID and DataKeyID are what new values are encrypted with.
	MasterKeyID string `json:"master_key_id,omitempty"`
	DataKeyID   string `json:"data_key_id,omitempty"`
	// KeySaved: an admin has saved the master key outside of the cluster.
	KeySaved    bool                 `json:"key_saved"`
	Tables      []*SecretsTable      `json:"tables"`
	Controllers []*SecretsController `json:"controllers"`
	// OldControllers are the connections of controllers that cannot read an encrypted value.
	OldControllers int `json:"old_controllers"`
}

// SecretsTable is the progress of the values of one table.
type SecretsTable struct {
	Table string `json:"table"`
	// Values are the stored secrets, Clear those in clear text, and Remaining those that do
	// not have the wanted form yet.
	Values    int `json:"values"`
	Clear     int `json:"clear"`
	Remaining int `json:"remaining"`
	// Failed could not be decrypted. They stay as they are.
	Failed int    `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
}

// SecretsController is a running process of the controller.
type SecretsController struct {
	Name         string    `json:"name"`
	MasterKeyIDs []string  `json:"master_key_ids"`
	Error        string    `json:"error,omitempty"`
	SeenAt       time.Time `json:"seen_at"`
}

// SecretsKeyRequest names a master key.
type SecretsKeyRequest struct {
	MasterKeyID string `json:"master_key_id"`
	// Data also makes a new data key, and encrypts every value again.
	Data bool `json:"data,omitempty"`
}

// SecretsBackupKey is what a cluster backup is encrypted with. File is nil while the stored
// secrets are in clear text: the backup is too.
type SecretsBackupKey struct {
	// MasterKeyID is the secrets key that opens the backup, also its database.
	MasterKeyID string             `json:"master_key_id,omitempty"`
	KeySaved    bool               `json:"key_saved"`
	File        *secretbox.FileKey `json:"file,omitempty"`
}
