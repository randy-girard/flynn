package plugin

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

const strategySirenia = "sirenia"

// validateRemoveEnv refuses to remove what the manifest sets.
func (m *Manifest) validateRemoveEnv() error {
	set := slices.Concat(m.InjectEnv, m.GenerateEnv, slices.Collect(maps.Keys(m.Env)), slices.Collect(maps.Keys(m.ImageEnv)))
	for _, p := range m.Setup {
		set = append(set, p.Env)
	}
	for i, key := range m.RemoveEnv {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("%s: remove_env[%d] is empty", ManifestName, i)
		}
		if slices.Contains(set, key) {
			return fmt.Errorf("%s: remove_env[%d]: the manifest also sets %s", ManifestName, i, key)
		}
	}
	return nil
}

// removeLeftovers takes the keys of remove_env out of env, the one of an update from
// prev, and reports whether the app has to lose the strategy sirenia: the controller
// deploys no sirenia app without a database process. Both stay while a process that m
// does not have is in use, or when that is not known. Its data needs the old password,
// and going back to the old version needs both.
func (in *Installer) removeLeftovers(app *ct.App, m *Manifest, prev *ct.Release, env map[string]string) (leaveSirenia bool) {
	var keys, what []string
	for _, key := range m.RemoveEnv {
		if prev.Env[key] != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) > 0 {
		what = append(what, "the env "+strings.Join(keys, ", "))
	}
	leaveSirenia = app.Strategy == strategySirenia && !m.Record().Sirenia
	if leaveSirenia {
		what = append(what, "the strategy "+strategySirenia)
	}
	if len(what) == 0 {
		return false
	}
	if err := in.removedProcessesUnused(app, m, prev); err != nil {
		in.logf("%s keeps %s: %v. The next update looks again", app.Name, strings.Join(what, " and "), err)
		return false
	}
	for _, key := range keys {
		delete(env, key)
	}
	in.logf("removing %s from %s", strings.Join(what, " and "), app.Name)
	return leaveSirenia
}

// removedProcessesUnused is an error when a process type that m does not have is asked
// for, runs or has data. After an update that kept it, only SIRENIA_PROCESS and the old
// formations still name it.
func (in *Installer) removedProcessesUnused(app *ct.App, m *Manifest, prev *ct.Release) error {
	formations, err := in.Client.FormationList(app.ID)
	if err != nil {
		return fmt.Errorf("could not list its formations: %w", err)
	}
	removed := map[string]bool{prev.Env["SIRENIA_PROCESS"]: true}
	for typ := range prev.Processes {
		removed[typ] = true
	}
	for _, f := range formations {
		for typ := range f.Processes {
			removed[typ] = true
		}
	}
	delete(removed, "")
	for typ := range m.App.Processes {
		delete(removed, typ)
	}
	for _, f := range formations {
		for typ, n := range f.Processes {
			if removed[typ] && n > 0 {
				return fmt.Errorf("release %s runs the process %s, which this version does not have", f.ReleaseID, typ)
			}
		}
	}
	jobs, err := in.Client.JobList(app.ID)
	if err != nil {
		return fmt.Errorf("could not list its jobs: %w", err)
	}
	for _, j := range jobs {
		ended := j.State == ct.JobStateDown || j.State == ct.JobStateCrashed || j.State == ct.JobStateFailed
		if removed[j.Type] && !ended {
			return fmt.Errorf("job %s is %s for the process %s, which this version does not have", cmp.Or(j.ID, j.UUID), j.State, j.Type)
		}
	}
	volumes, err := in.Client.AppVolumeList(app.ID)
	if err != nil {
		return fmt.Errorf("could not list its volumes: %w", err)
	}
	for _, v := range volumes {
		if removed[v.JobType] && v.State != ct.VolumeStateDestroyed && v.DecommissionedAt == nil {
			return fmt.Errorf("volume %s has data of the process %s, which this version does not have", v.ID, v.JobType)
		}
	}
	return nil
}

// leaveSirenia gives app the strategy of m. The new release runs already, so a failure
// does not fail the update.
func (in *Installer) leaveSirenia(app *ct.App, m *Manifest) {
	strategy := cmp.Or(m.App.Strategy, "all-at-once")
	if err := in.Client.UpdateApp(&ct.App{ID: app.ID, Strategy: strategy}); err != nil {
		in.logf("%s still has the strategy %s, with which it cannot be deployed: %v. Run plugin:update again", app.Name, strategySirenia, err)
	}
}
