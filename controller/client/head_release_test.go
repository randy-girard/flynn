package controller

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestHeadReleaseIDPrefersNewestUnfinishedDeploy(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-time.Minute)
	deps := []*ct.Deployment{
		{NewReleaseID: "queued", CreatedAt: &now},
		{NewReleaseID: "running", CreatedAt: &earlier},
		{NewReleaseID: "done", FinishedAt: &now, CreatedAt: &earlier},
	}
	if got := HeadReleaseID("live", deps); got != "queued" {
		t.Fatalf("got %q", got)
	}
	if got := HeadReleaseID("live", []*ct.Deployment{{NewReleaseID: "done", FinishedAt: &now}}); got != "live" {
		t.Fatalf("live fallback got %q", got)
	}
}

// releaseClient has the app a1 "shop", whose head release belongs to owner.
type releaseClient struct {
	Client
	owner string
	err   error
}

func (c releaseClient) DeploymentList(string) ([]*ct.Deployment, error) { return nil, nil }
func (c releaseClient) GetApp(string) (*ct.App, error)                  { return &ct.App{ID: "a1", Name: "shop"}, nil }
func (c releaseClient) GetAppRelease(string) (*ct.Release, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &ct.Release{ID: "r1", AppID: c.owner, Env: map[string]string{"SECRET": "x"}}, nil
}

// CORE-52-F1: a push must not make a copy of the release of another app.
func TestOwnHeadRelease(t *testing.T) {
	for _, tc := range []struct {
		ref, owner, foreign string
	}{
		{"a1", "a1", ""},
		{"shop", "a1", ""},
		{"a1", "", ""}, // an old controller does not say whose it is
		{"a1", "a2", "r1"},
		{"shop", "a2", "r1"},
	} {
		rel, foreign, err := OwnHeadRelease(releaseClient{owner: tc.owner}, tc.ref)
		if err != nil || foreign != tc.foreign || (rel.ID == "") != (tc.foreign != "") || (len(rel.Env) == 0) != (tc.foreign != "") {
			t.Errorf("%s with a release of %q: %d vars, foreign %q, %v", tc.ref, tc.owner, len(rel.Env), foreign, err)
		}
	}
	if _, _, err := OwnHeadRelease(releaseClient{err: ErrNotFound}, "a1"); err != ErrNotFound {
		t.Errorf("without a release: %v", err)
	}
}
