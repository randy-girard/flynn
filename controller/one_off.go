package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/placement"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

// oneOffHoldTTL is how long an admitted one-off counts without a job_cache row. The
// scheduler normally writes the row within a second of AddJob.
const oneOffHoldTTL = 2 * time.Minute

// oneOffUsage is what the account's one-offs hold: those that run, and those that a
// controller process has just admitted.
func (c *controllerAPI) oneOffUsage(account string) (int, int64, error) {
	if c == nil || c.tenancy == nil || account == "" {
		return 0, 0, nil
	}
	active, err := c.tenancy.ActiveOneOffs(account)
	if err != nil {
		return 0, 0, err
	}
	mb, err := oneOffsMemoryMB(active)
	return len(active), mb, err
}

func oneOffsMemoryMB(jobs []data.OneOffJob) (mb int64, err error) {
	for _, job := range jobs {
		if mb, err = addMemoryMB(mb, job.MemoryMB); err != nil {
			return 0, err
		}
	}
	return mb, nil
}

// errNothingToHold ends the admission of a release command that is no larger than its app: it counts
// as one of the processes that the app has.
var errNothingToHold = errors.New("the release command needs no more than the app has")

// admitOneOff refuses a one-off of an owned app whose account is suspended, and
// checks it against the account's max_processes and max_memory_mb, counting formations and running
// one-offs, then holds its place under jobUUID (TenancyRepo.HoldOneOff) and stamps
// job meta with the admitted MiB. The returned cancel drops the hold when AddJob
// fails. Apps without an owner are not checked or stamped.
func (c *controllerAPI) admitOneOff(ctx context.Context, app *ct.App, job *host.Job, jobUUID string) (func(), error) {
	noop := func() {}
	delete(job.Metadata, ct.JobMetaAboveQuota) // it can come from the app
	if !scaleQuotaApplies(c, app) {
		return noop, nil
	}
	if err := c.rejectAppIfSuspended(app); err != nil {
		return noop, err
	}
	extra, err := oneOffMemoryMB(job, c.buildJobMemoryAvailable())
	if err != nil {
		return noop, err
	}
	forms, err := c.accountFormations(app.OwnerAccount)
	if err != nil {
		return noop, err
	}
	moves, err := c.tenancy.OpenDeployments(app.OwnerAccount)
	if err != nil {
		return noop, err
	}
	use, err := c.formationsUse(app.OwnerAccount, forms, moves)
	if err != nil {
		return noop, err
	}
	with, err := use.plus(accountUse{1, extra})
	if err != nil {
		return noop, err
	}
	// The deployment has not started any of the new release yet. So its release command is one of the
	// processes of the app, and has to be no larger than what the app has, or to fit the quota.
	d := releaseCommand(ctx, moves, app, job)
	var inApp accountUse
	fits := false
	if d != nil {
		moves := asStep(moves, app.ID)
		now, err := c.formationsUse(app.OwnerAccount, forms, moves)
		if err != nil {
			return noop, err
		}
		if inApp, err = c.formationsUse(app.OwnerAccount, append(forms, releaseCommandFormation(app, d.NewRelease, extra)), moves); err != nil {
			return noop, err
		}
		fits = inApp.within(now)
	}
	limits, err := c.accountLimits(app.OwnerAccount)
	if err != nil {
		return noop, err
	}
	job.Metadata[ct.JobMetaOneOffMemoryMB] = strconv.FormatInt(extra, 10)
	err = c.tenancy.HoldOneOff(app.OwnerAccount, data.OneOffJob{UUID: jobUUID, MemoryMB: extra}, oneOffHoldTTL, func(active []data.OneOffJob) error {
		mem, err := oneOffsMemoryMB(active)
		if err != nil {
			return err
		}
		allows := func(use accountUse) error {
			all, err := use.plus(accountUse{len(active), mem})
			if err != nil {
				return err
			}
			memArg, err := memoryQuotaArg(all.memMB)
			if err != nil {
				return err
			}
			return limitsAllow(limits, 0, all.procs, memArg, 0, 0)
		}
		err = allows(with)
		if !isQuotaExceeded(err) || d == nil {
			return err
		}
		if fits {
			return errNothingToHold
		}
		if allows(inApp) != nil {
			return err
		}
		job.Metadata[ct.JobMetaAboveQuota] = d.ID
		return nil
	})
	if err == errNothingToHold {
		job.Metadata[ct.JobMetaAboveQuota] = d.ID
		return noop, nil
	}
	if err != nil {
		return noop, err
	}
	return func() {
		if err := c.tenancy.DropOneOffHold(jobUUID); err != nil {
			// It ends by itself after oneOffHoldTTL.
			logger.Error("error dropping the quota hold of a job that did not start", "app", app.ID, "job.id", job.ID, "err", err)
		}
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
	return pickAnswering(allowed, func(hosts []utils.HostClient) (utils.HostClient, func(), error) {
		return c.pickOneOffHostBelowCap(hosts, app, jobUUID, random.Math.Intn)
	})
}

// oneOffHostWait is how long a host has to answer before a one-off job goes to another one.
var oneOffHostWait = 3 * time.Second

// pickAnswering picks one of hosts with pick, and another one when that host does not answer
// (CORE-120): discoverd lists a host for some seconds after it was lost, and a user who runs
// a command then often does so because of that. Nothing was sent to the host yet.
func pickAnswering(hosts []utils.HostClient, pick func([]utils.HostClient) (utils.HostClient, func(), error)) (utils.HostClient, func(), error) {
	for left := hosts; len(left) > 0; {
		h, release, err := pick(left)
		if err != nil {
			return nil, nil, err
		}
		answer := make(chan error, 1)
		go func() {
			_, err := h.GetStatus()
			answer <- err
		}()
		select {
		case err = <-answer:
		case <-time.After(oneOffHostWait):
			err = fmt.Errorf("no answer in %s", oneOffHostWait)
		}
		if err == nil {
			return h, release, nil
		}
		release()
		logger.Warn("a one-off job goes to another host, because this one does not answer", "host.id", h.ID(), "err", err)
		left = slices.DeleteFunc(slices.Clone(left), func(o utils.HostClient) bool { return o.ID() == h.ID() })
	}
	return nil, nil, httphelper.JSONError{
		Code:    httphelper.ServiceUnavailableErrorCode,
		Message: "no host that can run this job answers",
		Retry:   true,
	}
}
