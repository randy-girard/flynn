package deployment

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/worker/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	sireniaclient "github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
	"github.com/randy-girard/flynn/pkg/updaterdeploy"
)

// syncTimeout bounds how long the sirenia deploy waits for a freshly started
// peer to catch up with its upstream (or for a new primary to become
// read-write). Large databases can take far longer than the historical
// 3-minute value to complete their initial base backup, so the default is
// generous and can be overridden via SIRENIA_DEPLOY_SYNC_TIMEOUT (a Go
// duration string, e.g. "30m").
var syncTimeout = func() time.Duration {
	const def = 15 * time.Minute
	if v := os.Getenv("SIRENIA_DEPLOY_SYNC_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}()

// killStoppedSireniaPeers kills old-release jobs whose sirenia peer was sent
// /stop by a deploy that then failed. A stopped peer leaves the cluster but its
// job keeps running, and the rollback restores the old formation count, so the
// scheduler would never replace it and the cluster stays a peer short.
func killStoppedSireniaPeers(client controller.Client, appID string, jobIDs []string, log log15.Logger) {
	for _, id := range jobIDs {
		if id == "" {
			continue
		}
		log.Warn("killing stopped sirenia peer job after failed deploy", "job_id", id)
		if err := client.DeleteJob(appID, id); err != nil {
			log.Error("error killing stopped sirenia peer job", "job_id", id, "err", err)
		}
	}
}

// asyncBackupSource is the peer a newly started async replacement replicates
// from while the async it replaces is still running. Sirenia appends a
// brand-new appliance id at the tail, so the new job follows the current
// tail. That tail is the async being replaced only when the chain has one
// async. On a longer chain the first replacement follows the original tail,
// and each later replacement follows the previous new job.
func asyncBackupSource(async []*discoverd.Instance, replacedIndex int, previousReplacement *discoverd.Instance) *discoverd.Instance {
	if previousReplacement != nil {
		return previousReplacement
	}
	if len(async) == 0 || replacedIndex < 0 || replacedIndex >= len(async) {
		return nil
	}
	return async[len(async)-1]
}

// syncReplacementUpstream is the peer a new sync replacement replicates from
// while the old sync is still running. The new job is appended at the tail,
// so it follows the last async replacement. That peer is the first new
// instance only when the chain had a single async.
func syncReplacementUpstream(lastAsyncReplacement, firstNewInstance *discoverd.Instance) *discoverd.Instance {
	if lastAsyncReplacement != nil {
		return lastAsyncReplacement
	}
	return firstNewInstance
}

func (d *DeployJob) deploySirenia() (err error) {
	log := d.logger.New("fn", "deploySirenia")
	log.Info("starting sirenia deployment")

	var stoppedJobs []string
	defer func() {
		if err != nil {
			killStoppedSireniaPeers(d.client, d.AppID, stoppedJobs, log)
		}
	}()

	if repairErr := repairOrphanSireniaFormations(d.client, log); repairErr != nil {
		log.Warn("error repairing orphan sirenia formations", "err", repairErr)
	} else if f, ferr := d.client.GetFormation(d.AppID, d.NewReleaseID); ferr == nil {
		d.newFormation = f
		if d.newFormation.Processes == nil {
			d.newFormation.Processes = make(map[string]int)
		}
	}

	processType := d.oldRelease.Env["SIRENIA_PROCESS"]
	// if the process type isn't set try getting it from the new release
	if processType == "" {
		processType = d.newRelease.Env["SIRENIA_PROCESS"]
	}
	// if it's still not set we have a problem.
	if processType == "" {
		return errors.New("unable to determine sirenia process type")
	}
	proc, ok := d.newRelease.Processes[processType]
	if !ok {
		return errors.New("sirenia process type not present in new release")
	}

	singletonRelease := func() bool {
		if d.oldRelease != nil && d.oldRelease.Env["SINGLETON"] == "true" {
			return true
		}
		return d.newRelease.Env["SINGLETON"] == "true"
	}()

	// EDGE-73: the engines may run from a release other than the one this
	// deploy starts from. Move them from there instead of finishing as a
	// no-op that leaves them on that release.
	if err := d.locateSireniaEngines(processType, proc, log); err != nil {
		log.Error("refusing sirenia deploy", "err", err)
		return err
	}

	// if sirenia process type is scaled to 0, skip and deploy non-sirenia processes
	if d.Processes[processType] == 0 {
		log.Info("sirenia process type scale = 0, skipping")
		return d.deployOneByOne()
	}
	// A single database peer runs in sirenia "singleton" mode. The HA rolling
	// strategy below requires primary, sync, and async peers; for a single
	// node we have to stop the old peer before starting the new one so the
	// data volume is released and can be adopted by the new release.
	if d.Processes[processType] == 1 {
		log.Info("sirenia process type scale = 1, using singleton deployment")
		return d.deploySireniaSingleton(processType, log)
	}
	// Bootstrap or legacy clusters can have SINGLETON=true while formation
	// counts still reflect HA; never use the HA rolling path in that case.
	if singletonRelease {
		log.Info("sirenia SINGLETON=true in release env, using singleton deployment")
		return d.deploySireniaSingleton(processType, log)
	}

	if err := sireniaRollHA(d, processType, proc, &stoppedJobs, log); err == errSireniaSingletonState {
		return d.deploySireniaSingleton(processType, log)
	} else if err != nil {
		return err
	}

	log.Info("stopping old jobs")
	d.oldFormation.Processes[processType] = 0
	if err := d.scaleOldRelease(true); err != nil {
		log.Error("error scaling old formation", "err", err)
		return err
	}
	if err := d.scaleSireniaEngineReleaseDown(processType, true, log); err != nil {
		return err
	}

	// do a one-by-one deploy for the other process types
	return d.deployOneByOne()
}

// deploySireniaSingleton replaces a single sirenia peer by submitting both
// formation changes (new release -> target, then old release -> 0) while the
// database is still up, then waiting for the new peer to register in
// discoverd.
//
// The serial scaleOneDownOneUp path cannot be used here because the singleton
// sirenia process is typically the controller's own datastore: once the
// scheduler stops the old job, the controller can no longer persist scale
// request or job state transitions, so waiting on the controller event stream
// for confirmation of the scale-down hangs until the deploy times out.
//
// The new formation is written first so the scale-up is committed and the
// scheduler has seen it before SIGTERM reaches postgres. Scaling the old
// release down first races a fast postgres shutdown: the second PutFormation
// (or the controller GetExpanded that turns it into a scheduler event) is
// aborted, the new job is never started, and the cluster is left without a
// datastore. The scheduler will not allocate a second empty volume while the
// old singleton still holds /data; it retries until that job is stopping and
// then adopts the existing dataset. Discoverd is independent of the
// controller database, so waiting for the new peer's Up event still works
// after postgres has restarted.
func (d *DeployJob) deploySireniaSingleton(processType string, log log15.Logger) error {
	proc, ok := d.newRelease.Processes[processType]
	if !ok {
		return fmt.Errorf("sirenia process type %q not present in new release", processType)
	}
	if proc.Service == "" {
		return fmt.Errorf("sirenia process type %q has no discoverd service", processType)
	}

	svc := discoverd.NewService(proc.Service)
	events := make(chan *discoverd.Event)
	stream, err := svc.Watch(events)
	if err != nil {
		log.Error("error creating service discovery watcher", "service", proc.Service, "err", err)
		return err
	}
	defer stream.Close()

	// drain initial events until current so any pre-existing Up events for
	// the old peer are absorbed before we start tracking the swap
	timeout := time.After(d.timeout)
waitCurrent:
	for {
		select {
		case <-d.stop:
			return worker.ErrStopped
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("service event stream closed unexpectedly: %s", stream.Err())
			}
			if event.Kind == discoverd.EventKindCurrent {
				break waitCurrent
			}
		case <-timeout:
			return errors.New("timed out waiting for sirenia discoverd current event")
		}
	}

	// write the new formation first while postgres can still commit, then
	// scale the old peer to zero. the scheduler places the new job against
	// the in-use volume (retrying) and only then stops the old job.
	d.newFormation.Processes[processType] = d.Processes[processType]
	log.Info("scaling new formation up", "release.id", d.NewReleaseID, "job.type", processType, "count", d.Processes[processType])
	if err := d.putFormation(d.newFormation, log); err != nil {
		log.Error("error scaling new formation up", "release.id", d.NewReleaseID, "err", err)
		return err
	}
	d.deployEvents <- ct.DeploymentEvent{
		ReleaseID: d.NewReleaseID,
		JobState:  ct.JobStateStarting,
		JobType:   processType,
	}

	d.oldFormation.Processes[processType] = 0
	log.Info("scaling old formation down", "release.id", d.OldReleaseID, "job.type", processType)
	if err := d.putFormation(d.oldFormation, log); err != nil {
		log.Error("error scaling old formation down", "release.id", d.OldReleaseID, "err", err)
		return err
	}
	if err := d.scaleSireniaEngineReleaseDown(processType, false, log); err != nil {
		return err
	}
	d.deployEvents <- ct.DeploymentEvent{
		ReleaseID: d.OldReleaseID,
		JobState:  ct.JobStateStopping,
		JobType:   processType,
	}

	// wait for the new peer to register in discoverd, which happens once
	// the new job is started by the scheduler and the sirenia process
	// reaches its running state on the adopted volume. Poll discoverd in
	// case the Up event was already consumed (or missed) after PutFormation.
	timeout = time.After(d.timeout)
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	for {
		if inst := lookupSireniaPeer(svc, d.NewReleaseID, processType, sireniaclient.ProcessIDKey(processType)); inst != nil {
			log.Info("new sirenia peer registered", "addr", inst.Addr)
			d.deployEvents <- ct.DeploymentEvent{
				ReleaseID: d.NewReleaseID,
				JobState:  ct.JobStateUp,
				JobType:   processType,
			}
			log.Info("waiting for new sirenia peer to accept writes", "addr", inst.Addr)
			if err := d.waitSireniaProgress(log, processType, "new peer read-write", []string{inst.Addr}, func() error {
				if err := d.sireniaClient(inst.Addr).WaitForReadWrite(syncTimeout); err != nil {
					return fmt.Errorf("new sirenia peer did not become read-write: %s", err)
				}
				return nil
			}); err != nil {
				return err
			}
			// proceed with non-sirenia process types now that
			// postgres is back up and the controller can again
			// persist scale state
			return d.deployOneByOne()
		}
		select {
		case <-d.stop:
			return worker.ErrStopped
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("service event stream closed unexpectedly: %s", stream.Err())
			}
			if event.Kind == discoverd.EventKindDown &&
				sireniaPeerMatchesRelease(event.Instance, d.OldReleaseID, processType) {
				d.deployEvents <- ct.DeploymentEvent{
					ReleaseID: d.OldReleaseID,
					JobState:  ct.JobStateDown,
					JobType:   processType,
				}
			}
		case <-poll.C:
		case <-timeout:
			return errors.New("timed out waiting for new sirenia peer to come up")
		}
	}
}

// sireniaRollHA replaces every peer of an HA sirenia cluster with a peer of
// the new release (asyncs, then the sync, then the primary) and returns once
// the new primary accepts writes. Scaling the replaced formations down is
// left to the caller. Tests replace it with a fake cluster.
var sireniaRollHA = (*DeployJob).deploySireniaHA

// locateSireniaEngines finds the formation that runs the app's engines when it
// is not the deploy's old release (EDGE-73). The deployment copies the
// current release's formation, so when an older release runs the engines
// (the sirenia primary's FLYNN_RELEASE_ID) and the current release asks for
// none, the deploy used to scale nothing and leave them there for good. Here
// the deploy adopts that release: it rolls the engines it runs onto the new
// release and scales that formation down at the end, as it does the old
// one. When engines run elsewhere but not from the primary's release and the
// current release asks for none, the deploy fails rather than finish without
// moving them.
func (d *DeployJob) locateSireniaEngines(processType string, proc ct.ProcessType, log log15.Logger) error {
	d.sireniaEngine = nil
	var forms []*ct.Formation
	err := d.retryAPI("list formations to find the sirenia engines", log, func() (err error) {
		forms, err = d.client.FormationList(d.AppID)
		return err
	})
	if err != nil {
		log.Warn("could not list formations to find the sirenia engines", "err", err)
		return nil
	}
	var elsewhere []*ct.Formation
	for _, f := range forms {
		if f == nil || f.ReleaseID == d.OldReleaseID || f.ReleaseID == d.NewReleaseID || f.Processes[processType] <= 0 {
			continue
		}
		elsewhere = append(elsewhere, f)
	}
	if len(elsewhere) == 0 {
		return nil
	}
	primary, perr := sireniaPrimaryRelease(proc.Service)
	if perr != nil {
		log.Warn("could not read the sirenia primary", "service", proc.Service, "err", perr)
	}
	var engine *ct.Formation
	for _, f := range elsewhere {
		if primary != "" && f.ReleaseID == primary {
			engine = f
		}
	}
	target := d.Processes[processType]
	describe := func() string {
		parts := make([]string, 0, len(elsewhere))
		for _, f := range elsewhere {
			parts = append(parts, fmt.Sprintf("%s=%d", f.ReleaseID, f.Processes[processType]))
		}
		return strings.Join(parts, ", ")
	}
	if engine == nil {
		if target > 0 || (primary != "" && primary == d.NewReleaseID) {
			log.Warn("other formations run sirenia engines but the sirenia primary is not on them; leaving them to the orphan repair",
				"process", processType, "formations", describe(), "active.release.id", primary)
			return nil
		}
		return fmt.Errorf("the current release %s runs no %s engines but %s do and the sirenia primary (%q) is not on one of them; not deploying without moving the engines",
			d.OldReleaseID, processType, describe(), primary)
	}
	d.sireniaEngine = engine
	if target <= 0 {
		log.Warn("the current release runs no sirenia engines; moving the engines of the primary's release to the new release",
			"process", processType, "current.release.id", d.OldReleaseID, "engines.release.id", engine.ReleaseID,
			"count", engine.Processes[processType], "new.release.id", d.NewReleaseID)
		d.Processes[processType] = engine.Processes[processType]
	} else {
		log.Warn("the sirenia primary runs from a release that is not the current release; scaling it down with the old release once the engines have moved",
			"process", processType, "current.release.id", d.OldReleaseID, "engines.release.id", engine.ReleaseID,
			"count", engine.Processes[processType])
	}
	return nil
}

func (d *DeployJob) sireniaEngineReleaseID() string {
	if d.sireniaEngine == nil {
		return ""
	}
	return d.sireniaEngine.ReleaseID
}

// scaleSireniaEngineReleaseDown zeroes processType on the formation adopted
// by locateSireniaEngines once its engines have been replaced (wait) or, for
// a singleton, right after the old release (no wait). Other process types of
// that formation are kept.
func (d *DeployJob) scaleSireniaEngineReleaseDown(processType string, wait bool, log log15.Logger) error {
	if d.sireniaEngine == nil {
		return nil
	}
	rid := d.sireniaEngine.ReleaseID
	var form *ct.Formation
	err := d.retryAPI("get the engines' formation "+rid, log, func() (err error) {
		form, err = d.client.GetFormation(d.AppID, rid)
		return err
	})
	if err == controller.ErrNotFound {
		return nil
	} else if err != nil {
		log.Error("error getting the engines' formation", "release.id", rid, "err", err)
		return err
	}
	if form.Processes[processType] <= 0 {
		return nil
	}
	processes := make(map[string]int, len(form.Processes))
	for typ, n := range form.Processes {
		processes[typ] = n
	}
	processes[processType] = 0
	log.Info("scaling the replaced engines' formation down", "release.id", rid, "job.type", processType)
	if !wait {
		form.Processes = processes
		if err := d.putFormation(form, log); err != nil {
			log.Error("error scaling the engines' formation down", "release.id", rid, "err", err)
			return err
		}
		return nil
	}
	err = d.scaleAppRelease(rid, ct.ScaleOptions{
		Processes:        processes,
		Tags:             form.Tags,
		Timeout:          &d.timeout,
		Stop:             d.stop,
		JobEventCallback: d.logJobEvent,
	})
	if err != nil {
		log.Error("error scaling the engines' formation down", "release.id", rid, "err", err)
	}
	return err
}

// putFormation writes a formation, retrying a transient error for
// apiRetryBudget (EDGE-65). The write sets absolute counts, so repeating it
// after a lost answer is safe.
func (d *DeployJob) putFormation(form *ct.Formation, log log15.Logger) error {
	return d.retryAPI("put formation "+form.ReleaseID, log, func() error {
		return d.client.PutFormation(form)
	})
}

// sireniaState is the cluster state that discoverd publishes for service, nil when there
// is none.
func sireniaState(service string) (*state.State, error) {
	meta, err := discoverd.NewService(service).GetMeta()
	if err != nil {
		if discoverd.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if meta == nil || len(meta.Data) == 0 {
		return nil, nil
	}
	cluster := &state.State{}
	return cluster, json.Unmarshal(meta.Data, cluster)
}

func instanceRelease(inst *discoverd.Instance) string {
	if inst == nil {
		return ""
	}
	return inst.Meta["FLYNN_RELEASE_ID"]
}

// sireniaPrimaryRelease returns FLYNN_RELEASE_ID of the sirenia primary that
// discoverd publishes for service ("" when there is none). Tests replace it.
var sireniaPrimaryRelease = func(service string) (string, error) {
	cluster, err := sireniaState(service)
	if err != nil || cluster == nil {
		return "", err
	}
	return instanceRelease(cluster.Primary), nil
}

// sireniaClusterReleases returns FLYNN_RELEASE_ID of every member of the
// sirenia cluster that discoverd publishes for service: the primary first,
// then the sync, then the asyncs. Tests replace it.
var sireniaClusterReleases = func(service string) ([]string, error) {
	cluster, err := sireniaState(service)
	if err != nil || cluster == nil {
		return nil, err
	}
	var out []string
	for _, inst := range append([]*discoverd.Instance{cluster.Primary, cluster.Sync}, cluster.Async...) {
		if inst != nil {
			out = append(out, instanceRelease(inst))
		}
	}
	return out, nil
}

// sireniaCaughtUp is caughtUpPeer for the cluster that discoverd publishes for service.
// Tests replace it.
var sireniaCaughtUp = func(service, newRelease string, client func(addr string) *sireniaclient.Client) (bool, error) {
	cluster, err := sireniaState(service)
	if err != nil || cluster == nil {
		return false, err
	}
	return caughtUpPeer(cluster, newRelease, client), nil
}

// caughtUpPeer is whether a standby of another release than newRelease has what the
// primary has, so that it can be the sync at once. A peer is a member of the cluster from
// before its base backup. When the primary itself is of newRelease nobody can replace it.
func caughtUpPeer(cluster *state.State, newRelease string, client func(addr string) *sireniaclient.Client) bool {
	if cluster.Singleton {
		return true
	}
	if cluster.Primary == nil || instanceRelease(cluster.Primary) == newRelease {
		return false
	}
	up, err := client(cluster.Primary.Addr).Status()
	if err != nil {
		return false
	}
	for _, inst := range append([]*discoverd.Instance{cluster.Sync}, cluster.Async...) {
		if inst == nil || instanceRelease(inst) == newRelease {
			continue
		}
		if down, err := client(inst.Addr).Status(); err == nil && sireniaclient.CaughtUp(up, down) {
			return true
		}
	}
	return false
}

// sireniaRollbackJoinTimeout bounds how long a sirenia rollback waits for the
// old release's peers to join the cluster before it removes the new
// release's peers; sireniaRollbackCatchUpTimeout is how long one of them may take for
// its base backup after that, and sireniaRollbackPoll is how often it looks.
var (
	sireniaRollbackJoinTimeout    = 2 * time.Minute
	sireniaRollbackCatchUpTimeout = 15 * time.Minute
	sireniaRollbackPoll           = time.Second
)

// errSireniaSingletonState is returned by the HA roll when discoverd says the
// cluster runs in singleton mode; the caller then deploys it as a singleton.
var errSireniaSingletonState = errors.New("sirenia cluster is in singleton mode")

// repairOrphanSireniaFormations is the updater's orphan repair; tests replace
// it because it reads discoverd.
var repairOrphanSireniaFormations = updaterdeploy.RepairOrphanSireniaFormations

func (d *DeployJob) deploySireniaHA(processType string, proc ct.ProcessType, stoppedJobs *[]string, log log15.Logger) error {
	loggedErr := func(format string, v ...interface{}) error {
		e := fmt.Sprintf(format, v...)
		log.Error(e)
		return errors.New(e)
	}

	events := make(chan *discoverd.Event)
	stream, err := discoverd.NewService(proc.Service).Watch(events)
	if err != nil {
		log.Error("error creating service discovery watcher", "service", processType, "err", err)
		return err
	}
	defer stream.Close()

	var serviceMeta *discoverd.ServiceMeta
	timeout := time.After(d.timeout)
loop:
	for {
		select {
		case <-d.stop:
			return worker.ErrStopped
		case event, ok := <-events:
			if !ok {
				return loggedErr("service event stream closed unexpectedly: %s", stream.Err())
			}
			switch event.Kind {
			case discoverd.EventKindCurrent:
				break loop
			case discoverd.EventKindServiceMeta:
				serviceMeta = event.ServiceMeta
			case discoverd.EventKindUp:
				// A second worker can claim this job after the primary
				// stop drops the que lock. The new-release peer it sees
				// was started by the attempt that is still running.
				// Failing here rolls that formation back and deletes the
				// only live database.
				if err := sireniaStartupPeerError(d.NewReleaseID, event.Instance); err != nil {
					log.Warn("new release peer already registered, leaving the in-progress deploy alone", "addr", event.Instance.Addr)
					return err
				}
			}
		case <-timeout:
			return loggedErr("timed out waiting for current service event")
		}
	}

	if serviceMeta == nil {
		return loggedErr("missing sirenia cluster state")
	}

	var state state.State
	log.Info("decoding sirenia cluster state")
	if err := json.Unmarshal(serviceMeta.Data, &state); err != nil {
		log.Error("error decoding sirenia cluster state", "err", err)
		return err
	}

	// abort if in singleton mode or not deploying from a clean state
	if state.Singleton {
		log.Info("sirenia discoverd state is singleton, using singleton deployment")
		return errSireniaSingletonState
	}
	readyState, err := d.waitForSireniaClusterReady(proc.Service, processType, &state, events, stream, log)
	if err != nil {
		return loggedErr("%s", err.Error())
	}
	state = *readyState

	// Peers from aborted rolling deploys can linger briefly in discoverd even
	// after orphan formation repair; try repair again before failing the deploy.
	if repairErr := repairOrphanSireniaFormations(d.client, log); repairErr != nil {
		log.Warn("error repairing orphan sirenia formations before deploy", "err", repairErr)
	}
	instances, err := discoverd.InstancesOrEmpty(discoverd.NewService(proc.Service))
	if err != nil {
		return loggedErr("error listing sirenia service instances: %s", err)
	}
	for _, inst := range instances {
		if inst == nil || inst.Meta == nil {
			continue
		}
		if rid := inst.Meta["FLYNN_RELEASE_ID"]; rid != "" && rid != d.OldReleaseID && rid != d.sireniaEngineReleaseID() {
			log.Warn("sirenia peer from non-active release still in discoverd after repair",
				"release.id", rid, "active.release.id", d.OldReleaseID, "addr", inst.Addr)
		}
	}

	svc := discoverd.NewService(proc.Service)
	// instanceRegistered reports whether an instance is still present in
	// discoverd. On a discoverd error it assumes the instance is still present
	// so callers fall back to the event stream / timeout rather than declaring
	// a live peer gone.
	instanceRegistered := func(id string) bool {
		insts, err := discoverd.InstancesOrEmpty(svc)
		if err != nil {
			return true
		}
		for _, i := range insts {
			if i != nil && i.ID == id {
				return true
			}
		}
		return false
	}

	stopInstance := func(inst *discoverd.Instance) error {
		log := log.New("job_id", inst.Meta["FLYNN_JOB_ID"], "addr", inst.Addr)

		sendDown := func() {
			d.deployEvents <- ct.DeploymentEvent{
				ReleaseID: d.OldReleaseID,
				JobState:  ct.JobStateDown,
				JobType:   processType,
			}
		}

		d.deployEvents <- ct.DeploymentEvent{
			ReleaseID: d.OldReleaseID,
			JobState:  ct.JobStateStopping,
			JobType:   processType,
		}

		// A peer left over from a previous aborted deploy may already be gone
		// from discoverd (its job is dead and its heartbeat lease expired).
		// There is nothing to stop, and trying to reach it would block on dial
		// retries for ~30s and then fail the whole deploy.
		if !instanceRegistered(inst.ID) {
			log.Info("peer already gone from discoverd, treating as stopped")
			sendDown()
			return nil
		}

		peer := d.sireniaClient(inst.Addr)
		log.Info("stopping peer")
		*stoppedJobs = append(*stoppedJobs, inst.Meta["FLYNN_JOB_ID"])
		if err := peer.Stop(); err != nil {
			switch {
			case sireniaclient.IsRecoverableStopError(err):
				log.Warn("stop request timed out, waiting for peer to leave discoverd", "err", err)
			case sireniaclient.IsPeerUnreachableError(err):
				log.Warn("peer unreachable, treating as already stopping and waiting for it to leave discoverd", "err", err)
			default:
				log.Error("error stopping peer", "err", err)
				return err
			}
		}
		log.Info("waiting for peer to stop")
		timeout := time.After(d.timeout)
		poll := time.NewTicker(2 * time.Second)
		defer poll.Stop()
		for {
			select {
			case event, ok := <-events:
				if !ok {
					return loggedErr("service event stream closed unexpectedly: %s", stream.Err())
				}
				if event.Kind == discoverd.EventKindDown && event.Instance != nil && event.Instance.ID == inst.ID {
					sendDown()
					return nil
				}
			case <-poll.C:
				// The instance's Down event may have been consumed while
				// waiting for another instance to come up, so also detect
				// departure by polling discoverd directly.
				if !instanceRegistered(inst.ID) {
					log.Info("peer no longer registered in discoverd, treating as stopped")
					sendDown()
					return nil
				}
			case <-timeout:
				return loggedErr("timed out waiting for peer to stop")
			}
		}
	}

	idKey := sireniaclient.ProcessIDKey(processType)

	// newPrimary is the first new instance started, newSync the second.
	// started is every new peer already accepted, including later asyncs.
	var newPrimary, newSync *discoverd.Instance
	var started []*discoverd.Instance
	startInstance := func() (*discoverd.Instance, error) {
		log.Info("starting new instance")
		d.deployEvents <- ct.DeploymentEvent{
			ReleaseID: d.NewReleaseID,
			JobState:  ct.JobStateStarting,
			JobType:   processType,
		}
		d.newFormation.Processes[processType]++
		// use PutFormation rather than ScaleAppRelease so we can use a
		// custom wait loop below
		if err := d.putFormation(d.newFormation, log); err != nil {
			log.Error("error scaling new formation up by one", "err", err)
			return nil, err
		}
		log.Info("waiting for new instance to come up")
		exclude := sireniaStartExclude(started)
		var inst *discoverd.Instance
		timeout := time.After(d.timeout)
		poll := time.NewTicker(2 * time.Second)
		defer poll.Stop()
	loop:
		for {
			if found := lookupSireniaPeer(svc, d.NewReleaseID, processType, idKey, exclude...); found != nil {
				inst = found
				break loop
			}
			select {
			case event, ok := <-events:
				if !ok {
					return nil, loggedErr("service event stream closed unexpectedly: %s", stream.Err())
				}
				if event.Kind == discoverd.EventKindUp &&
					sireniaPeerMatchesRelease(event.Instance, d.NewReleaseID, processType) &&
					!sireniaPeerExcluded(event.Instance, idKey, exclude) {
					inst = event.Instance
					break loop
				}
			case <-poll.C:
			case <-timeout:
				return nil, loggedErr("timed out waiting for new instance to come up")
			}
		}
		if newPrimary == nil {
			newPrimary = inst
		} else if newSync == nil {
			newSync = inst
		}
		started = append(started, inst)
		d.deployEvents <- ct.DeploymentEvent{
			ReleaseID: d.NewReleaseID,
			JobState:  ct.JobStateUp,
			JobType:   processType,
		}
		return inst, nil
	}
	waitForSync := func(upstream, downstream *discoverd.Instance) error {
		log.Info("waiting for replication sync", "upstream", upstream.Addr, "downstream", downstream.Addr)
		return d.waitSireniaProgress(log, processType, "replication sync", []string{upstream.Addr, downstream.Addr}, func() error {
			sc := d.sireniaClient(upstream.Addr)
			if err := sc.WaitForReplSync(downstream, sireniaclient.ProcessIDKey(processType), syncTimeout); err != nil {
				log.Error("error waiting for replication sync", "err", err)
				return err
			}
			return nil
		})
	}
	waitForReadWrite := func(inst *discoverd.Instance) error {
		log.Info("waiting for read-write", "inst", inst.Addr)
		return d.waitSireniaProgress(log, processType, "read-write", []string{inst.Addr}, func() error {
			sc := d.sireniaClient(inst.Addr)
			if err := sc.WaitForReadWrite(syncTimeout); err != nil {
				log.Error("error waiting for read-write", "err", err)
				return err
			}
			return nil
		})
	}
	waitForTopology := func(pred func(*sireniaclient.Status) bool, what string) error {
		log.Info("waiting for sirenia topology", "what", what)
		primaryAddr := ""
		if state.Primary != nil {
			primaryAddr = state.Primary.Addr
		}
		return d.waitSireniaProgress(log, processType, what, []string{primaryAddr}, func() error {
			sc := d.sireniaClient(state.Primary.Addr)
			if err := sc.WaitUntil(pred, syncTimeout); err != nil {
				if st, serr := sc.Status(); serr == nil && st != nil && st.Peer != nil && st.Peer.State != nil {
					log.Error("error waiting for sirenia topology", "what", what, "err", err, "asyncs", len(st.Peer.State.Async))
				} else {
					log.Error("error waiting for sirenia topology", "what", what, "err", err)
				}
				return err
			}
			return nil
		})
	}
	waitForReplica := func(inst, upstream *discoverd.Instance, what string) error {
		log.Info("waiting for replica to follow upstream", "what", what, "inst", inst.Addr, "upstream", upstream.Addr)
		return d.waitSireniaProgress(log, processType, what, []string{upstream.Addr, inst.Addr}, func() error {
			sc := d.sireniaClient(inst.Addr)
			if err := sc.WaitUntil(sireniaclient.ReplicaOf(upstream, idKey), syncTimeout); err != nil {
				log.Error("error waiting for replica to follow upstream", "what", what, "err", err)
				return err
			}
			return nil
		})
	}
	// waitForSyncPeer blocks until the cluster (as reported by upstream) names
	// successor as its synchronous peer. Stopping the primary before its
	// designated successor is the recorded sync leaves the cluster unable to
	// elect a new primary: only the sync can take over, so if a different peer
	// is still the sync when the primary dies, that peer must take over instead
	// of the new peer we started, and the new primary never becomes read-write.
	waitForSyncPeer := func(upstream, successor *discoverd.Instance) error {
		log.Info("waiting for successor to become the synchronous peer", "upstream", upstream.Addr, "successor", successor.Addr)
		return d.waitSireniaProgress(log, processType, "successor is recorded sync", []string{upstream.Addr}, func() error {
			sc := d.sireniaClient(upstream.Addr)
			deadline := time.After(syncTimeout)
			poll := time.NewTicker(time.Second)
			defer poll.Stop()
			for {
				status, err := sc.Status()
				if err == nil && status.Peer != nil && status.Peer.State != nil &&
					sireniaclient.SamePeer(idKey, status.Peer.State.Sync, successor) {
					return nil
				}
				select {
				case <-deadline:
					return loggedErr("timed out waiting for successor %s to become the synchronous peer", successor.Addr)
				case <-poll.C:
				}
			}
		})
	}

	// asyncUpstream is the instance we will query for replication status
	// of the new async, which will be the sync if there is only one
	// async, or the tail async otherwise.
	asyncUpstream := state.Sync
	if len(state.Async) > 1 {
		asyncUpstream = state.Async[len(state.Async)-1]
	}
	var previousReplacement *discoverd.Instance
	for i := 0; i < len(state.Async); i++ {
		log.Info("replacing an Async node")
		oldAsync := state.Async[i]
		newInst, err := startInstance()
		if err != nil {
			return err
		}
		// Discoverd registration happens before pg_basebackup. The new job
		// is appended at the tail and replicates from the current tail, so
		// keep that backup source up until the new database is running.
		if err := waitForTopology(sireniaclient.AsyncReplaceTopologyReady(oldAsync, newInst, idKey), "new peer is tail async of the peer it replaces"); err != nil {
			return err
		}
		if err := waitForReplica(newInst, asyncBackupSource(state.Async, i, previousReplacement), "new async finished base backup"); err != nil {
			return err
		}
		if err := stopInstance(oldAsync); err != nil {
			return err
		}
		if err := waitForSync(asyncUpstream, newInst); err != nil {
			return err
		}
		// the new instance is now the tail async
		asyncUpstream = newInst
		previousReplacement = newInst
	}

	log.Info("replacing the Sync node")
	// Start the replacement *before* stopping the old sync so the replica
	// set keeps three live peers during the new job's base backup. The new
	// job is appended at the tail and replicates from the last async
	// replacement, then the old sync can stop.
	newInst, err := startInstance()
	if err != nil {
		return err
	}
	if err := waitForTopology(sireniaclient.SyncReplaceTopologyReady(state.Sync, newPrimary, newInst, idKey), "new peer is tail async"); err != nil {
		return err
	}
	if err := waitForReplica(newInst, syncReplacementUpstream(previousReplacement, newPrimary), "sync replacement finished base backup"); err != nil {
		return err
	}
	if err := stopOldSync(state.Sync, newPrimary, waitForSync, stopInstance); err != nil {
		return err
	}
	if err := waitForSyncPeer(state.Primary, newPrimary); err != nil {
		return err
	}
	if err := waitForSync(state.Primary, newPrimary); err != nil {
		return err
	}

	// wait for the new Sync to catch the new Primary *before* killing the
	// old Primary to avoid backups failing
	if err := waitForSync(newPrimary, newSync); err != nil {
		return err
	}

	log.Info("replacing the Primary node")
	_, err = startInstance()
	if err != nil {
		return err
	}
	// Ensure newPrimary is the recorded synchronous peer before stopping the
	// old primary so the takeover elects it (and not some other peer) as the
	// new primary.
	if err := waitForSyncPeer(state.Primary, newPrimary); err != nil {
		return err
	}
	if err := stopInstance(state.Primary); err != nil {
		return err
	}
	if err := waitForReadWrite(newPrimary); err != nil {
		return err
	}
	return nil
}

// stopOldSync stops the old sync once the peer after it has replayed what it
// has. That peer becomes the sync, which every commit waits for, and it can have
// fallen behind again since it started: the base backup of the next peer lies in
// between.
func stopOldSync(oldSync, successor *discoverd.Instance, waitForSync func(upstream, downstream *discoverd.Instance) error, stop func(*discoverd.Instance) error) error {
	if err := waitForSync(oldSync, successor); err != nil {
		return err
	}
	return stop(oldSync)
}
