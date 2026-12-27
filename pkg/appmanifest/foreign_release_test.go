package appmanifest

import (
	"io"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
	router "github.com/randy-girard/flynn/router/types"
)

// foreignClient has the app a1, which runs the release r1 of owner.
type foreignClient struct {
	controller.Client
	owner, status string
	writes        []string
}

func (c *foreignClient) GetApp(string) (*ct.App, error) {
	app := &ct.App{ID: "a1", Name: "shop", Meta: map[string]string{}}
	if c.status != "" {
		app.Meta[MetaStatus] = c.status
	}
	return app, nil
}
func (c *foreignClient) DeploymentList(string) ([]*ct.Deployment, error)    { return nil, nil }
func (c *foreignClient) AppResourceList(string) ([]*ct.Resource, error)     { return nil, nil }
func (c *foreignClient) AppRouteList(string) ([]*router.Route, error)       { return nil, nil }
func (c *foreignClient) ListRuntimeProfiles() ([]*ct.RuntimeProfile, error) { return nil, nil }
func (c *foreignClient) GetRuntimeSettings() (*ct.RuntimeSettings, error) {
	return &ct.RuntimeSettings{}, nil
}
func (c *foreignClient) GetFormation(string, string) (*ct.Formation, error) {
	return nil, controller.ErrNotFound
}
func (c *foreignClient) GetAppRelease(string) (*ct.Release, error) {
	return &ct.Release{ID: "r1", AppID: c.owner, ArtifactIDs: []string{"image"}, Env: map[string]string{"SECRET": "x"}, Processes: map[string]ct.ProcessType{"web": {}}}, nil
}
func (c *foreignClient) UpdateAppMeta(*ct.App) error {
	c.writes = append(c.writes, "meta")
	return nil
}
func (c *foreignClient) CreateRelease(_ string, rel *ct.Release) error {
	c.writes = append(c.writes, "release with "+rel.Env["SECRET"])
	return nil
}
func (c *foreignClient) SetAppRelease(string, string) error                     { return nil }
func (c *foreignClient) DeployAppRelease(string, string, <-chan struct{}) error { return nil }

// CORE-52-F1: a manifest writes its env into a copy of the release that the app
// runs. An app that already runs one skips its manifest, unless its first setup
// did not finish: that must not copy the release of another app.
func TestManifestCopiesNoReleaseOfAnotherApp(t *testing.T) {
	for owner, refused := range map[string]bool{"a1": false, "": false, "a2": true} {
		for how, setUp := range map[string]func(*Applier) error{
			"flynn-app.json": func(a *Applier) error {
				_, err := a.Prepare("a1", []byte(`{"env":{"A":"1"}}`), PrepareOptions{})
				return err
			},
			"flynn.yml": func(a *Applier) error {
				_, err := a.ApplyContainerSetup("a1", nil, map[string]string{"A": "1"})
				return err
			},
		} {
			c := &foreignClient{owner: owner, status: StatusPending}
			err := setUp(&Applier{b: controllerBackend{client: c}, Log: io.Discard, Catalog: &plugin.Catalog{}})
			if !refused {
				if err != nil || !strings.Contains(strings.Join(c.writes, ","), "release with x") {
					t.Errorf("%s, release of %q: %v, %v", how, owner, err, c.writes)
				}
				continue
			}
			if err == nil || !strings.Contains(err.Error(), "another app") || len(c.writes) != 0 {
				t.Errorf("%s, release of %q: %v, wrote %v", how, owner, err, c.writes)
			}
		}
		// A setup would make a release without an image the current one, and
		// the jobs of r1 would run on beside those of the next deploy.
		a := &Applier{b: controllerBackend{client: &foreignClient{owner: owner}}}
		if st, err := a.LoadState("a1"); err != nil || Decide(st, true) != ActionSkip {
			t.Errorf("release of %q: the setup is not skipped: %v", owner, err)
		}
	}
}
