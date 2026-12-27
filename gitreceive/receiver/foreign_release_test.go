package main

import (
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// foreignClient has the app a1, which runs the release r1 of owner.
type foreignClient struct {
	controller.Client
	owner  string
	scaled bool
}

func (c foreignClient) GetApp(string) (*ct.App, error)                  { return &ct.App{ID: "a1", Name: "shop"}, nil }
func (c foreignClient) DeploymentList(string) ([]*ct.Deployment, error) { return nil, nil }
func (c foreignClient) GetAppRelease(string) (*ct.Release, error) {
	if c.owner == "none" {
		return nil, controller.ErrNotFound
	}
	return &ct.Release{ID: "r1", AppID: c.owner, Env: map[string]string{"FLYNN_STACK": "container", "SECRET": "of-the-owner", "A": "old"}, Processes: map[string]ct.ProcessType{"web": {}}}, nil
}
func (c foreignClient) GetFormation(_, id string) (*ct.Formation, error) {
	if id != "r1" || !c.scaled {
		return nil, controller.ErrNotFound
	}
	return &ct.Formation{ReleaseID: "r1", Processes: map[string]int{"web": 3}}, nil
}

// CORE-52-F1: a push to an app that runs the release of another app copied the
// env and the processes of that app into a release of its own.
func TestPushDoesNotStartFromTheReleaseOfAnotherApp(t *testing.T) {
	app := &ct.App{ID: "a1", Name: "shop"}
	for _, tc := range []struct {
		owner   string
		scaled  bool
		foreign string
		env     map[string]string
		scale   bool // the first web process is started
	}{
		{"a1", true, "", map[string]string{"SECRET": "of-the-owner", "A": "new"}, false},
		{"", true, "", map[string]string{"SECRET": "of-the-owner", "A": "new"}, false},
		{"a2", true, "r1", map[string]string{"A": "new"}, false}, // the deploy takes the scale of r1 over
		{"a2", false, "r1", map[string]string{"A": "new"}, true},
		{"none", false, "", map[string]string{"A": "new"}, true},
	} {
		client := foreignClient{owner: tc.owner, scaled: tc.scaled}
		base, err := pushBase(client, app, map[string]string{"A": "new"})
		if err != nil {
			t.Fatal(err)
		}
		wantStack := stackContainer
		if tc.owner == "none" {
			wantStack = stackHeroku24
		}
		if stack, err := resolveStack(base.env); err != nil || stack != wantStack {
			t.Errorf("release of %q: builds with the stack %q (%v)", tc.owner, stack, err)
		}
		delete(base.env, "FLYNN_STACK")
		if base.foreign != tc.foreign || len(base.env) != len(tc.env) || base.env["A"] != "new" || base.env["SECRET"] != tc.env["SECRET"] {
			t.Errorf("release of %q: %d vars, foreign %q", tc.owner, len(base.env), base.foreign)
		}
		if own := tc.owner == "a1" || tc.owner == ""; own != (base.release.ID == "r1") || own != (len(base.release.Processes) == 1) {
			t.Errorf("release of %q: starts from %q with %d processes", tc.owner, base.release.ID, len(base.release.Processes))
		}
		got := !base.keepsScale(client, app) && needsDefaultScale(app.ID, base.release.ID, map[string]ct.ProcessType{"web": {}}, client)
		if got != tc.scale {
			t.Errorf("release of %q, scaled %v: default scale %v", tc.owner, tc.scaled, got)
		}
	}
}
