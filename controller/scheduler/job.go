package main

import (
	"sort"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/typeconv"
)

// JobState is a job's in-memory state
type JobState string

const (
	// JobStateStarting is a job's state when it has started in the cluster
	// (i.e. a host.StatusStarting event has been received)
	JobStateStarting JobState = "starting"

	// JobStateRunning is a job's state when it is running in the cluster
	// (i.e. a host.StatusRunning event has been received)
	JobStateRunning JobState = "running"

	// JobStateStopping is a job's state when a request has been made to
	// stop the job in the cluster
	JobStateStopping JobState = "stopping"

	// JobStateStopped is a job's state when it has stopped in the cluster
	// (i.e. either a host.StatusDone, host.StatusCrashed or
	// host.StatusFailed event has been received)
	JobStateStopped JobState = "stopped"

	// JobStatePending is a job's state when it is scheduled to start in
	// the future, either because it is a new job being started due to a
	// formation change, or is scheduled to replace a crashed job after a
	// backoff period
	JobStatePending JobState = "pending"

	// JobStateBlocked is a job's state when it cannot be scheduled due to
	// either having tags which don't match any hosts or having volumes on
	// hosts which are currently down
	JobStateBlocked JobState = "blocked"
)

// Job is an in-memory representation of a cluster job
type Job struct {
	// ID is used to track jobs in-memory and is the UUID part of the
	// cluster job's ID.
	//
	// We only use the UUID part due to the fact that a cluster job only
	// has a HostID once a host has been picked to run the job on, and we
	// need to track it before that happens.
	ID string `json:"id"`

	Type string `json:"type"`
	// Name is the short label (web.4821) shown in CLI and dashboards.
	Name      string `json:"name,omitempty"`
	AppID     string `json:"app_id"`
	ReleaseID string `json:"release_id"`

	// Reason is why this job is being started (start, restart, replace, scale).
	// Copied onto the host job as flynn-controller.reason for app logs/events.
	Reason string `json:"reason,omitempty"`

	Args []string `json:"args,omitempty"`

	// Owner is apps.owner_account for a compile. Empty is the shared bucket.
	Owner string `json:"owner,omitempty"`

	// createdAt is when the controller accepted the compile. Pending
	// admission orders by it. It is not a formation start time.
	createdAt time.Time

	// explicitVolumes are volume requests that do not come from a formation.
	// Compiles always request a new ephemeral /tmp.
	explicitVolumes []ct.VolumeReq

	// addJobFailedHost is the host whose AddJob last failed for this job.
	// The next placement prefers any other eligible host. Only the loop
	// reads or writes it.
	addJobFailedHost string

	// addJobFailures counts AddJob refusals in a row by addJobFailedHost.
	addJobFailures int

	// rebalanceOf is the ID of the stacked replica this job replaces
	// (see rebalance.go). Only the loop reads or writes it.
	rebalanceOf string

	// HostID is the ID of the host the job has been placed on, and is set
	// when a StartJob goroutine makes a placement request to the scheduler
	// loop
	HostID string `json:"host_id"`

	// layersAt is when the host last said that the job waits for image layers
	// (host.ActiveJob.LayersAt).
	layersAt *time.Time

	// placedAt is when the scheduler loop assigned HostID/JobID. A job that
	// is still pending a long time after placement never got a host event
	// (see resolveInactiveJobs).
	placedAt time.Time

	// JobID is the ID of the cluster job that this in-memory job
	// represents, and is set either by a StartJob goroutine when it makes
	// a placement request to the scheduler loop, or when an event is
	// received for a yet unknown job (e.g. one started by the controller)
	JobID string `json:"job_id"`

	// Formation is the formation this job belongs to
	Formation *Formation `json:"-"`

	// Volumes is a list of the job's assigned volumes
	Volumes []*Volume `json:"volumes,omitempty"`

	// Restarts is the number of times this job has been restarted and is
	// used to calculate the amount of time to wait before restarting the
	// job again when it stops (see scheduler.restartJob)
	Restarts uint `json:"restarts"`

	// restartTimer is a timer set when scheduling a job to start in the
	// future
	restartTimer *time.Timer

	// RunAt is the time we expect this job to be started at if it is the
	// restart of a crashed job.
	RunAt *time.Time `json:"run_at,omitempty"`

	// StartedAt is the time the job started in the cluster, assigned
	// whenever a host event is received for the job, and is used to sort
	// jobs when deciding which job to stop when a formation is scaled down
	StartedAt time.Time `json:"started_at"`

	// State is the job's current in-memory state and should only be
	// referenced from within the main scheduler loop
	State JobState `json:"state"`

	// metadata is the cluster job's metadata, assigned whenever a host
	// event is received for the job, and is used when persisting the job
	// to the controller
	metadata map[string]string

	// exitStatus is the job's exit status once it has stopped running
	exitStatus *int

	// hostError is the error from the host if the job fails to start
	hostError *string

	serviceFirstSeen *time.Time

	// plannedRestart is set when the scheduler stops this job on purpose
	// because it exceeded the cluster job restart interval, so restartJob
	// replaces it without counting a crash
	plannedRestart bool
}

// Tags returns the tags for the job's process type from the formation
func (j *Job) Tags() map[string]string {
	if j.Formation == nil {
		return nil
	}
	return j.Formation.Tags[j.Type]
}

// TagsMatchHost checks whether all of the job's tags match the corresponding
// host's tags. FormationHostIDsTag is matched against host.ID, not host.Tags,
// so omni rolling can pin a process to specific hosts without mutating
// discoverd host metadata.
func (j *Job) TagsMatchHost(host *Host) bool {
	return tagsMatchHost(j.Tags(), host)
}

func tagsMatchHost(tags map[string]string, host *Host) bool {
	if host == nil {
		return false
	}
	return ct.PlacementTagsMatchHost(tags, host.ID, host.Tags)
}

func (s *Scheduler) placementTags(j *Job) map[string]string {
	var runtime map[string]string
	if s != nil && s.profileTags != nil {
		runtime = s.profileTags[jobRuntimeProfileName(j)]
	}
	return ct.MergePlacementTags(j.Tags(), runtime)
}

func (s *Scheduler) jobMatchesHost(j *Job, host *Host) bool {
	if j == nil {
		return false
	}
	return tagsMatchHost(s.placementTags(j), host)
}

func (j *Job) VolumeRequests() []ct.VolumeReq {
	if j != nil && len(j.explicitVolumes) > 0 {
		return j.explicitVolumes
	}
	if j == nil || j.Formation == nil || j.Formation.Release == nil {
		return nil
	}
	proc := j.Formation.Release.Processes[j.Type]
	if len(proc.Volumes) > 0 {
		return proc.Volumes
	} else if proc.DeprecatedData {
		return []ct.VolumeReq{{Path: "/data"}}
	}
	return nil
}

func (j *Job) processType() (ct.ProcessType, bool) {
	if j == nil || j.Formation == nil || j.Formation.Release == nil {
		return ct.ProcessType{}, false
	}
	proc, ok := j.Formation.Release.Processes[j.Type]
	return proc, ok
}

// omniPerHost returns how many jobs of this omni type each host runs, and
// false when the type is not omni.
func (j *Job) omniPerHost() (int, bool) {
	proc, ok := j.processType()
	if !ok || !proc.Omni {
		return 0, false
	}
	return j.Formation.OriginalProcesses[j.Type], true
}

// isPersistentSingleton is a one-process job whose /data (or other) volume
// stays on the host. Redis, Kafka, ClickHouse, and plugin mysql/mongo are
// this shape. Sirenia HA (OriginalProcesses > 1) and omni jobs are not.
// A Sirenia rolling peer can still be a persistent singleton while
// OriginalProcesses is 1; spreadsAcrossHosts is what keeps that peer off
// the singleton score.
func (j *Job) isPersistentSingleton() bool {
	proc, ok := j.processType()
	if !ok || proc.Omni {
		return false
	}
	persistent := false
	for _, r := range j.VolumeRequests() {
		if !r.DeleteOnStop {
			persistent = true
			break
		}
	}
	if !persistent {
		return false
	}
	if j.Formation.OriginalProcesses != nil && j.Formation.OriginalProcesses[j.Type] > 1 {
		return false
	}
	return true
}

func (j *Job) Service() string {
	if j.Formation == nil {
		return ""
	}
	return j.Formation.Release.Processes[j.Type].Service
}

func (j *Job) IsRunning() bool {
	return j.State == JobStateStarting || j.State == JobStateRunning
}

func (j *Job) IsInFormation(key utils.FormationKey) bool {
	return j.State != JobStateStopped && j.State != JobStateStopping && j.Formation != nil && j.Formation.key() == key
}

func (j *Job) IsInApp(appID string) bool {
	return j.Formation != nil && j.Formation.key().AppID == appID
}

// noteLayers takes a report of the host that the job waits for image layers, and tells
// whether it is a new one. Reports can arrive in another order than they were sent.
func (j *Job) noteLayers(at *time.Time) bool {
	if at == nil || j.layersAt != nil && !at.After(*j.layersAt) {
		return false
	}
	j.layersAt = at
	return true
}

func (j *Job) ControllerJob() *ct.Job {
	job := &ct.Job{
		ID:        j.JobID,
		UUID:      j.ID,
		HostID:    j.HostID,
		AppID:     j.AppID,
		ReleaseID: j.ReleaseID,
		Type:      j.Type,
		Name:      j.Name,
		Meta:      utils.JobMetaFromMetadata(j.metadata),
		HostError: j.hostError,
		RunAt:     j.RunAt,
		Args:      j.Args,
		LayersAt:  j.layersAt,
	}
	ct.EnsureJobName(job)

	switch j.State {
	case JobStatePending:
		job.State = ct.JobStatePending
	case JobStateBlocked:
		job.State = ct.JobStateBlocked
	case JobStateStarting:
		job.State = ct.JobStateStarting
	case JobStateRunning:
		job.State = ct.JobStateUp
	case JobStateStopping:
		job.State = ct.JobStateStopping
	case JobStateStopped:
		job.State = ct.JobStateDown
	}

	job.VolumeIDs = make([]string, 0, len(j.Volumes))
	for _, vol := range j.Volumes {
		if vol == nil {
			continue
		}
		job.VolumeIDs = append(job.VolumeIDs, vol.ID)
	}

	if j.exitStatus != nil {
		job.ExitStatus = typeconv.Int32Ptr(int32(*j.exitStatus))
	}
	if j.Restarts > 0 {
		job.Restarts = typeconv.Int32Ptr(int32(j.Restarts))
	}

	return job
}

type Jobs map[string]*Job

// processTypeKey is an app and process type that has already had a
// non-blocked job. It replaces keeping every stopped job in memory so a
// later start is still a scale. Blocked jobs are not recorded.
type processTypeKey struct {
	appID string
	typ   string
}

// startReason is why the scheduler is adding jobs of this type: a first start,
// a scale-up of an existing formation, or a replacement for another release.
// Stopped/stopping jobs still count: one-down-one-up drains the old release
// before the new job is created, and that must be a scale-up, not a first start.
func (j Jobs) startReason(appID, releaseID, typ string) string {
	return j.startReasonSeen(appID, releaseID, typ, nil)
}

// startReasonSeen is startReason plus types whose stopped jobs have already
// been dropped from the map. A missing set behaves like startReason.
func (j Jobs) startReasonSeen(appID, releaseID, typ string, seen map[processTypeKey]struct{}) string {
	liveSame, liveOther := 0, 0
	knownType := false
	for _, job := range j {
		if job == nil || job.AppID != appID || job.Type != typ {
			continue
		}
		if job.State == JobStateBlocked {
			continue
		}
		knownType = true
		live := job.State != JobStateStopped && job.State != JobStateStopping
		if job.ReleaseID == releaseID {
			if live {
				liveSame++
			}
		} else if live {
			liveOther++
		}
	}
	if !knownType {
		if _, ok := seen[processTypeKey{appID, typ}]; ok {
			knownType = true
		}
	}
	if liveOther > 0 && liveSame == 0 {
		return host.JobReasonReplace
	}
	if liveSame > 0 || knownType {
		return host.JobReasonScale
	}
	return host.JobReasonStart
}

// WithFormationAndType returns a list of jobs which belong to the given
// formation and have the given type, ordered with the most recently started
// job first
func (j Jobs) WithFormationAndType(f *Formation, typ string) sortJobs {
	jobs := make(sortJobs, 0, len(j))
	for _, job := range j {
		if job.Formation == f && job.Type == typ {
			jobs = append(jobs, job)
		}
	}
	jobs.Sort()
	return jobs
}

// sortJobs sorts Jobs in reverse chronological order based on their StartedAt
// time. A job the host has created but not started yet has no StartedAt and
// sorts as the newest, so surplus stops pick it over a job already running.
type sortJobs []*Job

func (s sortJobs) Len() int { return len(s) }
func (s sortJobs) Less(i, j int) bool {
	if iz, jz := s[i].StartedAt.IsZero(), s[j].StartedAt.IsZero(); iz != jz {
		return iz
	}
	return s[i].StartedAt.Sub(s[j].StartedAt) > 0
}
func (s sortJobs) Swap(i, j int) { s[i], s[j] = s[j], s[i] }
func (s sortJobs) Sort()         { sort.Sort(s) }
func (s sortJobs) SortReverse()  { sort.Sort(sort.Reverse(s)) }

// builderHostCounts is how many compiles each host already has. Builds have
// no formation, so formation job counts stay empty and every compile would
// land on the first shuffled host.
func (j Jobs) builderHostCounts() map[string]int {
	counts := make(map[string]int)
	for _, job := range j {
		if job == nil || job.HostID == "" || !ct.IsBuilderProcessType(job.Type) {
			continue
		}
		if job.State == JobStateStopped || job.State == JobStateStopping {
			continue
		}
		counts[job.HostID]++
	}
	return counts
}

func (j Jobs) GetHostJobCounts(key utils.FormationKey, typ string) map[string]int {
	counts := make(map[string]int)
	for _, job := range j {
		if job.IsInFormation(key) && job.Type == typ && job.HostID != "" {
			counts[job.HostID]++
		}
	}
	return counts
}

// GetHostJobCountsByAppType counts running/starting jobs of typ for an app
// across releases. Sirenia HA must spread peers even when an old release
// still holds a host.
func (j Jobs) GetHostJobCountsByAppType(appID, typ string) map[string]int {
	counts := make(map[string]int)
	for _, job := range j {
		if job == nil || job.HostID == "" || job.AppID != appID || job.Type != typ {
			continue
		}
		if job.State == JobStateStopped || job.State == JobStateStopping {
			continue
		}
		counts[job.HostID]++
	}
	return counts
}

// spreadsAcrossHosts reports whether peers of this job's type must land on
// distinct hosts: multi-process formations and HA sirenia releases, which a
// rolling deploy scales up from 1.
func (j *Job) spreadsAcrossHosts() bool {
	f := j.Formation
	if f == nil {
		return false
	}
	if f.OriginalProcesses[j.Type] > 1 {
		return true
	}
	return f.ExpandedFormation != nil && f.Release.IsSirenia() && !f.Release.IsSireniaSingleton()
}

// isSireniaReplica reports whether this job is one of several peers that
// sirenia keeps equal. Other process types of the release are not.
func (j *Job) isSireniaReplica() bool {
	return j.spreadsAcrossHosts() && j.Formation.ExpandedFormation != nil && j.Formation.Release.IsSirenia() &&
		j.Type == j.Formation.Release.Env["SIRENIA_PROCESS"]
}

// formationHasPeerOnHost reports whether another running job of the same
// formation and type is on hostID.
func (s *Scheduler) formationHasPeerOnHost(job *Job, hostID string) bool {
	if job.Formation == nil || job.Formation.ExpandedFormation == nil {
		return false
	}
	key := job.Formation.key()
	for _, other := range s.jobs {
		if other == nil || other.ID == job.ID || other.HostID != hostID || other.Type != job.Type {
			continue
		}
		if other.IsInFormation(key) {
			return true
		}
	}
	return false
}

// spreadFormationWeight makes one peer of the placing formation outrank any
// number of peers from other releases of the same app.
const spreadFormationWeight = 1000

// GetHostSpreadCounts ranks hosts by running jobs of typ in the formation
// first, then by the app's jobs of typ across releases. A sirenia rolling
// deploy places each new peer while old peers that are about to stop still
// hold hosts; counting all releases equally let two new peers tie onto the
// same host and left a third host with no peer after the deploy.
func (j Jobs) GetHostSpreadCounts(key utils.FormationKey, typ string) map[string]int {
	counts := j.GetHostJobCountsByAppType(key.AppID, typ)
	for _, job := range j {
		if job == nil || job.HostID == "" || job.Type != typ || !job.IsInFormation(key) {
			continue
		}
		counts[job.HostID] += spreadFormationWeight
	}
	return counts
}

func (js Jobs) GetProcesses(key utils.FormationKey) Processes {
	procs := make(Processes)
	for _, j := range js {
		if j.IsInFormation(key) {
			procs[j.Type]++
		}
	}
	return procs
}

func (js Jobs) Add(j *Job) *Job {
	js[j.ID] = j
	return j
}

func (js Jobs) usedNames(appID string) []string {
	var out []string
	for _, job := range js {
		if job == nil || job.AppID != appID || job.Name == "" || job.State == JobStateStopped {
			continue
		}
		out = append(out, job.Name)
	}
	return out
}
