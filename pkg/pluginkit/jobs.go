package pluginkit

import (
	"slices"

	ct "github.com/randy-girard/flynn/controller/types"
)

// ReleasesToStop is current and each other release of app that asks for a job of
// process. A plugin writes a new role on a new release without a restart, and
// the job stays on the older one: to start a job on another release, all of
// these have to stop, or one instance has two jobs.
func ReleasesToStop(c interface {
	FormationList(appID string) ([]*ct.Formation, error)
}, app, current, process string) ([]string, error) {
	list, err := c.FormationList(app)
	if err != nil {
		return nil, err
	}
	ids := []string{current}
	for _, f := range list {
		if f != nil && f.ReleaseID != current && f.Processes[process] > 0 {
			ids = append(ids, f.ReleaseID)
		}
	}
	return ids, nil
}

// NeverUp tells whether an instance with these jobs, all that its app has had, never
// served. The process of an instance has a service, so its job is up only once it has
// registered, which it does after its first copy or initdb. So such an instance has no data
// that another one does not have. One without a job tells nothing.
func NeverUp(jobs []*ct.Job) bool {
	for _, j := range jobs {
		if j == nil || j.State != ct.JobStatePending && j.State != ct.JobStateBlocked && j.State != ct.JobStateStarting {
			return false
		}
	}
	return len(jobs) > 0
}

// DeployedBy runs move and returns the names of those apps that have another
// current release after it, sorted, and the error of move.
func DeployedBy(c interface {
	GetApp(appID string) (*ct.App, error)
	GetAppRelease(appID string) (*ct.Release, error)
}, apps []string, move func() error) ([]string, error) {
	current := func(app string) string {
		rel, err := c.GetAppRelease(app)
		if err != nil || rel == nil {
			return ""
		}
		return rel.ID
	}
	before := map[string]string{}
	for _, app := range apps {
		before[app] = current(app)
	}
	err := move()
	var names []string
	for app, was := range before {
		if is := current(app); was == "" || is == "" || is == was {
			continue
		}
		if a, err := c.GetApp(app); err == nil && a != nil && a.Name != "" {
			app = a.Name
		}
		names = append(names, app)
	}
	slices.Sort(names)
	return names, err
}
