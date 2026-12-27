package pluginkit

import (
	"slices"
	"strings"
	"sync"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// JobRuns is whether j runs on a host, or is about to start or to stop there.
//
// A pending job without a host does not run, and nothing says that it soon will. When the
// host of a database is lost, the scheduler makes a new job, which needs the volume there.
// It has no host as long as that one is away. The state is blocked, and with an older
// controller, which does not take that, pending (NEW-220).
func JobRuns(j *ct.Job) bool {
	if j == nil {
		return false
	}
	switch j.State {
	case ct.JobStateUp, ct.JobStateStarting, ct.JobStateStopping:
		return true
	case ct.JobStatePending:
		return strings.TrimSpace(j.HostID) != ""
	}
	return false
}

// JobCanRun is whether j runs, or the scheduler can still start it. What stops an app for
// good waits until none of its jobs can, or the app runs again when its host is back.
func JobCanRun(j *ct.Job) bool {
	return JobRuns(j) || j != nil && (j.State == ct.JobStatePending || j.State == ct.JobStateBlocked)
}

// JobWaits is whether j is pending or runs. Of a job that is blocked nobody knows when it
// starts.
func JobWaits(j *ct.Job) bool { return JobCanRun(j) && j.State != ct.JobStateBlocked }

// neverRan is whether the scheduler has not started j on any host. A scale to 0 ends such a
// job, and so does a new scheduler. Then it is down, and has no host still.
func neverRan(j *ct.Job) bool {
	if j.State == ct.JobStateDown {
		return strings.TrimSpace(j.HostID) == "" && j.ExitStatus == nil && j.HostError == nil
	}
	return JobCanRun(j) && !JobRuns(j)
}

// RanSince is whether an app ran on a host after its jobs were listed as before: jobs, which
// are those of now, have one that did not run then, or the end of one whose host was away.
//
// A failover asks it when it has stopped a lost primary. The host can come back right before
// that, and what the primary wrote then nobody has seen (NEW-241).
func RanSince(before, jobs []*ct.Job) bool {
	ended := func(j *ct.Job) bool { return j.ExitStatus != nil || j.HostError != nil }
	was := map[string]*ct.Job{}
	for _, j := range before {
		if j != nil {
			was[jobRef(j)] = j
		}
	}
	return slices.ContainsFunc(jobs, func(j *ct.Job) bool {
		if j == nil || neverRan(j) {
			return false
		}
		old := was[jobRef(j)]
		return old == nil || neverRan(old) || JobRuns(j) && !JobRuns(old) || ended(j) && !ended(old)
	})
}

// waitIsLong is how long something waits before Waits says so.
const waitIsLong = time.Minute

// Waits tells what waits for long, for example a failover target, so that the log says it
// once for each reason. The zero value is ready.
type Waits struct {
	mu    sync.Mutex
	since map[string]time.Time
	said  map[[2]string]bool
}

// Say is true when id has waited for over a minute at now, and why was not said yet in this
// wait.
func (w *Waits) Say(id, why string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	since, ok := w.since[id]
	if !ok {
		if w.since == nil {
			w.since = map[string]time.Time{}
		}
		since, w.since[id] = now, now
	}
	if now.Sub(since) <= waitIsLong || w.said[[2]string{id, why}] {
		return false
	}
	if w.said == nil {
		w.said = map[[2]string]bool{}
	}
	w.said[[2]string{id, why}] = true
	return true
}

// Over ends the wait of id.
func (w *Waits) Over(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.since, id)
	for key := range w.said {
		if key[0] == id {
			delete(w.said, key)
		}
	}
}

// Reset ends every wait.
func (w *Waits) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.since, w.said = nil, nil
}
