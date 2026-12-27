package types

import (
	"fmt"
	"strings"
	"time"

	host "github.com/randy-girard/flynn/host/types"
)

// IsReleaseProcessType reports a Procfile `release` process: run once after
// the new release is created and before traffic is swapped, then shut down.
func IsReleaseProcessType(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), ProcessTypeRelease)
}

// ProcessDisplayCommand is the command shown in the dashboard Resources tab
// and git-push output. Prefer the stored Procfile/Docker command; fall back
// to joining Args.
func ProcessDisplayCommand(p ProcessType) string {
	if c := strings.TrimSpace(p.Command); c != "" {
		return c
	}
	if len(p.Args) == 0 {
		return ""
	}
	if len(p.Args) >= 3 && p.Args[0] == "/runner/init" && p.Args[1] == "start" {
		return strings.Join(p.Args[2:], " ")
	}
	return strings.Join(p.Args, " ")
}

// WithoutReleaseProcessCounts drops `release` from a formation so the
// scheduler never keeps a release dyno running.
func WithoutReleaseProcessCounts(in map[string]int) map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		if IsReleaseProcessType(k) {
			continue
		}
		out[k] = v
	}
	return out
}

// ReleasePhaseNewJob is the one-off job that runs a release's `release`
// process type. Nil when the release has no such type (or no args to run).
func ReleasePhaseNewJob(release *Release) *NewJob {
	if release == nil {
		return nil
	}
	proc, ok := release.Processes[ProcessTypeRelease]
	if !ok || len(proc.Args) == 0 {
		return nil
	}
	job := &NewJob{
		ReleaseID:  release.ID,
		ReleaseEnv: true,
		Type:       ProcessTypeRelease,
		Args:       append([]string{}, proc.Args...),
		Resources:  proc.Resources,
		Profiles:   proc.Profiles,
		MountsFrom: ProcessTypeRelease,
	}
	if proc.Artifact != "" {
		job.ArtifactIDs = []string{proc.Artifact}
	}
	return job
}

// ReleasePhaseCompleted reports a successful `release` job for this release
// (gitreceive already ran it before DeployAppRelease). Only a job that
// exited 0 counts. A job that is down with no exit status has not reported
// one: its host is not followed at the moment or was lost, or the job did
// not start (EDGE-80). Its outcome is unknown; see ReleasePhaseUnsettled.
//
// The host gives a job that was stopped (flynn kill, a host shutdown) the
// status host.StoppedExitStatus, so it does not count. A host from before
// EDGE-126 gives it 0.
func ReleasePhaseCompleted(jobs []*Job, releaseID string) bool {
	if releaseID == "" {
		return false
	}
	for _, j := range jobs {
		if j == nil || j.ReleaseID != releaseID || !IsReleaseProcessType(j.Type) {
			continue
		}
		if j.State == JobStateDown && j.ExitStatus != nil && *j.ExitStatus == 0 {
			return true
		}
	}
	return false
}

// ReleasePhaseUnsettled returns a `release` job of this release that went
// down without an exit status less than within ago, nil when there is none.
// The scheduler writes such a row when it stops following the job's host;
// the command may still be running there, and the row gets its exit status
// when the host is back. A deploy does not start the command beside it. An
// older one is taken as lost: the command is run again.
func ReleasePhaseUnsettled(jobs []*Job, releaseID string, within time.Duration, now time.Time) *Job {
	if releaseID == "" {
		return nil
	}
	for _, j := range jobs {
		if j == nil || j.ReleaseID != releaseID || !IsReleaseProcessType(j.Type) {
			continue
		}
		if j.State != JobStateDown || j.ExitStatus != nil {
			continue
		}
		// a job that failed to start has a host error and did not run
		if j.HostError != nil && *j.HostError != "" {
			continue
		}
		if j.UpdatedAt != nil && now.Sub(*j.UpdatedAt) < within {
			return j
		}
	}
	return nil
}

// ReleasePhaseRunning returns a `release` job of this release that has not
// finished (pending, starting, up or stopping), nil when there is none. A
// deploy waits for it instead of starting the command a second time
// (EDGE-80).
func ReleasePhaseRunning(jobs []*Job, releaseID string) *Job {
	if releaseID == "" {
		return nil
	}
	for _, j := range jobs {
		if j == nil || j.ReleaseID != releaseID || !IsReleaseProcessType(j.Type) {
			continue
		}
		switch j.State {
		case JobStatePending, JobStateBlocked, JobStateStarting, JobStateUp, JobStateStopping:
			return j
		}
	}
	return nil
}

// ReleasePhaseNoExitError is a release job that ended without an exit
// status: its host was lost while it ran, or it never started.
func ReleasePhaseNoExitError(job *Job) error {
	why := "its host was lost or it did not start"
	if job != nil && job.HostError != nil && *job.HostError != "" {
		why = *job.HostError
	}
	return fmt.Errorf("release command ended without an exit status (%s); its outcome is unknown", why)
}

// ReleasePhaseExitError is a non-zero exit from the release command.
func ReleasePhaseExitError(exitStatus int) error {
	if exitStatus == host.StoppedExitStatus {
		return fmt.Errorf("release command was stopped before its end (exit status %d)", exitStatus)
	}
	return fmt.Errorf("release command failed with exit status %d", exitStatus)
}
