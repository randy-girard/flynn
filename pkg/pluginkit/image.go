package pluginkit

import (
	"html"
	"strconv"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// ImageStatus is how a resource stands against the plugin's current image, for
// GET /version, <plugin>:info and the add-on page (NEW-99). The plugins embed
// a pointer to it. Nil means that it is not known.
type ImageStatus struct {
	// PluginImageVersion is the image_version of the image that the resource
	// runs, nil when that image has none.
	PluginImageVersion *int `json:"plugin_image_version,omitempty"`
	// NeedsMaintenance is whether <plugin>:maintenance has something to do: the
	// image is not the plugin's current one, or the resource lacks what a new
	// one gets (Backfill).
	NeedsMaintenance bool `json:"needs_maintenance"`
}

// Label is the status in a few words.
func (s *ImageStatus) Label() string {
	if s == nil {
		return "-"
	}
	version, state := "unversioned", "current"
	if s.PluginImageVersion != nil {
		version = strconv.Itoa(*s.PluginImageVersion)
	}
	if s.NeedsMaintenance {
		state = "needs maintenance"
	}
	return version + " (" + state + ")"
}

// Images reads the ImageStatus of resources. Make one per request: it reads
// each image and the runtimes once.
type Images struct {
	c               imageReader
	current         string
	engine, process string
	fill            *Backfill
	versions        map[string]*int
}

type imageReader interface {
	GetAppRelease(app string) (*ct.Release, error)
	GetArtifact(id string) (*ct.Artifact, error)
}

// NewImages compares with current, the artifact ID of the plugin's image. c is
// the controller client, engine and process are those of NewBackfill.
func NewImages(c any, current, engine, process string) *Images {
	r, _ := c.(imageReader)
	return &Images{c: r, current: strings.TrimSpace(current), engine: engine, process: process, versions: map[string]*int{}}
}

// Of is the status of the instance app, nil when it cannot be read.
func (i *Images) Of(app string) *ImageStatus {
	if i == nil || i.c == nil || i.current == "" || strings.TrimSpace(app) == "" {
		return nil
	}
	rel, err := i.c.GetAppRelease(app)
	if err != nil || rel == nil || len(rel.ArtifactIDs) == 0 {
		return nil
	}
	id := strings.TrimSpace(rel.ArtifactIDs[0])
	version, read := i.versions[id]
	if !read {
		art, err := i.c.GetArtifact(id)
		if err != nil {
			return nil
		}
		if v, ok := plugin.ArtifactImageVersion(art); ok {
			version = &v
		}
		i.versions[id] = version
	}
	return &ImageStatus{PluginImageVersion: version, NeedsMaintenance: id != i.current || i.lacks(rel)}
}

// HTML is the card with the status of apps for the add-on page of the plugin
// whose CLI command is command. It leaves out what is not known.
func (i *Images) HTML(command string, apps ...string) string {
	var rows string
	old := false
	for _, app := range apps {
		if st := i.Of(app); st != nil {
			rows += `<p>Plugin image version of <code>` + html.EscapeString(app) + `</code>: ` + html.EscapeString(st.Label()) + `</p>`
			old = old || st.NeedsMaintenance
		}
	}
	if rows == "" {
		return ""
	}
	if old {
		rows += `<p class="muted">Run <code>flynn ` + html.EscapeString(command) + `:maintenance</code> to bring it up to date with the plugin.</p>`
	}
	return `<div class="card">` + rows + `</div>`
}

func (i *Images) lacks(rel *ct.Release) bool {
	if i.fill == nil {
		// Without the runtimes only the limits are not checked.
		fill, _ := NewBackfill(i.c, i.engine, i.process)
		i.fill = &fill
	}
	return len(i.fill.Missing(rel)) > 0
}
