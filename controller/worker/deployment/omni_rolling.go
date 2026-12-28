package deployment

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	worker "github.com/randy-girard/flynn/controller/worker/types"
)

// omniRollStep is one host in an omni one-down-one-up: stop old jobs except
// OldHostIDs (or all of them when OldZero), then start new jobs on NewHostIDs
// (or every host when ClearNewTags).
type omniRollStep struct {
	OldHostIDs   []string
	NewHostIDs   []string
	OldZero      bool
	ClearNewTags bool
}

func uniqueSortedHostIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func omniRollPlan(oldHosts, alreadyNew []string) []omniRollStep {
	oldHosts = uniqueSortedHostIDs(oldHosts)
	alreadyNew = uniqueSortedHostIDs(alreadyNew)
	if len(oldHosts) == 0 {
		return nil
	}
	steps := make([]omniRollStep, 0, len(oldHosts))
	for i := range oldHosts {
		remaining := append([]string{}, oldHosts[i+1:]...)
		newSet := uniqueSortedHostIDs(append(append([]string{}, alreadyNew...), oldHosts[:i+1]...))
		step := omniRollStep{NewHostIDs: newSet}
		if len(remaining) == 0 {
			step.OldZero = true
			step.ClearNewTags = true
			step.NewHostIDs = nil
		} else {
			step.OldHostIDs = remaining
		}
		steps = append(steps, step)
	}
	return steps
}

func (d *DeployJob) processIsOmni(typ string) bool {
	if d.newRelease != nil {
		if p, ok := d.newRelease.Processes[typ]; ok && p.Omni {
			return true
		}
	}
	if d.oldRelease != nil {
		if p, ok := d.oldRelease.Processes[typ]; ok && p.Omni {
			return true
		}
	}
	return false
}

func (d *DeployJob) processHostNetwork(typ string) bool {
	if d.newRelease != nil {
		if p, ok := d.newRelease.Processes[typ]; ok && p.HostNetwork {
			return true
		}
	}
	if d.oldRelease != nil {
		if p, ok := d.oldRelease.Processes[typ]; ok && p.HostNetwork {
			return true
		}
	}
	return false
}

func (d *DeployJob) oldReleaseStillActive() bool {
	if d.oldFormation == nil {
		return false
	}
	for _, n := range d.oldFormation.Processes {
		if n > 0 {
			return true
		}
	}
	return false
}

func jobHoldsHostPort(job *ct.Job) bool {
	if job == nil {
		return false
	}
	switch job.State {
	case ct.JobStatePending, ct.JobStateStarting, ct.JobStateUp, ct.JobStateStopping:
		return true
	default:
		return false
	}
}

func (d *DeployJob) omniHostIDs(typ, releaseID string) ([]string, error) {
	jobs, err := d.client.JobList(d.AppID)
	if err != nil {
		return nil, err
	}
	return omniHostIDsIn(jobs, typ, releaseID), nil
}

// omniHostIDsRetry is omniHostIDs for a one-off read of the roll, retried on
// a transient error for omniStopWaitLimit (EDGE-65).
func (d *DeployJob) omniHostIDsRetry(typ, releaseID string, log log15.Logger) ([]string, error) {
	var ids []string
	err := retryAPICall("omni roll: list "+typ+" jobs of release "+releaseID, omniStopWaitLimit, d.stop, log, func() (err error) {
		ids, err = d.omniHostIDs(typ, releaseID)
		return err
	})
	return ids, err
}

func omniHostIDsIn(jobs []*ct.Job, typ, releaseID string) []string {
	var ids []string
	for _, job := range jobs {
		if job == nil || job.ReleaseID != releaseID || job.Type != typ || job.HostID == "" {
			continue
		}
		if !jobHoldsHostPort(job) {
			continue
		}
		ids = append(ids, job.HostID)
	}
	return uniqueSortedHostIDs(ids)
}

// pinnedTags is tags with the pin to the hosts ids, or without a pin. The other tags are the user's.
// It is a new map: the formations and the deployment share the old one.
func pinnedTags(tags map[string]string, ids []string, clear bool) map[string]string {
	out := make(map[string]string, len(tags)+1)
	for k, v := range tags {
		if k != ct.FormationHostIDsTag {
			out[k] = v
		}
	}
	if !clear && len(ids) > 0 {
		out[ct.FormationHostIDsTag] = ct.EncodeHostIDsTag(ids)
	}
	return out
}

func (d *DeployJob) setFormationHostIDs(form *ct.Formation, typ string, ids []string, clear bool, processes int) {
	if form.Processes == nil {
		form.Processes = make(map[string]int)
	}
	form.Processes[typ] = processes
	if form.Tags == nil {
		form.Tags = make(map[string]map[string]string)
	}
	form.Tags[typ] = pinnedTags(form.Tags[typ], ids, clear)
}

func (d *DeployJob) scaleOmniOneDownOneUp(typ string, log log15.Logger) error {
	log = log.New("fn", "scaleOmniOneDownOneUp", "job.type", typ)
	log.Info("rolling omni process one host at a time")
	if d.Processes[typ] == 0 {
		return d.scaleOmniToZero(typ, log)
	}

	oldHosts, err := d.omniHostIDsRetry(typ, d.OldReleaseID, log)
	if err != nil {
		return err
	}
	alreadyNew, err := d.omniHostIDsRetry(typ, d.NewReleaseID, log)
	if err != nil {
		return err
	}
	d.noteOmniKnownHosts(oldHosts...)
	d.noteOmniKnownHosts(alreadyNew...)
	if d.processHostNetwork(typ) {
		// A listed host that runs neither release (the scheduler has not
		// placed the old job yet, or the host just joined) gets its new job
		// on the first step: nothing holds its ports, and the old formation
		// is pinned away from it from then on (EDGE-42).
		var targets []string
		err := retryAPICall("omni roll: list hosts for "+typ, omniStopWaitLimit, d.stop, log, func() (err error) {
			targets, _, err = d.omniTargetHosts(typ)
			return err
		})
		if err != nil {
			return err
		}
		held := make(map[string]struct{}, len(oldHosts)+len(alreadyNew))
		for _, id := range append(append([]string{}, oldHosts...), alreadyNew...) {
			held[id] = struct{}{}
		}
		for _, id := range targets {
			if _, ok := held[id]; !ok {
				log.Info("host runs no "+typ+" job yet, starting the new release there first", "host.id", id)
				alreadyNew = append(alreadyNew, id)
			}
		}
	}

	plan := omniRollPlan(oldHosts, alreadyNew)
	if len(plan) == 0 {
		return d.finishOmniRoll(typ, log)
	}

	for i, step := range plan {
		log.Info("omni roll step", "step", i+1, "old_hosts", step.OldHostIDs, "new_hosts", step.NewHostIDs, "old_zero", step.OldZero)

		if step.OldZero && !d.processHostNetwork(typ) {
			// Overlay omni (controller scheduler): never stop the last old
			// job until some new scheduler exists. Do not wait for every
			// cluster host (add-node node4 may not have the new job yet;
			// 30s of waiting for it blocked the upgrade). Host-network
			// omni (router) still stops first so :80/:443 can bind.
			haveNew, err := d.omniHostIDsRetry(typ, d.NewReleaseID, log)
			if err != nil {
				return err
			}
			if len(haveNew) == 0 {
				if err := d.scaleNewOmni(typ, nil, true, nil, log); err != nil {
					return err
				}
			} else {
				d.setFormationHostIDs(d.newFormation, typ, nil, true, d.Processes[typ])
				if err := d.scaleNewReleaseWait(false); err != nil {
					log.Error("error clearing new omni host tags", "err", err)
					return err
				}
				// Start first: the new job on the last host serves
				// before its old one stops (EDGE-42).
				if err := d.waitNewOmniJobsUp(typ, nil, true, log); err != nil {
					return err
				}
			}
			d.setFormationHostIDs(d.oldFormation, typ, nil, true, 0)
			if err := d.scaleOldRelease(false); err != nil {
				log.Error("error scaling old omni formation to zero", "err", err)
				return err
			}
			if err := d.waitOldOmniJobsStopped(typ, nil, log); err != nil {
				return err
			}
			continue
		}

		oldCount := d.Processes[typ]
		if step.OldZero {
			oldCount = 0
		}
		d.setFormationHostIDs(d.oldFormation, typ, step.OldHostIDs, step.OldZero, oldCount)
		// NoWait: ScaleAppRelease waits for ScaleRequest complete, and the
		// scheduler still counts stopping jobs as running, so a leftover
		// router/scheduler can block the whole deploy timeout (HA pass 2
		// sat 600s here and never reached force-stop). Put the formation
		// and wait on JobList + DeleteJob instead.
		if err := d.scaleOldRelease(false); err != nil {
			log.Error("error scaling old omni formation", "err", err)
			return err
		}
		if err := d.waitOldOmniJobsStopped(typ, step.OldHostIDs, log); err != nil {
			return err
		}
		if err := d.scaleNewOmni(typ, step.NewHostIDs, step.ClearNewTags, step.NewHostIDs, log); err != nil {
			return err
		}
	}

	return d.finishOmniRoll(typ, log)
}

// scaleOmniToZero is the roll of a type that the app has at 0: there is no job to wait for.
func (d *DeployJob) scaleOmniToZero(typ string, log log15.Logger) error {
	_, exists := d.newRelease.Processes[typ]
	_, pinned := d.newFormation.Tags[typ][ct.FormationHostIDsTag]
	if exists && (d.newFormation.Processes[typ] != 0 || pinned) {
		d.setFormationHostIDs(d.newFormation, typ, nil, true, 0)
		if err := d.scaleNewReleaseWait(false); err != nil {
			log.Error("error scaling new omni formation to zero", "err", err)
			return err
		}
	}
	if d.oldFormation.Processes[typ] != 0 {
		d.setFormationHostIDs(d.oldFormation, typ, nil, true, 0)
		if err := d.scaleOldRelease(false); err != nil {
			log.Error("error scaling old omni formation to zero", "err", err)
			return err
		}
	}
	return nil
}

// scaleNewOmni pins (or, with clear, unpins) the new formation and waits
// for the new jobs on waitHosts to serve. Clearing the pins is the roll's
// last step, so it also waits for every host the roll must cover.
func (d *DeployJob) scaleNewOmni(typ string, hostIDs []string, clear bool, waitHosts []string, log log15.Logger) error {
	d.setFormationHostIDs(d.newFormation, typ, hostIDs, clear, d.Processes[typ])
	if err := d.scaleNewReleaseWait(false); err != nil {
		log.Error("error scaling new omni formation", "err", err)
		return err
	}
	return d.waitNewOmniJobsUp(typ, waitHosts, clear, log)
}

func (d *DeployJob) finishOmniRoll(typ string, log log15.Logger) error {
	_, pinned := d.newFormation.Tags[typ][ct.FormationHostIDsTag]
	if d.newFormation.Processes[typ] != d.Processes[typ] || pinned {
		if err := d.scaleNewOmni(typ, nil, true, nil, log); err != nil {
			return err
		}
	}
	if d.oldFormation.Processes[typ] != 0 {
		d.setFormationHostIDs(d.oldFormation, typ, nil, true, 0)
		if err := d.scaleOldRelease(false); err != nil {
			log.Error("error scaling old omni formation to zero", "err", err)
			return err
		}
		if err := d.waitOldOmniJobsStopped(typ, nil, log); err != nil {
			return err
		}
	}
	// The roll is complete only when every host it must cover runs a
	// serving job of the new release (EDGE-42). The waits above saw them
	// already, so this normally answers on its first poll.
	return d.waitNewOmniJobsUp(typ, nil, true, log)
}

func leftoverOmniJobs(jobs []*ct.Job, oldReleaseID, typ string, allowed map[string]struct{}) []*ct.Job {
	var leftover []*ct.Job
	for _, job := range jobs {
		if job == nil || job.ReleaseID != oldReleaseID || job.Type != typ {
			continue
		}
		if !jobHoldsHostPort(job) {
			continue
		}
		if _, ok := allowed[job.HostID]; ok {
			continue
		}
		leftover = append(leftover, job)
	}
	return leftover
}

func jobStopID(job *ct.Job) string {
	if job == nil {
		return ""
	}
	if job.UUID != "" {
		return job.UUID
	}
	return job.ID
}

// omniForceStopAfter is how long waitOldOmniJobsStopped waits for a graceful
// stop before DeleteJob on leftovers. Scheduler/router jobs that sit in
// stopping/up after formation=0 block the next host's omni start.
var omniForceStopAfter = 8 * time.Second

// omniStopWaitLimit caps leftover waiting. The deploy timeout is not a
// substitute for stopping jobs; local smoke should finish this in seconds.
var omniStopWaitLimit = 30 * time.Second

var omniStopPoll = 200 * time.Millisecond

// omniPortReleaseSettle is a brief pause after DeleteJob so host-network
// ports (:80/:443) can unbind before the replacement omni job starts.
var omniPortReleaseSettle = time.Second

func (d *DeployJob) waitOldOmniJobsStopped(typ string, remainingHosts []string, log log15.Logger) error {
	allowed := make(map[string]struct{}, len(remainingHosts))
	for _, id := range remainingHosts {
		allowed[id] = struct{}{}
	}
	started := time.Now()
	deadline := started.Add(omniStopWaitLimit)
	var lastForce time.Time
	polls := newMissedPolls("omni roll: waiting for old "+typ+" jobs to stop", "JobList")
	// hosts is what the last answered poll saw; nil until one answers.
	var hosts []string
	for {
		jobs, err := d.client.JobList(d.AppID)
		if err != nil {
			// A missed poll (EDGE-65): one timed-out JobList ended the
			// controller deploy c7b6063a right after its last old
			// scheduler was scaled to zero.
			if err := polls.miss(err, deadline, log); err != nil {
				return err
			}
			if time.Now().After(deadline) {
				return polls.timedOut(fmt.Sprintf("timed out waiting for old %s jobs to stop on %v", typ, hostsOrUnknown(hosts, remainingHosts)))
			}
			select {
			case <-d.stop:
				return worker.ErrStopped
			case <-time.After(polls.wait(omniStopPoll)):
			}
			continue
		}
		polls.answered(log)
		leftover := leftoverOmniJobs(jobs, d.OldReleaseID, typ, allowed)
		if len(leftover) == 0 {
			return nil
		}
		hosts = make([]string, 0, len(leftover))
		for _, job := range leftover {
			hosts = append(hosts, job.HostID)
		}
		log.Info("waiting for old omni jobs to release host ports", "hosts", hosts)
		if time.Since(started) >= omniForceStopAfter && (lastForce.IsZero() || time.Since(lastForce) >= omniForceStopAfter) {
			forced := false
			for _, job := range leftover {
				id := jobStopID(job)
				if id == "" {
					continue
				}
				log.Warn("force-stopping leftover omni job", "job.id", id, "host.id", job.HostID, "job.state", job.State)
				err := d.client.DeleteJob(d.AppID, id)
				if err != nil && !leftoverJobReleasedOnHost(err) {
					log.Warn("force-stop leftover omni job failed", "job.id", id, "err", err)
					continue
				}
				// Host accepted the stop (or the job is already gone). Persist
				// down so a stale stopping/up JobList row cannot block the
				// next host. One-shot force-stop left pass 2 waiting forever.
				d.persistOmniJobReleased(job, log)
				forced = true
			}
			lastForce = time.Now()
			if forced {
				select {
				case <-d.stop:
					return worker.ErrStopped
				case <-time.After(omniPortReleaseSettle):
				}
			}
		}
		if time.Now().After(deadline) {
			return polls.timedOut(fmt.Sprintf("timed out waiting for old %s jobs to stop on %v", typ, hosts))
		}
		select {
		case <-d.stop:
			return worker.ErrStopped
		case <-time.After(omniStopPoll):
		}
	}
}

// hostsOrUnknown names the hosts a stop wait is about before any poll has
// answered.
func hostsOrUnknown(seen, remaining []string) string {
	if seen != nil {
		return fmt.Sprint(seen)
	}
	if len(remaining) > 0 {
		return fmt.Sprintf("hosts other than %v", remaining)
	}
	return "any host"
}

func leftoverJobReleasedOnHost(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already stopped") ||
		strings.Contains(msg, "unknown job") ||
		strings.Contains(msg, "not found")
}

func (d *DeployJob) persistOmniJobReleased(job *ct.Job, log log15.Logger) {
	if d == nil || d.client == nil || job == nil {
		return
	}
	down := *job
	down.State = ct.JobStateDown
	if err := d.client.PutJob(&down); err != nil && log != nil {
		log.Warn("could not persist omni job as down", "job.id", jobStopID(job), "err", err)
	}
}
