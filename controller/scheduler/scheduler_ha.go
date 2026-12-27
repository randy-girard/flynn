package main

import (
	"github.com/randy-girard/flynn/controller/placement"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/sirenia/ha"
)

// maybePromoteSireniaHA flips the platform postgres appliance to HA when the
// cluster has at least three active hosts. While split is on, that count is
// core hosts that are not shutting down, not every host. Releases are immutable, so
// SINGLETON=false is a new release at scale 1 (volume handoff), then a later
// pass scales the data process to 3 once that primary is running.
//
// The instance of an add-on is not an appliance, and neither is a user's app with the
// same variables (NEW-230). A tenant MongoDB app sets SINGLETON=true and is not
// flynn-plugin, so this loop used to flip it and scale straight to 3. That races
// provision. The plugin availability lease adds one member at a time.
func (s *Scheduler) maybePromoteSireniaHA() {
	if !s.IsLeader() || s.sireniaHostCount() < ha.MinHosts {
		return
	}
	seen := make(map[string]struct{})
	for _, f := range s.formations {
		if f == nil || f.App == nil || f.Release == nil || !f.Release.IsSirenia() {
			continue
		}
		if !f.App.System() || f.App.Plugin() || !utils.ReservedAppName(f.App.Name) {
			continue
		}
		appID := f.App.ID
		if _, ok := seen[appID]; ok {
			continue
		}
		procs := map[string]int(f.OriginalProcesses)
		if ha.NeedsEnvFlip(f.Release, procs) {
			if s.sireniaNonSingletonFormation(appID) != nil {
				seen[appID] = struct{}{}
				continue
			}
			log := s.logger.New("fn", "maybePromoteSireniaHA", "app", f.App.Name, "app.id", appID)
			log.Info("promoting singleton sirenia appliance to HA (env flip)")
			if err := s.promoteSireniaEnvFlip(f); err != nil {
				log.Error("error flipping SINGLETON", "err", err)
			}
			seen[appID] = struct{}{}
			continue
		}
		if ha.NeedsScale(f.Release, procs) {
			if s.sireniaSkipAutoscale(appID) {
				seen[appID] = struct{}{}
				continue
			}
			if !s.sireniaDataJobRunning(f) {
				continue
			}
			log := s.logger.New("fn", "maybePromoteSireniaHA", "app", f.App.Name, "app.id", appID)
			log.Info("scaling sirenia appliance to HA replica count")
			if err := s.scaleSireniaHA(f); err != nil {
				log.Error("error scaling sirenia to HA", "err", err)
			}
			seen[appID] = struct{}{}
		}
	}
}

// sireniaHostCount is activeHostCount while mixed. While split, only core
// hosts count, so app hosts added for user work do not promote platform Postgres.
func (s *Scheduler) sireniaHostCount() int {
	if s.placementMode() != placement.ModeSplit {
		return s.activeHostCount()
	}
	n := 0
	for _, host := range s.hosts {
		if host == nil || host.Shutdown {
			continue
		}
		if host.Tags[placement.TagRole] == placement.RoleCore {
			n++
		}
	}
	return n
}

func (s *Scheduler) sireniaNonSingletonFormation(appID string) *Formation {
	for _, f := range s.formations {
		if f == nil || f.App == nil || f.Release == nil || f.App.ID != appID {
			continue
		}
		if f.Release.IsSirenia() && !f.Release.IsSireniaSingleton() {
			data := ha.DataProcess(f.Release)
			if f.OriginalProcesses[data] > 0 {
				return f
			}
		}
	}
	return nil
}

func (s *Scheduler) sireniaDataJobRunning(f *Formation) bool {
	proc := ha.DataProcess(f.Release)
	for _, job := range s.jobs {
		if job.AppID != f.App.ID || job.ReleaseID != f.Release.ID || job.Type != proc {
			continue
		}
		if job.State == JobStateRunning {
			return true
		}
	}
	return false
}

// sireniaSkipAutoscale reports whether the scheduler must not force a
// formation to HA replica count. A rolling sirenia deploy keeps the old
// replica set (often already at DataCount) while incrementing the new
// release one peer at a time; autoscaling the new release to 3 mid-deploy
// starts extra asyncs and the sync-replacement wait never sees that job as
// the tail. The same skip applies when any formation of the app is already
// at HA count: the replica set exists, and a lagging formation is a deploy
// in progress rather than a singleton that still needs promotion.
func (s *Scheduler) sireniaSkipAutoscale(appID string) bool {
	active, maxData := 0, 0
	for _, f := range s.formations {
		if f == nil || f.App == nil || f.App.ID != appID || f.Release == nil || !f.Release.IsSirenia() {
			continue
		}
		n := f.OriginalProcesses[ha.DataProcess(f.Release)]
		if n > 0 {
			active++
		}
		if n > maxData {
			maxData = n
		}
	}
	return active > 1 || maxData >= ha.DataCount
}

func (s *Scheduler) promoteSireniaEnvFlip(f *Formation) error {
	newRel := ha.CloneWithoutSingleton(f.Release)
	if err := s.CreateRelease(f.App.ID, newRel); err != nil {
		return err
	}
	procs := copyProcMap(f.OriginalProcesses)
	if err := s.PutFormation(&ct.Formation{AppID: f.App.ID, ReleaseID: newRel.ID, Processes: procs}); err != nil {
		return err
	}
	if err := s.SetAppRelease(f.App.ID, newRel.ID); err != nil {
		return err
	}
	zeros := zeroProcMap(f.OriginalProcesses)
	if err := s.PutFormation(&ct.Formation{AppID: f.App.ID, ReleaseID: f.Release.ID, Processes: zeros}); err != nil {
		return err
	}
	newEF := *f.ExpandedFormation
	newEF.Release = newRel
	newEF.Processes = procs
	s.formations.Add(NewFormation(&newEF))
	f.SetProcesses(Processes(zeros))
	return nil
}

func (s *Scheduler) scaleSireniaHA(f *Formation) error {
	procs := ha.HAProcesses(f.Release, f.OriginalProcesses)
	if err := s.PutFormation(&ct.Formation{AppID: f.App.ID, ReleaseID: f.Release.ID, Processes: procs}); err != nil {
		return err
	}
	f.SetProcesses(Processes(procs))
	return nil
}

func copyProcMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func zeroProcMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for k := range in {
		out[k] = 0
	}
	return out
}
