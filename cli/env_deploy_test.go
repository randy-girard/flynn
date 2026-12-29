package main

import (
	"errors"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// deployingClient has an app with one release. CreateDeployment answers with deployment and err.
type deployingClient struct {
	controller.Client
	deployment *ct.Deployment
	err        error
}

func (c *deployingClient) GetApp(string) (*ct.App, error) { return &ct.App{ID: "app"}, nil }
func (c *deployingClient) DeploymentList(string) ([]*ct.Deployment, error) {
	return nil, nil
}
func (c *deployingClient) GetAppRelease(string) (*ct.Release, error) {
	return &ct.Release{ID: "old", AppID: "app", ArtifactIDs: []string{"image"}}, nil
}
func (c *deployingClient) CreateRelease(_ string, r *ct.Release) error {
	r.ID = "new"
	return nil
}
func (c *deployingClient) CreateDeployment(string, string) (*ct.Deployment, error) {
	return c.deployment, c.err
}

// env:set does not wait for the deploy, so it says where to see whether it failed. One that the
// controller refuses, for example for the quota, fails the command.
func TestEnvSetSaysHowTheDeployEnds(t *testing.T) {
	out := captureLog(t)
	val := "1"
	set := func(c controller.Client) error {
		_, err := setAppEnv(c, "app", "", map[string]*string{"A": &val})
		return err
	}
	if err := set(&deployingClient{deployment: &ct.Deployment{Status: "pending"}}); err != nil || !strings.Contains(out.String(), "`flynn deploy` shows whether it failed") {
		t.Errorf("%v %q", err, out.String())
	}
	refused := errors.New("validation_error: max_memory_mb account quota exceeded")
	if err := set(&deployingClient{err: refused}); err == nil || !strings.Contains(err.Error(), refused.Error()) || !strings.Contains(err.Error(), "not deployed") {
		t.Errorf("refused: %v", err)
	}
}
