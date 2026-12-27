package data

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// EDGE-78: one worker runs a deployment, until it is done or gone.
func TestClaimDeployment(t *testing.T) {
	db := smallPoolDB(t, "controllertest_deploy_claim")
	app := &ct.App{Name: "e78"}
	if err := NewAppRepo(db, "", NewRouteRepo(db)).Add(app); err != nil {
		t.Fatal(err)
	}
	release, id := random.UUID(), random.UUID()
	exec := func(query string, args ...interface{}) {
		t.Helper()
		if err := db.Exec(query, args...); err != nil {
			t.Fatal(query, err)
		}
	}
	exec(`INSERT INTO releases (release_id, app_id) VALUES ($1, $2)`, release, app.ID)
	exec(`INSERT INTO deployments (deployment_id, app_id, new_release_id, type, strategy, deploy_timeout, created_at, started_at)
		VALUES ($1, $2, $3, 'code', 'all-at-once', 120, now() - interval '1 hour', now() - interval '1 hour')`, id, app.ID, release)
	claim := func(worker string, want bool) {
		t.Helper()
		if got, err := ClaimDeployment(db, id, worker, DeploymentClaimTimeout); err != nil || got != want {
			t.Errorf("claim of %s: %v %v", worker, got, err)
		}
	}
	keep := func(worker string, want bool) {
		t.Helper()
		if got, err := KeepDeploymentClaim(db, id, worker); err != nil || got != want {
			t.Errorf("%s keeps the claim: %v %v", worker, got, err)
		}
	}
	age := func(by time.Duration) {
		t.Helper()
		exec(`UPDATE deployments SET claimed_at = now() - $1::float8 * interval '1 second' WHERE deployment_id = $2`, by.Seconds(), id)
	}
	keep("one", false)
	claim("one", true)
	claim("one", true) // a retry, when the first answer was lost
	claim("two", false)
	age(DeploymentClaimTimeout - 5*time.Second)
	claim("two", false)
	age(DeploymentClaimTimeout + time.Second)
	keep("one", true) // late, but nobody else came
	claim("two", false)
	age(DeploymentClaimTimeout + time.Second)
	claim("two", true)
	keep("one", false)
	if err := ReleaseDeploymentClaim(db, id, "one"); err != nil {
		t.Fatal(err)
	}
	claim("three", false)

	// The job of que has no lock any more, after the claim of a second worker was refused. A new
	// deploy must not finish the old one while its worker runs.
	exec(`INSERT INTO que_jobs (job_class, args, locked_until) VALUES ('deployment', json_build_object('ID', $1::text), now() - interval '1 minute')`, id)
	deployments := NewDeploymentRepo(db, NewAppRepo(db, "", nil), nil, nil)
	if deployments.releaseStaleOpenDeploy(app.ID) {
		t.Error("a deployment was finished while a worker runs it")
	}
	if err := ReleaseDeploymentClaim(db, id, "two"); err != nil {
		t.Fatal(err)
	}
	if !deployments.releaseStaleOpenDeploy(app.ID) {
		t.Error("a deployment that nobody runs was not finished")
	}
	claim("three", false) // it is finished
}
