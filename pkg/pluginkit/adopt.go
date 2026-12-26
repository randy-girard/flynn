package pluginkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// AppController is the controller subset Adopt needs.
type AppController interface {
	GetApp(string) (*ct.App, error)
	UpdateApp(*ct.App) error
	GetAppRelease(string) (*ct.Release, error)
	GetFormation(appID, releaseID string) (*ct.Formation, error)
	CreateRelease(string, *ct.Release) error
	SetAppRelease(string, string) error
	ScaleAppRelease(string, string, ct.ScaleOptions) error
}

// Identity is the part of a plugin's instance record that names its app.
type Identity struct {
	App         string
	ServiceHost string
	TLSCA       string
}

// AdoptTLS names the release env of an instance's server TLS material.
type AdoptTLS struct {
	CAEnv, CertEnv, KeyEnv string
	// Issue returns a new CA, server certificate and key for the app.
	Issue func(app string) (ca, cert, key string, err error)
}

// Adoption moves a replacement instance app (started under a temporary
// name by an upgrade, image refresh, follower replace or switchover) onto
// the original resource name (Adopt), or makes a replica the primary while both
// apps keep their names (Promote).
type Adoption struct {
	// ProcessName is the instance process, scaled when a release lists none.
	ProcessName string
	// DefaultScale is used for an app with no running formation.
	DefaultScale ct.ScaleOptions
	// TLS, when set, reissues the server certificate for the original name.
	TLS *AdoptTLS
	// Stopped runs when the original is stopped and the replacement, still
	// under its own name, is not: has the replacement every write of the
	// original? An error undoes the switch.
	Stopped func() error
	// Prepare changes the release that the replacement restarts on, for
	// example from follower to primary. to is the original name.
	Prepare func(rel *ct.Release, to Identity) error
	// Verify is a last check on the replacement under the original name
	// (redis and mysql switchover: is it writable?). An error undoes every
	// step, unless Served says that clients can have used the replacement.
	Verify func(Identity) error

	// Resumable stores the Switch in the meta of the original app (MetaSwitch)
	// before the first step, and does not start when it cannot. It stays there
	// after a success, until the caller has done the rest and calls Done, and
	// after ErrUnsettled. Another job can then call Settle.
	Resumable bool
	// Note goes into Switch.Note.
	Note map[string]string
	// Holding runs before each step that changes a running app, for example
	// Lock.Check. After an error nothing more is done, also no undo: another
	// job may do that already.
	Holding func() error
	// Served tells whether clients can have used the replacement on s.Next. If
	// not, it makes sure that they never will. Without it an undo throws away
	// what clients wrote after the restart.
	Served func(s *Switch) (bool, error)
	// Back returns the release on which the replacement runs again after an
	// undo. "" leaves it stopped. Without it that is the release from before.
	Back func(s *Switch) (string, error)
}

// Switch is one run of an Adoption, with all that is needed to undo it.
type Switch struct {
	// Original is the name of the old app, and at the end that of the new one.
	Original string `json:"original"`
	// Retired is the name that the old app gets. Without it both keep theirs.
	Retired string `json:"retired,omitempty"`
	// Temp is the name of the new app before the switch.
	Temp string     `json:"temp"`
	Old  SwitchSide `json:"old"`
	New  SwitchSide `json:"new"`
	// Next is the release that the new app restarts on. It is empty until the
	// release exists, and then nothing runs on it yet.
	Next string            `json:"next,omitempty"`
	Note map[string]string `json:"note,omitempty"`
	At   time.Time         `json:"at"`

	// What a run in this process has not touched needs no undo.
	oldUntouched, newUntouched bool
}

// SwitchSide is an app as it was before the switch.
type SwitchSide struct {
	App string `json:"app,omitempty"`
	// Release is the current release, Running the one that the job is on. They
	// differ after a release that nothing was restarted for.
	Release string                       `json:"release,omitempty"`
	Running string                       `json:"running,omitempty"`
	Procs   map[string]int               `json:"procs,omitempty"`
	Tags    map[string]map[string]string `json:"tags,omitempty"`
}

// MetaSwitch has the Switch of a Resumable adoption. It is on the old app, or
// on the new one when there is no old app.
const MetaSwitch = "flynn-switch"

var (
	// ErrUnsettled says that a switch failed and is not undone. No app may be
	// deleted: which one has the data is open until Settle succeeds.
	ErrUnsettled = errors.New("the switch is not finished and not undone")
	// ErrKept says that the check of the replacement failed after clients could
	// use it. It stays in its new place, and the original stays stopped.
	ErrKept = errors.New("clients may have written to the new instance, so it stays")
	// errNotHolding wraps an error of Adoption.Holding.
	errNotHolding = errors.New("stopped in the middle")
)

const (
	// stopTimeout bounds each scale-down.
	stopTimeout = 60 * time.Second
	stepTries   = 3
)

var (
	// goneTimeout is how long a job can take to end after the scale-down.
	goneTimeout = 15 * time.Second
	stepPause   = time.Second
)

// Adopt renames the original app aside (<name>-retired1), gives the
// replacement the original name, and restarts it on a copy of its release
// with the temporary name replaced by the original in env, service and args
// (RES-08: with its original process counts and tags). On any error every
// step is undone: the rewritten release is stopped, the names go back, and
// both apps are scaled back to what they ran. The error says when that did not
// work. Adopt returns the retired name and next's adopted identity; on error or
// when there is nothing to do (no client, an empty or equal name) retired is ""
// and adopted is next. ErrKept is the exception: it comes with both. The
// retired app is stamped for RetiredReaper.
func (a Adoption) Adopt(c AppController, previous, next Identity) (retired string, adopted Identity, err error) {
	original := strings.TrimSpace(previous.App)
	temp := strings.TrimSpace(next.App)
	if c == nil || original == "" || temp == "" || original == temp {
		return "", next, nil
	}
	oldApp, err := c.GetApp(original)
	if err != nil || oldApp == nil {
		return "", next, notFound(err, "app %s not found", original)
	}
	retired = original + retiredSuffix
	if existing, lookupErr := c.GetApp(retired); lookupErr == nil && existing != nil {
		retired = fmt.Sprintf("%s%s-%d", original, retiredSuffix, time.Now().Unix()%100000)
	}
	adopted, err = a.run(c, &Switch{Original: original, Retired: retired, Temp: temp}, oldApp, next)
	if err != nil && !errors.Is(err, ErrKept) {
		return "", next, err
	}
	return retired, adopted, err
}

// Promote stops the app previous and restarts next, a replica, on a copy of
// its release that Prepare turns into that of a primary. Both keep their names.
// Without previous.App there is only the restart. Errors are those of Adopt.
func (a Adoption) Promote(c AppController, previous, next Identity) error {
	original, temp := strings.TrimSpace(previous.App), strings.TrimSpace(next.App)
	if c == nil || temp == "" || original == temp {
		return errors.New("nothing to promote")
	}
	var oldApp *ct.App
	if original != "" {
		var err error
		if oldApp, err = c.GetApp(original); err != nil || oldApp == nil {
			return notFound(err, "app %s not found", original)
		}
	}
	_, err := a.run(c, &Switch{Original: original, Temp: temp}, oldApp, next)
	return err
}

func (a Adoption) run(c AppController, s *Switch, oldApp *ct.App, next Identity) (Identity, error) {
	newApp, err := c.GetApp(s.Temp)
	if err != nil || newApp == nil {
		return next, notFound(err, "app %s not found", s.Temp)
	}
	replica, err := c.GetAppRelease(newApp.ID)
	if err != nil || replica == nil {
		return next, notFound(err, "app %s has no release", s.Temp)
	}
	if s.New, err = a.side(c, newApp.ID, replica); err != nil {
		return next, err
	}
	if oldApp != nil {
		s.Old.App = oldApp.ID
		rel, relErr := c.GetAppRelease(oldApp.ID)
		switch {
		case relErr == nil && rel != nil && rel.ID != "":
			if s.Old, err = a.side(c, oldApp.ID, rel); err != nil {
				return next, err
			}
		case a.Resumable:
			return next, notFound(relErr, "app %s has no release", s.Original)
		}
	}
	s.Note, s.At = a.Note, time.Now().UTC()
	s.oldUntouched, s.newUntouched = true, true
	if a.Resumable {
		if err := a.save(c, s); err != nil {
			return next, fmt.Errorf("nothing was changed: record the switch: %w", err)
		}
	}
	adopted, err := a.forward(c, s, replica, next)
	if err == nil {
		return adopted, nil
	}
	if errors.Is(err, errNotHolding) {
		return next, fmt.Errorf("%w: %w", ErrUnsettled, err)
	}
	kept, settleErr := a.Settle(c, s)
	switch {
	case settleErr != nil && a.Resumable:
		return next, fmt.Errorf("%w: %w; %w", ErrUnsettled, err, settleErr)
	case settleErr != nil:
		return next, fmt.Errorf("%w; the undo failed too: %w", err, settleErr)
	case kept:
		return adopted, fmt.Errorf("%w: %w", ErrKept, err)
	}
	return next, err
}

// side is app before the switch. Its job can be on another release than rel,
// the current one.
func (a Adoption) side(c AppController, app string, rel *ct.Release) (SwitchSide, error) {
	s := SwitchSide{App: app, Release: rel.ID, Running: rel.ID}
	jobs, listed, err := occupyingJobs(c, app)
	if err != nil {
		return s, fmt.Errorf("list the jobs of %s: %w", app, err)
	}
	if listed && len(jobs) > 0 && jobs[0].ReleaseID != "" {
		s.Running = jobs[0].ReleaseID
	} else if len(jobs) == 0 {
		// The host may be dead. When it is back, the scheduler starts what the
		// formation says.
		lister, ok := c.(interface {
			FormationList(string) ([]*ct.Formation, error)
		})
		if ok {
			formations, err := lister.FormationList(app)
			if err != nil {
				return s, fmt.Errorf("list the formations of %s: %w", app, err)
			}
			for _, f := range formations {
				if f != nil && processes(f) > 0 {
					s.Running = f.ReleaseID
				}
			}
		}
	}
	up := a.originalScale(c, app, s.Running)
	s.Procs, s.Tags = up.Processes, up.Tags
	return s, nil
}

func (a Adoption) scaleOf(s SwitchSide) ct.ScaleOptions {
	opts := a.DefaultScale
	if len(s.Procs) > 0 {
		opts.Processes = s.Procs
	}
	if len(s.Tags) > 0 {
		opts.Tags = s.Tags
	}
	return opts
}

func (a Adoption) holding() error {
	if a.Holding == nil {
		return nil
	}
	if err := a.Holding(); err != nil {
		return fmt.Errorf("%w: %w", errNotHolding, err)
	}
	return nil
}

func (a Adoption) forward(c AppController, s *Switch, replica *ct.Release, next Identity) (Identity, error) {
	if err := a.holding(); err != nil {
		return next, err
	}
	if s.Old.Release != "" {
		// From here on an error starts the original again, also when only the
		// answer of the scale-down is missing (DATA-21).
		s.oldUntouched = false
		if err := a.stop(c, s.Old.App, s.Old.Running); err != nil {
			return next, fmt.Errorf("stop %s: %w", s.Original, err)
		}
	}
	if a.Stopped != nil {
		if err := a.Stopped(); err != nil {
			return next, err
		}
	}
	if err := a.holding(); err != nil {
		return next, err
	}
	s.newUntouched = false
	if err := a.stop(c, s.New.App, s.New.Running); err != nil {
		return next, fmt.Errorf("stop %s: %w", s.Temp, err)
	}
	rewritten, adopted := cloneRelease(replica), next
	if s.Retired != "" {
		if err := rename(c, s.Old.App, s.Retired, func(meta map[string]string) { stampRetired(meta, time.Now()) }); err != nil {
			return next, fmt.Errorf("rename %s to %s: %w", s.Original, s.Retired, err)
		}
		var err error
		if rewritten, err = a.RewriteRelease(replica, s.Temp, s.Original); err != nil {
			return next, err
		}
		adopted = a.adopted(next, rewritten, s.Temp, s.Original)
	}
	if a.Prepare != nil {
		if err := a.Prepare(rewritten, adopted); err != nil {
			return next, err
		}
	}
	if err := c.CreateRelease(s.New.App, rewritten); err != nil {
		return next, err
	}
	s.Next = rewritten.ID
	if a.Resumable {
		// Whoever undoes this must know the release before it can run.
		if err := again(func() error { return a.save(c, s) }); err != nil {
			return next, fmt.Errorf("record the new release: %w", err)
		}
	}
	if err := c.SetAppRelease(s.New.App, rewritten.ID); err != nil {
		return next, err
	}
	if s.Retired != "" {
		if err := rename(c, s.New.App, s.Original, nil); err != nil {
			return next, fmt.Errorf("rename %s to %s: %w", s.Temp, s.Original, err)
		}
	}
	if err := a.holding(); err != nil {
		return next, err
	}
	if err := c.ScaleAppRelease(s.New.App, rewritten.ID, a.scaleOf(s.New)); err != nil {
		return adopted, err
	}
	if a.Verify != nil {
		if err := a.Verify(adopted); err != nil {
			return adopted, err
		}
	}
	return adopted, nil
}

// Settle ends a switch that failed or whose job died. It undoes the switch,
// except when clients can have used the new instance (Served): then every step
// was done, kept is true, and the caller does what it does after a success.
// Settle can run again after an error, in any job.
func (a Adoption) Settle(c AppController, s *Switch) (kept bool, err error) {
	if s.Next != "" && a.Served != nil && !deleted(c, s.New.App) {
		served, err := a.Served(s)
		if err != nil {
			return false, fmt.Errorf("find out whether clients used %s: %w", s.Next, err)
		}
		if served {
			return true, nil
		}
	}
	return false, a.undo(c, s)
}

// undo puts both apps back. It tries every step, because the original can
// serve also when, for example, a rename fails. When the new app was deleted,
// the original is the only copy left, and there is nothing else to put back.
func (a Adoption) undo(c AppController, s *Switch) error {
	var errs []error
	onNew := func(step func() error) error {
		return again(func() error {
			if deleted(c, s.New.App) {
				return nil
			}
			return step()
		})
	}
	note := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	if err := a.holding(); err != nil {
		return err
	}
	if s.Next != "" {
		// Both may register under the same service name, so the new instance has
		// to be gone before the original starts.
		if err := onNew(func() error { return a.stop(c, s.New.App, s.Next) }); err != nil {
			err = fmt.Errorf("stop the new instance: %w", err)
			if a.Resumable {
				return err
			}
			// Nobody comes back to this switch. An original that stays stopped is
			// worse than an instance that the host may still have to stop.
			errs = append(errs, err)
		}
	}
	if s.Retired != "" && !s.newUntouched {
		note("rename the new instance back", onNew(func() error {
			app, err := c.GetApp(s.New.App)
			if err != nil || app.Name != s.Original {
				return err
			}
			return rename(c, s.New.App, s.Temp, nil)
		}))
		note("rename the original back", again(func() error {
			return rename(c, s.Old.App, s.Original, func(meta map[string]string) { delete(meta, MetaRetiredAt) })
		}))
	}
	// The next steps start the current releases. A job that is still on the
	// release from before would run next to them, under the same name.
	startOld, startNew := !s.oldUntouched && s.Old.Release != "", !s.newUntouched
	for _, side := range []struct {
		SwitchSide
		what  string
		start *bool
		try   func(func() error) error
	}{{s.Old, "the original", &startOld, again}, {s.New, "the new instance", &startNew, onNew}} {
		if !*side.start {
			continue
		}
		if err := a.holding(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := side.try(func() error { return a.leave(c, side.SwitchSide) }); err != nil {
			note("stop "+side.what+" on its old release", err)
			*side.start = false
		}
	}
	if err := a.holding(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if startOld {
		note("set the release of the original", again(func() error { return c.SetAppRelease(s.Old.App, s.Old.Release) }))
		note("start the original", again(func() error { return c.ScaleAppRelease(s.Old.App, s.Old.Release, a.scaleOf(s.Old)) }))
	}
	if startNew {
		note("start the new instance as before", onNew(func() error {
			back := s.New.Release
			if a.Back != nil {
				var err error
				if back, err = a.Back(s); err != nil {
					return err
				}
			}
			if err := c.SetAppRelease(s.New.App, firstOf(back, s.New.Release)); err != nil || back == "" {
				return err
			}
			return c.ScaleAppRelease(s.New.App, back, a.scaleOf(s.New))
		}))
	}
	if len(errs) == 0 && a.Resumable {
		note("remove the record of the switch", a.Done(c, firstOf(s.Old.App, s.New.App)))
	}
	return errors.Join(errs...)
}

// leave stops the job on side.Running when the undo starts another release.
func (a Adoption) leave(c AppController, side SwitchSide) error {
	if side.Running == "" || side.Running == side.Release {
		return nil
	}
	err := a.stop(c, side.App, side.Running)
	if err != nil && !a.Resumable && wantsNone(c, side.App, side.Running) {
		// Only the host still has to end the job. Nobody comes back to this
		// switch, and an app that stays stopped is worse.
		return nil
	}
	return err
}

// deleted tells whether app is gone, and with it its jobs.
func deleted(c AppController, app string) bool {
	_, err := c.GetApp(app)
	return errors.Is(err, ct.ErrNotFound)
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// again repeats a step of an undo, which has nobody to fall back on.
func again(step func() error) (err error) {
	for try := range stepTries {
		if try > 0 {
			time.Sleep(stepPause)
		}
		if err = step(); err == nil {
			return nil
		}
	}
	return err
}

// stop scales release down and makes sure that the app has no job left, on any
// release. The formations and the jobs count, not the answer of the scale-down:
// it fails for example when the event stream breaks, after the controller did
// its part.
func (a Adoption) stop(c AppController, app, release string) error {
	// down has the last error of each release that the scheduler may still run.
	down := map[string]error{}
	if err := a.scaleDown(c, app, release); err != nil {
		down[release] = err
	}
	seen := map[string]bool{release: true}
	for deadline := time.Now().Add(goneTimeout); ; time.Sleep(stepPause) {
		jobs, listed, left := occupyingJobs(c, app)
		if !listed {
			return down[release]
		}
		for _, j := range jobs {
			if j.ReleaseID != "" && !seen[j.ReleaseID] {
				seen[j.ReleaseID], down[j.ReleaseID] = true, a.scaleDown(c, app, j.ReleaseID)
			}
		}
		for id, err := range down {
			if err == nil || wantsNone(c, app, id) {
				delete(down, id)
			}
		}
		if left == nil && len(jobs) > 0 {
			left = fmt.Errorf("job %s of release %s is %s", jobs[0].ID, jobs[0].ReleaseID, jobs[0].State)
		}
		if left == nil && len(down) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			errs := make([]error, 0, len(down)+1)
			for _, err := range down {
				errs = append(errs, err)
			}
			return errors.Join(append(errs, left)...)
		}
		for id := range down {
			down[id] = a.scaleDown(c, app, id)
		}
	}
}

// wantsNone tells whether the scheduler has no reason to start a job of
// release. A release without a formation never had one.
func wantsNone(c AppController, app, release string) bool {
	f, err := c.GetFormation(app, release)
	if err != nil {
		return errors.Is(err, ct.ErrNotFound)
	}
	return f != nil && processes(f) == 0
}

func processes(f *ct.Formation) (n int) {
	for _, count := range f.Processes {
		n += count
	}
	return n
}

func (a Adoption) scaleDown(c AppController, app, release string) error {
	f, err := c.GetFormation(app, release)
	procs := map[string]int{a.ProcessName: 0}
	if err == nil && f != nil && len(f.Processes) > 0 {
		procs = map[string]int{}
		for name := range f.Processes {
			procs[name] = 0
		}
	}
	timeout := stopTimeout
	return c.ScaleAppRelease(app, release, ct.ScaleOptions{Processes: procs, Timeout: &timeout})
}

// occupyingJobs are the jobs of app that run or can still run. listed is false
// for a controller that has no JobList.
func occupyingJobs(c AppController, app string) (jobs []*ct.Job, listed bool, err error) {
	lister, ok := c.(interface {
		JobList(string) ([]*ct.Job, error)
	})
	if !ok {
		return nil, false, nil
	}
	all, err := lister.JobList(app)
	for _, j := range all {
		if j != nil && occupies(j.State) {
			jobs = append(jobs, j)
		}
	}
	return jobs, true, err
}

func occupies(state ct.JobState) bool {
	switch state {
	case ct.JobStatePending, ct.JobStateStarting, ct.JobStateUp, ct.JobStateStopping:
		return true
	}
	return false
}

// rename gives app a name and changes its meta in the same update.
func rename(c AppController, app, name string, change func(map[string]string)) error {
	return updateApp(c, app, func(a *ct.App) error {
		a.Name = name
		if change != nil {
			change(a.Meta)
		}
		return nil
	})
}

func updateApp(c AppController, id string, change func(*ct.App) error) error {
	app, err := c.GetApp(id)
	if err != nil || app == nil {
		return notFound(err, "app %s not found", id)
	}
	before := *app
	app.Meta = make(map[string]string, len(before.Meta)+1)
	for k, v := range before.Meta {
		app.Meta[k] = v
	}
	if err = change(app); err == nil {
		err = c.UpdateApp(app)
	}
	if err != nil {
		*app = before
	}
	return err
}

func (a Adoption) save(c AppController, s *Switch) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return updateApp(c, firstOf(s.Old.App, s.New.App), func(app *ct.App) error {
		other, err := SwitchOf(app)
		if err != nil {
			return err
		}
		if other != nil && !other.At.Equal(s.At) {
			return fmt.Errorf("a switch of %s from %s is not settled yet", app.Name, other.At.Format(time.RFC3339))
		}
		app.Meta[MetaSwitch] = string(data)
		return nil
	})
}

// Done removes the record of a Resumable switch from app: the retired app, the
// stopped primary of Promote, or its replica when there was no primary. When
// the app was deleted, its record is gone too.
func (a Adoption) Done(c AppController, app string) error {
	return again(func() error {
		err := updateApp(c, app, func(app *ct.App) error {
			delete(app.Meta, MetaSwitch)
			return nil
		})
		if errors.Is(err, ct.ErrNotFound) {
			return nil
		}
		return err
	})
}

// SwitchOf returns the switch that is recorded on app, or nil.
func SwitchOf(app *ct.App) (*Switch, error) {
	if app == nil || app.Meta[MetaSwitch] == "" {
		return nil, nil
	}
	s := &Switch{}
	if err := json.Unmarshal([]byte(app.Meta[MetaSwitch]), s); err != nil {
		return nil, fmt.Errorf("%s of app %s: %w", MetaSwitch, app.Name, err)
	}
	return s, nil
}

// adopted is next's identity once it runs on rel under the original name.
func (a Adoption) adopted(next Identity, rel *ct.Release, temp, original string) Identity {
	id := next
	id.App = original
	if strings.TrimSpace(id.ServiceHost) == "" {
		id.ServiceHost = "leader." + original + ".discoverd"
	} else {
		id.ServiceHost = strings.ReplaceAll(id.ServiceHost, temp, original)
	}
	if a.TLS != nil {
		if ca := strings.TrimSpace(rel.Env[a.TLS.CAEnv]); ca != "" {
			id.TLSCA = ca
		}
	}
	return id
}

func notFound(err error, format string, args ...any) error {
	if err != nil {
		return err
	}
	return fmt.Errorf(format, args...)
}

// originalScale is the scale to restore for an app's release: its current
// formation when it has running processes, else DefaultScale.
func (a Adoption) originalScale(c AppController, appID, releaseID string) ct.ScaleOptions {
	opts := a.DefaultScale
	f, err := c.GetFormation(appID, releaseID)
	if err != nil || f == nil {
		return opts
	}
	if processes(f) == 0 {
		return opts
	}
	procs := make(map[string]int, len(f.Processes))
	for name, n := range f.Processes {
		procs[name] = n
	}
	opts.Processes = procs
	if len(f.Tags) > 0 {
		opts.Tags = f.Tags
	}
	return opts
}

// RewriteRelease returns a copy of rel (no ID) with from replaced by to in
// env values, process args and a matching process service. With TLS set
// and server TLS material in the env it carries a new CA, certificate and
// key issued for to: the old certificate names the temporary app and the
// plugin verifies the host it dials (leader.<to>.discoverd).
func (a Adoption) RewriteRelease(rel *ct.Release, from, to string) (*ct.Release, error) {
	next := cloneRelease(rel)
	for k, v := range next.Env {
		next.Env[k] = strings.ReplaceAll(v, from, to)
	}
	for name, proc := range next.Processes {
		if proc.Service == from {
			proc.Service = to
		}
		if len(proc.Args) > 0 {
			args := append([]string(nil), proc.Args...)
			for i := range args {
				args[i] = strings.ReplaceAll(args[i], from, to)
			}
			proc.Args = args
		}
		next.Processes[name] = proc
	}
	if a.TLS != nil && a.TLS.Issue != nil && strings.TrimSpace(next.Env[a.TLS.CertEnv]) != "" {
		ca, cert, key, err := a.TLS.Issue(to)
		if err != nil {
			return nil, err
		}
		next.Env[a.TLS.CAEnv] = ca
		next.Env[a.TLS.CertEnv] = cert
		next.Env[a.TLS.KeyEnv] = key
	}
	return next, nil
}

// cloneRelease returns a copy without ID whose env and processes can change.
func cloneRelease(rel *ct.Release) *ct.Release {
	next := *rel
	next.ID = ""
	next.Env = make(map[string]string, len(rel.Env))
	for k, v := range rel.Env {
		next.Env[k] = v
	}
	next.Processes = make(map[string]ct.ProcessType, len(rel.Processes))
	for name, proc := range rel.Processes {
		next.Processes[name] = proc
	}
	return &next
}
