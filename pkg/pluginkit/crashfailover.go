package pluginkit

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// MetaCrashFailover is on the apps of a primary in a crash loop and of its follower when a
// failover gave the follower, or tried to give it, the place of that primary.
const MetaCrashFailover = "flynn-crash-failover"

// crashFailoverEvery is how long after such a failover the plugin does no other one. The
// new primary can crash for the same reason, for example a full disk or a bad setting, and
// then each failover would only cost another copy.
const crashFailoverEvery = time.Hour

// ErrCrashedAgain is the answer of CrashFailover when the last one was a short time ago.
var ErrCrashedAgain = errors.New("a failover for a crash loop was tried less than an hour ago, so the cause is likely in the data or in a setting")

// CrashClient is what CrashFailover needs of the controller.
type CrashClient interface {
	GetApp(string) (*ct.App, error)
}

// CrashFailover is the CrashLoop for a failover from the primary app to its follower
// target. Call it with the locks of both, right before the failover stops the primary, and
// BeginCrashFailover after it: a switch, an upgrade or maintenance holds these locks.
//
// inUse gives the releases that have a job or a formation. With more than one a deploy runs:
// it can be the repair, and goes back by itself when it fails. With one that is not the
// release of the app, only the deployments tell: a deploy sets the release of the app at its
// end, and a promote changes it without a restart.
func (s *Sightings) CrashFailover(c CrashClient, app, target string, jobs []*ct.Job, inUse func(string) (map[string]struct{}, error), now time.Time, maxAge time.Duration) (Sighting, error) {
	if !CrashLoops(jobs) {
		return Sighting{}, ErrNoCrashLoop
	}
	releases, err := inUse(app)
	if err != nil {
		return Sighting{}, err
	}
	for _, name := range []string{app, target} {
		a, err := c.GetApp(name)
		if err != nil {
			return Sighting{}, fmt.Errorf("read %s: %w", name, err)
		}
		if name == app {
			if err := refuseDeploy(c, a, releases); err != nil {
				return Sighting{}, err
			}
		}
		if !crashFailoverUntil(a, now).IsZero() {
			return Sighting{}, ErrCrashedAgain
		}
	}
	return s.CrashLoop(app, jobs, now, maxAge)
}

// refuseDeploy is ErrNoCrashLoop while app, which has jobs on releases, is deployed.
func refuseDeploy(c CrashClient, app *ct.App, releases map[string]struct{}) error {
	if len(releases) != 1 {
		return ErrNoCrashLoop
	}
	if _, uses := releases[app.ReleaseID]; uses {
		return nil
	}
	lister, ok := c.(interface { // controller.Client has it.
		DeploymentList(string) ([]*ct.Deployment, error)
	})
	if !ok {
		return ErrNoCrashLoop
	}
	list, err := lister.DeploymentList(app.Name)
	if err != nil {
		return fmt.Errorf("list the deployments of %s: %w", app.Name, err)
	}
	if slices.ContainsFunc(list, func(d *ct.Deployment) bool {
		return d.FinishedAt == nil && d.Status != "complete" && d.Status != "failed"
	}) {
		return ErrNoCrashLoop
	}
	return nil
}

// crashFailoverUntil is until when there is no other failover from app for a crash loop,
// zero when there can be one now.
func crashFailoverUntil(app *ct.App, now time.Time) time.Time {
	mark := app.Meta[MetaCrashFailover]
	if mark == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, mark)
	if err != nil {
		at = now
	}
	if now.Sub(at).Abs() >= crashFailoverEvery {
		return time.Time{}
	}
	return at.Add(crashFailoverEvery)
}

// BeginCrashFailover records right before a failover for a crash loop that target, a
// follower, gets the place of the primary app. The mark is on both, because one of them can
// be replaced within the hour. The one on target is enough to go on.
func BeginCrashFailover(c interface {
	CrashClient
	UpdateAppMeta(*ct.App) error
}, app, target string, now time.Time) error {
	if err := MarkCrashFailover(c, target, now); err != nil {
		return err
	}
	_ = MarkCrashFailover(c, app, now)
	return nil
}

// MarkCrashFailover records that a failover for a crash loop gives target the place of its
// primary now.
func MarkCrashFailover(c interface {
	CrashClient
	UpdateAppMeta(*ct.App) error
}, target string, now time.Time) error {
	app, err := c.GetApp(target)
	if err != nil {
		return fmt.Errorf("read %s: %w", target, err)
	}
	next := *app
	next.Meta = maps.Clone(app.Meta)
	if next.Meta == nil {
		next.Meta = map[string]string{}
	}
	next.Meta[MetaCrashFailover] = now.UTC().Format(time.RFC3339)
	return c.UpdateAppMeta(&next)
}

// CrashNote is what a user reads about an instance that has jobs and ends again and again,
// "" for any other.
func CrashNote(app *ct.App, jobs []*ct.Job, now time.Time) string {
	n := restarts(presentJob(jobs))
	if n < crashRestarts {
		return ""
	}
	note := fmt.Sprintf("restarted %d times in a row", n)
	if until := crashFailoverUntil(app, now); !until.IsZero() {
		note += fmt.Sprintf("; the plugin tried a failover for a crash loop, and starts no other one before %s: look at the log of the instance", until.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return note
}
