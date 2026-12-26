package pluginkittest

import (
	"encoding/json"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// CurrentImage is the artifact ID of the plugin's current image in Images.
const CurrentImage = "11111111-0000-0000-0000-000000000001"

// Images is a controller with four instances: one on the plugin's current
// image, one on an older image, one on an image from before there were image
// versions, and one on the current image without memory limits (NEW-99). The app of a tenant is there too. Every other call of
// the client panics.
type Images struct {
	controller.Client
	// Labels is what pluginkit.ImageStatus.Label must say, by app.
	Labels map[string]string
	// Attached is the instance that every app has as its resource.
	Attached string

	resourceEnv string
	apps        []*ct.App
	rels        map[string]*ct.Release
	arts        map[string]*ct.Artifact
}

// NewImages names the four instances. They run process at the engine version,
// and resourceEnv (FLYNN_REDIS) names each in its own env.
func NewImages(process, resourceEnv, engineVersion, current, older, unversioned, unlimited string) *Images {
	c := &Images{resourceEnv: resourceEnv, Labels: map[string]string{}, rels: map[string]*ct.Release{}, arts: map[string]*ct.Artifact{}}
	for _, i := range []struct{ app, image, version, label, memory string }{
		{current, CurrentImage, "2", "2 (current)", "536870912"},
		{older, "11111111-0000-0000-0000-000000000002", "1", "1 (needs maintenance)", "536870912"},
		{unversioned, "11111111-0000-0000-0000-000000000003", "", "unversioned (needs maintenance)", "536870912"},
		{unlimited, CurrentImage, "2", "2 (needs maintenance)", ""},
	} {
		env := map[string]string{resourceEnv: i.app, "ENGINE_VERSION": engineVersion,
			// What pluginkit.Backfill looks for.
			appliancehttp.ApplianceKeyEnv: "key", dbruntime.EnvMemoryLimit: i.memory}
		c.apps = append(c.apps, &ct.App{ID: i.app, Name: i.app, ReleaseID: "rel-" + i.app, Meta: map[string]string{"flynn-system-app": "true"}})
		c.rels[i.app] = &ct.Release{ID: "rel-" + i.app, AppID: i.app, ArtifactIDs: []string{i.image}, Env: env, Processes: map[string]ct.ProcessType{process: {}}}
		c.arts[i.image] = &ct.Artifact{ID: i.image}
		if i.version != "" {
			c.arts[i.image].Meta = map[string]string{plugin.ArtifactMetaImageVersion: i.version}
		}
		c.Labels[i.app] = i.label
	}
	c.apps = append(c.apps, &ct.App{ID: "shop", Name: "shop"})
	c.rels["shop"] = &ct.Release{ID: "rel-shop", AppID: "shop", ArtifactIDs: []string{"shop"}, Env: map[string]string{resourceEnv: current}}
	return c
}

// CheckCard checks what body, the answer of /dashboard/card to an app that has app as its
// resource, says about maintenance (pluginkit.Images.Card). command is that of the CLI.
func (c *Images) CheckCard(t testing.TB, app, command, body string) {
	t.Helper()
	var card struct{ Details map[string]string }
	if err := json.Unmarshal([]byte(body), &card); err != nil {
		t.Fatalf("card of %s: %v %s", app, err, body)
	}
	needs, run := "", ""
	if strings.Contains(c.Labels[app], "needs maintenance") {
		needs, run = app, command+":maintenance"
	}
	if card.Details["needs_maintenance"] != needs || card.Details["maintenance"] != run {
		t.Errorf("card of %s (%s): %v", app, c.Labels[app], card.Details)
	}
}

func (c *Images) AppList() ([]*ct.App, error) { return c.apps, nil }

func (c *Images) GetApp(ref string) (*ct.App, error) {
	for _, app := range c.apps {
		if app.Name == ref {
			return app, nil
		}
	}
	return nil, ct.ErrNotFound
}

func (c *Images) GetAppRelease(ref string) (*ct.Release, error) {
	if rel := c.rels[ref]; rel != nil {
		return rel, nil
	}
	return nil, ct.ErrNotFound
}

func (c *Images) GetRelease(id string) (*ct.Release, error) {
	for _, rel := range c.rels {
		if rel.ID == id {
			return rel, nil
		}
	}
	return nil, ct.ErrNotFound
}

func (c *Images) GetArtifact(id string) (*ct.Artifact, error) {
	if art := c.arts[id]; art != nil {
		return art, nil
	}
	return nil, ct.ErrNotFound
}

func (c *Images) GetFormation(app, release string) (*ct.Formation, error) {
	rel, err := c.GetRelease(release)
	if err != nil {
		return nil, err
	}
	f := &ct.Formation{AppID: app, ReleaseID: release, Processes: map[string]int{}}
	for process := range rel.Processes {
		f.Processes[process] = 1
	}
	return f, nil
}

func (c *Images) FormationList(app string) ([]*ct.Formation, error) {
	f, err := c.GetFormation(app, "rel-"+app)
	return []*ct.Formation{f}, err
}

func (c *Images) JobList(string) ([]*ct.Job, error)           { return nil, nil }
func (c *Images) ResourceListAll() ([]*ct.Resource, error)    { return nil, nil }
func (c *Images) ResourceList(string) ([]*ct.Resource, error) { return nil, nil }

func (c *Images) AppResourceList(app string) ([]*ct.Resource, error) {
	if c.Attached == "" {
		return nil, nil
	}
	return []*ct.Resource{{ID: "resource", Apps: []string{app}, Env: map[string]string{c.resourceEnv: c.Attached}}}, nil
}

func (c *Images) ListDBRuntimes() (*dbruntime.Catalog, error) {
	cat := dbruntime.BuiltinCatalog()
	return &cat, nil
}
