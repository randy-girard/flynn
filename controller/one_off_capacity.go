package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/randy-girard/flynn/controller/placement"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// oneOffCountsTowardProcessCap is whether a one-off of app is held back by
// a host's flynn-max-processes: a job of a tenant app or of a tenant's
// datastore. A platform app's one-off (the controller, the platform
// postgres, a plugin app: cluster backups and flynn-host jobs run as those)
// is not, so that a full cluster can still be backed up and repaired.
func oneOffCountsTowardProcessCap(app *ct.App) bool {
	if app == nil || placement.PlatformApp(app) {
		return false
	}
	if app.Meta["flynn-datastore"] == "true" {
		return true
	}
	return app.Meta["flynn-system-app"] != "true"
}

// oneOffPickTTL is how long a host pick is remembered when nothing ends
// it sooner. A pick ends when its job gets a job_cache row (the scheduler
// writes it when the host reports the job, usually within a second; the
// count reads those rows) or when the request fails before the job starts.
// The TTL is the backstop for a job whose row is never written.
var oneOffPickTTL = 2 * time.Minute

type oneOffPick struct {
	host    string
	expires time.Time
}

// oneOffPicks is this controller process's tenant one-off picks, by job
// UUID, whose job has no job_cache row yet. Without it a burst of one-offs
// would all see the same free slot. Another controller process does not
// see them: a burst spread over processes can pass the cap until the rows
// are written.
var oneOffPicks = struct {
	mu   sync.Mutex
	byID map[string]oneOffPick
}{byID: map[string]oneOffPick{}}

// pendingOneOffPicks drops expired picks and returns the UUIDs of the rest.
func pendingOneOffPicks(now time.Time) []string {
	oneOffPicks.mu.Lock()
	defer oneOffPicks.mu.Unlock()
	ids := make([]string, 0, len(oneOffPicks.byID))
	for id, p := range oneOffPicks.byID {
		if !now.Before(p.expires) {
			delete(oneOffPicks.byID, id)
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// addOneOffPicks drops the picks whose job is known and adds the others to
// counts by host. The caller holds oneOffPicks.mu.
func addOneOffPicks(counts map[string]int, known map[string]bool) {
	for id, p := range oneOffPicks.byID {
		if known[id] {
			delete(oneOffPicks.byID, id)
			continue
		}
		counts[p.host]++
	}
}

func releaseOneOffPick(jobUUID string) {
	oneOffPicks.mu.Lock()
	delete(oneOffPicks.byID, jobUUID)
	oneOffPicks.mu.Unlock()
}

// hostsBelowProcessCap returns the hosts, in order, that are not at their
// flynn-max-processes given the placed tenant jobs per host, and how many
// were left out. A host with no numeric cap always passes.
func hostsBelowProcessCap(hosts []utils.HostClient, tenantJobs map[string]int) (ok []utils.HostClient, atCap int) {
	for _, h := range hosts {
		if max, capped := ct.ParseHostMaxProcesses(h.Tags()); capped && tenantJobs[h.ID()] >= max {
			atCap++
			continue
		}
		ok = append(ok, h)
	}
	return ok, atCap
}

// pickOneOffHostBelowCap picks one of hosts for the one-off jobUUID of app
// by the scheduler's per-host process cap, which a one-off used to skip
// (CORE-28-F1). The count is the scheduler's (placed, not yet down jobs of
// tenant apps and datastores, omni types left out) from job_cache, plus
// running one-offs and builds, which the scheduler does not count, plus
// this process's picks that have no row yet. When every host is at its cap
// the caller gets a 503 it can retry. pick chooses among the hosts with
// room. The caller calls release when the request ends without the job
// having started, so that a refused or failed request holds no slot.
func (c *controllerAPI) pickOneOffHostBelowCap(hosts []utils.HostClient, app *ct.App, jobUUID string, pick func(n int) int) (h utils.HostClient, release func(), err error) {
	release = func() {}
	if !oneOffCountsTowardProcessCap(app) {
		return hosts[pick(len(hosts))], release, nil
	}
	capped := false
	for _, h := range hosts {
		if _, ok := ct.ParseHostMaxProcesses(h.Tags()); ok {
			capped = true
			break
		}
	}
	if !capped {
		return hosts[pick(len(hosts))], release, nil
	}
	// Which picks have a row is read before the count: a row written in
	// between is counted twice for this one pick, never missed.
	now := time.Now()
	known, err := c.tenancy.KnownJobs(pendingOneOffPicks(now))
	if err != nil {
		return nil, nil, err
	}
	counts, err := c.jobRepo.TenantJobsByHost()
	if err != nil {
		return nil, nil, err
	}
	oneOffPicks.mu.Lock()
	defer oneOffPicks.mu.Unlock()
	addOneOffPicks(counts, known)
	ok, _ := hostsBelowProcessCap(hosts, counts)
	if len(ok) == 0 {
		return nil, nil, httphelper.JSONError{
			Code:    httphelper.ServiceUnavailableErrorCode,
			Message: fmt.Sprintf("no host has room for this job: every host it may run on is at its process limit (%s)", ct.FormationMaxProcessesTag),
			Retry:   true,
		}
	}
	h = ok[pick(len(ok))]
	oneOffPicks.byID[jobUUID] = oneOffPick{host: h.ID(), expires: now.Add(oneOffPickTTL)}
	return h, func() { releaseOneOffPick(jobUUID) }, nil
}
