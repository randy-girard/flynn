package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/controller/placement"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

// oneOffReservationTTL is how long an admitted one-off counts from memory
// alone. The scheduler normally writes the job_cache row within a second of
// AddJob. After this the job counts only once that row exists.
const oneOffReservationTTL = 2 * time.Minute

type oneOffReservation struct {
	account string
	mb      int64
	expires time.Time
}

// oneOffLedger closes the gap between AddJob and the scheduler's job_cache
// write, so back-to-back one-offs cannot each pass the quota alone. mu also
// serializes the quota check and the reservation in this process. Another
// controller web process has its own ledger.
type oneOffLedger struct {
	mu   sync.Mutex
	byID map[string]oneOffReservation
}

var oneOffs = &oneOffLedger{byID: make(map[string]oneOffReservation)}

// oneOffUsageLocked is the account's running one-offs: job_cache rows that
// carry the one-off stamp, plus reservations whose job has no row yet.
// A reservation whose job has any row (even down) is dropped. Callers hold mu.
func (c *controllerAPI) oneOffUsageLocked(account string, now time.Time) (int, int64, error) {
	if c == nil || c.tenancy == nil || account == "" {
		return 0, 0, nil
	}
	rows, err := c.tenancy.ActiveOneOffs(account)
	if err != nil {
		return 0, 0, err
	}
	seen := make(map[string]bool, len(rows))
	n := 0
	var mb int64
	for _, r := range rows {
		seen[r.UUID] = true
		n++
		if mb, err = addMemoryMB(mb, r.MemoryMB); err != nil {
			return 0, 0, err
		}
	}
	var pending []string
	for id, r := range oneOffs.byID {
		if now.After(r.expires) {
			delete(oneOffs.byID, id)
			continue
		}
		if r.account != account {
			continue
		}
		if seen[id] {
			delete(oneOffs.byID, id)
			continue
		}
		pending = append(pending, id)
	}
	known, err := c.tenancy.KnownJobs(pending)
	if err != nil {
		return 0, 0, err
	}
	for _, id := range pending {
		if known[id] {
			delete(oneOffs.byID, id)
			continue
		}
		n++
		if mb, err = addMemoryMB(mb, oneOffs.byID[id].mb); err != nil {
			return 0, 0, err
		}
	}
	return n, mb, nil
}

// oneOffUsage is oneOffUsageLocked for callers outside admitOneOff
// (formation scale).
func (c *controllerAPI) oneOffUsage(account string) (int, int64, error) {
	oneOffs.mu.Lock()
	defer oneOffs.mu.Unlock()
	return c.oneOffUsageLocked(account, time.Now())
}

// admitOneOff refuses a one-off of an owned app whose account is suspended, and
// checks it against the account's max_processes and max_memory_mb, counting formations and running
// one-offs, then reserves it under jobUUID and stamps job meta with the
// admitted MiB. The returned cancel drops the reservation when AddJob
// fails. Apps without an owner are not checked or stamped.
func (c *controllerAPI) admitOneOff(app *ct.App, job *host.Job, jobUUID string) (func(), error) {
	noop := func() {}
	if !scaleQuotaApplies(c, app) {
		return noop, nil
	}
	if err := c.rejectAppIfSuspended(app); err != nil {
		return noop, err
	}
	meta := job.Metadata
	extra, err := oneOffMemoryMB(job, c.buildJobMemoryAvailable())
	if err != nil {
		return noop, err
	}
	forms, err := c.accountFormations(app.OwnerAccount)
	if err != nil {
		return noop, err
	}
	hosts, err := c.memoryHosts(forms)
	if err != nil {
		return noop, err
	}
	profiles, err := c.memoryProfiles(forms)
	if err != nil {
		return noop, err
	}
	formMem, err := accountMemoryMB(app.OwnerAccount, forms, hosts, profiles)
	if err != nil {
		return noop, err
	}
	usage, err := c.tenancy.Usage(app.OwnerAccount)
	if err != nil {
		return noop, err
	}

	oneOffs.mu.Lock()
	defer oneOffs.mu.Unlock()
	now := time.Now()
	running, runningMem, err := c.oneOffUsageLocked(app.OwnerAccount, now)
	if err != nil {
		return noop, err
	}
	total, err := addMemoryMB(formMem, runningMem)
	if err != nil {
		return noop, err
	}
	if total, err = addMemoryMB(total, extra); err != nil {
		return noop, err
	}
	memArg, err := memoryQuotaArg(total)
	if err != nil {
		return noop, err
	}
	if err := c.quotaAllows(app.OwnerAccount, 0, usage.Processes+running+1, memArg, 0, 0); err != nil {
		return noop, err
	}
	oneOffs.byID[jobUUID] = oneOffReservation{account: app.OwnerAccount, mb: extra, expires: now.Add(oneOffReservationTTL)}
	if meta != nil {
		meta[ct.JobMetaOneOffMemoryMB] = strconv.FormatInt(extra, 10)
	}
	return func() {
		oneOffs.mu.Lock()
		delete(oneOffs.byID, jobUUID)
		oneOffs.mu.Unlock()
	}, nil
}

// stopIfSuspended stops the one-off jobID, which client has just taken, when the
// account was suspended after admitOneOff. stopOneOffs cannot see the job yet:
// the scheduler writes its row. When the account cannot be checked, the job
// runs on: admitOneOff has just found the account in good standing.
func (c *controllerAPI) stopIfSuspended(app *ct.App, client utils.HostClient, jobID string) error {
	err := c.rejectAppIfSuspended(app)
	if err == nil {
		return nil
	}
	if err != errAccountSuspended {
		logger.Error("could not check whether the account of a new job was suspended meanwhile", "app", app.ID, "job.id", jobID, "err", err)
		return nil
	}
	if stopErr := stopSurplusJob(client, jobID); stopErr != nil {
		logger.Error("error stopping a job of a suspended account", "app", app.ID, "job.id", jobID, "err", stopErr)
		return httphelper.JSONError{
			Code:    httphelper.UnknownErrorCode,
			Message: fmt.Sprintf("%s, but job %s did not stop: %s", errAccountSuspended.Message, jobID, stopErr),
		}
	}
	return err
}

const (
	// maxOneOffStops is how many jobs one suspension stops at the same time.
	maxOneOffStops = 10
	// defaultOneOffStopWait is less than the 8 seconds after which billing
	// gives up on the answer. A job can need its whole stop timeout, which is
	// longer.
	defaultOneOffStopWait = 5 * time.Second
)

// oneOffStop is a stop that runs, or waits for its turn.
type oneOffStop struct {
	jobID, app string
	done       chan struct{}
	err        error // once done is closed
}

// oneOffStops are the stops of this process that have not ended, by job id, so
// that a repeated suspension waits for them and does not stop the jobs again.
var oneOffStops = struct {
	sync.Mutex
	byJob map[string]*oneOffStop
}{byJob: make(map[string]*oneOffStop)}

// stopOneOffs stops the jobs of apps that no formation holds: one-offs and
// builds. It tries them all and returns the failures joined. It does not wait
// longer than oneOffStopWait: then the stops go on, and the error names the
// jobs that still run. A repeat finds out what became of them.
func (c *controllerAPI) stopOneOffs(apps []*ct.App) error {
	var (
		errs  []error
		stops []*oneOffStop
		slots = make(chan struct{}, maxOneOffStops)
	)
	for _, app := range apps {
		if app.System() {
			continue
		}
		jobs, err := c.jobRepo.ListActiveForApp(app.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list jobs of app %s: %w", app.Name, err))
			continue
		}
		for _, job := range jobs {
			if job.Meta[ct.JobMetaOneOffMemoryMB] != "" || ct.IsBuilderProcessType(job.Type) {
				stops = append(stops, c.startOneOffStop(app, job, slots))
			}
		}
	}
	wait := time.Duration(c.oneOffStopWait.Load())
	if wait <= 0 {
		wait = defaultOneOffStopWait
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var late []string
	for _, stop := range stops {
		select {
		case <-stop.done:
		case <-ctx.Done():
		}
		select {
		case <-stop.done:
			if stop.err != nil {
				errs = append(errs, stop.err)
			}
		default:
			late = append(late, fmt.Sprintf("%s of app %s", stop.jobID, stop.app))
		}
	}
	if len(late) > 0 {
		errs = append(errs, httphelper.JSONError{
			Code:    httphelper.ServiceUnavailableErrorCode,
			Message: fmt.Sprintf("the account is suspended, but %d jobs have not stopped yet: %s. Suspend it again to see whether they have", len(late), strings.Join(late, ", ")),
			Retry:   true,
		})
	}
	if len(errs) == 1 {
		return errs[0] // joined, the caller would not see the message
	}
	return errors.Join(errs...)
}

// startOneOffStop stops job in the background when it gets one of slots. A stop
// of the job that has not ended is returned instead.
func (c *controllerAPI) startOneOffStop(app *ct.App, job *ct.Job, slots chan struct{}) *oneOffStop {
	id := job.UUID
	oneOffStops.Lock()
	defer oneOffStops.Unlock()
	if stop := oneOffStops.byJob[id]; stop != nil {
		return stop
	}
	stop := &oneOffStop{jobID: job.ID, app: app.Name, done: make(chan struct{})}
	if stop.jobID == "" {
		stop.jobID = id
	}
	oneOffStops.byJob[id] = stop
	go func() {
		slots <- struct{}{}
		var err error
		if job.HostID == "" {
			err = c.jobRepo.MarkUnplacedBuildDown(job)
		} else {
			err = c.stopPlacedJob(job)
		}
		<-slots
		if err != nil {
			stop.err = fmt.Errorf("stop job %s of app %s: %w", stop.jobID, app.Name, err)
			logger.Error("error stopping a job of a suspended account", "app", app.ID, "job.id", stop.jobID, "err", err)
		}
		oneOffStops.Lock()
		delete(oneOffStops.byJob, id)
		oneOffStops.Unlock()
		close(stop.done)
	}()
	return stop
}

// pickOneOffHost chooses a random host for a one-off among those that may
// take it. Hosts that are shutting down are skipped, and for a tenant's job
// so are hosts at their flynn-max-processes (pickOneOffHostBelowCap). The
// returned func gives the pick back; call it when the job was not started.
// While placement is split, the host must also
// pass placement.HostAllows for the app's role, the same filter the
// scheduler uses for formation jobs, so a user one-off never lands on a
// flynn-role=core host.
func (c *controllerAPI) pickOneOffHost(app *ct.App, jobUUID string) (utils.HostClient, func(), error) {
	hosts, err := c.clusterClient.Hosts()
	if err != nil {
		return nil, nil, err
	}
	if len(hosts) == 0 {
		return nil, nil, fmt.Errorf("no hosts found")
	}
	mode, err := c.workloadPlacement()
	if err != nil {
		return nil, nil, err
	}
	class := placement.Classify(app, false)
	allowed := make([]utils.HostClient, 0, len(hosts))
	for _, h := range hosts {
		if h == nil || placementHost(h).Shutdown {
			continue
		}
		if !placement.HostAllows(mode, class, h.Tags()) {
			continue
		}
		allowed = append(allowed, h)
	}
	if len(allowed) == 0 {
		msg := "no host that is not shutting down can run this job"
		if mode == placement.ModeSplit {
			msg = fmt.Sprintf("no host that is not shutting down has %s=%s, which placement split requires for this job", placement.TagRole, class.Role)
		}
		return nil, nil, httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: msg}
	}
	return c.pickOneOffHostBelowCap(allowed, app, jobUUID, random.Math.Intn)
}
