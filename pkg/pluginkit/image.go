package pluginkit

import (
	"html"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	// image is not the plugin's current one, the resource lacks what a new one
	// gets (Backfill), or not all its instances moved yet (Images.Unfinished).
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
	// Unfinished tells whether instances of app still run on another release than
	// rel, its current one, because a roll stopped halfway. Maintenance goes on
	// with it. Nil when the plugin does not replace instances one at a time.
	Unfinished func(app string, rel *ct.Release) (bool, error)

	c               imageReader
	current         string
	engine, process string

	mu       sync.Mutex // of what follows
	fill     *Backfill
	versions map[string]*int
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
	version, err := i.version(id)
	if err != nil {
		return nil
	}
	fill := i.backfill()
	needs := id != i.current || len(fill.Missing(rel)) > 0
	if !needs && fill.Unknown(rel) != nil {
		return nil // It may lack its limits.
	}
	if !needs && i.Unfinished != nil {
		if needs, err = i.Unfinished(app, rel); err != nil {
			return nil
		}
	}
	return &ImageStatus{PluginImageVersion: version, NeedsMaintenance: needs}
}

func (i *Images) version(id string) (*int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	version, read := i.versions[id]
	if !read {
		art, err := i.c.GetArtifact(id)
		if err != nil {
			return nil, err
		}
		if v, ok := plugin.ArtifactImageVersion(art); ok {
			version = &v
		}
		i.versions[id] = version
	}
	return version, nil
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

// cardTime is how long Card asks. The dashboard waits two seconds for a card, and shows
// nothing of one that takes longer.
var cardTime = time.Second

// cardReads is how many instances Card reads at a time.
const cardReads = 8

// Card is for the details of the plugin's card (/dashboard/card). When some of apps, the
// instances of the app that is looked at, need maintenance, "needs_maintenance" has their
// names with commas in between and "maintenance" has the command, such as pg:maintenance.
// An instance that cannot be read, or not in time, is left out.
func (i *Images) Card(command string, apps ...string) map[string]string {
	var names []string
	for _, app := range apps {
		if !slices.Contains(names, app) {
			names = append(names, app)
		}
	}
	type reading struct {
		at    int
		needs bool
	}
	todo, done, stop := make(chan int, len(names)), make(chan reading, len(names)), make(chan struct{})
	defer close(stop)
	for at := range names {
		todo <- at
	}
	close(todo)
	for range min(cardReads, len(names)) {
		go func() {
			for at := range todo {
				select {
				case <-stop:
					return
				default:
				}
				st := i.Of(names[at])
				done <- reading{at, st != nil && st.NeedsMaintenance}
			}
		}()
	}
	needs := make([]bool, len(names))
	timer := time.NewTimer(cardTime)
	defer timer.Stop()
wait:
	for range names {
		select {
		case r := <-done:
			needs[r.at] = r.needs
		case <-timer.C:
			break wait
		}
	}
	var need []string
	for at, app := range names {
		if needs[at] {
			need = append(need, app)
		}
	}
	if len(need) == 0 {
		return nil
	}
	return map[string]string{"needs_maintenance": strings.Join(need, ","), "maintenance": command + ":maintenance"}
}

func (i *Images) backfill() Backfill {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fill == nil {
		fill, _ := NewBackfill(i.c, i.engine, i.process) // Unknown has the error.
		i.fill = &fill
	}
	return *i.fill
}
