package pluginkit

import (
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/datastoreguard"
)

const (
	retiredSuffix = "-retired1"

	// MetaRetiredAt is when Adopt put an instance app aside (RFC 3339).
	MetaRetiredAt = "flynn-retired-at"

	// RetiredGrace is how long a retired instance app keeps its data.
	RetiredGrace = 7 * 24 * time.Hour
)

// RetiredFrom returns the resource name that app had before Adopt put it
// aside. isolated tells whether a name is one of the plugin's instances. The
// controller lets no tenant create a flynn-system-app.
func RetiredFrom(app *ct.App, isolated func(string) bool) (original string, ok bool) {
	if app == nil || app.Meta["flynn-system-app"] != "true" {
		return "", false
	}
	original, n, found := strings.Cut(strings.TrimSpace(app.Name), retiredSuffix)
	if !found || !isolated(original) || strings.Trim(n, "-0123456789") != "" {
		return "", false
	}
	return original, true
}

func retiredMeta(meta map[string]string, at time.Time) map[string]string {
	out := make(map[string]string, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	out[MetaRetiredAt] = at.UTC().Format(time.RFC3339)
	return out
}

// RetiredController is the controller subset RetiredReaper needs.
type RetiredController interface {
	datastoreguard.Controller
	JobList(appID string) ([]*ct.Job, error)
	UpdateAppMeta(*ct.App) error
	DeleteApp(appID string) (*ct.AppDeletion, error)
}

// RetiredReaper deletes the apps that Adopt put aside.
type RetiredReaper struct {
	// Isolated tells whether an app name is one of the plugin's instances.
	Isolated func(string) bool
	// Now is time.Now unless a test sets it.
	Now func() time.Time
}

// Reap deletes the retired apps whose RetiredGrace is over. It keeps one that
// runs or that an attached app still points at. One without a readable stamp
// (retired by an older plugin) gets its stamp now. An error with one app does
// not stop the others; the first error is returned.
func (r RetiredReaper) Reap(c RetiredController) (deleted []string, err error) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	apps, err := c.AppList()
	if err != nil {
		return nil, err
	}
	note := func(e error) {
		if err == nil {
			err = e
		}
	}
	for _, app := range apps {
		if _, ok := RetiredFrom(app, r.Isolated); !ok {
			continue
		}
		at, perr := time.Parse(time.RFC3339, app.Meta[MetaRetiredAt])
		if perr != nil {
			app.Meta = retiredMeta(app.Meta, now())
			if e := c.UpdateAppMeta(app); e != nil {
				note(e)
			}
			continue
		}
		if now().Sub(at) < RetiredGrace {
			continue
		}
		if running, e := appRuns(c, app.ID); e != nil || running {
			if e != nil {
				note(e)
			}
			continue
		}
		if who, e := datastoreguard.ReferencingApp(datastoreguard.NewControllerSource(c), app.Name); e != nil || who != "" {
			if e != nil {
				note(e)
			}
			continue
		}
		if _, e := c.DeleteApp(app.ID); e != nil {
			note(e)
			continue
		}
		deleted = append(deleted, app.Name)
	}
	return deleted, err
}

// Of returns the retired apps of the instance named original. They go when
// its resource is deleted.
func (r RetiredReaper) Of(c interface{ AppList() ([]*ct.App, error) }, original string) ([]*ct.App, error) {
	apps, err := c.AppList()
	if err != nil {
		return nil, err
	}
	var out []*ct.App
	for _, app := range apps {
		if from, ok := RetiredFrom(app, r.Isolated); ok && from == original {
			out = append(out, app)
		}
	}
	return out, nil
}

func appRuns(c RetiredController, appID string) (bool, error) {
	jobs, err := c.JobList(appID)
	if err != nil {
		return false, err
	}
	for _, j := range jobs {
		if j == nil {
			continue
		}
		switch j.State {
		case ct.JobStatePending, ct.JobStateStarting, ct.JobStateUp, ct.JobStateStopping:
			return true, nil
		}
	}
	return false, nil
}
