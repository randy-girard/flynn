package controller

import (
	"errors"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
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

// userClient answers as the controller does to a user of the app: GET /releases/:id is for
// cluster admins.
type userClient struct {
	releaseClient
	listErr error
}

func (userClient) DeploymentList(string) ([]*ct.Deployment, error) {
	return []*ct.Deployment{{NewReleaseID: "r3"}}, nil
}
func (userClient) GetRelease(string) (*ct.Release, error) {
	return nil, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode}
}
func (c userClient) AppReleaseList(string) ([]*ct.Release, error) {
	return []*ct.Release{{ID: "r3", AppID: "a1"}, {ID: "r1", AppID: "a1"}}, c.listErr
}

// During a deploy the change of a user began with the live release, and the change before
// it was lost without a word.
func TestHeadReleaseOfAUserDuringADeploy(t *testing.T) {
	if rel, err := HeadRelease(userClient{}, "shop"); err != nil || rel.ID != "r3" {
		t.Errorf("%+v, %v", rel, err)
	}
	down := errors.New("down")
	if rel, err := HeadRelease(userClient{listErr: down}, "shop"); !errors.Is(err, down) {
		t.Errorf("a release that cannot be read: %+v, %v", rel, err)
	}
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
