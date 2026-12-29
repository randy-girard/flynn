package data

import (
	"encoding/json"

	ct "github.com/randy-girard/flynn/controller/types"
)

// MaxDeployTimeoutAboveQuota is the longest deploy_timeout, in seconds, with which a deployment may
// go above the quota of the account. A deployment waits that long for each of its steps, so without
// a limit an app could run both of its releases for good.
const MaxDeployTimeoutAboveQuota = 3600

// OpenDeployment is a deployment that moves an app from one release to another now.
type OpenDeployment struct {
	AppID      string
	OldRelease string
	NewRelease string
	Processes  map[string]int // what the app had when it began
	Tags       map[string]map[string]string
	OldTypes   map[string]ct.ProcessType
	NewTypes   map[string]ct.ProcessType
}

// OpenDeployments lists the deployments of the account that run and may go above its quota.
func (r *TenancyRepo) OpenDeployments(account string) ([]OpenDeployment, error) {
	if r == nil || r.db == nil || account == "" {
		return nil, nil
	}
	rows, err := r.db.Query(`
		SELECT d.app_id::text, d.old_release_id::text, d.new_release_id::text, d.processes, d.tags, o.processes, n.processes
		FROM deployments d
		JOIN apps a ON a.app_id = d.app_id
		JOIN releases o ON o.release_id = d.old_release_id
		JOIN releases n ON n.release_id = d.new_release_id
		WHERE a.owner_account = $1 AND d.finished_at IS NULL AND d.started_at IS NOT NULL
		  AND d.deploy_timeout <= $2`, account, MaxDeployTimeoutAboveQuota)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenDeployment
	for rows.Next() {
		var d OpenDeployment
		var processes, tags, oldTypes, newTypes []byte
		if err := rows.Scan(&d.AppID, &d.OldRelease, &d.NewRelease, &processes, &tags, &oldTypes, &newTypes); err != nil {
			return nil, err
		}
		for _, f := range []struct {
			raw []byte
			to  interface{}
		}{{processes, &d.Processes}, {tags, &d.Tags}, {oldTypes, &d.OldTypes}, {newTypes, &d.NewTypes}} {
			if len(f.raw) == 0 {
				continue
			}
			if err := json.Unmarshal(f.raw, f.to); err != nil {
				return nil, err
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Unfinished lists the deployments of the app that run or wait, the last one first.
func (r *DeploymentRepo) Unfinished(appID string) ([]*ct.Deployment, error) {
	rows, err := r.db.Query("deployment_list_unfinished", appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ct.Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
