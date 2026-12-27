package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// borrowedClient has the app "shop", whose release belongs to the app owner.
type borrowedClient struct {
	controller.Client
	owner   string
	created []*ct.Release
}

func (c *borrowedClient) GetApp(string) (*ct.App, error) { return &ct.App{ID: "a1", Name: "shop"}, nil }
func (c *borrowedClient) DeploymentList(string) ([]*ct.Deployment, error) {
	return nil, nil
}
func (c *borrowedClient) GetAppRelease(string) (*ct.Release, error) { return c.GetRelease("r1") }
func (c *borrowedClient) GetRelease(id string) (*ct.Release, error) {
	return &ct.Release{ID: id, AppID: c.owner, Env: map[string]string{"SECRET": "of-the-owner"}}, nil
}
func (c *borrowedClient) GetRuntimeSettings() (*ct.RuntimeSettings, error) {
	return &ct.RuntimeSettings{AllowCustomLimits: true}, nil
}
func (c *borrowedClient) ListRuntimeProfiles() ([]*ct.RuntimeProfile, error) {
	return []*ct.RuntimeProfile{{Name: "small", Memory: 1 << 28, CPU: 100}}, nil
}
func (c *borrowedClient) CreateRelease(_ string, r *ct.Release) error {
	r.ID = "r2"
	c.created = append(c.created, r)
	return nil
}
func (c *borrowedClient) AppResourceList(string) ([]*ct.Resource, error) { return nil, nil }
func (c *borrowedClient) SetAppRelease(string, string) error             { return nil }
func (c *borrowedClient) DeployAppRelease(string, string, <-chan struct{}) error {
	return nil
}

// CORE-52-F1: an app of before CORE-18 can run the release of another app. A command that
// copies it gives the app the image and the env of the other one for good, and
// cross-app:check no longer sees it.
func TestNoCopyOfTheReleaseOfAnotherApp(t *testing.T) {
	withApp(t, "shop")
	captureLog(t)
	file := filepath.Join(t.TempDir(), "release.json")
	if err := os.WriteFile(file, []byte(`{"env":{"A":"1"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		argv []string
		run  func(*docopt.Args, controller.Client) error
	}{
		{[]string{"env:set", "A=1"}, runEnvSet},
		{[]string{"env:unset", "A"}, runEnvUnset},
		{[]string{"release:update", file}, runReleaseUpdate},
		{[]string{"release:update", file, "r1"}, runReleaseUpdate},
		{[]string{"limit:set", "web", "memory=512MB"}, runLimitSet},
		{[]string{"limit:runtime", "web", "small"}, runLimitProfile},
	} {
		c := &borrowedClient{owner: "a2"}
		err := tc.run(parseDelete(t, tc.argv...), c)
		if err == nil || !strings.Contains(err.Error(), "another app") || !strings.Contains(err.Error(), "release:rollback") || len(c.created) != 0 {
			t.Errorf("%v: %v, created %d releases", tc.argv, err, len(c.created))
		}
		if err != nil && strings.Contains(err.Error(), "of-the-owner") {
			t.Errorf("%v shows the env of the other app", tc.argv)
		}
		for _, owner := range []string{"a1", ""} { // an old controller does not say whose it is
			c := &borrowedClient{owner: owner}
			if err := tc.run(parseDelete(t, tc.argv...), c); err != nil || len(c.created) != 1 {
				t.Errorf("%v with a release of %q: %v, created %d releases", tc.argv, owner, err, len(c.created))
			}
		}
	}
}
