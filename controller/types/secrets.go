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
	SecretsRotating  = "rotating"  // as enabling, and values had another data key before
	SecretsDisabling = "disabling" // new values are in clear text, the stored ones follow
)

// SecretsStatus is how the controller stores the secrets of its database. It has no key.
type SecretsStatus struct {
	State string `json:"state"`
	// MasterKeyID and DataKeyID are what new values are encrypted with.
	MasterKeyID string `json:"master_key_id,omitempty"`
	DataKeyID   string `json:"data_key_id,omitempty"`
	// SavedKeyID is the last master key that an admin has saved outside of the cluster, and
	// KeySaved is true when that is MasterKeyID.
	SavedKeyID string `json:"saved_key_id,omitempty"`
	KeySaved   bool   `json:"key_saved"`
	// KnownKeyIDs are the master keys that the database has a data key of, also of a data key
	// that no value needs now.
	KnownKeyIDs []string             `json:"known_key_ids"`
	Tables      []*SecretsTable      `json:"tables"`
	Controllers []*SecretsController `json:"controllers"`
	// Checking: the values are rewritten, and the controller looks at each of them once more.
	Checking bool `json:"checking,omitempty"`
	// OldControllers are the connections of controllers that cannot read an encrypted value.
	OldControllers int `json:"old_controllers"`
	// Unreadable are the damaged values that Flynn needs for what runs now. Only set when somebody
	// asked for it: it takes a look at each of them.
	Unreadable []*SecretsUnreadable `json:"unreadable,omitempty"`
}

// SecretsUnreadable is a stored secret that cannot be decrypted while others can.
type SecretsUnreadable struct {
	// Secret is the table and the column, and Row the id of the row.
	Secret string `json:"secret"`
	Row    string `json:"row"`
	// Name is the app of a release, an add-on or a sink, or the domain of a certificate.
	Name  string `json:"name,omitempty"`
	Error string `json:"error"`
}

// Progress is how much of the tables has the wanted form, from 0 to 1. It counts their size.
func (s *SecretsStatus) Progress() float64 {
	var done, all float64
	for _, t := range s.Tables {
		size := float64(max(t.Bytes, 1))
		all += size
		done += size * t.Progress
	}
	if all == 0 {
		return 1
	}
	return done / all
}

// SecretsTable is the state of the values of one table.
type SecretsTable struct {
	Table string `json:"table"`
	// Bytes is the size on the disk, with the indexes.
	Bytes int64 `json:"bytes"`
	// Progress is how far the rewrite is in the table, from 0 to 1. 1 when there is none.
	Progress float64 `json:"progress"`
	// Failed could not be decrypted. They stay as they are.
	Failed int    `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
	// Count is nil unless somebody asked for it: it takes a look at every value.
	Count *SecretsCount `json:"count,omitempty"`
}

// SecretsCount are the values of one table.
type SecretsCount struct {
	// Values are the stored secrets, Clear those in clear text, and Remaining those that do
	// not have the wanted form yet.
	Values    int `json:"values"`
	Clear     int `json:"clear"`
	Remaining int `json:"remaining"`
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
