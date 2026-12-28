package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// A deployment that nobody runs any more ended well when its release is the one of the app.
// Without that release it is not known, and "failed" would be a guess that stays.
func TestAStaleDeploymentIsNotFinishedWhenItsReleaseCannotBeRead(t *testing.T) {
	const dbname = "controllertest_stale_secret"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	apps := NewAppRepo(db, "", NewRouteRepo(db))
	app := lifecycleApp(t, apps, nil)
	release := &ct.Release{AppID: app.ID, Env: map[string]string{"A": "b"}}
	must(t, NewReleaseRepo(db, NewArtifactRepo(db), nil).Add(release))
	must(t, apps.SetRelease(app, release.ID))
	id := random.UUID()
	execSQL(t, db, `INSERT INTO deployments (deployment_id, app_id, new_release_id, type, strategy, deploy_timeout, created_at, started_at)
		VALUES ($1, $2, $3, 'code', 'all-at-once', 120, now() - interval '1 hour', now() - interval '1 hour')`, id, app.ID, release.ID)
	var env string
	must(t, db.QueryRow("SELECT env::text FROM releases WHERE release_id = $1", release.ID).Scan(&env))
	execSQL(t, db, `UPDATE releases SET env = to_jsonb(left(env #>> '{}', -4) || 'AAAA') WHERE release_id = $1`, release.ID)

	deployments := NewDeploymentRepo(db, apps, nil, nil)
	if deployments.releaseStaleOpenDeploy(app.ID) {
		t.Error("the deployment was finished")
	}
	if d, err := deployments.GetOpen(app.ID); err != nil || d == nil || d.ID != id {
		t.Fatalf("the open deployment is %+v, %v", d, err)
	}

	execSQL(t, db, `UPDATE releases SET env = $2::text::jsonb WHERE release_id = $1`, release.ID, env)
	if !deployments.releaseStaleOpenDeploy(app.ID) {
		t.Fatal("the deployment was not finished when its release could be read again")
	}
	if d, err := deployments.Get(id); err != nil || d.Status != "complete" {
		t.Errorf("it ended as %+v, %v", d, err)
	}
}
