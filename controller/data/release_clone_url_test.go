package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// Every reader of an app sees the meta of its releases, and any client can
// create one: an older taffy or receiver, or a script with the API.
func TestReleaseCloneURLHasNoCredentials(t *testing.T) {
	db := smallPoolDB(t, "controllertest_release_clone_url")
	appID := random.UUID()
	if err := db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'clone-url')`, appID); err != nil {
		t.Fatal(err)
	}
	releases := NewReleaseRepo(db, NewArtifactRepo(db), nil)
	for in, want := range map[string]string{
		"https://x-access-token:ghs_1@github.com/a/b.git": "https://github.com/a/b.git",
		"git@github.com:a/b.git":                          "git@github.com:a/b.git",
	} {
		r := &ct.Release{AppID: appID, Meta: map[string]string{"clone_url": in, "rev": "abc"}}
		if err := releases.Add(r); err != nil {
			t.Fatal(err)
		}
		got, err := releases.Get(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if meta := got.(*ct.Release).Meta; meta["clone_url"] != want || meta["rev"] != "abc" || len(meta) != 2 {
			t.Errorf("%s: stored %v", in, meta)
		}
		var event string
		if err := db.QueryRow("SELECT data#>>'{meta,clone_url}' FROM events WHERE object_type = 'release' AND object_id = $1", r.ID).Scan(&event); err != nil || event != want {
			t.Errorf("%s: event %q %v", in, event, err)
		}
	}
	r := &ct.Release{AppID: appID}
	if err := releases.Add(r); err != nil || len(r.Meta) != 0 {
		t.Errorf("without meta: %v %v", r.Meta, err)
	}
}
