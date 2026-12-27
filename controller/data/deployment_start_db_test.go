package data

import (
	"testing"

	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
)

// EDGE-78: a run compares the start with updated_at of the formations, which the database writes.
// A controller whose clock is ahead must not give a deployment a start that is later.
func TestDeploymentStartsByTheClockOfTheDatabase(t *testing.T) {
	if err := schema.Load("../../schema"); err != nil {
		t.Fatal(err)
	}
	db := smallPoolDB(t, "controllertest_deploy_start")
	apps := NewAppRepo(db, "", NewRouteRepo(db))
	artifacts := NewArtifactRepo(db)
	releases := NewReleaseRepo(db, artifacts, nil)
	formations := NewFormationRepo(db, apps, releases, artifacts)
	deployments := NewDeploymentRepo(db, apps, releases, formations)
	app := &ct.App{Name: "e78-start"}
	if err := apps.Add(app); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < 3; i++ {
		release := &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{"web": {}}}
		if err := releases.Add(release); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := apps.SetRelease(app, release.ID); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(`INSERT INTO formations (app_id, release_id, processes) VALUES ($1, $2, '{"web": 1}')`, app.ID, release.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		d, err := deployments.AddExpanded(app.ID, release.ID)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	for i, want := range []string{"the start is that of the row", "queued"} {
		var got string
		if err := db.QueryRow(`SELECT CASE WHEN started_at IS NULL THEN 'queued' WHEN started_at = created_at THEN 'the start is that of the row' ELSE 'another clock' END
			FROM deployments WHERE deployment_id = $1`, ids[i]).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("deployment %d: %s, want %s", i+1, got, want)
		}
	}
}
