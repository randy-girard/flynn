package pluginkit

import (
	"slices"
	"strings"
)

// AlreadyCurrent follows the name of an instance that a maintenance run left
// alone, in the "skipped" of its answer.
const AlreadyCurrent = ": already current"

const notRunning = ": not a running instance"

// Refreshed is what a maintenance run did besides engine upgrades: instances
// that moved to the plugin's image or got what they lacked (Backfill). The
// upgrades do not know of it and call an instance current that is not.
type Refreshed struct {
	// Notes are lines for the answer.
	Notes  []string
	seen   []string
	moved  []string
	failed []string // "<app>: <reason>"
}

// Saw says that the run looked at app, which has the other names too. A follower
// is no candidate for an upgrade, so nothing else knows that it exists.
func (r *Refreshed) Saw(names ...string) { r.seen = append(r.seen, names...) }

// Note adds a line for the answer, unless it is empty.
func (r *Refreshed) Note(line string) {
	if line != "" {
		r.Notes = append(r.Notes, line)
	}
}

// Moved says that app was restarted on the plugin's image, with what it lacked.
// That is not that it serves: the run does not ask a follower.
func (r *Refreshed) Moved(app string) {
	r.moved = append(r.moved, app)
	r.Note(app + " was restarted on the current image")
}

// Failed says that app still needs maintenance, and why. No error is no failure.
func (r *Refreshed) Failed(app string, err error) {
	if err == nil {
		return
	}
	line := strings.TrimSpace(app) + ": " + strings.TrimPrefix(err.Error(), strings.TrimSpace(app)+": ")
	if !slices.Contains(r.failed, line) {
		r.failed = append(r.failed, line)
	}
}

// Skipped is skipped, the lines of the upgrades, with what they do not know.
func (r *Refreshed) Skipped(skipped []string) []string {
	var out []string
	for _, line := range skipped {
		app, current := strings.CutSuffix(line, AlreadyCurrent)
		if current && (slices.Contains(r.moved, app) || slices.ContainsFunc(r.failed, func(f string) bool { return strings.HasPrefix(f, app+": ") })) {
			continue
		}
		if name, missing := strings.CutSuffix(line, notRunning); missing && slices.Contains(r.seen, name) {
			continue
		}
		if !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return append(out, r.failed...)
}
