package plugin

import (
	"fmt"
	"slices"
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
		if !m.CLI.runsInResourceImage(&a) {
			return fmt.Errorf("%s: cli.actions[%d] (%s) runs in the plugin's current image; min_image_version applies only to actions that run in a resource's image", ManifestName, i, a.Name)
		}
		if a.MinImageVersion > m.ImageVersion {
			return fmt.Errorf("%s: cli.actions[%d].min_image_version %d is above image_version %d: no image of this plugin could run it", ManifestName, i, a.MinImageVersion, m.ImageVersion)
		}
	}
	return nil
}

// ResourceImageMinimum is the min_image_version of the action that a job in a
// resource's image runs, read from the plugin's stored manifest (NEW-97).
// action is the name a current CLI sends. An older CLI sends none, but it
// builds the job's argv from this same manifest, so the argv tells: the
// action whose args it starts with, and for a passthrough action also the
// action's own words, which follow them. If several actions fit equally, the
// highest minimum counts. An argv that starts with no action's args (a shell,
// a script of the user's own) has no minimum.
func (c *CLI) ResourceImageMinimum(action string, argv []string) int {
	if c == nil {
		return 0
	}
	min, best := 0, 0
	named := false
	for i := range c.Actions {
		a := &c.Actions[i]
		if !c.runsInResourceImage(a) {
			continue
		}
		if action != "" && a.Name == action {
			if !named {
				named, min = true, 0
			}
			min = max(min, a.MinImageVersion)
			continue
		}
		if named {
			continue
		}
		score := argvScore(a, argv)
		switch {
		case score == 0 || score < best:
		case score > best:
			best, min = score, a.MinImageVersion
		default:
			min = max(min, a.MinImageVersion)
		}
	}
	return min
}

// runsInResourceImage is false for the actions that always run in the
// plugin's current image or as a built-in command.
func (c *CLI) runsInResourceImage(a *CLIAction) bool {
	return strings.TrimSpace(c.ResourceEnv) != "" && !a.Owned && strings.TrimSpace(a.Flynn) == "" && !a.UsesSystemApp()
}

// argvScore is how many words of argv name action a: the literal words of its
// args, and the words of its name after them when it is a passthrough action.
// Zero means that argv is not this action's.
func argvScore(a *CLIAction, argv []string) int {
	literals, rest, ok := matchArgs(a.Args, argv)
	if !ok || literals == 0 {
		return 0
	}
	if words := strings.Fields(a.Name); a.Passthrough && len(rest) >= len(words) && slices.Equal(rest[:len(words)], words) {
		literals += len(words)
	}
	return literals
}

// matchArgs reports whether argv starts with what a CLI makes of args, and
// returns the number of literal words and the rest of argv. A word with a
// template matches any word, or none: the CLI drops an empty one. It also
// moves the password flags -a and --pass with their value into the env.
func matchArgs(args, argv []string) (literals int, rest []string, ok bool) {
	if len(args) == 0 {
		return 0, argv, true
	}
	if strings.Contains(args[0], "${") {
		if len(argv) > 0 {
			if n, rest, ok := matchArgs(args[1:], argv[1:]); ok {
				return n, rest, true
			}
		}
		return matchArgs(args[1:], argv)
	}
	if len(argv) > 0 && argv[0] == args[0] {
		if n, rest, ok := matchArgs(args[1:], argv[1:]); ok {
			return n + 1, rest, true
		}
	}
	if (args[0] == "-a" || args[0] == "--pass") && len(args) > 1 {
		return matchArgs(args[2:], argv)
	}
	return 0, nil, false
}

// HasOwnedMaintenance is whether an app's owner can run <command>:maintenance
// on an attached resource. Without it only an operator can.
func (c *CLI) HasOwnedMaintenance() bool {
	return c != nil && slices.ContainsFunc(c.Actions, func(a CLIAction) bool { return a.Owned && a.Name == "maintenance" })
}
