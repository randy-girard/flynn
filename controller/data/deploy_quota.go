package data

import (
	"encoding/json"

	ct "github.com/randy-girard/flynn/controller/types"
)

// MaxDeployTimeoutAboveQuota is the longest deploy_timeout, in seconds, with which a deployment may
// go above the quota of the account. A deployment waits that long for each of its steps, and for its
// release command, so without a limit one that hangs would run both releases for good.
const MaxDeployTimeoutAboveQuota = 3600

// OpenDeployment is a deployment that moves an app from one release to another now.
type OpenDeployment struct {
	ID         string
	AppID      string
	OldRelease string
	NewRelease string
	Processes  map[string]int // what the app had when it began
	Tags       map[string]map[string]string
	OldTypes   map[string]ct.ProcessType
	NewTypes   map[string]ct.ProcessType
	// CommandMB is the memory of its release command while that runs with ct.JobMetaAboveQuota.
	CommandMB int64
}

// OpenDeployments lists the deployments of the account that run and may go above its quota, the first
// that started first. Two
// strategies may not: discoverd-meta does not take its new processes away when it fails, and sirenia
// keeps them when they have the data.
func (r *TenancyRepo) OpenDeployments(account string) ([]OpenDeployment, error) {
	if r == nil || r.db == nil || account == "" {
		return nil, nil
	}
	rows, err := r.db.Query(`
		SELECT d.deployment_id::text, d.app_id::text, d.old_release_id::text, d.new_release_id::text, d.processes, d.tags, o.processes, n.processes,
		  COALESCE((SELECT max((j.meta ->> $3)::bigint) FROM job_cache j WHERE j.app_id = d.app_id
		    AND j.state IN ('pending', 'starting', 'up', 'stopping') AND j.meta ->> $4 = d.deployment_id::text
		    AND (j.meta ->> $3) ~ '^[0-9]{1,12}$'), 0)
		FROM deployments d
		JOIN apps a ON a.app_id = d.app_id
		JOIN releases o ON o.release_id = d.old_release_id
		JOIN releases n ON n.release_id = d.new_release_id
		WHERE a.owner_account = $1 AND a.deleted_at IS NULL AND d.finished_at IS NULL AND d.started_at IS NOT NULL
		  AND d.deploy_timeout <= $2 AND d.strategy NOT IN ('sirenia', 'discoverd-meta')
		ORDER BY d.started_at, d.deployment_id`,
		account, MaxDeployTimeoutAboveQuota, ct.JobMetaOneOffMemoryMB, ct.JobMetaAboveQuota)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenDeployment
	for rows.Next() {
		var d OpenDeployment
		var processes, tags, oldTypes, newTypes []byte
		if err := rows.Scan(&d.ID, &d.AppID, &d.OldRelease, &d.NewRelease, &processes, &tags, &oldTypes, &newTypes, &d.CommandMB); err != nil {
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
