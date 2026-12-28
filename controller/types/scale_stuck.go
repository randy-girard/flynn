package types

import (
	"fmt"
	"strings"
	"time"
)

// ScaleStartingStuckTimeout is how long a host-accepted job may stay in
// "starting" before ScaleAppRelease fails. The scheduler only marks a
// ScaleRequest complete when running counts match the formation; starting
// jobs never count, so without this check the client sits until Timeout
// (10m for system apps). Pending jobs (no host yet) are not stuck-starting.
// The time in which the host says that it still fetches or unpacks image
// layers does not count either (Job.LayersAt): only the timeout of the scale
// limits it.
var ScaleStartingStuckTimeout = 30 * time.Second

// ScaleJobListProbeTimeout is how long ScaleAppRelease waits for JobList
// while looking for stuck starts. A hung JobList means the controller HTTP
// path is wedged (for example logmux blocking Follow), not a slow placement.
var ScaleJobListProbeTimeout = 15 * time.Second

// ScaleStallPollInterval is how often ScaleAppRelease polls JobList during
// a long wait.
var ScaleStallPollInterval = 5 * time.Second

// ShouldProbeScaleStall is true when the caller asked for a wait longer
// than a normal app deploy. DefaultDeployTimeout (120s) and DefaultScaleTimeout
// (30s) already bound git-push and CLI scale. The 10m system-app ceiling is
// for pending placement after a host restart, not for wedged starts.
func ShouldProbeScaleStall(timeout time.Duration) bool {
	return timeout > time.Duration(DefaultDeployTimeout)*time.Second
}

// jobStuckKey names one clock. A new report about image layers starts a new
// one. The times are only compared for being the same: the clock of the host is
// not that of the client.
func jobStuckKey(j *Job) string {
	key := j.ID
	if key == "" {
		key = j.UUID
	}
	if key != "" && j.LayersAt != nil {
		key += "@" + j.LayersAt.UTC().Format(time.RFC3339Nano)
	}
	return key
}

func describeStartingJob(j *Job) string {
	id := j.ID
	if id == "" {
		id = j.UUID
	}
	return fmt.Sprintf("%s %s host=%s", j.Type, id, j.HostID)
}

func jobIsHostAcceptedStarting(j *Job) bool {
	if j == nil || j.State != JobStateStarting {
		return false
	}
	return j.HostID != "" || j.ID != ""
}

// ErrJobsStuckStarting returns a fail-fast error when formation jobs have
// been accepted by a host without becoming up. Age is measured from the
// first observation in seen, not CreatedAt: a job can be pending for minutes
// before starting, and CreatedAt includes that wait.
func ErrJobsStuckStarting(jobs []*Job, releaseID string, now time.Time, seen map[string]time.Time) error {
	if seen == nil {
		return fmt.Errorf("scale stall detection requires a seen map")
	}
	current := make(map[string]struct{})
	var stuck []*Job
	for _, j := range jobs {
		if j == nil {
			continue
		}
		if releaseID != "" && j.ReleaseID != releaseID {
			continue
		}
		if !jobIsHostAcceptedStarting(j) {
			continue
		}
		key := jobStuckKey(j)
		if key == "" {
			continue
		}
		current[key] = struct{}{}
		first, ok := seen[key]
		if !ok {
			seen[key] = now
			continue
		}
		if now.Sub(first) < ScaleStartingStuckTimeout {
			continue
		}
		stuck = append(stuck, j)
	}
	for k := range seen {
		if _, ok := current[k]; !ok {
			delete(seen, k)
		}
	}
	if len(stuck) == 0 {
		return nil
	}
	parts := make([]string, 0, len(stuck))
	for _, j := range stuck {
		part := describeStartingJob(j)
		if j.LayersAt != nil {
			part += " (after its image layers)"
		}
		parts = append(parts, part)
	}
	return fmt.Errorf("scale failed: jobs stuck in starting for >%s (not waiting for the deploy timeout): %s", ScaleStartingStuckTimeout, strings.Join(parts, "; "))
}

// JobsLoadingLayers names the starting jobs of the release that waited for image layers.
// A scale that times out says so: with a slow image a second try goes on.
func JobsLoadingLayers(jobs []*Job, releaseID string) string {
	var parts []string
	for _, j := range jobs {
		if j != nil && j.ReleaseID == releaseID && jobIsHostAcceptedStarting(j) && j.LayersAt != nil {
			parts = append(parts, describeStartingJob(j))
		}
	}
	return strings.Join(parts, "; ")
}

// ScaleSatisfied reports whether the up jobs of releaseID match processes
// exactly. ScaleAppRelease uses it to finish when the scale request's
// completion event was lost, e.g. because the controller instance serving
// the event stream was stopped by the same deploy.
func ScaleSatisfied(jobs []*Job, releaseID string, processes map[string]int) bool {
	if processes == nil {
		return false
	}
	up := make(map[string]int)
	for _, j := range jobs {
		if j == nil || j.ReleaseID != releaseID {
			continue
		}
		if j.State == JobStateStarting || j.State == JobStatePending || j.State == JobStateBlocked {
			return false
		}
		if j.State == JobStateUp {
			up[j.Type]++
		}
	}
	for typ, n := range up {
		if processes[typ] != n {
			return false
		}
	}
	for typ, n := range processes {
		if up[typ] != n {
			return false
		}
	}
	return true
}

// ErrScaleJobListHung is returned when JobList does not return in time
// during stall detection.
func ErrScaleJobListHung(waited time.Duration) error {
	return fmt.Errorf("scale failed: JobList did not return in %s (controller HTTP is wedged, not a slow scale)", waited)
}
