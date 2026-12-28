package data

import (
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// Somebody who writes "flynn env:set =value" has put a secret there by mistake.
func TestAnEnvVarWithoutANameKeepsItsValueToItself(t *testing.T) {
	db := smallPoolDB(t, "controllertest_env_key")
	app := &ct.App{Name: "env-key"}
	must(t, NewAppRepo(db, "", NewRouteRepo(db)).Add(app))
	err := NewReleaseRepo(db, NewArtifactRepo(db), nil).Add(&ct.Release{AppID: app.ID, Env: map[string]string{"": "hunter2"}})
	if e, ok := err.(ct.ValidationError); !ok || e.Field != "env" {
		t.Fatalf("got %v, want a ValidationError for env", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("the error has the value: %s", err)
	}
}
