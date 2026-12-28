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
	MetaRetiredAt = datastoreguard.MetaRetiredAt

	// RetiredGrace is how long a retired instance app keeps its data.
	RetiredGrace = 7 * 24 * time.Hour
)

// RetiredFrom returns the resource name that app had before Adopt put it
// aside. isolated tells whether a name is one of the plugin's instances. The
// controller lets no tenant create a flynn-system-app.
func RetiredFrom(app *ct.App, isolated func(string) bool) (original string, ok bool) {
	if app == nil || !app.System() {
		return "", false
	}
	original, n, found := strings.Cut(strings.TrimSpace(app.Name), retiredSuffix)
	if !found || !isolated(original) || strings.Trim(n, "-0123456789") != "" {
		return "", false
	}
	return original, true
}

func stampRetired(meta map[string]string, at time.Time) {
	meta[MetaRetiredAt] = at.UTC().Format(time.RFC3339)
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
	// Serving tells whether current, the app that has the name of retired now,
	// took its place: for a primary, that it is the primary and accepts writes.
	// Reap asks when current runs. Without Serving it deletes nothing.
	Serving func(current, retired *ct.App) (bool, error)
	// Now is time.Now unless a test sets it.
	Now func() time.Time
}

// Reap deletes the retired apps whose RetiredGrace is over. A retired app can
// be the last copy of the data (DATA-21), so it goes only when another instance
// has its name, runs and serves (Serving), or when no app has it and no resource
// names it: then the resource was destroyed. A tenant's app that has the name
// says nothing. Reap also keeps one that runs, that an
// attached app still points at, or that is part of an unsettled switch. One
// without a readable stamp (retired by an older plugin) gets its stamp now. An
// error with one app does not stop the others; the first error is returned.
func (r RetiredReaper) Reap(c RetiredController) (deleted []string, err error) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	apps, err := c.AppList()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*ct.App, len(apps))
	for _, app := range apps {
		if app != nil {
			byName[app.Name] = app
		}
	}
	for _, app := range apps {
		original, ok := RetiredFrom(app, r.Isolated)
		if !ok || app.Meta[MetaSwitch] != "" {
			continue
		}
		at, perr := time.Parse(time.RFC3339, app.Meta[MetaRetiredAt])
		var e error
		switch {
		case perr != nil:
			stampRetired(app.Meta, now())
			e = c.UpdateAppMeta(app)
		case now().Sub(at) < RetiredGrace:
		default:
			if ok, e = r.replaced(c, original, byName[original], app); ok && e == nil {
				if _, e = c.DeleteApp(app.ID); e == nil {
					deleted = append(deleted, app.Name)
				}
			}
		}
		if err == nil {
			err = e
		}
	}
	return deleted, err
}

// replaced tells whether nobody needs retired any more. Every doubt is a no.
func (r RetiredReaper) replaced(c RetiredController, original string, current, retired *ct.App) (bool, error) {
	if r.Serving == nil || current != nil && (!IsInstance(current, r.Isolated) || current.ID == retired.ID || current.Meta[MetaSwitch] != "") {
		return false, nil
	}
	if runs, err := appRuns(c, retired.ID, JobCanRun); err != nil || runs {
		return false, err
	}
	if current == nil {
		if named, err := resourceNames(c, original); err != nil || named {
			return false, err
		}
	} else if up, err := appRuns(c, current.ID, func(j *ct.Job) bool { return j.State == ct.JobStateUp }); err != nil || !up {
		return false, err
	}
	if who, err := datastoreguard.ReferencingApp(datastoreguard.NewControllerSource(c), retired.Name); err != nil || who != "" {
		return false, err
	}
	if current == nil {
		return true, nil
	}
	return r.Serving(current, retired)
}

// resourceNames tells whether a resource is still that of the instance name.
func resourceNames(c RetiredController, name string) (bool, error) {
	resources, err := c.ResourceListAll()
	if err != nil {
		return false, err
	}
	for _, res := range resources {
		if res == nil {
			continue
		}
		for _, v := range res.Env {
			if strings.Contains(v, name) {
				return true, nil
			}
		}
	}
	return false, nil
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

func appRuns(c RetiredController, appID string, counts func(*ct.Job) bool) (bool, error) {
	jobs, err := c.JobList(appID)
	for _, j := range jobs {
		if j != nil && counts(j) {
			return true, err
		}
	}
	return false, err
}
