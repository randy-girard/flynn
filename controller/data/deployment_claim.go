package data

import (
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// DeploymentClaimTimeout is how old the claim of a worker that still runs can get.
const DeploymentClaimTimeout = 30 * time.Second

// ClaimDeployment makes worker the one that runs the deployment (EDGE-78). It returns false when
// the deployment is finished, or when the claim of another worker was refreshed in the last
// staleAfter. The time is that of the database. again says that another worker had it before.
func ClaimDeployment(db *postgres.DB, deploymentID, worker string, staleAfter time.Duration) (ok, again bool, err error) {
	err = db.QueryRow("deployment_claim", deploymentID, worker, staleAfter.Seconds()).Scan(&again)
	if err == pgx.ErrNoRows {
		return false, false, nil
	}
	return err == nil, again, err
}

// SetDeploymentCounts changes the processes and the tags that the deployment moves, and that its
// rollback starts again. It returns false when worker does not have the claim.
func SetDeploymentCounts(db *postgres.DB, d *ct.Deployment, worker string) (bool, error) {
	return updatedRow(db.QueryRow("deployment_set_counts", d.ID, worker, d.Processes, d.Tags))
}

// KeepDeploymentClaim refreshes the claim. It returns false when worker does not have it.
func KeepDeploymentClaim(db *postgres.DB, deploymentID, worker string) (bool, error) {
	return updatedRow(db.QueryRow("deployment_keep_claim", deploymentID, worker))
}

// ReleaseDeploymentClaim gives the claim back, if worker has it. claimed_at stays, so the next
// worker knows that it is not the first one.
func ReleaseDeploymentClaim(db *postgres.DB, deploymentID, worker string) error {
	return db.Exec("deployment_release_claim", deploymentID, worker)
}

func updatedRow(row postgres.Scanner) (bool, error) {
	var id string
	err := row.Scan(&id)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}
