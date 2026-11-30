package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// NEW-54: a plugin CLI action that runs in a resource's own image (a client
// tool, a console or dump script) comes from the plugin's current manifest,
// while the resource stays on the image it was created or last maintained
// with. An action that needs a newer image names its min_image_version; the
// controller refuses an older image with a 412 and this file turns that
// into "run <plugin>:maintenance".

// explainImageTooOld rewrites the controller's (or the legacy path's) "image
// too old" refusal into a message that names the action and the command
// that rolls the resource forward. Any other error is returned unchanged.
func explainImageTooOld(spec *plugin.CLI, action *plugin.CLIAction, app string, err error) error {
	if err == nil || spec == nil || action == nil {
		return err
	}
	var resource, reason string
	var tooOld *plugin.ImageTooOldError
	var jsonErr httphelper.JSONError
	switch {
	case errors.As(err, &tooOld):
		resource, reason = tooOld.Resource, tooOld.Error()
	case errors.As(err, &jsonErr) && jsonErr.Code == httphelper.PreconditionFailedErrorCode:
		var detail struct {
			Field    string `json:"field"`
			Resource string `json:"resource"`
		}
		if json.Unmarshal(jsonErr.Detail, &detail) != nil || detail.Field != "plugin.min_image_version" {
			return err
		}
		resource, reason = detail.Resource, jsonErr.Message
	default:
		return err
	}
	maintenance := plugin.ColonName(spec.Command, "maintenance")
	host := fmt.Sprintf("`flynn-host %s %s`", maintenance, resource)
	how := "ask an operator to run " + host
	if ownedMaintenance(spec) {
		how = fmt.Sprintf("run `flynn -a %s %s %s` to move it to the plugin's current image, then try again (an operator can also run %s)", app, maintenance, resource, host)
	}
	return fmt.Errorf("%s needs a newer %s image: %s.\nTo upgrade the resource, %s", pluginActionName(spec, action), spec.Command, reason, how)
}

func ownedMaintenance(spec *plugin.CLI) bool {
	for i := range spec.Actions {
		if spec.Actions[i].Name == "maintenance" && spec.Actions[i].Owned {
			return true
		}
	}
	return false
}

type artifactGetter interface {
	GetArtifact(id string) (*ct.Artifact, error)
}

// checkLegacyResourceImage is the image check for a job the CLI starts with
// the resource's release id itself (an operator, the legacy path): the
// controller cannot see the action's minimum there.
func checkLegacyResourceImage(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, resource string, release *ct.Release) error {
	if action == nil || action.MinImageVersion <= 0 || strings.TrimSpace(spec.ResourceEnv) == "" || strings.TrimSpace(resource) == "" {
		return nil
	}
	var art *ct.Artifact
	if g, ok := client.(artifactGetter); ok && release != nil && len(release.ArtifactIDs) > 0 {
		if a, err := g.GetArtifact(release.ArtifactIDs[0]); err == nil {
			art = a
		}
	}
	return plugin.CheckImageVersion(resource, art, action.MinImageVersion)
}
