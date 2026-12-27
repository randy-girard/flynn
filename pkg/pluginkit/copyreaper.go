package pluginkit

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/datastoreguard"
)

// CopyReaper deletes the followers that a swap (SwapCopy) left when it failed or
// stopped half way. Nobody uses such a follower, and while it is there no other
// swap of its primary starts (NEW-201). A follower can be the last copy of the
// data, so every doubt keeps it, as in RetiredReaper.
type CopyReaper struct {
	// Copies tells which followers count. Its Image does not matter.
	Copies SwapCopy
	// Grace is the age before which a copy can belong to a swap that runs.
	Grace time.Duration
	// Records are the keys of the app metadata in which the plugin records a
	// change. Neither an app with one of them goes, nor the app that one names.
	Records []string
	// Serving tells whether leader is the primary and takes writes.
	Serving func(leader *ct.App) (bool, error)
	// Claim takes the locks of a change of app and of a swap of leader. When
	// another process has one (ErrLocked), the copy stays. check fails when a
	// lock is lost.
	Claim func(app, leader string) (check func() error, release func(), err error)
	// Delete deletes the instance app.
	Delete func(app string) error
	// Now is time.Now unless a test sets it.
	Now func() time.Time
}

// Reap deletes the copies that nothing needs. An error with one app does not stop
// the others.
func (r CopyReaper) Reap(c RetiredController) (deleted []string, err error) {
	found, err := r.leftovers(c, "")
	for app, leader := range found {
		ok, e := r.reap(c, app, leader)
		if ok {
			deleted = append(deleted, app)
		}
		err = errors.Join(err, e)
	}
	slices.Sort(deleted)
	return deleted, err
}

func (r CopyReaper) reap(c RetiredController, app, leader string) (bool, error) {
	check, release, err := r.Claim(app, leader)
	if errors.Is(err, ErrLocked) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer release()
	// A promote, a failover or a new resource can have come first.
	again, err := r.leftovers(c, app)
	if err != nil || again[app] != leader {
		return false, err
	}
	if err := check(); err != nil {
		return false, err
	}
	return true, r.Delete(app)
}

// leftovers returns the copies that nothing needs with the leader of each, or only
// that of the app one.
func (r CopyReaper) leftovers(c RetiredController, one string) (map[string]string, error) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	apps, err := c.AppList()
	if err != nil {
		return nil, fmt.Errorf("list the apps: %w", err)
	}
	resources, err := c.ResourceListAll()
	if err != nil {
		return nil, fmt.Errorf("list the resources: %w", err)
	}
	named := r.Copies.AddOns.Destroy(resources, "")
	if named.None() {
		return nil, nil // Nothing says that an instance has no resource.
	}
	byName := map[string]*ct.App{}
	var recorded []string
	for _, app := range apps {
		if !IsInstance(app, r.Copies.Instance) {
			continue
		}
		byName[app.Name] = app
		if app.Meta[MetaSwitch] != "" {
			s, err := SwitchOf(app)
			if err != nil {
				return nil, err
			}
			recorded = append(recorded, app.Name, s.Old.App, s.New.App)
		}
		for _, key := range r.Records {
			if app.Meta[key] != "" {
				recorded = append(recorded, app.Name, app.Meta[key])
			}
		}
	}
	out := map[string]string{}
	var errs []error
	for name, app := range byName {
		if one != "" && name != one || slices.Contains(recorded, name) || app.Meta["flynn-plugin"] == "true" ||
			app.CreatedAt == nil || now().Sub(*app.CreatedAt) < r.Grace || named.Named(name, app.ID) {
			continue
		}
		leader, err := r.unused(c, app, byName, named)
		if err != nil {
			errs = append(errs, fmt.Errorf("is %s in use: %w", name, err))
		} else if leader != "" {
			out[name] = leader
		}
	}
	return out, errors.Join(errs...)
}

// unused returns the leader of app when app is the copy of a swap that no app
// uses, and the leader has all of its data.
func (r CopyReaper) unused(c RetiredController, app *ct.App, byName map[string]*ct.App, named Destroy) (string, error) {
	rel, err := c.GetAppRelease(app.ID)
	if errors.Is(err, ct.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(rel.Env[r.Copies.LeaderEnv])
	leader := byName[name]
	if leader == nil || leader == app || !strings.EqualFold(strings.TrimSpace(rel.Env[r.Copies.RoleEnv]), "follower") ||
		r.Copies.Failover(rel.Env) || named.Named(rel.Env[r.Copies.AddOns.IDKey]) {
		return "", nil
	}
	if who, err := datastoreguard.ReferencingApp(datastoreguard.NewControllerSource(c), app.Name); err != nil || who != "" {
		return "", err
	}
	if up, err := appRuns(c, leader.ID, func(j *ct.Job) bool { return j.State == ct.JobStateUp }); err != nil || !up {
		return "", err
	}
	if ok, err := r.Serving(leader); err != nil || !ok {
		return "", err
	}
	return name, nil
}
