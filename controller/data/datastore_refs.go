package data

import (
	"encoding/json"

	"github.com/randy-girard/flynn/pkg/datastoreguard"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// DatastoreRefSource is the app-deletion datastore guard's view of the
// cluster, read from the controller database in one query.
type DatastoreRefSource struct {
	db *postgres.DB
}

func NewDatastoreRefSource(db *postgres.DB) *DatastoreRefSource {
	return &DatastoreRefSource{db: db}
}

// AppRefs lists every live app with its owner account, meta, current release env
// and the env of its attached resources.
func (s *DatastoreRefSource) AppRefs() ([]datastoreguard.AppRef, error) {
	rows, err := s.db.Query("datastore_guard_app_refs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	secrets := secretsOf(s.db)
	var refs []datastoreguard.AppRef
	for rows.Next() {
		var ref datastoreguard.AppRef
		var releaseID *string
		var env []byte
		var resources []struct {
			ID  string          `json:"id"`
			Env json.RawMessage `json:"env"`
		}
		if err := rows.Scan(&ref.ID, &ref.Name, &ref.OwnerAccount, &ref.Meta, &releaseID, &env, &resources); err != nil {
			return nil, err
		}
		if releaseID != nil {
			if err := secrets.openJSON(secretReleaseEnv, *releaseID, env, &ref.Env); err != nil {
				return nil, err
			}
		}
		for _, r := range resources {
			var env map[string]string
			if err := secrets.openJSON(secretResourceEnv, r.ID, r.Env, &env); err != nil {
				return nil, err
			}
			ref.ResourceEnvs = append(ref.ResourceEnvs, env)
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}
