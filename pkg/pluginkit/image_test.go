package pluginkit

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// NewImages takes any client, so that the narrower ones of the plugins fit. It
// must not leave out the real one.
var _ imageReader = controller.Client(nil)

// imageCtl has one release per app, named like its image.
type imageCtl struct {
	images map[string]string // image id -> image_version, "" for none
	rels   map[string]*ct.Release
	reads  int
	err    error
}

func (c *imageCtl) GetAppRelease(app string) (*ct.Release, error) {
	if rel := c.rels[app]; rel != nil {
		return rel, nil
	}
	return nil, ct.ErrNotFound
}

func (c *imageCtl) GetArtifact(id string) (*ct.Artifact, error) {
	c.reads++
	v, ok := c.images[id]
	if c.err != nil || !ok {
		return nil, errors.Join(c.err, ct.ErrNotFound)
	}
	art := &ct.Artifact{ID: id}
	if v != "" {
		art.Meta = map[string]string{plugin.ArtifactMetaImageVersion: v}
	}
	return art, nil
}

func (c *imageCtl) ListDBRuntimes() (*dbruntime.Catalog, error) {
	cat := dbruntime.BuiltinCatalog()
	return &cat, nil
}

func newImageCtl() *imageCtl {
	c := &imageCtl{images: map[string]string{"now": "2", "older": "1", "unversioned": ""}, rels: map[string]*ct.Release{}}
	cat := dbruntime.BuiltinCatalog()
	for id := range c.images {
		rel := &ct.Release{ArtifactIDs: []string{id}, Processes: map[string]ct.ProcessType{"redis": {}}}
		Backfill{Engine: dbruntime.EngineRedis, Process: "redis", Catalog: &cat}.Apply(rel)
		c.rels[id] = rel
	}
	return c
}

func TestImageStatus(t *testing.T) {
	c := newImageCtl()
	c.rels["lacks"] = &ct.Release{ArtifactIDs: []string{"now"}, Env: map[string]string{"CONTROLLER_KEY": "k"}}
	images := NewImages(c, "now", dbruntime.EngineRedis, "redis")
	for app, want := range map[string]struct{ label, json string }{
		"now":         {"2 (current)", `{"plugin_image_version":2,"needs_maintenance":false}`},
		"older":       {"1 (needs maintenance)", `{"plugin_image_version":1,"needs_maintenance":true}`},
		"unversioned": {"unversioned (needs maintenance)", `{"needs_maintenance":true}`},
		"lacks":       {"2 (needs maintenance)", `{"plugin_image_version":2,"needs_maintenance":true}`},
		"gone":        {"-", `{}`},
	} {
		st := images.Of(app)
		// The types of the plugins embed it, so that its fields are among theirs.
		got, err := json.Marshal(struct{ *ImageStatus }{st})
		if err != nil || st.Label() != want.label || string(got) != want.json {
			t.Errorf("%s: %q %s %v, want %q %s", app, st.Label(), got, err, want.label, want.json)
		}
	}
	// "now" and "lacks" have one image.
	if c.reads != 3 {
		t.Errorf("%d artifact reads for 3 images", c.reads)
	}
}

// What cannot be read is not reported as old or as unversioned.
func TestImageStatusNotKnown(t *testing.T) {
	c := newImageCtl()
	c.err = errors.New("no answer")
	if st := NewImages(c, "now", dbruntime.EngineRedis, "redis").Of("older"); st != nil {
		t.Errorf("unreadable artifact: %s", st.Label())
	}
	c.err = nil
	if st := NewImages(c, "", dbruntime.EngineRedis, "redis").Of("older"); st != nil {
		t.Errorf("the plugin does not know its image: %s", st.Label())
	}
	if st := NewImages(nil, "now", dbruntime.EngineRedis, "redis").Of("older"); st != nil {
		t.Errorf("no controller: %s", st.Label())
	}
}

func TestImageStatusHTML(t *testing.T) {
	c := newImageCtl()
	images := NewImages(c, "now", dbruntime.EngineRedis, "redis")
	if got := images.HTML("redis", "older", "now", "gone"); !strings.Contains(got, "<code>now</code>: 2 (current)") || !strings.Contains(got, "<code>older</code>: 1 (needs maintenance)") ||
		strings.Contains(got, "gone") || strings.Count(got, "<code>flynn redis:maintenance</code>") != 1 {
		t.Errorf("one of them is older: %s", got)
	}
	if got := images.HTML("redis", "now"); !strings.Contains(got, "2 (current)") || strings.Contains(got, "redis:maintenance") {
		t.Errorf("current: %s", got)
	}
	c.rels["<b>"] = c.rels["now"]
	if got := images.HTML("redis", "<b>"); strings.Contains(got, "<b>") {
		t.Errorf("not escaped: %s", got)
	}
	if got := images.HTML("redis", "gone", ""); got != "" {
		t.Errorf("not known: %s", got)
	}
}
