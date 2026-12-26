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
// timestamp as the resource, and hands over no timestamp. A word that is not
// the resource is never dropped when it can be a mistyped timestamp: the newest
// backup would be restored instead.
func RestoreTimestamp(resource string, args []string) (string, error) {
	usage := func() (string, error) {
		return "", fmt.Errorf("restore takes [<resource>] [<timestamp>], got %q", strings.Join(args, " "))
	}
	rest := args
	if len(rest) > 0 && rest[0] == "restore" {
		rest = rest[1:]
		if len(rest) > 0 && (strings.EqualFold(rest[0], resource) || uuidArg.MatchString(rest[0]) || rest[0] != "" && (rest[0][0] < '0' || rest[0][0] > '9')) {
			if strings.HasPrefix(rest[0], "-") {
				return usage()
			}
			rest = rest[1:]
		}
	}
	if len(rest) > 1 || len(rest) == 1 && strings.HasPrefix(rest[0], "-") {
		return usage()
	}
	if len(rest) == 0 {
		return "", nil
	}
	return strings.TrimSpace(rest[0]), nil
}
