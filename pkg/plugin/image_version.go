package plugin

import (
	"fmt"
	"strconv"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// ArtifactMetaImageVersion is the artifact meta key that records a plugin
// image's image_version (NEW-54). The installer writes it from the
// manifest; the controller reads it from a resource's current release to
// refuse a CLI action whose min_image_version the resource's image is below.
const ArtifactMetaImageVersion = "flynn.plugin.image_version"

// ArtifactImageVersion is the image_version recorded on art. An image that
// records none (installed before image versions, or a plugin that does not
// version its image) is not known.
func ArtifactImageVersion(art *ct.Artifact) (int, bool) {
	if art == nil || art.Meta == nil {
		return 0, false
	}
	raw := strings.TrimSpace(art.Meta[ArtifactMetaImageVersion])
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// ImageTooOldError is a resource whose image is older than an action needs.
type ImageTooOldError struct {
	Resource string
	// Have is the resource image's version when Known.
	Have  int
	Known bool
	Need  int
}

func (e *ImageTooOldError) Error() string {
	if !e.Known {
		return fmt.Sprintf("%s runs an image that records no image version (installed before image versions); this needs image version %d or newer", e.Resource, e.Need)
	}
	return fmt.Sprintf("%s runs image version %d; this needs image version %d or newer", e.Resource, e.Have, e.Need)
}

// CheckImageVersion refuses a job that needs image version need on a
// resource whose current image is art. No minimum never refuses, whatever
// the image (or no image) records.
func CheckImageVersion(resource string, art *ct.Artifact, need int) error {
	if need <= 0 {
		return nil
	}
	have, known := ArtifactImageVersion(art)
	if known && have >= need {
		return nil
	}
	return &ImageTooOldError{Resource: resource, Have: have, Known: known, Need: need}
}

// validateImageVersions checks image_version and every action's
// min_image_version: a minimum is only meaningful on an action that runs in
// a resource's image (the owned and system actions and built-in commands
// run in the plugin's current image), and it cannot be above the plugin's
// own image_version, or no image could ever run it.
func (m *Manifest) validateImageVersions() error {
	if m.ImageVersion < 0 {
		return fmt.Errorf("%s: image_version must not be negative", ManifestName)
	}
	if m.CLI == nil {
		return nil
	}
	for i, a := range m.CLI.Actions {
		if a.MinImageVersion == 0 {
			continue
		}
		if a.MinImageVersion < 0 {
			return fmt.Errorf("%s: cli.actions[%d].min_image_version must not be negative", ManifestName, i)
		}
		if strings.TrimSpace(m.CLI.ResourceEnv) == "" || a.Owned || strings.TrimSpace(a.Flynn) != "" || a.UsesSystemApp() {
			return fmt.Errorf("%s: cli.actions[%d] (%s) runs in the plugin's current image; min_image_version applies only to actions that run in a resource's image", ManifestName, i, a.Name)
		}
		if a.MinImageVersion > m.ImageVersion {
			return fmt.Errorf("%s: cli.actions[%d].min_image_version %d is above image_version %d: no image of this plugin could run it", ManifestName, i, a.MinImageVersion, m.ImageVersion)
		}
	}
	return nil
}
