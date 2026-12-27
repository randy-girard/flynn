package data

import (
	"reflect"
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
		VALUES ($1, $2, $3, 'code', 'all-at-once', 120, now() - interval '1 hour', now() - interval '30 minutes')`, id, app.ID, release)
	counted := false
	claim := func(worker string, want bool) {
		t.Helper()
		got, err := ClaimDeployment(db, id, worker, DeploymentClaimTimeout)
		if err != nil || (got != nil) != want {
			t.Errorf("claim of %s: %v %v", worker, got, err)
		}
		if got != nil && got.Counted != counted {
			t.Errorf("claim of %s: the counts are written: %v", worker, got.Counted)
		}
		if got != nil {
			if age := time.Since(got.StartedAt); age < 29*time.Minute || age > 31*time.Minute {
				t.Errorf("claim of %s: it started at %v", worker, got.StartedAt)
			}
		}
	}
	counts := func(worker string, want bool) {
		t.Helper()
		d := &ct.Deployment{ID: id, Processes: map[string]int{"web": 3}, Tags: map[string]map[string]string{"web": {"by": worker}}}
		if got, err := SetDeploymentCounts(db, d, worker); err != nil || got != want {
			t.Errorf("%s sets the counts: %v %v", worker, got, err)
		}
		if !want {
			return
		}
		stored, err := NewDeploymentRepo(db, nil, nil, nil).Get(id)
		if err != nil || !reflect.DeepEqual(stored.Processes, d.Processes) || !reflect.DeepEqual(stored.Tags, d.Tags) {
			t.Errorf("%s set the counts: %+v %v", worker, stored, err)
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
	if err := ReleaseDeploymentClaim(db, id, "one"); err != nil {
		t.Fatal(err)
	}
	claim("one", true) // it has written nothing
	counts("two", false)
	counts("one", true)
	counted = true
	claim("one", true)
	claim("two", false)
	age(DeploymentClaimTimeout - 5*time.Second)
	claim("two", false)
	age(DeploymentClaimTimeout + time.Second)
	keep("one", true) // late, but nobody else came
	claim("two", false)
	age(DeploymentClaimTimeout + time.Second)
	claim("two", true)
	keep("one", false)
	counts("one", false)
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
	claim("three", true)
	if err := ReleaseDeploymentClaim(db, id, "three"); err != nil {
		t.Fatal(err)
	}
	if !deployments.releaseStaleOpenDeploy(app.ID) {
		t.Error("a deployment that nobody runs was not finished")
	}
	claim("three", false) // it is finished

	exec(`UPDATE deployments SET claimed_by = 'three' WHERE deployment_id = $1`, id)
	counts("three", false) // also for the worker that has the claim
}
