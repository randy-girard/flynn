package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	router "github.com/randy-girard/flynn/router/types"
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

// docker:push is what the refusal recommends, so it must not make the copy.
func TestDockerPushStartsFromNoReleaseOfAnotherApp(t *testing.T) {
	out := captureLog(t)
	app := &ct.App{ID: "a1", Name: "shop"}
	for owner, own := range map[string]bool{"a1": true, "": true, "a2": false} {
		out.Reset()
		rel, err := dockerPushBase(&borrowedClient{owner: owner}, app)
		if err != nil {
			t.Fatal(err)
		}
		if (rel.ID == "r1") != own || (rel.Env["SECRET"] != "") != own {
			t.Errorf("release of %q: starts from %q with %d vars", owner, rel.ID, len(rel.Env))
		}
		if said := strings.Contains(out.String(), "another app") && strings.Contains(out.String(), "env:set"); said == own {
			t.Errorf("release of %q: said %q", owner, out)
		}
	}
}

// The other app's image and env would become those of the app that is imported.
func TestNoExportOfTheReleaseOfAnotherApp(t *testing.T) {
	withApp(t, "shop")
	var tar strings.Builder
	err := exportApp(&exportBorrowed{borrowedClient{owner: "a2"}}, &tar, nil, exportOptions{})
	if err == nil || !strings.Contains(err.Error(), "another app") {
		t.Fatalf("exported: %v", err)
	}
	if tar.Len() != 0 {
		t.Errorf("wrote %d bytes", tar.Len())
	}
}

type exportBorrowed struct{ borrowedClient }

func (c *exportBorrowed) ListPluginAddons(string) ([]*ct.PluginAddon, error) { return nil, nil }
func (c *exportBorrowed) GetFormation(string, string) (*ct.Formation, error) {
	return nil, controller.ErrNotFound
}
func (c *exportBorrowed) AppRouteList(string) ([]*router.Route, error) { return nil, nil }

// CORE-52-F1: these commands changed the add-on first, and only then found that
// they may not change the env of the app.
func TestAddonCommandsCheckTheReleaseFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		app string
		run func(*addonFakeClient) error
	}{
		"create": {"shop", func(c *addonFakeClient) error {
			args := &docopt.Args{String: map[string]string{"<type>": "mysql"}, Bool: map[string]bool{}}
			return runAddonsCreate(args, provisioning{c})
		}},
		"attach":               {"reports", func(c *addonFakeClient) error { return runAddonsAttach(addonArgs("res-primary"), c) }},
		"detach":               {"wiki", func(c *addonFakeClient) error { return runAddonsDetach(detachArgs("res-primary"), c) }},
		"detach by attachment": {"wiki", func(c *addonFakeClient) error { return runAddonsDetach(detachArgs("GREEN"), c) }},
		"destroy":              {"shop", func(c *addonFakeClient) error { return runAddonsDestroy(destroyArgs("res-primary"), c) }},
	} {
		t.Run(name, func(t *testing.T) {
			useAddonTestCatalog(t)
			captureLog(t)
			setup := func(foreign bool) *addonFakeClient {
				c := newAddonFakeClient()
				owner := c.addApp("shop", primaryAppEnv())
				wiki := c.addApp("wiki", map[string]string{"FLYNN_MYSQL_GREEN_URL": mysqlPrimaryURL})
				c.addApp("reports", map[string]string{"OWN": "1"})
				c.resources = []*ct.Resource{mysqlPrimary(owner.ID, wiki.ID)}
				if foreign {
					c.releases[tc.app+"-id"].AppID = "another-id"
				}
				return c
			}
			useApp(t, tc.app)
			c := setup(true)
			if err := tc.run(c); err == nil || !strings.Contains(err.Error(), "another app") {
				t.Errorf("not refused: %v", err)
			}
			if len(c.calls) != 0 {
				t.Errorf("refused after it had changed something: %v", c.calls)
			}
			c = setup(false)
			if err := tc.run(c); err != nil || len(c.calls) == 0 {
				t.Errorf("with a release of its own: %v, %v", err, c.calls)
			}
		})
	}
}

// An add-on that left nothing in the env can go: there is nothing to copy.
func TestDestroyWithoutEnvNeedsNoOwnRelease(t *testing.T) {
	useAddonTestCatalog(t)
	useApp(t, "shop")
	captureLog(t)
	c := newAddonFakeClient()
	owner := c.addApp("shop", map[string]string{"OWN": "1"})
	c.releases[owner.ID].AppID = "another-id"
	c.resources = []*ct.Resource{mysqlPrimary(owner.ID)}
	if err := runAddonsDestroy(destroyArgs("res-primary"), c); err != nil || !c.wrote("delete:") {
		t.Errorf("%v, %v", err, c.calls)
	}
}

type provisioning struct{ *addonFakeClient }

func (c provisioning) ListDBRuntimes() (*dbruntime.Catalog, error) { return nil, nil }

func (c provisioning) ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error) {
	c.calls = append(c.calls, "provision")
	res := mysqlPrimary("shop-id")
	c.resources = []*ct.Resource{res}
	return res, nil
}

// An export that an older CLI made can hold the release of another app. It may
// be all that is left of the data, so it is imported, but not in silence.
func TestImportSaysThatTheReleaseIsOfAnotherApp(t *testing.T) {
	out := captureLog(t)
	for owner, warn := range map[string]bool{"a1": false, "": false, "a2": true} {
		out.Reset()
		noteReleaseOfAnotherApp("a1", &ct.Release{AppID: owner})
		if strings.Contains(out.String(), "another app") != warn {
			t.Errorf("release of %q: said %q", owner, out)
		}
	}
	out.Reset()
	path := writeTestArchive(t, jsonEntry(t, "app.json", sourceApp()), jsonEntry(t, "release.json", &ct.Release{ID: "r1", AppID: "a2"}))
	client := &importClient{}
	if err := runImport(importArgs(path, true), client); err != nil || client.app == nil {
		t.Fatalf("not imported: %v", err)
	}
	if !strings.Contains(out.String(), "another app") {
		t.Errorf("the import said only %q", out)
	}
}
