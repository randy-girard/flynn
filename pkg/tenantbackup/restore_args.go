package tenantbackup

import (
	"fmt"
	"regexp"
	"strings"
)

var uuidArg = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// RestoreTimestamp is the backup that a restore command names, or "" for the
// newest one. args is what follows resource in the plugin's task: a timestamp,
// or the command line that the flynn CLI adds for an action with
// "passthrough": true ("restore [<resource>] [<timestamp>]").
//
// The action needs passthrough, not "append": "<timestamp>": a CLI before
// 2026-12-26 takes the name of the resource out of the command line, reads the
// timestamp as the resource, and hands over no timestamp. A word that is
// neither the name nor an ID of the resource is therefore the timestamp, and a
// blank one is an error: the newest backup must not take the place of the one
// that somebody asked for.
func RestoreTimestamp(resource string, args []string) (string, error) {
	rest := args
	if len(rest) > 0 && rest[0] == "restore" {
		if rest = rest[1:]; len(rest) > 0 && namesResource(rest[0], resource) {
			rest = rest[1:]
		}
	}
	if len(rest) == 0 {
		return "", nil
	}
	timestamp := strings.TrimSpace(rest[0])
	if len(rest) > 1 || timestamp == "" || strings.HasPrefix(timestamp, "-") {
		return "", fmt.Errorf("restore takes [<resource>] [<timestamp>], got %q", args)
	}
	return timestamp, nil
}

// namesResource is what the CLI accepts for resource: its name, also without
// the prefix of the plugin (kelp-20218), its ID or its external ID.
func namesResource(word, resource string) bool {
	_, short, _ := strings.Cut(resource, "-")
	return word != "" && (strings.EqualFold(word, resource) || strings.EqualFold(word, short) || word[0] == '/' || uuidArg.MatchString(word))
}
