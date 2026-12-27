package updaterdeploy

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// hostInfraApps are persistent host-daemon jobs. Controller all-at-once
// cannot bind their host ports on every node at once. Image pull only
// fills layer-cache; resurrection Dup()s the old Mountspecs. Replace
// these jobs per-host after layers are on disk.
var hostInfraApps = []string{"discoverd", "flannel"}

type hostInfraHost interface {
	ID() string
	ListJobs() (map[string]host.ActiveJob, error)
	StopJob(id string) error
	AddJob(job *host.Job) error
}

// hostInfraReplaceTimeout is a var so tests can shorten it.
var hostInfraReplaceTimeout = 90 * time.Second

// hostInfraMaxExternalStops is how many started jobs may be stopped by
// someone else before the host is given up on. A scheduler with a stale
// formation stops each fresh job as scale-down; starting another every
// 100ms only produced hundreds of jobs and never converged.
const hostInfraMaxExternalStops = 3

// hostInfraRestartBackoff is the wait after the first externally stopped
// job; it doubles for each further stop.
var hostInfraRestartBackoff = 2 * time.Second

const hostInfraReleaseKey = "flynn-controller.release"

// Overridable so tests do not wait for a scheduler that does not exist.
var (
	hostInfraSchedulerGrace      = 20 * time.Second
	hostInfraFormationRetryDelay = 2 * time.Second
	hostInfraStopRetryWait       = 200 * time.Millisecond
	// hostInfraFormationBudget is how long a host-infra formation write is
	// retried. Replacing discoverd on every host makes the controller
	// database fail over, and PutFormation returned SQLSTATE 25006
	// (read-only transaction) for about a minute on the dev cluster, longer
	// than three tries.
	hostInfraFormationBudget = 3 * time.Minute
)

// hostInfraStopBudget is how long a transient StopJob may be retried.
// Three quick tries were not enough: stopping discoverd returned
// unknown_error for longer than that while the job was still listed,
// and the update aborted with the node missing discoverd.
const hostInfraStopBudget = 15 * time.Second

// HostInfraController is the controller API used to move discoverd/flannel
// onto a release that carries the pulled image.
type HostInfraController interface {
	GetApp(appID string) (*ct.App, error)
	GetAppRelease(appID string) (*ct.Release, error)
	GetArtifact(artifactID string) (*ct.Artifact, error)
	CreateArtifact(artifact *ct.Artifact) error
	AppReleaseList(appID string) ([]*ct.Release, error)
	CreateRelease(appID string, release *ct.Release) error
	GetFormation(appID, releaseID string) (*ct.Formation, error)
	PutFormation(formation *ct.Formation) error
	SetAppRelease(appID, releaseID string) error
}

// ReplaceHostInfraJobs stops discoverd/flannel on one host at a time and
// starts them with Mountspecs from the pulled image. Other hosts keep DNS
// and overlay. force replaces even when layer IDs already match.
//
// With a controller client, each app also moves to a release that uses the
// pulled image, so the scheduler restarts the new image after a reboot. The
// old formation drops one host at a time (flynn-avoid-host-ids) and the new
// formation picks it up (flynn-host-ids), so the two releases never share a
// host port.
func ReplaceHostInfraJobs(client HostInfraController, hosts []*cluster.Host, images map[string]*ct.Artifact, force bool, log log15.Logger) error {
	hosts = cluster.UniqueHosts(hosts)
	list := make([]hostInfraHost, 0, len(hosts))
	for _, h := range hosts {
		if h != nil {
			list = append(list, h)
		}
	}
	rollouts := make(map[string]*hostInfraRollout, len(hostInfraApps))
	if client != nil {
		for _, name := range hostInfraApps {
			img := images[name]
			if img == nil {
				continue
			}
			r, err := prepareHostInfraRollout(client, name, img, log)
			if err != nil {
				return err
			}
			rollouts[name] = r
		}
	}
	return replaceHostInfraJobs(list, images, rollouts, force, log)
}

func replaceHostInfraJobs(hosts []hostInfraHost, images map[string]*ct.Artifact, rollouts map[string]*hostInfraRollout, force bool, log log15.Logger) error {
	hosts = uniqueInfraHosts(hosts)
	if log != nil {
		log.Info("replacing persistent host-infra jobs", "hosts", len(hosts), "force", force)
	}
	for _, h := range hosts {
		for _, name := range hostInfraApps {
			img := images[name]
			if img == nil {
				continue
			}
			if err := replaceHostInfraOnHost(h, name, img, rollouts[name], force, log); err != nil {
				return err
			}
		}
	}
	for _, name := range hostInfraApps {
		if r := rollouts[name]; r.switching() {
			if err := r.finish(log); err != nil {
				return err
			}
		}
	}
	return nil
}

func replaceHostInfraOnHost(h hostInfraHost, name string, image *ct.Artifact, r *hostInfraRollout, force bool, log log15.Logger) error {
	jobs, err := h.ListJobs()
	if err != nil {
		return fmt.Errorf("list jobs on %s: %w", h.ID(), err)
	}
	switching := r.switching()
	release := r.targetReleaseID()
	want := artifactLayerIDs(image)
	// Prefer the job already on the target: a host can also list a job of a
	// superseded release, and picking that one first left the duplicate.
	old := findRunningHostInfraJobWithLayers(jobs, name, want, release)
	if old == nil || force {
		old = findRunningHostInfraJob(jobs, name)
	}
	if old == nil && !switching {
		if log != nil {
			log.Info("no running host-infra job to replace", "host", h.ID(), "app", name)
		}
		return nil
	}
	if old != nil && !force && hostInfraJobMatches(old, want, release) {
		if switching {
			if err := r.releaseHost(h.ID(), log); err != nil {
				return err
			}
			if err := r.adoptHost(h.ID(), log); err != nil {
				return err
			}
		}
		if err := r.stopZeroedReleaseJobs(h, name, log); err != nil {
			return err
		}
		if log != nil {
			log.Info("host-infra job already on pulled image", "host", h.ID(), "app", name)
		}
		return nil
	}
	source := old
	if source == nil {
		source = anyHostInfraJob(jobs, name)
	}
	var template *host.Job
	if source != nil {
		template = hostInfraReplacementJob(source, h.ID(), image, release)
	}
	if switching {
		if err := r.releaseHost(h.ID(), log); err != nil {
			return err
		}
	}
	if old != nil {
		if log != nil {
			log.Info("replacing host-infra job", "host", h.ID(), "app", name, "old", old.ID)
		}
		if err := stopHostInfraJob(h, old.ID, name); err != nil {
			return err
		}
	}
	adopted := false
	var adoptedAt time.Time
	// pendingID is the job we already handed to the host. ListJobs can lag
	// behind AddJob. Starting another job in that gap replaces flannel in a
	// loop and none of them stay running.
	var pendingID string
	externalStops := 0
	start := time.Now()
	deadline := start.Add(hostInfraReplaceTimeout)
	// A ListJobs that fails while the replacement starts is a missed poll
	// until the deadline (EDGE-65): the old job is already stopped, so
	// giving up here leaves the host without it.
	var listErr error
	var addErr error // of the last AddJob
	listFailures := 0
	for time.Now().Before(deadline) {
		jobs, err := h.ListJobs()
		if err != nil {
			if !isTransientHostStop(err) && !strings.Contains(err.Error(), "unexpected status 5") {
				return fmt.Errorf("list jobs on %s: %w", h.ID(), err)
			}
			listErr = err
			listFailures++
			if log != nil {
				log.Warn("missed host job list poll, retrying until the deadline", "host", h.ID(), "app", name, "attempt", listFailures,
					"waited", time.Since(start).Round(time.Millisecond), "budget", hostInfraReplaceTimeout, "err", err)
			}
			time.Sleep(hostInfraListRetryWait(listFailures))
			continue
		}
		if listErr != nil {
			if log != nil {
				log.Info("host job list answered again", "host", h.ID(), "app", name, "missed", listFailures)
			}
			listErr = nil
		}
		if j := findRunningHostInfraJobWithLayers(jobs, name, want, release); j != nil {
			if log != nil {
				log.Info("host-infra job running on pulled image", "host", h.ID(), "app", name, "job", j.ID)
			}
			return nil
		}
		if pendingID != "" {
			j, ok := jobs[pendingID]
			if !ok || j.Status == host.StatusStarting {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if j.Status == host.StatusRunning && j.Job != nil && hostInfraJobMatches(j.Job, want, release) {
				return nil
			}
			if j.Status == host.StatusDone || j.Status == host.StatusCrashed || j.Status == host.StatusFailed {
				externalStops++
				if log != nil {
					log.Warn("started host-infra job was stopped before it ran", "host", h.ID(), "app", name, "job", pendingID, "status", j.Status, "count", externalStops)
				}
				if externalStops >= hostInfraMaxExternalStops {
					return fmt.Errorf("%s on %s: %d started jobs were stopped right away (the scheduler may hold a stale formation for release %s)", name, h.ID(), externalStops, release)
				}
				if switching {
					// The scheduler stopped it as scale-down: make it apply
					// the formation again, then give it the grace to start
					// the job itself before starting another.
					if err := r.restore(log); err != nil {
						return err
					}
					adoptedAt = time.Now()
				}
				time.Sleep(hostInfraRestartBackoff << uint(externalStops-1))
			}
			pendingID = ""
		}
		stale := findStaleHostInfraJob(jobs, name, want, release)
		if stale != nil {
			if log != nil {
				log.Info("stopping scheduler restart on old host-infra image", "host", h.ID(), "app", name, "job", stale.ID)
			}
			_ = stopHostInfraJob(h, stale.ID, name)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if startingHostInfraJobWithLayers(jobs, name, want, release) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if switching {
			if !adopted {
				if err := r.adoptHost(h.ID(), log); err != nil {
					return err
				}
				adopted = true
				adoptedAt = time.Now()
				continue
			}
			if template == nil || time.Since(adoptedAt) < hostInfraSchedulerGrace {
				time.Sleep(250 * time.Millisecond)
				continue
			}
		}
		if msg := templateVolumeMissing(template, jobs, name); msg != "" {
			return fmt.Errorf("%s on %s: data volume is missing (%s)", name, h.ID(), msg)
		}
		job := hostInfraReplacementJob(template, h.ID(), image, release)
		if log != nil {
			log.Info("starting host-infra job", "host", h.ID(), "app", name, "job", job.ID)
		}
		if err := h.AddJob(job); err != nil {
			if volumeMissing(err) {
				return fmt.Errorf("%s on %s: %w", name, h.ID(), err)
			}
			if log != nil && (addErr == nil || addErr.Error() != err.Error()) {
				log.Error("host does not start the host-infra job, trying again", "host", h.ID(), "app", name, "job", job.ID, "err", err)
			}
			addErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		pendingID, addErr = job.ID, nil
		time.Sleep(100 * time.Millisecond)
	}
	if listErr != nil {
		return fmt.Errorf("%s on %s did not become running on pulled image after %s: list jobs failed %d times, after %s; last error: %w",
			name, h.ID(), hostInfraReplaceTimeout, listFailures, time.Since(start).Round(time.Millisecond), listErr)
	}
	if addErr != nil {
		return fmt.Errorf("%s on %s did not become running on pulled image after %s: the host does not start the job; last error: %w",
			name, h.ID(), hostInfraReplaceTimeout, addErr)
	}
	return fmt.Errorf("%s on %s did not become running on pulled image after %s", name, h.ID(), hostInfraReplaceTimeout)
}

// hostInfraListRetryWait backs off a failed ListJobs poll: 100 ms doubling
// to 2 s.
func hostInfraListRetryWait(failures int) time.Duration {
	d := 100 * time.Millisecond
	for i := 1; i < failures && d < 2*time.Second; i++ {
		d *= 2
	}
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	return d
}

func anyHostInfraJob(jobs map[string]host.ActiveJob, appName string) *host.Job {
	var found *host.Job
	for _, j := range jobs {
		if j.Job == nil || j.Job.Metadata["flynn-controller.app_name"] != appName {
			continue
		}
		found = j.Job
		if j.Status == host.StatusRunning || j.Status == host.StatusStarting {
			return j.Job
		}
	}
	return found
}

func uniqueInfraHosts(hosts []hostInfraHost) []hostInfraHost {
	seen := make(map[string]bool, len(hosts))
	out := make([]hostInfraHost, 0, len(hosts))
	for _, h := range hosts {
		if h == nil {
			continue
		}
		id := h.ID()
		if id != "" && seen[id] {
			continue
		}
		if id != "" {
			seen[id] = true
		}
		out = append(out, h)
	}
	return out
}

func jobStillActive(jobs map[string]host.ActiveJob, id string) bool {
	j, ok := jobs[id]
	if !ok || j.Job == nil {
		return false
	}
	return j.Status == host.StatusRunning || j.Status == host.StatusStarting
}

func isTransientHostStop(err error) bool {
	if err == nil {
		return false
	}
	// The host marks what it wants retried, such as a stop refused while
	// its state database is closing for a host update.
	if httphelper.IsRetryableError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "temporarily unavailable") ||
		strings.Contains(msg, "unknown_error") ||
		strings.Contains(msg, "something went wrong") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "use of closed") ||
		strings.Contains(msg, "eof")
}

// stopHostInfraJob retries StopJob on transient HTTP errors. A timeout
// after the job is already gone (Delete hung, then the container exited)
// is treated as success so one slow host does not abort the whole update.
// unknown_error is the host's generic 500. Stopping discoverd has returned
// that while the job was still listed; aborting there leaves the node
// without a replacement.
func stopHostInfraJob(h hostInfraHost, id, name string) error {
	deadline := time.Now().Add(hostInfraStopBudget)
	for {
		err := h.StopJob(id)
		if err == nil {
			return nil
		}
		jobs, listErr := h.ListJobs()
		if listErr == nil && !jobStillActive(jobs, id) {
			return nil
		}
		if !isTransientHostStop(err) || !time.Now().Before(deadline) {
			return fmt.Errorf("stop %s on %s: %w", name, h.ID(), err)
		}
		time.Sleep(hostInfraStopRetryWait)
	}
}

func volumeMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "volume") && strings.Contains(msg, "does not exist")
}

// templateVolumeMissing reports when the job we are about to start pins a
// volume that a previous start already found missing. Older failures for a
// different volume must not block a healthy replacement.
func templateVolumeMissing(template *host.Job, jobs map[string]host.ActiveJob, appName string) string {
	if template == nil || len(template.Config.Volumes) == 0 {
		return ""
	}
	for _, j := range jobs {
		if j.Job == nil || j.Error == nil || j.Status != host.StatusFailed {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] != appName || !volumeMissing(fmt.Errorf("%s", *j.Error)) {
			continue
		}
		for _, v := range template.Config.Volumes {
			if v.VolumeID != "" && strings.Contains(*j.Error, v.VolumeID) {
				return *j.Error
			}
		}
	}
	return ""
}

func hostInfraReplacementJob(old *host.Job, hostID string, image *ct.Artifact, releaseID string) *host.Job {
	newJob := old.Dup()
	newJob.ID = cluster.GenerateJobID(hostID, "")
	newJob.Mountspecs = nil
	utils.SetupMountspecs(newJob, []*ct.Artifact{image})
	if newJob.Config.Env == nil {
		newJob.Config.Env = map[string]string{}
	}
	newJob.Config.Env["FLYNN_JOB_ID"] = newJob.ID
	if newJob.Metadata == nil {
		newJob.Metadata = map[string]string{}
	}
	newJob.Metadata[host.MetaControllerReason] = host.JobReasonReplace
	if releaseID != "" {
		newJob.Metadata[hostInfraReleaseKey] = releaseID
	}
	return newJob
}

// hostInfraJobMatches reports whether job runs the wanted layers and, when
// releaseID is set, belongs to that controller release.
func hostInfraJobMatches(job *host.Job, want []string, releaseID string) bool {
	if !reflect.DeepEqual(jobLayerIDs(job), want) {
		return false
	}
	return releaseID == "" || job.Metadata[hostInfraReleaseKey] == releaseID
}

func findRunningHostInfraJob(jobs map[string]host.ActiveJob, appName string) *host.Job {
	for _, j := range jobs {
		if j.Job == nil || j.Status != host.StatusRunning {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] == appName {
			return j.Job
		}
	}
	return nil
}

func findRunningHostInfraJobWithLayers(jobs map[string]host.ActiveJob, appName string, want []string, releaseID string) *host.Job {
	for _, j := range jobs {
		if j.Job == nil || j.Status != host.StatusRunning {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] != appName {
			continue
		}
		if hostInfraJobMatches(j.Job, want, releaseID) {
			return j.Job
		}
	}
	return nil
}

func startingHostInfraJobWithLayers(jobs map[string]host.ActiveJob, appName string, want []string, releaseID string) bool {
	for _, j := range jobs {
		if j.Job == nil || j.Status != host.StatusStarting {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] != appName {
			continue
		}
		if hostInfraJobMatches(j.Job, want, releaseID) {
			return true
		}
	}
	return false
}

// findStaleHostInfraJob returns a running or starting job on the old layers
// or (when releaseID is set) on another controller release.
func findStaleHostInfraJob(jobs map[string]host.ActiveJob, appName string, want []string, releaseID string) *host.Job {
	for _, j := range jobs {
		if j.Job == nil || j.Status != host.StatusRunning && j.Status != host.StatusStarting {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] != appName {
			continue
		}
		if !hostInfraJobMatches(j.Job, want, releaseID) {
			return j.Job
		}
	}
	return nil
}

func jobLayerIDs(job *host.Job) []string {
	if job == nil {
		return nil
	}
	ids := make([]string, 0, len(job.Mountspecs))
	for _, m := range job.Mountspecs {
		if m != nil && m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func artifactLayerIDs(image *ct.Artifact) []string {
	if image == nil || image.Manifest() == nil || len(image.Manifest().Rootfs) != 1 {
		return nil
	}
	var ids []string
	for _, layer := range image.Manifest().Rootfs[0].Layers {
		if layer != nil && layer.ID != "" {
			ids = append(ids, layer.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// hostInfraRollout moves one host-infra app from oldRelease to newRelease.
// When both are the same release the app already uses the pulled image and
// only the jobs are replaced.
type hostInfraRollout struct {
	client     HostInfraController
	appID      string
	oldRelease *ct.Release
	newRelease *ct.Release
	processes  map[string]int
	oldTags    map[string]map[string]string
	avoid      []string
	newHosts   []string
	// zeroed holds releases this run scaled to zero because they were
	// superseded; their jobs are stopped where a current job already runs.
	zeroed map[string]bool
	// restores counts restore writes, so each one's tags differ.
	restores int
}

func (r *hostInfraRollout) switching() bool {
	return r != nil && r.oldRelease != nil && r.newRelease != nil && r.oldRelease.ID != r.newRelease.ID
}

func (r *hostInfraRollout) targetReleaseID() string {
	if r == nil || r.newRelease == nil {
		return ""
	}
	return r.newRelease.ID
}

// prepareHostInfraRollout returns the release the app's jobs should run.
// A new release (or one left by an interrupted update) is used when the
// current release does not carry the pulled image.
func prepareHostInfraRollout(client HostInfraController, name string, image *ct.Artifact, log log15.Logger) (*hostInfraRollout, error) {
	app, err := client.GetApp(name)
	if err == controller.ErrNotFound {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("get %s app: %w", name, err)
	}
	current, err := client.GetAppRelease(app.ID)
	if err != nil {
		return nil, fmt.Errorf("get %s release: %w", name, err)
	}
	if len(current.ArtifactIDs) == 0 {
		return nil, nil
	}
	r := &hostInfraRollout{client: client, appID: app.ID, oldRelease: current, newRelease: current}
	artifact, err := client.GetArtifact(current.ArtifactIDs[0])
	if err != nil {
		return nil, fmt.Errorf("get %s release artifact: %w", name, err)
	}
	if artifact.ID == image.ID || artifactsShareLayers(artifact, image) {
		// The app is already on the pulled image, but an earlier update may
		// have failed after the swap and left a superseded formation active.
		// Returning without looking left it there for good (EDGE-38).
		if err := r.zeroStaleFormations(current.ID, log); err != nil {
			return nil, err
		}
		return r, nil
	}
	oldFormation, err := client.GetFormation(app.ID, current.ID)
	if err != nil {
		return nil, fmt.Errorf("get %s formation: %w", name, err)
	}
	r.processes = copyProcesses(oldFormation.Processes)
	r.oldTags = oldFormation.Tags
	r.avoid = formationHostIDs(oldFormation.Tags, ct.FormationAvoidHostIDsTag)

	if err := CreateArtifactWithRetry(client, name, image, log); err != nil {
		return nil, err
	}
	releases, err := client.AppReleaseList(app.ID)
	if err != nil {
		return nil, fmt.Errorf("list %s releases: %w", name, err)
	}
	next := ReusableUpdateRelease(current.ID, image.ID, releases)
	if next == nil {
		release := *current
		release.ID = ""
		release.CreatedAt = nil
		release.ArtifactIDs = append([]string{image.ID}, current.ArtifactIDs[1:]...)
		if err := client.CreateRelease(app.ID, &release); err != nil {
			return nil, fmt.Errorf("create %s release: %w", name, err)
		}
		next = &release
	} else if f, err := client.GetFormation(app.ID, next.ID); err == nil && f != nil {
		r.newHosts = formationHostIDs(f.Tags, ct.FormationHostIDsTag)
		if processCount(r.processes) == 0 {
			r.processes = copyProcesses(f.Processes)
		}
	}
	r.newRelease = next
	if processCount(r.processes) == 0 {
		if err := client.SetAppRelease(app.ID, next.ID); err != nil {
			return nil, fmt.Errorf("set %s release: %w", name, err)
		}
		r.oldRelease = next
	}
	if log != nil {
		log.Info("moving host-infra app to pulled image release", "app", name,
			"old_release", current.ID, "new_release", next.ID, "switching", r.switching())
	}
	if r.switching() {
		if err := r.stage(log); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// stage writes the new release's formation, on the hosts already moved (none
// on a first run), before any job is stopped (EDGE-116). Replacing discoverd
// moves the scheduler leader, and a v20261114.0 scheduler's promotion sync
// (NEW-04, fixed in head's scheduler) zeroes every formation missing from the
// active list it read at promotion, stopping its jobs as scale-down. Written
// here, the formation is active in every list read during the swap: a
// present but empty flynn-host-ids matches no host, so nothing starts yet.
func (r *hostInfraRollout) stage(log log15.Logger) error {
	if log != nil {
		log.Info("staging host-infra formation before the swap", "app", r.appID, "release", r.newRelease.ID, "hosts", r.newHosts)
	}
	return r.putFormation(r.newRelease.ID, r.processes, r.newHostTags(0), log)
}

// releaseHost stops the old release from scheduling onto hostID.
func (r *hostInfraRollout) releaseHost(hostID string, log log15.Logger) error {
	r.avoid = appendHostID(r.avoid, hostID)
	return r.putFormation(r.oldRelease.ID, r.processes, r.oldFormationTags(), log)
}

// adoptHost lets the new release schedule onto hostID.
func (r *hostInfraRollout) adoptHost(hostID string, log log15.Logger) error {
	r.newHosts = appendHostID(r.newHosts, hostID)
	return r.putFormation(r.newRelease.ID, r.processes, r.newHostTags(0), log)
}

// restore writes the new release's formation again with tags that differ
// from every earlier write but place the same hosts. A v20261114.0 scheduler
// that zeroed the formation (NEW-04) ignores a write with the same counts and
// tags, so restarting the job alone was stopped every time; changed tags make
// it apply the formation again (EDGE-116).
func (r *hostInfraRollout) restore(log log15.Logger) error {
	r.restores++
	if log != nil {
		log.Warn("rewriting host-infra formation so the scheduler applies it again", "app", r.appID, "release", r.newRelease.ID, "hosts", r.newHosts, "attempt", r.restores)
	}
	return r.putFormation(r.newRelease.ID, r.processes, r.newHostTags(r.restores), log)
}

// newHostTags pins every process type to newHosts. pad appends that many
// commas to the host list: every reader parses the same IDs, but a scheduler
// comparing tag strings sees a change.
func (r *hostInfraRollout) newHostTags(pad int) map[string]map[string]string {
	ids := ct.EncodeHostIDsTag(r.newHosts) + strings.Repeat(",", pad)
	tags := make(map[string]map[string]string, len(r.processes))
	for typ := range r.processes {
		tags[typ] = map[string]string{ct.FormationHostIDsTag: ids}
	}
	return tags
}

// finish runs the new release on every host, scales the old release to zero,
// and then points the app at the new release. The old formation is zeroed
// first: if that write fails, the app is still on the old release and the
// next update takes this path again instead of seeing the pulled image and
// returning with the old formation still active (EDGE-38).
func (r *hostInfraRollout) finish(log log15.Logger) error {
	if err := r.putFormation(r.newRelease.ID, r.processes, nil, log); err != nil {
		return err
	}
	if err := r.putFormation(r.oldRelease.ID, zeroProcesses(r.processes), r.oldFormationTags(), log); err != nil {
		return err
	}
	if err := hostInfraRead("set host-infra app release", log, func() error {
		return r.client.SetAppRelease(r.appID, r.newRelease.ID)
	}); err != nil {
		return err
	}
	if err := r.zeroStaleFormations(r.newRelease.ID, log); err != nil {
		return err
	}
	if log != nil {
		log.Info("host-infra app moved to pulled image release", "app", r.appID, "release", r.newRelease.ID)
	}
	return nil
}

// zeroStaleFormations scales every release except keep to zero. An older
// release left at scale 1 by an interrupted update stays active, and a
// full-strength probe then waits for a second discoverd that never
// registers. Nothing is zeroed while keep's own formation is empty: that
// would leave the app with no jobs at all. Likewise a release that runs a
// process type keep's formation does not run stays (EDGE-72).
func (r *hostInfraRollout) zeroStaleFormations(keep string, log log15.Logger) error {
	var cur *ct.Formation
	err := hostInfraRead("get host-infra formation for release "+keep, log, func() (err error) {
		cur, err = r.client.GetFormation(r.appID, keep)
		return err
	})
	if errors.Is(err, controller.ErrNotFound) || err == nil && (cur == nil || processCount(cur.Processes) == 0) {
		if log != nil {
			log.Warn("current host-infra formation is empty, leaving other formations alone", "app", r.appID, "release", keep)
		}
		return nil
	} else if err != nil {
		return err
	}
	var releases []*ct.Release
	if err := hostInfraRead("list host-infra releases", log, func() (err error) {
		releases, err = r.client.AppReleaseList(r.appID)
		return err
	}); err != nil {
		return err
	}
	for _, rel := range releases {
		if rel == nil || rel.ID == "" || rel.ID == keep {
			continue
		}
		// The two reads above waited for the controller, so these are not
		// retried: an unreadable old formation is left for the next run, as
		// before, instead of costing a full budget per release.
		f, err := r.client.GetFormation(r.appID, rel.ID)
		if err != nil && !errors.Is(err, controller.ErrNotFound) && log != nil {
			log.Warn("could not read superseded host-infra formation, leaving it", "app", r.appID, "release", rel.ID, "err", err)
		}
		if err != nil || f == nil || processCount(f.Processes) == 0 {
			continue
		}
		if typ := uncoveredProcessType(f.Processes, cur.Processes); typ != "" {
			// keep's formation runs none of this type, so this release may
			// be the only one running it (EDGE-72).
			if log != nil {
				log.Warn("leaving superseded host-infra formation alone, the current release runs none of its type", "app", r.appID, "release", rel.ID, "type", typ, "processes", f.Processes, "current", keep)
			}
			continue
		}
		if log != nil {
			log.Info("scaling superseded host-infra formation to zero", "app", r.appID, "release", rel.ID, "processes", f.Processes, "current", keep)
		}
		if err := r.putFormation(rel.ID, zeroProcesses(f.Processes), f.Tags, log); err != nil {
			return err
		}
		if r.zeroed == nil {
			r.zeroed = make(map[string]bool)
		}
		r.zeroed[rel.ID] = true
	}
	return nil
}

// stopZeroedReleaseJobs stops jobs of releases zeroStaleFormations scaled
// down that still run on h beside the current job. The scheduler would stop
// them too; doing it here means the host is at one job when the update moves
// on.
func (r *hostInfraRollout) stopZeroedReleaseJobs(h hostInfraHost, name string, log log15.Logger) error {
	if r == nil || len(r.zeroed) == 0 {
		return nil
	}
	jobs, err := h.ListJobs()
	if err != nil {
		return fmt.Errorf("list jobs on %s: %w", h.ID(), err)
	}
	for _, j := range jobs {
		if j.Job == nil || j.Status != host.StatusRunning && j.Status != host.StatusStarting {
			continue
		}
		if j.Job.Metadata["flynn-controller.app_name"] != name || !r.zeroed[j.Job.Metadata[hostInfraReleaseKey]] {
			continue
		}
		if log != nil {
			log.Info("stopping host-infra job of superseded release", "host", h.ID(), "app", name, "job", j.Job.ID, "release", j.Job.Metadata[hostInfraReleaseKey])
		}
		if err := stopHostInfraJob(h, j.Job.ID, name); err != nil {
			return err
		}
	}
	return nil
}

func zeroProcesses(p map[string]int) map[string]int {
	zero := make(map[string]int, len(p))
	for typ := range p {
		zero[typ] = 0
	}
	return zero
}

func (r *hostInfraRollout) oldFormationTags() map[string]map[string]string {
	tags := make(map[string]map[string]string, len(r.processes))
	for typ := range r.processes {
		inner := make(map[string]string, len(r.oldTags[typ])+1)
		for k, v := range r.oldTags[typ] {
			inner[k] = v
		}
		inner[ct.FormationAvoidHostIDsTag] = ct.EncodeHostIDsTag(r.avoid)
		tags[typ] = inner
	}
	return tags
}

// hostInfraRead runs a controller call made after a host's discoverd was
// replaced, retrying for hostInfraFormationBudget like putFormation. Right
// after the swap the controller lookup answered 404 or a stale address that
// refused, and one failed GET ended the update (EDGE-69). A controller 404 and
// a 401 are answers, not outages, and return at once.
func hostInfraRead(what string, log log15.Logger, fn func() error) error {
	start := time.Now()
	deadline := start.Add(hostInfraFormationBudget)
	var err error
	attempt := 1
	for ; ; attempt++ {
		err = fn()
		if err == nil {
			if attempt > 1 && log != nil {
				log.Info("controller answered after the host-infra swap", "call", what, "attempts", attempt, "waited", time.Since(start).Round(time.Millisecond))
			}
			return nil
		}
		if errors.Is(err, controller.ErrNotFound) || httpclient.IsUnauthorized(err) {
			return err
		}
		if attempt >= 3 && time.Now().Add(hostInfraFormationRetryDelay).After(deadline) {
			break
		}
		if log != nil {
			log.Warn("waiting for the controller after the host-infra swap", "call", what, "attempt", attempt,
				"waited", time.Since(start).Round(time.Millisecond), "budget", hostInfraFormationBudget, "err", err)
		}
		time.Sleep(hostInfraFormationRetryDelay)
	}
	return fmt.Errorf("%s: controller did not answer within %s (%d attempts); last error: %w", what, hostInfraFormationBudget, attempt, err)
}

func (r *hostInfraRollout) putFormation(releaseID string, processes map[string]int, tags map[string]map[string]string, log log15.Logger) error {
	var err error
	deadline := time.Now().Add(hostInfraFormationBudget)
	for attempt := 1; ; attempt++ {
		err = r.client.PutFormation(&ct.Formation{
			AppID:     r.appID,
			ReleaseID: releaseID,
			Processes: copyProcesses(processes),
			Tags:      tags,
		})
		if err == nil {
			return nil
		}
		if attempt >= 3 && time.Now().Add(hostInfraFormationRetryDelay).After(deadline) {
			break
		}
		if log != nil {
			log.Warn("error updating host-infra formation, retrying", "app", r.appID, "release", releaseID, "attempt", attempt, "err", err)
		}
		time.Sleep(hostInfraFormationRetryDelay)
	}
	return fmt.Errorf("update %s formation for release %s: %w", r.appID, releaseID, err)
}

func artifactsShareLayers(a, b *ct.Artifact) bool {
	want := artifactLayerIDs(b)
	return len(want) > 0 && reflect.DeepEqual(artifactLayerIDs(a), want)
}

func formationHostIDs(tags map[string]map[string]string, key string) []string {
	var ids []string
	for _, inner := range tags {
		ids = append(ids, ct.ParseHostIDsTag(inner[key])...)
	}
	return ct.ParseHostIDsTag(ct.EncodeHostIDsTag(ids))
}

func appendHostID(ids []string, id string) []string {
	for _, existing := range ids {
		if existing == id {
			return ids
		}
	}
	return append(ids, id)
}

func copyProcesses(p map[string]int) map[string]int {
	out := make(map[string]int, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

// uncoveredProcessType returns a process type that p runs and cur does not,
// or "".
func uncoveredProcessType(p, cur map[string]int) string {
	var types []string
	for typ, n := range p {
		if n > 0 && cur[typ] <= 0 {
			types = append(types, typ)
		}
	}
	if len(types) == 0 {
		return ""
	}
	sort.Strings(types)
	return types[0]
}

func processCount(p map[string]int) int {
	n := 0
	for _, v := range p {
		n += v
	}
	return n
}
