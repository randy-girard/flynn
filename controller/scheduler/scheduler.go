package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/buildadmit"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/placement"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/stream"
	"github.com/randy-girard/flynn/pkg/typeconv"
	"github.com/randy-girard/flynn/router/types"
)

const (
	eventBufferSize = 1000
	// defaultHostSilentTimeout is how long the machine of a host that discoverd
	// lost (10 s) may not even refuse a connection. Then it is off, or cut off
	// from here, and others take the place of its jobs that keep no data.
	defaultHostSilentTimeout = 20 * time.Second
	// defaultHostAwayTimeout is how long flynn-host may not answer until all
	// jobs of the host count as stopped. They run on while flynn-host restarts
	// (about 10 s, at times 30 s), and also when only the network is away: a
	// database must not be replaced too soon.
	defaultHostAwayTimeout = 60 * time.Second
	hostDialTimeout        = 2 * time.Second
	routerDrainTimeout     = 10 * time.Second
	routerBackendUpTimeout = 10 * time.Second
	// capacityRefreshTimeout bounds one leader GetStats. It matches the
	// scheduler host HTTP client timeout and the controller jobs-stats
	// host bound. The shared client timeout stays 10s because placement
	// RPCs use that client.
	capacityRefreshTimeout = 10 * time.Second
	// capacityRefreshConcurrency matches the controller jobs-stats fan-out
	// so a large cluster does not open one stats connection per host.
	capacityRefreshConcurrency = 8
)

var (
	ErrNotLeader        = errors.New("scheduler is not the leader")
	ErrNoHosts          = errors.New("no hosts found")
	ErrJobNotPending    = errors.New("job is no longer pending")
	ErrNoHostsMatchTags = errors.New("no hosts found matching job tags")
	ErrHostIsDown       = errors.New("host is down")
	ErrNoHostCapacity   = errors.New("no hosts with enough reserved CPU or memory")
	// ErrPersistentSingletonCap is returned when every eligible host is
	// already at flynn-max-persistent-singletons. StartJob leaves the job
	// blocked. It is not a tag mismatch and it is not the CPU/memory cap.
	ErrPersistentSingletonCap = errors.New("every matching host is at its persistent singleton cap")
	// ErrVolumeInUse is returned when a singleton sirenia job must adopt an
	// existing data volume that is still held by a running peer. StartJob
	// retries until the old job is stopping so we never allocate a second
	// empty dataset (which would look like a successful deploy of a blank DB).
	ErrVolumeInUse = errors.New("matching persistent volume is still in use")
	// ErrOmniHostsFull is returned when every host that may run an omni job
	// already runs its share, e.g. a restart for a host that is rebooting.
	ErrOmniHostsFull = errors.New("every matching host already runs its omni jobs")
)

type Scheduler struct {
	utils.ControllerClient
	utils.ClusterClient

	discoverd Discoverd
	isLeader  *bool

	logger log15.Logger

	hostSilentTimeout time.Duration
	hostAwayTimeout   time.Duration
	// hostAnswers reports whether the machine of a host answers at all, replaced in tests.
	hostAnswers func(utils.HostClient) bool
	// hostGivenUp is when the jobs of a host last counted as stopped, by host ID.
	hostGivenUp map[string]time.Time

	// snapshotTimeout bounds one host, formation or volume stream connection:
	// if nothing of the current list has arrived for that long the stream is
	// dropped and reconnected. snapshotGiveUp bounds the whole wait; past
	// it the scheduler exits (deregistering from discoverd) so another
	// scheduler can lead. exit is the exit hook, replaced in tests.
	snapshotTimeout time.Duration
	snapshotGiveUp  time.Duration
	exit            func()

	formations Formations
	sinks      map[string]*ct.Sink
	hosts      map[string]*Host
	routers    map[string]*Router
	jobs       Jobs
	// seenProcessTypes records app+type pairs that have already run as
	// something other than blocked. Stopped jobs are removed from jobs;
	// this set is what keeps the next start a scale. It is in-memory only.
	seenProcessTypes map[processTypeKey]struct{}
	// downInFlight counts down PUTs queued for a job UUID and not yet
	// finished. downPersistFailed keeps a stopped job when the last down
	// PUT failed and the controller may still not have that row.
	downInFlight       map[string]int
	downPersistFailed  map[string]struct{}
	downPersistResults chan downPersistResult
	volumes            map[string]*Volume
	routes             *routerRoutes
	services           map[string]*Service

	jobEvents    chan *host.Event
	volumeEvents chan *VolumeEvent

	stop     chan struct{}
	stopOnce sync.Once

	syncJobs       chan struct{}
	syncFormations chan struct{}
	syncSinks      chan struct{}
	syncVolumes    chan struct{}

	// volumeReaps tracks in-flight host destroys of decommissioned
	// volumes; volumeReaping holds their IDs so a pass does not start a
	// second destroy of the same volume (volume_reap.go).
	volumeReaps           sync.WaitGroup
	volumeReaping         map[string]struct{}
	syncHosts             chan struct{}
	hostChecks            chan struct{}
	rectify               chan struct{}
	sendTelemetry         chan struct{}
	hostEvents            chan *discoverd.Event
	serviceEvents         chan *discoverd.Event
	routerServiceEvents   chan *discoverd.Event
	routerStreamEvents    chan *RouterEvent
	formationEvents       chan *ct.ExpandedFormation
	sinkEvents            chan *ct.Sink
	controllerPersist     chan interface{}
	placementRequests     chan *PlacementRequest
	internalStateRequests chan *InternalStateRequest

	// hostVolumeIDs maps host ID to app volume IDs present on that host.
	// Rebuilt during SyncVolumes and used to avoid adopting volumes that
	// were garbage-collected on the host but still exist in the scheduler.
	hostVolumeIDs map[string]map[string]struct{}

	// volumeMisses counts consecutive SyncVolumes polls where a tracked
	// volume was absent from the host listing. A single miss after host
	// restart is often an incomplete ListVolumes (ZFS still importing);
	// destroying then makes HA postgres deploys allocate empty datasets.
	volumeMisses map[string]int

	rectifyBatch map[utils.FormationKey]struct{}

	// formationlessJobs is a map of formation keys to a list of jobs
	// which are in-memory but do not have a formation (because the
	// formation lookup failed when we got an event for the job), and is
	// used to update the jobs once we get the formation during a sync
	// so that we can determine if the job should actually be running
	formationlessJobs map[utils.FormationKey]map[string]*Job

	// formationSeq counts handleFormation calls. A formation sync records it
	// before its controller request so it can tell which formations it
	// could not have seen.
	formationSeq uint64

	// pause and resume are used by tests to control the main loop
	pause  chan struct{}
	resume chan struct{}

	// generateJobUUID generates a UUID for new job IDs and is overridden in tests
	// to make them more predictable
	generateJobUUID func() string

	routerBackends map[string]*RouterBackend
	routersCurrent map[string]routerCurrent // by router ID, while its first events come

	// rebalance is the replica move in flight, rebalanceNext the earliest
	// time for the next one, and rebalanceCh triggers a check (rebalance.go).
	rebalance     *rebalanceMove
	rebalanceNext time.Time
	rebalanceCh   chan struct{}

	// reserveResources, when true on a runtime, only places jobs using
	// that runtime on a host that still has the requested CPU and memory
	// free. Off by default per runtime.
	profileReserve map[string]bool
	profileTags    map[string]map[string]string

	// tenancyMode is cluster_settings.tenancy_mode. Empty until the first
	// successful GET /tenancy. Hosted reserves builtin small, medium, and
	// large even when the stored flag is off. Self-hosted uses the flag.
	tenancyMode string

	// workloadPlacement is cluster_settings.workload_placement. Empty until
	// the first successful read, which behaves as mixed. A failed read keeps
	// the last mode. split filters new placements by flynn-role and does not
	// stop jobs that are already running.
	workloadPlacement string

	// maxRestarts is RuntimeSettings.MaxRestarts: how many consecutive
	// crashes are restarted before a process is left stopped. 0 is unlimited.
	maxRestarts int

	// restartsExhausted counts, per formation and process type, the
	// processes left stopped after reaching maxRestarts. formationDiff
	// subtracts them so rectify does not start replacements.
	restartsExhausted map[utils.FormationKey]Processes

	// jobRestartInterval is RuntimeSettings.JobRestartInterval: running jobs
	// older than this are restarted one at a time (see restartAgedJobs).
	// 0 disables periodic restarts, which is also the state until the
	// cluster setting has been loaded.
	jobRestartInterval time.Duration

	// singleInstanceRestart is RuntimeSettings.SingleInstanceRestart: when
	// true, periodic restarts may also replace the only instance of a user
	// app process type (see eligibleForAgeRestart).
	singleInstanceRestart bool

	// loopApply carries host and controller read results back onto the
	// scheduler goroutine. Workers only do I/O.
	loopApply chan func()
	// loopActive is set by the scheduler goroutine once the loop is
	// running. Startup sync stays synchronous while it is false.
	loopActive bool
	// holdRectify delays rectify until an in-loop leader promotion has
	// applied its host, formation, and job sync.
	holdRectify   bool
	leaderSeq     uint64
	pendingLeader *leaderBarrier

	jobsInFlight       bool
	jobsAgain          bool
	volsInFlight       bool
	volsAgain          bool
	formationsInFlight bool
	formationsAgain    bool
	sinksInFlight      bool
	sinksAgain         bool
	hostsInFlight      bool
	hostsAgain         bool
	checksInFlight     bool
	checksAgain        bool
	capacityInFlight   bool
	capacityAgain      bool

	hostFollowInFlight map[string]struct{}
	hostSyncWait       map[string]struct{}
	hostSyncPending    int
	hostSyncFailed     bool
	hostSyncLeader     uint64

	volListInFlight map[string]struct{}
	volSnap         map[string]map[string]struct{}
	volSnapFailed   map[string]struct{}
	placementHolds  []*placementHold

	// buildTick wakes the leader to place pending compiles. It stays nil
	// in tests so it never fires. The list itself runs off this loop.
	buildTick      <-chan time.Time
	buildStarting  map[string]struct{}
	buildsInFlight bool
	buildLimits    buildadmit.Limits
}

func NewScheduler(cluster utils.ClusterClient, cc utils.ControllerClient, disc Discoverd, l log15.Logger) *Scheduler {
	// One app whose secrets cannot be read must not stop the others: see handleFormation and
	// keepUnreadableSink.
	controller.MarkUnreadable(cc)
	return &Scheduler{
		ControllerClient:      cc,
		ClusterClient:         cluster,
		discoverd:             disc,
		logger:                l,
		hostSilentTimeout:     defaultHostSilentTimeout,
		hostAwayTimeout:       defaultHostAwayTimeout,
		hostAnswers:           hostAnswers,
		snapshotTimeout:       defaultSnapshotTimeout,
		snapshotGiveUp:        defaultSnapshotGiveUp,
		exit:                  func() { shutdown.ExitWithCode(1) },
		profileReserve:        make(map[string]bool),
		profileTags:           make(map[string]map[string]string),
		restartsExhausted:     make(map[utils.FormationKey]Processes),
		hosts:                 make(map[string]*Host),
		routers:               make(map[string]*Router),
		jobs:                  make(map[string]*Job),
		seenProcessTypes:      make(map[processTypeKey]struct{}),
		downInFlight:          make(map[string]int),
		downPersistFailed:     make(map[string]struct{}),
		downPersistResults:    make(chan downPersistResult, eventBufferSize),
		volumes:               make(map[string]*Volume),
		hostVolumeIDs:         make(map[string]map[string]struct{}),
		volumeMisses:          make(map[string]int),
		services:              make(map[string]*Service),
		routes:                newRouterRoutes(),
		formations:            make(Formations),
		sinks:                 make(map[string]*ct.Sink),
		jobEvents:             make(chan *host.Event, eventBufferSize),
		volumeEvents:          make(chan *VolumeEvent, eventBufferSize),
		stop:                  make(chan struct{}),
		syncJobs:              make(chan struct{}, 1),
		syncFormations:        make(chan struct{}, 1),
		syncSinks:             make(chan struct{}, 1),
		syncVolumes:           make(chan struct{}, 1),
		syncHosts:             make(chan struct{}, 1),
		hostChecks:            make(chan struct{}, 1),
		rectifyBatch:          make(map[utils.FormationKey]struct{}),
		rectify:               make(chan struct{}, 1),
		rebalanceCh:           make(chan struct{}, 1),
		sendTelemetry:         make(chan struct{}, 1),
		formationEvents:       make(chan *ct.ExpandedFormation, eventBufferSize),
		hostEvents:            make(chan *discoverd.Event, eventBufferSize),
		serviceEvents:         make(chan *discoverd.Event, eventBufferSize),
		routerServiceEvents:   make(chan *discoverd.Event, eventBufferSize),
		routerStreamEvents:    make(chan *RouterEvent, eventBufferSize),
		sinkEvents:            make(chan *ct.Sink, eventBufferSize),
		controllerPersist:     make(chan interface{}, eventBufferSize),
		placementRequests:     make(chan *PlacementRequest, eventBufferSize),
		internalStateRequests: make(chan *InternalStateRequest, eventBufferSize),
		formationlessJobs:     make(map[utils.FormationKey]map[string]*Job),
		pause:                 make(chan struct{}),
		resume:                make(chan struct{}),
		generateJobUUID:       random.UUID,
		routerBackends:        make(map[string]*RouterBackend),
		routersCurrent:        make(map[string]routerCurrent),
		loopApply:             make(chan func(), eventBufferSize),
		hostFollowInFlight:    make(map[string]struct{}),
		volListInFlight:       make(map[string]struct{}),
		volSnap:               make(map[string]map[string]struct{}),
		volSnapFailed:         make(map[string]struct{}),
		buildStarting:         make(map[string]struct{}),
	}
}

func main() {
	logger := log15.New("component", "scheduler")
	logger.SetHandler(log15.LvlFilterHandler(log15.LvlInfo, log15.StdoutHandler))
	log := logger.New("fn", "main")

	// The cluster client uses a 10s timeout. The controller client does not:
	// formation and job streams have no total timeout. The scheduler loop
	// does not wait on those calls. Startup, before the loop is running,
	// may still call them synchronously. A slow host stalls that host's
	// own call, not placement onto other hosts.
	httpClient := &http.Client{Timeout: 10 * time.Second}

	log.Info("creating cluster and controller clients")
	clusterClient := utils.ClusterClientWrapper(cluster.NewClientWithHTTP(nil, httpClient))
	controllerClient, err := controller.NewClient("", os.Getenv("AUTH_KEY"))
	if err != nil {
		log.Error("error creating controller client", "err", err)
		shutdown.Fatal(err)
	}

	log.Info("waiting for controller API to come up")
	if _, err := discoverd.GetInstances("controller", 5*time.Minute); err != nil {
		log.Error("error waiting for controller API", "err", err)
		shutdown.Fatal(err)
	}

	s := NewScheduler(clusterClient, controllerClient, newDiscoverdWrapper(logger), logger)
	log.Info("started scheduler")

	go s.startHTTPServer(os.Getenv("PORT"))

	s.Run()
	shutdown.Exit()
}

const (
	formationReconnectMin = 100 * time.Millisecond
	formationReconnectMax = 2 * time.Second

	// A healthy snapshot is one query and arrives in seconds. The
	// controller keeps a stream whose database query hangs open with
	// keepalives, so only a deadline notices it.
	defaultSnapshotTimeout = 90 * time.Second
	defaultSnapshotGiveUp  = 5 * time.Minute
)

// formationReconnectWait is the pause before another formation-stream connect.
// It grows until the scheduler has the current list, then the caller resets.
func formationReconnectWait(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	d := formationReconnectMin
	for i := 0; i < attempt && d < formationReconnectMax; i++ {
		d *= 2
	}
	if d > formationReconnectMax {
		d = formationReconnectMax
	}
	return d
}

func (s *Scheduler) streamFormationEvents() {
	followSnapshotStream(s, s.logger.New("fn", "streamFormationEvents"), snapshotStream[*ct.ExpandedFormation]{
		name: "formation",
		connect: func(since *time.Time, ch chan *ct.ExpandedFormation) (stream.Stream, error) {
			return s.StreamFormations(since, ch)
		},
		// an empty formation indicates we now have the current list
		isMarker:  func(f *ct.ExpandedFormation) bool { return f.App == nil },
		updatedAt: func(f *ct.ExpandedFormation) *time.Time { return &f.UpdatedAt },
		initial:   s.HandleFormationChange,
		deliver:   func(f *ct.ExpandedFormation) { s.formationEvents <- f },
	})
}

// streamHostEvents follows the hosts in discoverd. Before the marker that ends
// the current list each host is followed here, so that the scheduler streams the
// job events of all of them before it starts the main loop.
func (s *Scheduler) streamHostEvents() {
	followSnapshotStream(s, s.logger.New("fn", "streamHostEvents"), snapshotStream[*discoverd.Event]{
		name: "host",
		connect: func(_ *time.Time, ch chan *discoverd.Event) (stream.Stream, error) {
			return s.StreamHostEvents(ch)
		},
		isMarker:  func(e *discoverd.Event) bool { return e.Kind == discoverd.EventKindCurrent },
		updatedAt: func(*discoverd.Event) *time.Time { return nil },
		initial: func(e *discoverd.Event) {
			if hostEvent(e) {
				s.HandleHostEvent(e)
			}
		},
		deliver: func(e *discoverd.Event) {
			if hostEvent(e) {
				s.hostEvents <- e
			}
		},
	})
}

func hostEvent(e *discoverd.Event) bool {
	return e.Kind.Any(discoverd.EventKindUp, discoverd.EventKindUpdate, discoverd.EventKindDown)
}

func (s *Scheduler) streamVolumeEvents() {
	event := func(v *ct.Volume) *VolumeEvent {
		return &VolumeEvent{Type: VolumeEventTypeController, Volume: &Volume{Volume: *v}}
	}
	followSnapshotStream(s, s.logger.New("fn", "streamVolumeEvents"), snapshotStream[*ct.Volume]{
		name:    "volume",
		connect: s.StreamVolumes,
		// a volume without an ID indicates we now have the current list
		isMarker:  func(v *ct.Volume) bool { return v.ID == "" },
		updatedAt: func(v *ct.Volume) *time.Time { return v.UpdatedAt },
		initial:   func(v *ct.Volume) { s.HandleVolumeEvent(event(v)) },
		deliver:   func(v *ct.Volume) { s.volumeEvents <- event(v) },
	})
}

func (s *Scheduler) streamRouterEvents() {
	log := s.logger.New("fn", "streamRouterEvents")

	var events chan *discoverd.Event
	var stream stream.Stream
	connect := func() (err error) {
		log.Info("connecting router event stream")
		events = make(chan *discoverd.Event, eventBufferSize)
		stream, err = discoverd.NewService("router-api").Watch(events)
		if err != nil {
			log.Error("error connecting router event stream", "err", err)
		}
		return
	}
	for {
		for {
			if err := connect(); err == nil {
				break
			}
			time.Sleep(time.Second)
		}
		for event := range events {
			s.routerServiceEvents <- event
		}
		log.Warn("router event stream disconnected", "err", stream.Err())
	}
}

func (s *Scheduler) streamSinkEvents() error {
	log := s.logger.New("fn", "streamSinkEvents")

	var events chan *ct.Sink
	var stream stream.Stream
	var since *time.Time
	connect := func() (err error) {
		log.Info("connecting log sink event stream")
		events = make(chan *ct.Sink, eventBufferSize)
		stream, err = s.StreamSinks(since, events)
		if err != nil {
			log.Error("error connecting log sink event stream", "err", err)
		}
		return
	}
	for {
		for {
			if err := connect(); err == nil {
				break
			}
			time.Sleep(time.Second)
		}
		for event := range events {
			if event.ID == "" {
				continue
			}
			s.sinkEvents <- event
		}
		log.Warn("log sink event stream disconnected", "err", stream.Err())
	}
}

func (s *Scheduler) Run() {
	log := s.logger.New("fn", "Run")
	log.Info("starting scheduler loop")
	defer log.Info("scheduler loop exited")

	go s.ControllerPersistLoop()
	defer close(s.controllerPersist)

	// stream host events (which will start watching job events on
	// all current hosts before returning) *before* registering in
	// service discovery so that there is always at least one scheduler
	// watching all job events, even during a deployment.
	s.streamHostEvents()

	// Heartbeat before the formation snapshot. AddServiceAndRegister runs
	// before Register returns, so a snapshot that never sends the current
	// marker still leaves this process in discoverd. A rolling reload counts
	// that service. HandleLeaderChange stays after the snapshot so this
	// process does not lead with an empty formation list.
	isLeader := s.discoverd.Register()

	s.streamFormationEvents()

	// ensure we have the current list of volumes before starting the main
	// loop so we don't schedule any jobs using decommissioned volumes
	s.streamVolumeEvents()

	s.HandleLeaderChange(isLeader)
	leaderCh := s.discoverd.LeaderCh()

	go s.streamRouterEvents()
	go s.streamSinkEvents()

	s.tickSyncJobs(30 * time.Second)
	s.tickBuilds()
	s.tickSyncFormations(time.Minute)
	s.tickSyncSinks(time.Minute)
	s.tickSyncVolumes(time.Minute)
	s.tickSyncHosts(10 * time.Second)
	s.tickRebalance(rebalanceInterval)
	s.tickSendTelemetry()

	// Startup sync above ran before this flag, on this goroutine. Later
	// reads are started off the loop and applied through loopApply.
	s.loopActive = true
	defer func() { s.loopActive = false }()

	for {
		s.drainDownPersistResults()
		select {
		case <-s.stop:
			log.Info("stopping scheduler loop")
			s.drainDownPersistResults()
			return
		case isLeader := <-leaderCh:
			s.HandleLeaderChange(isLeader)
			continue
		default:
		}

		// Handle events that reconcile scheduler state with the cluster
		select {
		case fn := <-s.loopApply:
			fn()
			continue
		case req := <-s.placementRequests:
			s.HandlePlacementRequest(req)
			continue
		case e := <-s.hostEvents:
			s.HandleHostEvent(e)
			continue
		case e := <-s.serviceEvents:
			s.HandleServiceEvent(e)
			continue
		case e := <-s.routerServiceEvents:
			s.HandleRouterServiceEvent(e)
			continue
		case e := <-s.routerStreamEvents:
			s.HandleRouterStreamEvent(e)
			continue
		case <-s.hostChecks:
			s.beginAsyncHostChecks()
			continue
		case e := <-s.jobEvents:
			s.HandleJobEvent(e)
			continue
		case e := <-s.volumeEvents:
			s.HandleVolumeEvent(e)
			continue
		case f := <-s.formationEvents:
			s.HandleFormationChange(f)
			continue
		default:
		}

		// Handle sync events
		select {
		case fn := <-s.loopApply:
			fn()
			continue
		case <-s.syncFormations:
			s.beginAsyncSyncFormations()
			continue
		case <-s.syncSinks:
			s.beginAsyncSyncSinks()
			continue
		case <-s.syncJobs:
			s.beginAsyncSyncJobs()
			continue
		case <-s.syncHosts:
			s.beginAsyncSyncHosts()
			continue
		case <-s.syncVolumes:
			s.beginAsyncSyncVolumes()
			continue
		default:
		}

		// Finally, handle triggering cluster changes.
		// Re-select on all the channels so we don't have to sleep nor spin
		select {
		case fn := <-s.loopApply:
			fn()
		case <-s.rectify:
			s.HandleRectify()
		case <-s.rebalanceCh:
			s.maybeRebalance()
		case <-s.stop:
			log.Info("stopping scheduler loop")
			s.drainDownPersistResults()
			return
		case isLeader := <-leaderCh:
			s.HandleLeaderChange(isLeader)
		case req := <-s.placementRequests:
			s.HandlePlacementRequest(req)
		case req := <-s.internalStateRequests:
			s.HandleInternalStateRequest(req)
		case e := <-s.hostEvents:
			s.HandleHostEvent(e)
		case e := <-s.serviceEvents:
			s.HandleServiceEvent(e)
		case e := <-s.routerServiceEvents:
			s.HandleRouterServiceEvent(e)
		case e := <-s.routerStreamEvents:
			s.HandleRouterStreamEvent(e)
		case <-s.hostChecks:
			s.beginAsyncHostChecks()
		case e := <-s.jobEvents:
			s.HandleJobEvent(e)
		case e := <-s.volumeEvents:
			s.HandleVolumeEvent(e)
		case f := <-s.formationEvents:
			s.HandleFormationChange(f)
		case e := <-s.sinkEvents:
			s.HandleSinkChange(e)
		case <-s.syncFormations:
			s.beginAsyncSyncFormations()
		case <-s.syncJobs:
			s.beginAsyncSyncJobs()
		case <-s.syncHosts:
			s.beginAsyncSyncHosts()
		case <-s.syncVolumes:
			s.beginAsyncSyncVolumes()
		case <-s.sendTelemetry:
			s.SendTelemetry()
		case <-s.buildTick:
			if s.IsLeader() {
				s.beginAdmitBuilds()
			}
		case <-s.syncSinks:
			s.beginAsyncSyncSinks()
		case res := <-s.downPersistResults:
			s.finishDownPersist(res.id, res.err)
		case <-s.pause:
			<-s.resume
		}
	}
}

func (s *Scheduler) IsLeader() bool {
	return s.isLeader != nil && *s.isLeader
}

func (s *Scheduler) SyncJobs() (err error) {
	log := s.logger.New("fn", "SyncJobs")
	log.Info("syncing jobs")
	s.drainDownPersistResults()

	defer func() {
		if err != nil {
			// try again soon
			time.AfterFunc(100*time.Millisecond, s.triggerSyncJobs)
		}
	}()

	// ensure we have accurate in-memory states for all active jobs
	activeHostJobs := map[string]struct{}{}
	for id, host := range s.hosts {
		jobs, err := host.client.ListActiveJobs()
		if err != nil {
			log.Error("error getting active host jobs", "host.id", id, "err", err)
			return err
		}

		for _, job := range jobs {
			job := job
			activeHostJobs[job.Job.ID] = struct{}{}
			s.handleActiveJob(&job)
		}
	}

	// ensure any jobs we think are active are still active (in case we
	// missed the event which marked the job as down). Stopping is included:
	// once the host no longer lists the job as starting or running it will
	// not emit another stop event, and leaving the in-memory job in
	// stopping keeps the controller row there forever. Scale-down ignores
	// an already-stopping job, and DeleteJob then fails because the host
	// says the job is already gone.
	s.resolveInactiveJobs(activeHostJobs)

	// ensure that all pending / starting / up jobs in the controller are
	// still in those states
	jobs, err := s.JobListActive()
	if err != nil {
		if err == controller.ErrNotFound {
			// a 404 means the controller is a version behind the scheduler (which
			// can happen during an update), just ignore and wait for the next sync
			// when the controller may be updated to the correct version
			log.Warn("skipping controller job sync, controller missing active job route")
			return nil
		}
		log.Error("error getting controller active jobs", "err", err)
		return err
	}
	s.applyControllerJobList(jobs)
	return nil
}

type downPersistResult struct {
	id  string
	err error
}

func (s *Scheduler) noteProcessType(appID, typ string) {
	if s == nil {
		return
	}
	if s.seenProcessTypes == nil {
		s.seenProcessTypes = make(map[processTypeKey]struct{})
	}
	s.seenProcessTypes[processTypeKey{appID: appID, typ: typ}] = struct{}{}
}

// forgetStoppedJob drops a stopped job from the in-memory map and from
// formationlessJobs. The controller row is left alone. The app+type is
// recorded first so the next start of that type is still a scale.
func (s *Scheduler) forgetStoppedJob(job *Job) {
	if s == nil || job == nil || job.State != JobStateStopped {
		return
	}
	s.noteProcessType(job.AppID, job.Type)
	delete(s.jobs, job.ID)
	for key, jobs := range s.formationlessJobs {
		if _, ok := jobs[job.ID]; !ok {
			continue
		}
		delete(jobs, job.ID)
		if len(jobs) == 0 {
			delete(s.formationlessJobs, key)
		}
	}
}

func (s *Scheduler) trackDownPersist(id string) {
	if s == nil || id == "" {
		return
	}
	if s.downInFlight == nil {
		s.downInFlight = make(map[string]int)
	}
	delete(s.downPersistFailed, id)
	s.downInFlight[id]++
}

// finishDownPersist records the result of one down PUT. A failure leaves the
// stopped job in the map. Success drops it only when no earlier down PUT for
// that UUID is still in flight and the in-memory job is still stopped.
func (s *Scheduler) finishDownPersist(id string, err error) {
	if s == nil || id == "" {
		return
	}
	if s.downInFlight[id] > 0 {
		s.downInFlight[id]--
		if s.downInFlight[id] == 0 {
			delete(s.downInFlight, id)
		}
	}
	if err != nil {
		if s.downPersistFailed == nil {
			s.downPersistFailed = make(map[string]struct{})
		}
		s.downPersistFailed[id] = struct{}{}
		return
	}
	delete(s.downPersistFailed, id)
	job := s.jobs[id]
	if job == nil || job.State != JobStateStopped || s.downInFlight[id] > 0 {
		return
	}
	s.forgetStoppedJob(job)
}

func (s *Scheduler) reportDownPersist(id string, err error) {
	if s == nil || s.downPersistResults == nil || id == "" {
		return
	}
	res := downPersistResult{id: id, err: err}
	select {
	case s.downPersistResults <- res:
	case <-s.stop:
	}
}

func (s *Scheduler) drainDownPersistResults() {
	if s == nil || s.downPersistResults == nil {
		return
	}
	for {
		select {
		case res := <-s.downPersistResults:
			s.finishDownPersist(res.id, res.err)
		default:
			return
		}
	}
}

// forgetDurableStoppedJobs removes stopped jobs whose down row is already
// durable, or that this process did not write. A controller row that is
// still active, an in-flight down PUT, or a failed down PUT keeps the object
// so the retry can send the in-memory exit status.
func (s *Scheduler) forgetDurableStoppedJobs(active map[string]struct{}) {
	if s == nil {
		return
	}
	for id, job := range s.jobs {
		if job == nil || job.State != JobStateStopped {
			continue
		}
		if s.downInFlight[id] > 0 {
			continue
		}
		if _, failed := s.downPersistFailed[id]; failed {
			continue
		}
		if _, ok := active[id]; ok {
			continue
		}
		s.forgetStoppedJob(job)
	}
}

func (s *Scheduler) SyncFormations() {
	s.applyFormationFetch(s.loadFormationFetch(), 0)
}

func (s *Scheduler) SyncSinks() {
	log := s.logger.New("fn", "SyncSinks")
	log.Info("syncing log sinks")

	sinks, err := s.ListSinks()
	if err != nil {
		log.Error("error getting controller sinks", "err", err)
		return
	}

	active := make(map[string]struct{}, len(sinks))
	unreadable := make(map[string]struct{})
	offered := make(map[string]struct{})
	for _, sink := range sinks {
		active[sink.ID] = struct{}{}
		if sink.Unreadable != "" {
			unreadable[sink.ID] = struct{}{}
		}
		before := s.sinks[sink.ID]
		s.handleSink(sink)
		if s.sinks[sink.ID] != before {
			offered[sink.ID] = struct{}{}
		}
	}

	// check that all sinks we think are active are still active
	for _, sink := range s.sinks {
		if _, ok := active[sink.ID]; !ok {
			log.Warn("sink should no longer be active, removing", "sink.id", sink.ID)
			sink.Config = nil
			s.handleSink(sink)
		}
	}

	// make sure all hosts have the correct sinks
	for _, host := range s.hosts {
		sinks, err := host.GetSinks()
		if err != nil {
			log.Error("error getting host sinks", "host.id", host.ID, "err", err)
			continue
		}

		for _, sink := range sinks {
			if sink.HostManaged {
				continue // Ignore sinks managed by the host
			}
			expected, ok := s.sinks[sink.ID]
			if _, keep := unreadable[sink.ID]; !ok && keep {
				continue
			}
			if !ok {
				log.Warn("removing non existent host sink", "host.id", host.ID, "sink.id", sink.ID)
				host.RemoveSink(sink.ID)
			} else if !reflect.DeepEqual(sink.Config, expected.Config) {
				log.Warn("updating stale host sink", "host.id", host.ID, "sink.id", sink.ID)
				host.AddSink(expected)
			}
		}
		s.addLackingSinks(host, sinks, s.sinks, offered)
	}
}

// addLackingSinks gives a host the desired sinks that it does not have: it joined later, or it
// refused the kind because its flynn-host was older. The ones in offered it was asked to add
// just now.
func (s *Scheduler) addLackingSinks(h *Host, has []*ct.Sink, desired map[string]*ct.Sink, offered map[string]struct{}) {
	have := make(map[string]struct{}, len(has))
	for _, sink := range has {
		if sink != nil {
			have[sink.ID] = struct{}{}
		}
	}
	for id, sink := range desired {
		_, skip := offered[id]
		if _, ok := have[id]; ok || skip || sink == nil {
			continue
		}
		s.logger.Info("adding a sink that the host lacks", "host.id", h.ID, "sink.id", id)
		if err := h.AddSink(sink); err != nil {
			s.logger.Error("error adding sink", "host.id", h.ID, "sink.id", id, "err", err)
		}
	}
}

func (s *Scheduler) SyncVolumes() {
	log := s.logger.New("fn", "SyncVolumes")
	log.Info("syncing volumes")

	hostVolumeIDs := make(map[string]map[string]struct{})

	// ensure we know about all existing app volumes
	for _, host := range s.hosts {
		volumes, err := host.client.ListVolumes()
		if err != nil {
			log.Error("error getting host volumes", "host.id", host.ID, "err", err)
			return
		}
		set := make(map[string]struct{})
		listed := make([]*volume.Info, 0, len(volumes))
		for _, info := range volumes {
			if !isAppVolume(info) {
				continue
			}
			set[info.ID] = struct{}{}
			listed = append(listed, info)
		}
		s.importListedVolumes(host.ID, listed)
		hostVolumeIDs[host.ID] = set
	}
	s.hostVolumeIDs = hostVolumeIDs

	// volumes tracked by the scheduler but missing from the host were likely
	// garbage-collected out of band; mark them destroyed so placement will
	// allocate a fresh dataset instead of failing with "required volume ...
	// does not exist". Require two consecutive misses and no live holder:
	// a single incomplete ListVolumes after flynn-host restart would otherwise
	// destroy postgres data volumes and force empty replica datasets.
	s.sweepMissingVolumes(hostVolumeIDs)

	// ensure we know about all decommissioned volumes
	s.importControllerVolumes()

	// destroy decommissioned volumes no job holds any more (NEW-35)
	s.reapDecommissionedVolumes(time.Now())
}

func (s *Scheduler) SyncHosts() (err error) {
	log := s.logger.New("fn", "SyncHosts")
	log.Info("syncing hosts")

	defer func() {
		if err != nil {
			// try again soon
			time.AfterFunc(100*time.Millisecond, s.triggerSyncHosts)
		}
	}()

	hosts, err := s.Hosts()
	if err != nil {
		log.Error("error getting hosts", "err", err)
		return err
	}

	known := make(map[string]struct{})
	var followErr error
	for _, host := range hosts {
		known[host.ID()] = struct{}{}

		h, err := s.followHost(host)
		if err == nil {
			// make sure no jobs are blocked which needn't be
			s.maybeStartBlockedJobs(h)
		} else if err != errHostFollowStarted {
			log.Error("error following host", "host.id", host.ID(), "err", err)
			// finish the sync before returning the error
			followErr = err
		}
	}

	// mark any hosts as unhealthy which are not returned from s.Hosts()
	// and are not explicitly shutdown
	for id, host := range s.hosts {
		if _, ok := known[id]; !ok && !host.Shutdown {
			s.markHostAsUnhealthy(host)
		}
	}

	if followErr != nil {
		return followErr
	}

	// return an error to trigger another sync if no hosts were found
	if len(hosts) == 0 {
		log.Error(ErrNoHosts.Error())
		return ErrNoHosts
	}

	s.maybePromoteSireniaHA()
	return nil
}

func (s *Scheduler) HandleRectify() error {
	// A formation sync in flight, or an in-loop leader promotion, has not
	// applied yet. Leave the batch queued so rectify runs after that apply.
	if s.holdRectify || s.formationsInFlight {
		return nil
	}
	for key := range s.rectifyBatch {
		s.RectifyFormation(key)
	}
	s.rectifyBatch = make(map[utils.FormationKey]struct{})
	return nil
}

func (s *Scheduler) RectifyFormation(key utils.FormationKey) {
	if !s.IsLeader() {
		return
	}
	defer s.logger.New("fn", "RectifyFormation").Debug("rectified formation", "key", key)

	formation, ok := s.formations[key]
	if !ok {
		return
	}

	// stop surplus omni jobs first in case we need to reschedule them
	// on other hosts
	s.stopSurplusOmniJobs(formation)

	// stop jobs with mismatched tags first in case we need to reschedule
	// them on hosts with matching tags
	s.stopJobsWithMismatchedTags(formation)

	// if there is a pending scale request, mark it as complete if the
	// formation has the correct number of running jobs
	if req := formation.PendingScaleRequest; req != nil && req.State == ct.ScaleRequestStatePending {
		running := make(Processes)
		for _, job := range s.jobs {
			if job.IsInFormation(key) && (job.State == JobStateRunning || job.State == JobStateStopping) {
				running[job.Type]++
			}
		}
		if running.Equals(formation.GetProcesses()) {
			s.markScaleRequestAsComplete(req)
		}
	}

	s.cancelRebalanceOnScale(formation)
	diff := s.formationDiff(formation)
	if diff.IsEmpty() {
		return
	}
	s.handleFormationDiff(formation, diff)
}

func (s *Scheduler) markScaleRequestAsComplete(req *ct.ScaleRequest) {
	s.logger.Info("marking scale request as complete", "scale_request.id", req.ID, "app.id", req.AppID, "release.id", req.ReleaseID)
	req.State = ct.ScaleRequestStateComplete
	s.controllerPersist <- req
}

// stopSurplusOmniJobs stops surplus jobs which are running on a host which has
// more than the expected number of omni jobs for a given type (this happens
// for example when both the bootstrapper and scheduler are starting jobs and
// distribute omni jobs unevenly)
func (s *Scheduler) stopSurplusOmniJobs(formation *Formation) {
	log := s.logger.New("fn", "stopSurplusOmniJobs")

	for typ, proc := range formation.Release.Processes {
		if !proc.Omni {
			continue
		}

		// get a list of jobs per host so we can count them and
		// potentially stop any surplus ones
		hostJobs := make(map[string][]*Job)
		for _, job := range s.jobs.WithFormationAndType(formation, typ) {
			if job.IsRunning() {
				hostJobs[job.HostID] = append(hostJobs[job.HostID], job)
			}
		}

		// detect surplus jobs per host by comparing the expected count
		// from the formation with the number of jobs currently running
		// on that host
		expected := formation.OriginalProcesses[typ]
		var surplusJobs []*Job
		for _, jobs := range hostJobs {
			if diff := len(jobs) - expected; diff > 0 {
				// add the most recent jobs which are at the start
				// of the slice (WithFormationAndType returns them
				// in reverse chronological order above)
				surplusJobs = append(surplusJobs, jobs[0:diff]...)
			}
		}

		if len(surplusJobs) == 0 {
			continue
		}

		log.Info(fmt.Sprintf("detected %d surplus omni jobs", len(surplusJobs)), "type", typ)
		for _, job := range surplusJobs {
			// Name every copy the scheduler counts on that host, so a
			// scale-down of a fresh omni job (flannel after a host
			// update) shows which other job it was counted against and
			// what state the scheduler holds that job in.
			log.Info("stopping surplus omni job",
				"type", typ,
				"job.id", job.ID,
				"job.state", job.State,
				"job.reason", job.Reason,
				"host.id", job.HostID,
				"expected", expected,
				"counted", describeJobs(hostJobs[job.HostID]),
			)
			s.stopJobReason(job, host.JobReasonScaleDown)
		}
	}
}

// describeJobs renders jobs as id:state:startedAt for diagnostic logs.
func describeJobs(jobs []*Job) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		started := "unstarted"
		if !j.StartedAt.IsZero() {
			started = j.StartedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, fmt.Sprintf("%s:%s:%s", j.ID, j.State, started))
	}
	return out
}

// stopJobsWithMismatchedTags stops any running jobs whose tags do not match
// those of the host they are running on (possible after either the host's tags
// or the formation's tags are updated)
func (s *Scheduler) stopJobsWithMismatchedTags(formation *Formation) {
	log := s.logger.New("fn", "stopJobsWithMismatchedTags")
	for _, job := range s.jobs {
		if !job.IsInFormation(formation.key()) || !job.IsRunning() {
			continue
		}
		host, ok := s.hosts[job.HostID]
		if !ok {
			continue
		}
		if s.jobMatchesHost(job, host) {
			continue
		}
		log.Info("job has mismatched tags, stopping", "job.id", job.ID, "job.tags", job.Tags(), "host.id", host.ID, "host.tags", host.Tags)
		s.stopJob(job)
	}
}

// maybeStartBlockedJobs starts any jobs which are blocked due to not
// matching tags of any hosts on the given host, which is expected to be
// either a new host or a host whose tags have just changed
func (s *Scheduler) maybeStartBlockedJobs(host *Host) {
	for _, job := range s.jobs {
		if job.State != JobStateBlocked || !s.jobMatchesHost(job, host) {
			continue
		}
		// A volume that already lives on this host stays here even when the
		// role does not match. Other blocked jobs wait for a host that does.
		if !s.hostAllowsRole(job, host) && !s.volumePinsTo(job, host.ID) {
			continue
		}
		job.State = JobStatePending
		go s.StartJob(job)
	}
}

func (s *Scheduler) formationDiff(formation *Formation) Processes {
	if formation == nil {
		return nil
	}
	key := formation.key()
	actual := s.jobs.GetProcesses(key)
	for typ := range actual {
		actual[typ] -= s.movingOut(key, typ)
	}
	diff := formation.Diff(actual)
	for typ, n := range s.restartsExhausted[key] {
		if diff[typ] > 0 {
			diff[typ] -= n
			if diff[typ] < 0 {
				diff[typ] = 0
			}
		}
	}
	if !diff.IsEmpty() {
		log := s.logger.New("fn", "formationDiff", "app.id", key.AppID, "release.id", key.ReleaseID)
		log.Info("expected different from actual", "expected", formation.Processes, "actual", actual, "diff", diff)
	}
	return diff
}

func (s *Scheduler) HandleFormationChange(ef *ct.ExpandedFormation) {
	log := s.logger.New("fn", "HandleFormationChange", "app.id", ef.App.ID, "release.id", ef.Release.ID, "processes", ef.Processes)
	log.Info("handling formation change")
	defer log.Debug("formation change handled")
	s.handleFormation(ef)
}

func (s *Scheduler) HandleSinkChange(sink *ct.Sink) {
	s.logger.Info("handling sink change", "sink.id", sink.ID)
	s.handleSink(sink)
}

// findVolume looks for an existing, unassigned volume which matches the given
// job's app and type, and the volume request's path. Volumes from a different
// release of the same app are adopted as long as the scheduler still knows
// about that release, so that a `flynn-host update` (which mints a new
// release ID) reuses the existing data instead of allocating a fresh dataset.
// When several volumes match, the most recently used one is returned so a
// replacement job gets the newest data rather than an older leftover dataset.
// Of volumes that were freed together, one on a host that is up and has no peer
// wins.
func (s *Scheduler) findVolume(job *Job, req *ct.VolumeReq) *Volume {
	// a scratch volume is always a new, empty one
	if req.DeleteOnStop {
		return nil
	}
	var free []*Volume
	var newest time.Time
	for _, vol := range s.volumes {
		// skip destroyed or decommissioned volumes
		if vol.GetState() == ct.VolumeStateDestroyed || vol.DecommissionedAt != nil {
			continue
		}

		// skip ephemeral volumes: they are destroyed on the host when
		// the job that owned them exits, and the scheduler's in-memory
		// entry may outlive the underlying dataset, so adopting one
		// would result in the host rejecting the placement with
		// "required volume ... does not exist"
		if vol.DeleteOnStop {
			continue
		}

		// skip if the app, type or path do not match. A different release of
		// the same app still owns this data: dropping that formation must
		// not make the next job allocate an empty volume.
		if vol.AppID != job.AppID {
			continue
		}
		if vol.JobType != job.Type {
			continue
		}
		if vol.Path != req.Path {
			continue
		}

		// skip if the volume is assigned to a job that is still
		// running; if the holder is already stopping/stopped/blocked
		// the scheduler will not (re)start it, so the volume is
		// conceptually free for adoption by the replacement job. This
		// is required for singleton sirenia updates where the old job
		// is stopped and the new job is placed in rapid succession,
		// before the host has reported the old job as exited.
		// A JobID whose holder is gone from s.jobs (scale to zero
		// dropped the job before persistVolume cleared the pointer)
		// is also free.
		if vol.JobID != nil && *vol.JobID != job.ID {
			holder, ok := s.jobs[*vol.JobID]
			if ok && holder.State != JobStateStopping && holder.State != JobStateStopped && holder.State != JobStateBlocked {
				continue
			}
		}

		// skip if we have already assigned the job to a host
		// and this volume doesn't exist on that host
		if job.HostID != "" && vol.HostID != job.HostID {
			continue
		}

		// skip ephemeral volumes that were garbage-collected on the host
		// but are still present in the scheduler's in-memory state.
		// Persistent volumes are still adopted: a single incomplete
		// ListVolumes after host restart must not force a new empty dataset
		// (HA sirenia would then never catch up). If an ephemeral dataset
		// is gone, AddJob fails with "required volume ... does not exist"
		// and StartJob destroys then retries. Persistent volumes stay
		// blocked instead of being replaced with empty data.
		if vol.HostID != "" && vol.DeleteOnStop && !s.volumeExistsOnHost(vol.HostID, vol.ID) {
			continue
		}

		// A free volume on a host that already runs a peer of this
		// formation pins a second HA peer to that host.
		// Only a sirenia replica can start empty, because it copies the
		// primary. Any other job (a Kafka broker) has its data nowhere
		// else, so its own volume wins over the spread.
		if job.isSireniaReplica() && vol.HostID != "" && s.formationHasPeerOnHost(job, vol.HostID) && !s.staysNextToPeer(job, vol) {
			continue
		}

		free = append(free, vol)
		if vol.usedAt().After(newest) {
			newest = vol.usedAt()
		}
	}
	// Of equal ones, a host that can start the job goes first, then one without a
	// peer, then the last use. A single process has no equal ones: only the last
	// volume has its data. A sirenia replica next to a peer stays there, because
	// nothing moves it, so it rather waits for a host that is away.
	rank := func(vol *Volume) int {
		switch {
		case vol.HostID == "" || !job.spreadsAcrossHosts():
			return 0
		case job.isSireniaReplica() && s.formationHasPeerOnHost(job, vol.HostID):
			return 3
		case !hostCanPlace(s.hosts[vol.HostID]):
			return 2
		case s.formationHasPeerOnHost(job, vol.HostID):
			return 1
		}
		return 0
	}
	var best *Volume
	for _, vol := range free {
		if newest.Sub(vol.usedAt()) > volumesFreedTogether {
			continue
		}
		if best == nil || rank(vol) < rank(best) || rank(vol) == rank(best) && vol.usedAt().After(best.usedAt()) {
			best = vol
		}
	}
	return best
}

// staysNextToPeer reports whether a sirenia replica takes vol, whose host runs a peer:
// when that host can start it and pickHost knows none with fewer peers.
// An empty volume would then cost a full copy, and leave this one behind, for nothing.
// Data from long ago costs that copy too, or worse: a MongoDB member that is behind
// the oplog of the others stays in RECOVERING.
func (s *Scheduler) staysNextToPeer(job *Job, vol *Volume) bool {
	hostID := vol.HostID
	if time.Since(vol.usedAt()) > replicaCatchUpAge || !s.hostTakes(s.hosts[hostID], job) {
		return false
	}
	key := job.Formation.key()
	other := s.pickHost(job, s.jobs.GetHostSpreadCounts(key, job.Type))
	if other == nil || other.ID == hostID {
		return other != nil
	}
	if job.addJobFailedHost == hostID && job.addJobFailures >= maxSpreadRetriesOnRefusingHost {
		return false
	}
	peers := s.jobs.GetHostJobCounts(key, job.Type)
	return peers[other.ID] >= peers[hostID]
}

// replicaCatchUpAge is how old the data of a replica may be to catch up from it. In a
// rolling release the volume was used seconds ago; after a failed one, hours.
const replicaCatchUpAge = 24 * time.Hour

// volumesFreedTogether is how far apart the last uses of two volumes can be when
// neither has newer data than the other. The use of a running job is noted every
// 30 seconds.
const volumesFreedTogether = time.Minute

// shouldDeferVolumeAllocation reports whether placing this job would create a
// second persistent volume while a singleton sirenia peer still holds the
// existing dataset. HA rolling deploys increment the new release from 0 to 1
// while old peers still hold their volumes, so a formation count of 1 is not
// a singleton signal; only SINGLETON=true defers allocation. Non-sirenia jobs
// keep the historical allocate-new behavior.
func (s *Scheduler) shouldDeferVolumeAllocation(job *Job, volReq *ct.VolumeReq) bool {
	if volReq.DeleteOnStop {
		return false
	}
	if s.findVolume(job, volReq) != nil {
		return false
	}
	if job.Formation == nil || job.Formation.Release == nil || !job.Formation.Release.IsSirenia() {
		return false
	}
	if job.Formation.Release.IsSireniaSingleton() {
		if job.Formation.OriginalProcesses[job.Type] > 1 {
			return false
		}
		return s.busyMatchingPersistentVolume(job, volReq) != nil
	}
	// Singleton → HA env flip: new release is SINGLETON=false at scale 1
	// while the old singleton peer still holds /data. HA rolling deploys
	// also start at scale 1, but their old peers are not singletons.
	if job.Formation.OriginalProcesses[job.Type] == 1 {
		return s.busyVolumeHeldBySireniaSingleton(job, volReq)
	}
	return false
}

// surplus reports whether the formation of job has all the jobs that it wants without
// it. That happens when a host comes back with its jobs running after the scheduler
// gave it up and made others for them. The next rectify stops the surplus job; with a
// volume it would first start next to the running one, on empty or old data (NEW-221).
func (s *Scheduler) surplus(job *Job) bool {
	if job.Formation == nil || job.Formation.ExpandedFormation == nil || job.Formation.App == nil {
		return false
	}
	key := job.Formation.key()
	running := 0
	for _, other := range s.jobs {
		if other.ID != job.ID && other.Type == job.Type && other.IsRunning() && other.IsInFormation(key) {
			running++
		}
	}
	want := job.Formation.GetProcesses()[job.Type]
	return want > 0 && running >= want
}

func (s *Scheduler) busyVolumeHeldBySireniaSingleton(job *Job, req *ct.VolumeReq) bool {
	vol := s.busyMatchingPersistentVolume(job, req)
	if vol == nil || vol.JobID == nil {
		return false
	}
	if holder, ok := s.jobs[*vol.JobID]; ok && holder.Formation != nil && holder.Formation.Release != nil {
		return holder.Formation.Release.IsSireniaSingleton()
	}
	if f := s.formations.Get(vol.AppID, vol.ReleaseID); f != nil && f.Release != nil {
		return f.Release.IsSireniaSingleton()
	}
	return false
}

// busyMatchingPersistentVolume returns a same-app/type/path data volume whose
// holder is still running or starting (not yet stopping).
func (s *Scheduler) busyMatchingPersistentVolume(job *Job, req *ct.VolumeReq) *Volume {
	for _, vol := range s.volumes {
		if vol.GetState() == ct.VolumeStateDestroyed || vol.DecommissionedAt != nil {
			continue
		}
		if vol.DeleteOnStop {
			continue
		}
		if vol.AppID != job.AppID || vol.JobType != job.Type || vol.Path != req.Path {
			continue
		}
		if vol.JobID == nil || *vol.JobID == job.ID {
			continue
		}
		holder, ok := s.jobs[*vol.JobID]
		if !ok {
			continue
		}
		if holder.State == JobStateStopping || holder.State == JobStateStopped || holder.State == JobStateBlocked {
			continue
		}
		return vol
	}
	return nil
}

func (s *Scheduler) volumeHeldByLiveJob(vol *Volume) bool {
	if vol == nil || vol.JobID == nil || *vol.JobID == "" {
		return false
	}
	job, ok := s.jobs[*vol.JobID]
	if !ok {
		return false
	}
	switch job.State {
	case JobStateStopped, JobStateBlocked:
		return false
	default:
		return true
	}
}

func (s *Scheduler) noteVolumePresentOnHost(id string) {
	if s.volumeMisses != nil {
		delete(s.volumeMisses, id)
	}
}

// noteVolumeMissingFromHost records a ListVolumes miss. It reports true when
// the volume has been missing for two consecutive SyncVolumes polls.
func (s *Scheduler) noteVolumeMissingFromHost(id string) bool {
	if s.volumeMisses == nil {
		s.volumeMisses = make(map[string]int)
	}
	s.volumeMisses[id]++
	return s.volumeMisses[id] >= 2
}

func (s *Scheduler) volumeExistsOnHost(hostID, volumeID string) bool {
	if exists, known := s.volumeKnown(hostID, volumeID); known {
		return exists
	}
	if s.loopActive {
		// Placement parks on a cache miss before it gets here. Trust the
		// positive cache, otherwise treat the volume as absent for this
		// attempt rather than listing the host on the scheduler goroutine.
		s.logger.Error("volume list missing during placement", "fn", "volumeExistsOnHost", "host.id", hostID, "vol.id", volumeID)
		if set, ok := s.hostVolumeIDs[hostID]; ok {
			_, exists := set[volumeID]
			return exists
		}
		return false
	}
	// hostVolumeIDs is only rebuilt in SyncVolumes. A volume created since
	// the last sync is on the host but missing from the cache; treating
	// that as "gc'd" makes scale 0→1 allocate a new empty dataset.
	return s.volumeExistsOnHostSync(hostID, volumeID)
}

func isMissingHostVolumeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "required volume") && strings.Contains(msg, "does not exist")
}

// shouldReplaceMissingVolumes is true only when every attached volume is
// ephemeral. Persistent volumes must not be destroyed and replaced with empty
// datasets: that is silent data loss (redis AOF, kafka topics).
func shouldReplaceMissingVolumes(vols []*Volume) bool {
	if len(vols) == 0 {
		return true
	}
	any := false
	for _, vol := range vols {
		if vol == nil {
			continue
		}
		any = true
		if !vol.DeleteOnStop {
			return false
		}
	}
	return any
}

func (s *Scheduler) HandlePlacementRequest(req *PlacementRequest) {
	if !s.IsLeader() {
		req.Error(ErrNotLeader)
		return
	}

	// don't attempt to place a job which is no longer pending, which could
	// be the case either if the job has been marked as stopped, or AddJob
	// failed in some way (e.g. a timeout) but the job did actually start
	if req.Job.State != JobStatePending {
		req.Error(ErrJobNotPending)
		return
	}

	log := s.logger.New("fn", "HandlePlacementRequest", "app.id", req.Job.AppID, "release.id", req.Job.ReleaseID, "job.type", req.Job.Type, "job.tags", req.Job.Tags())
	log.Info("handling placement request")

	if len(s.hosts) == 0 {
		req.Error(ErrNoHosts)
		return
	}

	// reset the job's HostID in case we already placed it but it failed to
	// start
	req.Job.HostID = ""
	if ct.IsBuilderProcessType(req.Job.Type) {
		s.dropForeignBuildVolumes(req.Job)
		req.Job.explicitVolumes = []ct.VolumeReq{{Path: "/tmp", DeleteOnStop: true}}
	}

	// checked before volumes too: discoverd's volume pins it to a host
	// without going through pickHost
	if !s.omniHostAvailable(req.Job) {
		req.Job.State = JobStateBlocked
		s.persistJob(req.Job)
		req.Error(ErrOmniHostsFull)
		return
	}

	// if the job has volume requests, assign existing volumes if
	// possible (which will lead to the job being scheduled on the
	// same host as the volumes) or initialize new ones
	if reqs := req.Job.VolumeRequests(); len(reqs) > 0 {
		if hostID, need := s.placementNeedsVolumeList(req.Job); need {
			s.parkPlacement(req, hostID)
			return
		}
		for _, volReq := range reqs {
			if !volReq.DeleteOnStop && s.surplus(req.Job) {
				log.Info("not placing a job with a volume that its formation does not need")
				req.Error(ErrVolumeInUse)
				return
			}
			if s.shouldDeferVolumeAllocation(req.Job, &volReq) {
				log.Info("waiting to adopt in-use persistent volume rather than creating a new one")
				req.Error(ErrVolumeInUse)
				return
			}
		}

		req.Job.Volumes = make([]*Volume, len(reqs))

		for i, volReq := range reqs {
			// look for an existing, unassigned volume
			vol := s.findVolume(req.Job, &volReq)
			if vol != nil && vol.HostID != "" && !s.volumeExistsOnHost(vol.HostID, vol.ID) {
				if vol.DeleteOnStop {
					log.Warn("stale volume missing on host, marking destroyed", "vol.id", vol.ID, "host.id", vol.HostID)
					vol.SetState(ct.VolumeStateDestroyed)
					vol.JobID = nil
					s.persistVolume(vol)
					vol = nil
				} else {
					log.Warn("persistent volume missing from host listing, placing on recorded host anyway",
						"vol.id", vol.ID, "host.id", vol.HostID)
				}
			}

			if vol == nil {
				// did not assign an existing volume so initialize a new one
				// (the StartJob goroutine will actually create the volume
				// on the selected host)
				vol = &Volume{
					Volume: ct.Volume{
						VolumeReq: volReq,
						ID:        random.UUID(),
						Type:      volume.VolumeTypeData,
						State:     ct.VolumeStatePending,
						AppID:     req.Job.AppID,
						ReleaseID: req.Job.ReleaseID,
						JobID:     &req.Job.ID,
						JobType:   req.Job.Type,
						Meta: map[string]string{
							"flynn-controller.app":            req.Job.AppID,
							"flynn-controller.release":        req.Job.ReleaseID,
							"flynn-controller.type":           req.Job.Type,
							"flynn-controller.path":           volReq.Path,
							"flynn-controller.delete_on_stop": strconv.FormatBool(volReq.DeleteOnStop),
						},
					},
				}
				s.volumes[vol.ID] = vol
			}

			// if we picked a volume that exists on a host which
			// either doesn't match the job's tags or is down,
			// abort the placement and leave the job blocked until
			// either an operator decommissions the volume or the
			// host comes back up
			if vol.HostID != "" {
				host, ok := s.hosts[vol.HostID]
				if !ok {
					req.Job.State = JobStateBlocked
					s.persistJob(req.Job)
					req.Error(ErrHostIsDown)
					return
				} else if !s.jobMatchesHost(req.Job, host) {
					req.Job.State = JobStateBlocked
					s.persistJob(req.Job)
					req.Error(ErrNoHostsMatchTags)
					return
				}
				if !s.hostAllowsRole(req.Job, host) {
					log.Info("volume host role does not match workload placement; leaving job on volume host",
						"vol.id", vol.ID, "host.id", host.ID, "host.role", host.Tags[placement.TagRole])
				}
				req.Host = host
			}

			log.Info("assigning volume", "vol.id", vol.ID, "vol.path", vol.Path)
			vol.JobID = &req.Job.ID
			vol.noteUsed(time.Now())
			req.Job.Volumes[i] = vol
		}

		if req.Host != nil {
			log.Info(fmt.Sprintf("placed job on host with existing %s volumes", req.Job.Type), "host.id", req.Host.ID)
		}
	}

	// if we didn't pick a host for the job's volumes, pick a host with
	// the least amount of jobs running of the given type. Jobs whose
	// runtime reserves resources skip hosts that cannot fit the Request.
	if req.Host == nil {
		var counts map[string]int
		if ct.IsBuilderProcessType(req.Job.Type) {
			counts = s.jobs.builderHostCounts()
		} else {
			formation := req.Job.Formation
			counts = s.jobs.GetHostJobCounts(formation.key(), req.Job.Type)
			if req.Job.spreadsAcrossHosts() {
				counts = s.jobs.GetHostSpreadCounts(formation.key(), req.Job.Type)
			}
		}
		req.Host = s.pickHost(req.Job, counts)

		if req.Host == nil {
			req.Job.State = JobStateBlocked
			s.persistJob(req.Job)
			switch {
			case s.persistentSingletonCapBlocked(req.Job):
				req.Error(ErrPersistentSingletonCap)
			case s.jobReservesResources(req.Job) && s.anyHostMatchesPlacement(req.Job):
				req.Error(ErrNoHostCapacity)
			default:
				req.Error(ErrNoHostsMatchTags)
			}
			return
		}

		if len(req.Job.Tags()) == 0 {
			log.Info(fmt.Sprintf("placed job on host with least %s jobs", req.Job.Type), "host.id", req.Host.ID)
		} else {
			log.Info(fmt.Sprintf("placed job on host with matching tags and least %s jobs", req.Job.Type), "host.id", req.Host.ID, "host.tags", req.Host.Tags)
		}
	}

	s.assignJobName(req.Job)
	// A compile must not use utils.JobConfig: that copies release env and can
	// mark the job as a formation or system process. StartBuild fills the
	// host config from the build spec after this returns.
	if ct.IsBuilderProcessType(req.Job.Type) {
		req.Job.JobID = cluster.GenerateJobID(req.Host.ID, req.Job.ID)
		req.Job.HostID = req.Host.ID
		req.Job.placedAt = time.Now()
	} else {
		req.Config = jobConfig(req.Job, req.Host.ID)
		req.Job.JobID = req.Config.ID
		req.Job.HostID = req.Host.ID
		req.Job.placedAt = time.Now()
	}
	for _, vol := range req.Job.Volumes {
		if vol.HostID == "" {
			vol.HostID = req.Host.ID
		}
		if s.hostVolumeIDs[vol.HostID] == nil {
			s.hostVolumeIDs[vol.HostID] = make(map[string]struct{})
		}
		s.hostVolumeIDs[vol.HostID][vol.ID] = struct{}{}
	}
	req.Volumes = append([]*Volume(nil), req.Job.Volumes...)
	req.Error(nil)
}

type InternalState struct {
	JobID      string                `json:"job_id"`
	Hosts      map[string]*Host      `json:"hosts"`
	Jobs       Jobs                  `json:"jobs"`
	Formations map[string]*Formation `json:"formations"`
	Volumes    map[string]*Volume    `json:"volumes"`
	IsLeader   *bool                 `json:"is_leader,omitempty"`
}

func NewInternalStateRequest() *InternalStateRequest {
	return &InternalStateRequest{Done: make(chan struct{})}
}

type InternalStateRequest struct {
	State *InternalState
	Done  chan struct{}
}

func (s *Scheduler) HandleInternalStateRequest(req *InternalStateRequest) {
	log := s.logger.New("fn", "HandleInternalStateRequest")
	log.Info("handling internal state request")

	// create an InternalState as a snapshot of the current state by
	// copying objects and their exported fields
	req.State = &InternalState{
		JobID:      os.Getenv("FLYNN_JOB_ID"),
		Hosts:      make(map[string]*Host, len(s.hosts)),
		Jobs:       make(map[string]*Job, len(s.jobs)),
		Formations: make(map[string]*Formation, len(s.formations)),
		Volumes:    make(map[string]*Volume, len(s.volumes)),
		IsLeader:   s.isLeader,
	}

	for id, host := range s.hosts {
		// Copy the exported fields only: Host holds sync.Once values, so a
		// struct copy would copy their locks (go vet copylocks).
		h := &Host{
			ID:               host.ID,
			Tags:             make(map[string]string, len(host.Tags)),
			Healthy:          host.Healthy,
			Checks:           host.Checks,
			Shutdown:         host.Shutdown,
			MemoryTotalBytes: host.MemoryTotalBytes,
			CPUMilli:         host.CPUMilli,
		}
		for key, val := range host.Tags {
			h.Tags[key] = val
		}
		req.State.Hosts[id] = h
	}

	for id, job := range s.jobs {
		// &(*job) is not a copy in Go: *job is addressable, so this aliases
		// the live scheduler job. Tests and the debug dump then race with
		// handleActiveJob writing StartedAt/State (go test -race).
		j := *job
		req.State.Jobs[id] = &j
	}

	for key, formation := range s.formations {
		f := Formation{
			ExpandedFormation: &ct.ExpandedFormation{
				App: &ct.App{
					ID:   formation.App.ID,
					Name: formation.App.Name,
					Meta: formation.App.Meta,
				},
				Release: &ct.Release{
					ID:        formation.Release.ID,
					Processes: make(map[string]ct.ProcessType, len(formation.Release.Processes)),
				},
				Processes: make(map[string]int, len(formation.Processes)),
				Tags:      make(map[string]map[string]string, len(formation.Tags)),
				UpdatedAt: formation.UpdatedAt,
			},
			OriginalProcesses: formation.OriginalProcesses,
		}
		for typ, n := range formation.Processes {
			f.Processes[typ] = n
		}
		for typ, n := range formation.OriginalProcesses {
			f.OriginalProcesses[typ] = n
		}
		for typ, tags := range formation.Tags {
			f.Tags[typ] = make(map[string]string, len(tags))
			for key, val := range tags {
				f.Tags[typ][key] = val
			}
		}
		for name, proc := range formation.Release.Processes {
			f.Release.Processes[name] = ct.ProcessType{
				Args:    proc.Args,
				Volumes: proc.Volumes,
				Omni:    proc.Omni,
			}
		}
		req.State.Formations[key.String()] = &f
	}

	for id, vol := range s.volumes {
		// Do not copy Volume by value: it embeds a mutex. Snapshot exported
		// fields onto a new Volume with a fresh lock.
		snap := &Volume{Volume: vol.Volume}
		snap.State = vol.GetState()
		req.State.Volumes[id] = snap
	}

	close(req.Done)
}

func (s *Scheduler) InternalState() *InternalState {
	req := NewInternalStateRequest()
	s.internalStateRequests <- req
	<-req.Done
	return req.State
}

func (s *Scheduler) ShuffledHosts() []*Host {
	hosts := make([]*Host, 0, len(s.hosts))
	for _, host := range s.hosts {
		hosts = append(hosts, host)
	}
	for i := len(hosts) - 1; i > 0; i-- {
		j := random.Math.Intn(i + 1)
		hosts[i], hosts[j] = hosts[j], hosts[i]
	}
	return hosts
}

// controllerPersistAttempts retries a job, volume, or scale PUT for one
// minute. When that budget ends, the attempt is dropped from the per-UUID
// queue. A failed down PUT is reported and the stopped job stays in memory
// so a later sync can retry it. A failed up or pending PUT is retried only
// when something calls persistJob again. A failed scale PUT is not retried
// by this queue; the next formation sync can load the controller row and
// rectify again.
var controllerPersistAttempts = attempt.Strategy{
	Delay: 100 * time.Millisecond,
	Total: time.Minute,
}

// ControllerPersistLoop starts a loop which receives jobs, volumes and scale
// requests from the s.controllerPersist channel and persists them to the
// controller using the controllerPersistAttempts retry strategy.
//
// A goroutine is started per job, volume and scale request to persist, but
// care is taken to persist jobs with the same UUID sequentially and in order
// (to avoid for example a job transitioning from "down" to "up" in the
// controller) and scale requests after associated jobs (so that scale events
// are emitted after job events).
func (s *Scheduler) ControllerPersistLoop() {
	log := s.logger.New("fn", "ControllerPersistLoop")
	log.Info("starting controller persistence loop")

	// jobQueue is a map of job UUID to a slice of jobs to persist for that
	// given UUID, and the loop below persists the jobs in the slice in
	// FIFO order
	jobQueue := make(map[string][]*ct.Job)

	// jobDone is a channel which receives a UUID once a job has been
	// persisted for that UUID, thus potentially triggering the
	// persistence of the next job in the queue for that UUID
	jobDone := make(chan string)

	// volQueue is a map of volume ID to a slice of volumes to persist for
	// that given ID, and the loop below persists the volumes in the slice
	// in FIFO order
	volQueue := make(map[string][]*ct.Volume)

	// volDone is a channel which receives an ID once a volume has been
	// persisted for that ID, thus potentially triggering the persistence
	// of the next volume in the queue for that ID
	volDone := make(chan string)

	// scaleRequests is a queue of scale requests waiting to be persisted
	// after the associated job events
	scaleRequests := make(map[string]*ct.ScaleRequest)

	// persistJob makes multiple attempts to persist the given job, sending
	// to the jobDone channel once the attempts have finished
	persistJob := func(job *ct.Job) {
		err := controllerPersistAttempts.RunWithValidator(func() error {
			return s.PutJob(job)
		}, httphelper.IsRetryableError)
		if err != nil {
			log.Error("error persisting job", "job.id", job.ID, "job.state", job.State, "err", err)
		}
		if job.State == ct.JobStateDown {
			// jobDone is signaled on failure too. The scheduler forgets a
			// stopped job only from this result, and only when err is nil.
			s.reportDownPersist(job.UUID, err)
		}
		jobDone <- job.UUID
	}

	// persistVolume makes multiple attempts to persist the given volume,
	// sending to the volDone channel once the attempts have finished
	persistVolume := func(vol *ct.Volume) {
		err := controllerPersistAttempts.RunWithValidator(func() error {
			return s.PutVolume(vol)
		}, httphelper.IsRetryableError)
		if err != nil {
			s.logger.Error("error persisting volume", "vol.id", vol.ID, "vol.state", vol.State, "err", err)
		}
		volDone <- vol.ID
	}

	maybePersistScaleRequest := func(req *ct.ScaleRequest) {
		// if there are any associated jobs being persisted, add to the
		// scale request queue to be persisted later (to avoid scale
		// events preceding job events)
		for _, jobs := range jobQueue {
			for _, job := range jobs {
				if job.AppID == req.AppID && job.ReleaseID == req.ReleaseID {
					scaleRequests[req.ID] = req
					return
				}
			}
		}

		go func() {
			err := controllerPersistAttempts.RunWithValidator(func() error {
				return s.PutScaleRequest(req)
			}, httphelper.IsRetryableError)
			if err != nil {
				log.Error("error marking scale request as complete",
					"scale_request.id", req.ID, "app.id", req.AppID, "release.id", req.ReleaseID, "err", err)
			}
		}()
		delete(scaleRequests, req.ID)
	}

	// start the persistence loop which receives from s.controllerPersist,
	// jobDone and volDone, modifies the queues accordingly and then calls
	// the persist functions if necessary
	for {
		select {
		case v, ok := <-s.controllerPersist:
			if !ok {
				log.Info("stopping controller persistence loop")
				return
			}

			switch v := v.(type) {
			case *ct.Job:
				// push the job to the back of the queue
				jobQueue[v.UUID] = append(jobQueue[v.UUID], v)

				// if there is only one job in the queue, persist it
				if len(jobQueue[v.UUID]) == 1 {
					go persistJob(v)
				}
			case *ct.Volume:
				// push the volume to the back of the queue
				volQueue[v.ID] = append(volQueue[v.ID], v)

				// if there is only one volume in the queue, persist it
				if len(volQueue[v.ID]) == 1 {
					go persistVolume(v)
				}
			case *ct.ScaleRequest:
				maybePersistScaleRequest(v)
			}
		case uuid := <-jobDone:
			// remove the persisted job from the queue
			jobQueue[uuid] = jobQueue[uuid][1:]

			// if the queue has more jobs, persist the first one
			if len(jobQueue[uuid]) > 0 {
				go persistJob(jobQueue[uuid][0])
			} else {
				delete(jobQueue, uuid)
			}

			// try and persist scale requests
			for _, req := range scaleRequests {
				maybePersistScaleRequest(req)
			}
		case id := <-volDone:
			// remove the persisted volume from the queue
			volQueue[id] = volQueue[id][1:]

			// if the queue has more volumes, persist the first one
			if len(volQueue[id]) > 0 {
				go persistVolume(volQueue[id][0])
			} else {
				delete(volQueue, id)
			}
		}
	}
}

func (s *Scheduler) HandleLeaderChange(isLeader bool) {
	log := s.logger.New("fn", "HandleLeaderChange")
	s.isLeader = &isLeader
	// A move belongs to the leader that started it.
	s.rebalance = nil
	if !isLeader {
		log.Info("handling leader demotion")
		s.pendingLeader = nil
		s.holdRectify = false
		return
	}
	log.Info("handling leader promotion")
	s.triggerSendTelemetry()
	if !s.loopActive {
		// Startup runs before the loop. Keep this synchronous so the first
		// rectify sees the hosts, formations, and jobs just loaded.
		s.SyncHosts()
		s.SyncFormations()
		s.SyncJobs()
		s.rectifyAll()
		return
	}
	s.leaderSeq++
	s.pendingLeader = &leaderBarrier{id: s.leaderSeq}
	s.holdRectify = true
	s.beginAsyncSyncHosts()
	s.beginAsyncSyncFormations()
	s.beginAsyncSyncJobs()
}

func (s *Scheduler) handleFormationDiff(f *Formation, diff Processes) {
	log := s.logger.New("fn", "handleFormationDiff", "app.id", f.App.ID, "release.id", f.Release.ID)
	log.Info("formation in incorrect state", "diff", diff)
	for typ, n := range diff {
		if n > 0 {
			reason := s.jobs.startReasonSeen(f.App.ID, f.Release.ID, typ, s.seenProcessTypes)
			log.Info(fmt.Sprintf("starting %d new %s jobs", n, typ), "reason", reason)
			for i := 0; i < n; i++ {
				job := &Job{
					ID:        s.generateJobUUID(),
					Type:      typ,
					AppID:     f.App.ID,
					ReleaseID: f.Release.ID,
					Formation: f,
					StartedAt: time.Now(),
					State:     JobStatePending,
					Args:      f.Release.Processes[typ].Args,
					Reason:    reason,
				}
				s.jobs.Add(job)

				// persist the job so that it appears as pending in the database
				s.persistJob(job)

				go s.StartJob(job)
			}
		} else if n < 0 {
			log.Info(fmt.Sprintf("stopping %d %s jobs", -n, typ))
			for i := 0; i < -n; i++ {
				s.stopJobOfType(f, typ, host.JobReasonScaleDown)
			}
		}
	}
}

// activeFormationCount returns the number of formations which have running
// jobs for the given app
func (s *Scheduler) activeFormationCount(appID string) int {
	activeReleases := make(map[string]struct{})
	for _, job := range s.jobs {
		if job.IsRunning() && job.IsInApp(appID) {
			activeReleases[job.Formation.Release.ID] = struct{}{}
		}
	}
	return len(activeReleases)
}

func (s *Scheduler) StartJob(job *Job) {
	log := s.logger.New("fn", "StartJob", "app.id", job.AppID, "release.id", job.ReleaseID, "job.id", job.ID, "job.type", job.Type)
	log.Info("starting job")

outer:
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			// when making multiple attempts, backoff in increments
			// of 500ms (capped at 30s)
			delay := 500 * time.Millisecond * time.Duration(attempt)
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			log.Warn(fmt.Sprintf("waiting %s before re-attempting job placement", delay))
			time.Sleep(delay)
		}

		log.Info("placing job in the cluster")
		req, err := s.PlaceJob(job)
		if err == ErrNotLeader {
			log.Warn("not starting job as not leader")
			return
		} else if err == ErrNoHostsMatchTags {
			log.Warn("unable to place job as tags don't match any hosts")
			return
		} else if err == ErrOmniHostsFull {
			log.Info("not placing omni job as every matching host already runs one")
			return
		} else if err == ErrNoHostCapacity {
			log.Warn("unable to place job as no host has enough reserved CPU or memory")
			return
		} else if err == ErrPersistentSingletonCap {
			log.Warn("unable to place job as every host is at its persistent singleton cap")
			return
		} else if err == ErrJobNotPending {
			log.Warn("unable to place job as it is no longer pending")
			return
		} else if err == ErrHostIsDown {
			log.Warn("unable to place job as the host is down")
			return
		} else if err == ErrVolumeInUse {
			log.Info("matching persistent volume still in use, retrying")
			continue
		} else if err != nil {
			log.Error("error placing job in the cluster", "err", err)
			continue
		}

		// req.Volumes is the loop's copy of job.Volumes at placement.
		// The loop owns job and volume fields, so every change below
		// runs there through onLoop.
		for _, vol := range req.Volumes {
			if vol.GetState() == ct.VolumeStatePending {
				log.Info("creating new volume", "host.id", req.Host.ID, "vol.id", vol.ID, "vol.path", vol.Path)
				info := vol.Info()
				if err := req.Host.client.CreateVolume("default", info); err != nil {
					log.Error("error creating new volume", "vol.id", vol.ID, "err", err)
					// HostID was stored before the create. Leaving a pending
					// volume in place makes the retry pin this host forever.
					// A created volume keeps its host.
					if vol.GetState() == ct.VolumeStatePending {
						pending := vol
						s.onLoop(func() { s.dropPendingVolume(pending) })
					}
					continue outer
				}
				created := vol
				// The host answers with the size it gave the volume (its
				// default when the request had none); persist that (NEW-28).
				hostSize := info.Size
				s.onLoop(func() {
					if hostSize > 0 {
						created.Size = hostSize
					}
					created.SetState(ct.VolumeStateCreated)
					s.persistVolume(created)
				})
			}
		}

		log.Info("adding job to the cluster", "host.id", req.Host.ID)
		err = req.Host.client.AddJob(req.Config)
		if err == nil || addJobConflict(err) {
			// conflict or object_exists means this job is already on
			// the host (volumes_in_use, also a 409, does not: the host
			// refused the job). Retrying would
			// clear HostID and place a second copy on another host.
			return
		}
		if isMissingHostVolumeError(err) {
			var retry bool
			s.onLoop(func() { retry = s.handleMissingHostVolume(req, err) })
			if retry {
				continue outer
			}
			return
		}
		log.Error("error adding job to the cluster", "attempts", attempt+1, "err", err)
		failed := req.Host.ID
		s.onLoop(func() { s.noteAddJobFailure(job, failed) })
	}
}

// handleMissingHostVolume runs on the loop after a host rejected AddJob
// because a volume is missing. It reports whether StartJob should place the
// job again. A job the loop already moved on from (stopped, or placed again
// under another host job ID) is left alone.
func (s *Scheduler) handleMissingHostVolume(req *PlacementRequest, err error) bool {
	job := req.Job
	log := s.logger.New("fn", "handleMissingHostVolume", "app.id", job.AppID, "job.id", job.ID, "job.type", job.Type)
	if job.State != JobStatePending || req.Config == nil || job.JobID != req.Config.ID {
		log.Info("ignoring missing volume error for a job that is no longer pending", "job.state", job.State, "err", err)
		return false
	}
	if !shouldReplaceMissingVolumes(job.Volumes) {
		log.Error("host rejected job due to missing persistent volume; blocking to avoid empty replacement", "err", err)
		msg := err.Error()
		job.hostError = &msg
		job.State = JobStateBlocked
		s.persistJob(job)
		return false
	}
	log.Warn("host rejected job due to missing volume, retrying with new volumes", "err", err)
	for _, vol := range job.Volumes {
		if vol.GetState() != ct.VolumeStateDestroyed {
			s.dropScratchVolume(vol)
		}
	}
	job.Volumes = nil
	job.State = JobStatePending
	job.HostID = ""
	job.JobID = ""
	s.persistJob(job)
	return true
}

// PlacementRequest is sent from a StartJob goroutine to the main scheduler
// loop to place the job in the cluster (i.e. select a host and generate config
// for the job)
type PlacementRequest struct {
	Job    *Job
	Config *host.Job
	Host   *Host
	// Volumes is job.Volumes as the loop placed them. StartJob reads
	// this copy because the loop may replace job.Volumes afterwards.
	Volumes []*Volume
	Err     chan error
}

func (r *PlacementRequest) Error(err error) {
	r.Err <- err
}

func (s *Scheduler) PlaceJob(job *Job) (*PlacementRequest, error) {
	req := &PlacementRequest{
		Job: job,
		Err: make(chan error),
	}
	s.placementRequests <- req
	return req, <-req.Err
}

func (s *Scheduler) followHost(h utils.HostClient) (*Host, error) {
	if host, ok := s.hosts[h.ID()]; ok {
		return host, nil
	}
	if s.loopActive {
		if _, ok := s.hostFollowInFlight[h.ID()]; ok {
			return nil, errHostFollowStarted
		}
		if err := s.startHostFollow(h); err != nil {
			return nil, err
		}
		return nil, errHostFollowStarted
	}
	return s.followHostSync(h)
}

func (s *Scheduler) unfollowHost(host *Host) {
	log := s.logger.New("fn", "unfollowHost", "host.id", host.ID)
	log.Info("unfollowing host")
	s.noteGivenUp(host, time.Now())
	host.Close()
	delete(s.hosts, host.ID)

	// rectify the omni job counts so that when omni jobs are marked as
	// stopped, they are not restarted
	for _, formation := range s.formations {
		s.rectifyFormationOmni(formation)
	}

	for _, job := range s.jobs {
		if job.HostID == host.ID && job.State != JobStateStopped {
			log.Info("removing job", "job.id", job.JobID)
			s.markAsStopped(job)
		}
	}

	// Start the formation sync before returning so a rectify queued by the
	// job removals above waits for that sync to apply.
	if s.loopActive {
		s.beginAsyncSyncFormations()
	} else {
		s.triggerSyncFormations()
	}
}

func (s *Scheduler) markHostAsUnhealthy(host *Host) {
	s.logger.Warn("host service is down, marking as unhealthy and triggering host checks", "host.id", host.ID)
	host.Healthy = false
	s.triggerHostChecks()
}

func (s *Scheduler) HandleHostEvent(e *discoverd.Event) {
	log := s.logger.New("fn", "HandleHostEvent", "event.type", e.Kind)
	log.Info("handling host event")
	defer log.Debug("handled host event")

	switch e.Kind {
	case discoverd.EventKindUp:
		s.handleNewHost(e.Instance.Meta["id"])
	case discoverd.EventKindUpdate:
		id := e.Instance.Meta["id"]
		_, isShutdown := e.Instance.Meta["shutdown"]

		// if we haven't seen this host before, handle it as new
		// (provided it is not shutdown)
		host, ok := s.hosts[id]
		if !ok {
			if !isShutdown {
				s.handleNewHost(id)
			}
			return
		}

		// if the host is shutdown, just mark it as shutdown and return
		// rather than explicitly unfollowing to avoid a race where
		// SyncHosts could run before we get the down event, thus
		// re-following a host we know is shutdown (the host will be
		// unfollowed when we get the eventual down event)
		if isShutdown {
			log.Info("marking host as shutdown", "host.id", host.ID)
			host.Shutdown = true

			// rectify the omni job counts now the host is shutdown
			// so that when down events are received for omni jobs,
			// they are not restarted
			for _, formation := range s.formations {
				s.rectifyFormationOmni(formation)
			}

			return
		}

		// if the host's tags have changed, rectify all formations so
		// that any running jobs with mismatched tags are stopped, and
		// also try to start pending jobs in case tags now match
		tags := cluster.HostTagsFromMeta(e.Instance.Meta)
		if !host.TagsEqual(tags) {
			log.Info("host tags changed", "host.id", id, "from", host.Tags, "to", tags)
			host.Tags = tags
			s.rectifyAll()
			s.maybeStartBlockedJobs(host)
		}
	case discoverd.EventKindDown:
		id := e.Instance.Meta["id"]
		log = log.New("host.id", id)
		host, ok := s.hosts[id]
		if !ok {
			log.Warn("ignoring host down event, unknown host")
			return
		}
		if host.Shutdown {
			s.unfollowHost(host)
		} else {
			s.markHostAsUnhealthy(host)
		}
	}
}

func (s *Scheduler) HandleServiceEvent(e *discoverd.Event) {
	if e.Instance == nil {
		return
	}

	jobID := e.Instance.Meta["FLYNN_JOB_ID"]
	jobType := e.Instance.Meta["FLYNN_PROCESS_TYPE"]
	log := s.logger.New("fn", "HandleServiceEvent", "service", e.Service, "kind", e.Kind, "job.id", jobID, "job.type", jobType)
	log.Info("handling service event")

	id, err := cluster.ExtractUUID(jobID)
	if err != nil {
		log.Error("error handling service event, invalid job ID")
		return
	}

	job, ok := s.jobs[id]
	if !ok {
		log.Error("error handling service event, unknown job")
		return
	}
	s.bumpJobEpoch(job.HostID)

	if job.serviceFirstSeen == nil {
		now := time.Now()
		job.serviceFirstSeen = &now
	}

	if job.State != JobStatePending && job.State != JobStateStarting {
		return
	}

	shouldWaitForRouterBackends := func() bool {
		// don't wait if there are no routes for the service
		routes := s.routes.count(job.Service())
		if routes == 0 {
			return false
		}

		// don't wait if the service was first seen more than
		// routerBackendUpTimeout ago
		if time.Since(*job.serviceFirstSeen) > routerBackendUpTimeout {
			return false
		}

		// don't wait if the job is up in all the routers which
		// have a route for the service
		if backend, ok := s.routerBackends[jobID]; ok && len(backend.Routers) >= routes {
			return false
		}

		return true
	}

	if shouldWaitForRouterBackends() {
		log.Info("waiting for router backend events")
		time.AfterFunc(routerBackendUpTimeout, func() {
			s.serviceEvents <- e
		})
	} else {
		s.handleJobStatus(job, host.StatusRunning)
	}
}

func (s *Scheduler) HandleRouterServiceEvent(e *discoverd.Event) {
	switch e.Kind {
	case discoverd.EventKindUp, discoverd.EventKindUpdate:
		id := e.Instance.Meta["FLYNN_JOB_ID"]
		if _, ok := s.routers[id]; !ok {
			s.logger.Info("adding router", "router.id", id)
			s.routers[id] = NewRouter(id, e.Instance.Addr, s.routerStreamEvents, s.logger)
		}
	case discoverd.EventKindDown:
		id := e.Instance.Meta["FLYNN_JOB_ID"]
		if r, ok := s.routers[id]; ok {
			s.logger.Info("removing router", "router.id", id)
			r.Close()
			delete(s.routers, id)
		}
		delete(s.routersCurrent, id)
		s.keepOfRouter(id, routerCurrent{})
	}
}

// keepOfRouter forgets the routes and backends of a router that are not in cur.
func (s *Scheduler) keepOfRouter(id string, cur routerCurrent) {
	s.routes.keep(id, cur.routes)
	for jobID, b := range s.routerBackends {
		if _, ok := cur.backends[jobID]; !ok {
			s.routerBackendDrained(id, b)
		}
		// A job waits for no router that is gone or has no route any more.
		if n := len(b.Routers); n > 0 && n >= s.routes.count(b.Backend.Service) {
			s.markRouterBackendUp(b)
		}
	}
}

func (s *Scheduler) routerBackendDrained(routerID string, b *RouterBackend) {
	if _, ok := b.Routers[routerID]; !ok {
		return
	}
	delete(b.Routers, routerID)
	if len(b.Routers) == 0 {
		close(b.Drained)
		delete(s.routerBackends, b.Backend.JobID)
	}
}

func (s *Scheduler) HandleRouterStreamEvent(e *RouterEvent) {
	if _, ok := s.routers[e.RouterID]; !ok {
		return // it was removed while this event waited
	}
	log := s.logger.New("router.id", e.RouterID)
	if e.Backend != nil {
		log = log.New("job.id", e.Backend.JobID, "job.service", e.Backend.Service)
	}
	if e.Route != nil {
		log = log.New("route.service", e.Route.Service)
	}

	cur := s.routersCurrent[e.RouterID]
	switch e.Type {
	case routerConnected:
		s.routersCurrent[e.RouterID] = routerCurrent{routes: make(map[string]struct{}), backends: make(map[string]struct{})}
	case router.EventTypeCurrent:
		s.keepOfRouter(e.RouterID, cur)
		delete(s.routersCurrent, e.RouterID)
		log.Info("router is current", "route.count", len(cur.routes), "backend.count", len(cur.backends))
	case router.EventTypeRouteSet:
		if cur.routes != nil {
			cur.routes[e.Route.ID] = struct{}{}
		}
		if e.Route.DrainBackends {
			s.routes.set(e.RouterID, e.Route.ID, e.Route.Service)
		} else {
			// The router does not follow the backends of such a route, so no job may
			// wait for it.
			s.routes.remove(e.RouterID, e.Route.ID)
		}
		if cur.routes == nil { // else it can be one of thousands
			log.Info("route added", "router.count", s.routes.count(e.Route.Service))
		}
	case router.EventTypeRouteRemove:
		delete(cur.routes, e.Route.ID)
		s.routes.remove(e.RouterID, e.Route.ID)
		log.Info("route removed", "router.count", s.routes.count(e.Route.Service))
	case router.EventTypeBackendUp:
		if cur.backends != nil {
			cur.backends[e.Backend.JobID] = struct{}{}
		}
		backend, ok := s.routerBackends[e.Backend.JobID]
		if !ok {
			backend = NewRouterBackend(e.Backend)
			s.routerBackends[e.Backend.JobID] = backend
		}
		backend.Routers[e.RouterID] = struct{}{}
		if cur.backends == nil {
			log.Info("router backend is up", "router.count", len(backend.Routers))
		}

		// if the backend is up in all the routers which have a route
		// for the service, mark it as running
		if len(backend.Routers) >= s.routes.count(e.Backend.Service) {
			s.markRouterBackendUp(backend)
		}
	case router.EventTypeBackendDrained:
		delete(cur.backends, e.Backend.JobID)
		if backend, ok := s.routerBackends[e.Backend.JobID]; ok {
			s.routerBackendDrained(e.RouterID, backend)
			log.Info("router backend has drained", "router.count", len(backend.Routers))
		}
	}
}

func (s *Scheduler) markRouterBackendUp(b *RouterBackend) {
	id, err := cluster.ExtractUUID(b.Backend.JobID)
	if err != nil {
		return
	}
	job, ok := s.jobs[id]
	if !ok {
		return
	}
	if job.State == JobStatePending || job.State == JobStateStarting {
		s.handleJobStatus(job, host.StatusRunning)
	}
}

func (s *Scheduler) handleNewHost(id string) {
	log := s.logger.New("fn", "handleNewHost", "host.id", id)
	log.Info("host is up, starting job and volume event streams")
	h, err := s.Host(id)
	if err != nil {
		log.Error("error creating host client", "err", err)
		return
	}

	host, err := s.followHost(h)
	if err == errHostFollowStarted {
		return
	}
	if err != nil {
		// just log the error, following will be retried in SyncHosts
		log.Error("error following host", "host.id", id, "err", err)
		return
	}

	// we have a new host which may now match the tags of some blocked jobs
	// and have their volumes so try to start them
	s.maybeStartBlockedJobs(host)
	s.maybePromoteSireniaHA()
}

// activeHostCount returns the number of active hosts (i.e. all hosts which
// are not shutting down) and is used to determine how many omni jobs should
// be running when calling formation.RectifyOmni
func (s *Scheduler) activeHostCount() int {
	count := 0
	for _, host := range s.hosts {
		if !host.Shutdown {
			count++
		}
	}
	return count
}

// matchingOmniHostCount is the number of active hosts that may run this omni
// process type, honoring formation tags including flynn-host-ids. Unhealthy
// hosts still count: their jobs stay tracked as running until the host is
// unfollowed, so dropping them here would stop an omni job on a live host.
func (s *Scheduler) matchingOmniHostCount(formation *Formation, typ string) int {
	if formation == nil {
		return 0
	}
	job := &Job{Type: typ, Formation: formation}
	n := 0
	for _, host := range s.hosts {
		if host == nil || host.Shutdown {
			continue
		}
		if s.jobMatchesHost(job, host) {
			n++
		}
	}
	return n
}

func (s *Scheduler) rectifyFormationOmni(formation *Formation) bool {
	if formation == nil {
		return false
	}
	return formation.RectifyOmniFunc(func(typ string) int {
		return s.matchingOmniHostCount(formation, typ)
	})
}

func (s *Scheduler) PerformHostChecks() {
	log := s.logger.New("fn", "PerformHostChecks")
	log.Info("performing host checks")

	allHealthy := true

	for id, host := range s.hosts {
		if host.Healthy {
			continue
		}

		log.Info("getting status of unhealthy host", "host.id", id)
		if s.checkHost(host, s.lookAtHost(id, host.client), time.Now()) {
			allHealthy = false
		}
	}

	if !allHealthy {
		time.AfterFunc(time.Second, s.triggerHostChecks)
	}
}

func (s *Scheduler) HandleVolumeEvent(e *VolumeEvent) {
	if e != nil && e.Volume != nil {
		s.bumpVolEpoch(e.Volume.HostID)
	}
	log := s.logger.New("fn", "HandleVolumeEvent", "event.type", e.Type, "vol.type", e.Volume.Type, "vol.id", e.Volume.ID)

	log.Info("handling volume event")
	switch e.Type {
	case VolumeEventTypeCreate:
		if _, ok := s.volumes[e.Volume.ID]; !ok {
			s.volumes[e.Volume.ID] = e.Volume
			s.persistVolume(e.Volume)
		}
	case VolumeEventTypeDestroy:
		if vol, ok := s.volumes[e.Volume.ID]; ok && vol.GetState() != ct.VolumeStateDestroyed {
			vol.SetState(ct.VolumeStateDestroyed)
			s.persistVolume(vol)
		}
	case VolumeEventTypeController:
		s.handleControllerVolume(&e.Volume.Volume)
	}
}

func (s *Scheduler) handleControllerVolume(volume *ct.Volume) {
	vol, ok := s.volumes[volume.ID]
	if !ok {
		vol = &Volume{Volume: *volume}
		s.volumes[volume.ID] = vol
		vol.leftOver = volume.Meta[ct.VolumeMetaLeftOver] == "true"
	}
	if volume.DecommissionedAt != nil && vol.DecommissionedAt == nil {
		vol.leftOver = volume.Meta[ct.VolumeMetaLeftOver] == "true"
		if vol.leftOver && s.volumeHeldByLiveJob(vol) && (volume.JobID == nil || *volume.JobID != *vol.JobID) {
			// The job got it before we heard that nobody had it. The
			// controller takes the decommission back when it knows the job.
			s.persistVolume(vol)
			return
		}
	}
	if volume.DecommissionedAt == nil && vol.leftOver {
		vol.DecommissionedAt, vol.leftOver = nil, false
	}
	// if this is the first time we are hearing about a
	// decommissioned volume, mark it as decommissioned
	// and try starting any jobs which were waiting on
	// this volume (they will now either use a different
	// volume or get a new one)
	if volume.DecommissionedAt != nil && vol.DecommissionedAt == nil {
		vol.DecommissionedAt = volume.DecommissionedAt
		if vol.JobID == nil {
			return
		}
		if job, ok := s.jobs[*vol.JobID]; ok && job.State == JobStateBlocked {
			job.State = JobStatePending
			go s.StartJob(job)
		}
	}
}

func (s *Scheduler) HandleJobEvent(e *host.Event) {
	if e != nil && e.Job != nil {
		s.bumpJobEpoch(e.Job.HostID)
	}
	log := s.logger.New("fn", "HandleJobEvent", "job.id", e.JobID, "event.type", e.Event)

	log.Info("handling job event")
	job := s.handleActiveJob(e.Job)
	switch e.Event {
	case host.JobEventStart:
		log.Debug("handled job start event", "job", job)
	case host.JobEventStop:
		log.Debug("handled job stop event", "job", job)
	}
}

func (s *Scheduler) handleActiveJob(activeJob *host.ActiveJob) *Job {
	hostJob := activeJob.Job
	appID := hostJob.Metadata["flynn-controller.app"]
	releaseID := hostJob.Metadata["flynn-controller.release"]

	// if job has no app metadata, just ignore it
	if appID == "" || releaseID == "" {
		return nil
	}

	jobType := hostJob.Metadata["flynn-controller.type"]

	// lookup the job using the UUID part of the job ID (see the
	// description of Job.ID)
	id, err := cluster.ExtractUUID(hostJob.ID)
	if err != nil {
		// job has invalid ID, ignore (very unexpected)
		return nil
	}
	job, ok := s.jobs[id]
	if !ok {
		// this is the first time we have seen the job so
		// add it to s.jobs
		job = &Job{
			ID:        id,
			Type:      jobType,
			AppID:     appID,
			ReleaseID: releaseID,
			HostID:    activeJob.HostID,
			JobID:     hostJob.ID,
			Args:      hostJob.Config.Args,
		}
		s.jobs.Add(job)
	}

	if len(hostJob.Config.Volumes) > 0 {
		// ensure job.Volumes is accurate
		job.Volumes = make([]*Volume, 0, len(hostJob.Config.Volumes))

		for _, v := range hostJob.Config.Volumes {
			vol, ok := s.volumes[v.VolumeID]
			if !ok {
				// ignore volumes we don't know about as we simply
				// won't take them into account when placing jobs
				// (this is unlikely as we sync volumes before jobs)
				s.logger.Warn("ignoring unknown volume", "job.id", job.ID, "vol.id", v.VolumeID)
				continue
			}

			// either assign or unassign the job from the volume based on
			// the job's status; only clear the assignment if it still
			// points to this job, so we don't clobber a fresh claim
			// made by HandlePlacementRequest for a replacement job
			// while the host event for the exiting job is in flight.
			if activeJob.Status == host.StatusStarting || activeJob.Status == host.StatusRunning {
				vol.JobID = &job.ID
				vol.noteUsed(time.Now())
			} else if !vol.DeleteOnStop && vol.JobID != nil && *vol.JobID == job.ID {
				vol.JobID = nil
			}
			vol.noteUsed(activeJob.StartedAt)
			vol.noteUsed(activeJob.EndedAt)

			// persist the volume if its job is not the one that the
			// controller has
			if !vol.jobStored() {
				s.persistVolume(vol)
			}

			job.Volumes = append(job.Volumes, vol)
		}
	}

	// If the host ID of the active job is different to the host ID of the
	// in-memory job, then it shouldn't be running so just stop it.
	//
	// This can happen if an initial request to start the job fails but the
	// host does in fact start the job (e.g. the AddJob HTTP request timed
	// out), and in the meantime the job was started successfully on a
	// different host.
	//
	// A compile this scheduler adopted from the controller before anyone
	// placed it has no host yet (EDGE-34). Its first host event is the
	// placement another scheduler made, not a stray copy, so take it.
	if job.HostID == "" && ct.IsBuilderProcessType(job.Type) && buildadmit.JobOnHost(hostJob.ID, activeJob.HostID) {
		job.HostID = activeJob.HostID
		job.JobID = hostJob.ID
	}
	if job.HostID != activeJob.HostID {
		// Only the leader stops jobs. A follower's view may simply be older
		// than the leader's placement.
		if s.isLeader != nil && !*s.isLeader {
			return job
		}
		s.logger.Warn("stopping job with incorrect host ID", "job.id", job.ID, "expected", job.HostID, "actual", activeJob.HostID)
		if host, ok := s.hosts[activeJob.HostID]; ok && host.client != nil {
			client := host.client
			jobID := hostJob.ID
			hostID := activeJob.HostID
			schedID := job.ID
			go func() {
				if err := client.StopJob(jobID); err != nil {
					s.logger.Error("error stopping job", "job.id", schedID, "host.id", hostID, "err", err)
				}
			}()
		}
		return job
	}

	job.StartedAt = activeJob.StartedAt
	job.metadata = hostJob.Metadata
	job.exitStatus = activeJob.ExitStatus
	job.hostError = activeJob.Error
	if n := strings.TrimSpace(hostJob.Metadata[host.MetaControllerName]); n != "" {
		job.Name = n
	} else {
		s.assignJobName(job)
	}

	// A placement that is still pending or starting waits for its discoverd
	// registration before it counts as running. A job this scheduler already
	// stopped, or one it is no longer tracking, will not get that event
	// again. Leaving it unmarked keeps the volume claimed, so the
	// replacement stays pending and the set never returns to formation.
	if activeJob.Status == host.StatusRunning && job.Service() != "" {
		if !serviceReplayNeedsRunning(job.State) {
			return job
		}
		s.handleJobStatus(job, host.StatusRunning)
		return job
	}

	waits := job.noteLayers(activeJob.LayersAt)
	previousState := job.State
	s.handleJobStatus(job, activeJob.Status)
	// A change of the state has stored the report with it.
	if waits && job.State == JobStateStarting && previousState == JobStateStarting {
		s.persistJob(job)
	}

	return job
}

// serviceReplayNeedsRunning is true when a host job that is already running
// should be marked running without waiting for a discoverd event.
func serviceReplayNeedsRunning(state JobState) bool {
	switch state {
	case JobStatePending, JobStateStarting, JobStateStopping:
		return false
	default:
		return true
	}
}

func (s *Scheduler) markAsStopped(job *Job) {
	if job != nil {
		s.bumpJobEpoch(job.HostID)
	}
	s.handleJobStatus(job, host.StatusDone)
}

func (s *Scheduler) handleJobStatus(job *Job, status host.JobStatus) {
	log := s.logger.New("fn", "handleJobStatus", "job.id", job.JobID, "app.id", job.AppID, "release.id", job.ReleaseID, "job.type", job.Type)

	// update the job's state, keeping a reference to the previous state
	previousState := job.State
	switch status {
	case host.StatusStarting:
		// only transition from pending -> starting (avoids
		// out of order events marking jobs as starting which
		// are actually running / stopped)
		if job.State == "" || job.State == JobStatePending {
			job.State = JobStateStarting
		}
	case host.StatusRunning:
		if job.State != JobStateStopping {
			job.State = JobStateRunning
		}
	case host.StatusDone, host.StatusCrashed, host.StatusFailed:
		delete(s.routerBackends, job.JobID)
		job.State = JobStateStopped
	}

	// if the job's state has changed, persist it to the controller
	if job.State != previousState {
		log.Info("handling job status change", "from", previousState, "to", job.State)
		s.persistJob(job)
	}
	s.noteRebalanceJobState(job, previousState)
	if ct.IsBuilderProcessType(job.Type) && (job.State == JobStateStopped || job.State == JobStateStopping) && s.buildStarting != nil {
		delete(s.buildStarting, job.ID)
	}

	// ensure jobs started as part of a formation change have a known formation
	if job.metadata["flynn-controller.formation"] == "true" && job.Formation == nil {
		// Initial host replay happens before Register(). HTTP formation
		// lookups for already-stopped jobs delay discoverd registration
		// and trip the host-monitor repair loop.
		if s.isLeader == nil && job.State == JobStateStopped {
			return
		}
		formation := s.formations.Get(job.AppID, job.ReleaseID)
		if formation == nil {
			ef, err := s.GetExpandedFormation(job.AppID, job.ReleaseID)
			if err != nil {
				// if we can't find the formation, track it as a formation-less
				// job so that it will be handled if we find the formation from
				// a future sync
				key := utils.FormationKey{AppID: job.AppID, ReleaseID: job.ReleaseID}
				jobs, ok := s.formationlessJobs[key]
				if !ok {
					jobs = make(map[string]*Job)
					s.formationlessJobs[key] = jobs
				}
				jobs[job.ID] = job

				// only log an error if the state changed (so we don't
				// keep logging it in periodic SyncJobs calls)
				if job.State != previousState {
					log.Error("error looking up formation for job", "err", err)
				}
				return
			}
			formation = s.handleFormation(ef)
		}
		job.Formation = formation
	}

	// if the job was not started as part of a formation, then we are done
	if job.Formation == nil {
		return
	}

	// if we are not the leader, then we are done
	if !s.IsLeader() {
		return
	}

	// if the job has just transitioned to the stopped state, check if we
	// expect it to be running, and if we do, restart it
	if previousState != JobStateStopped && job.State == JobStateStopped {
		before := len(s.jobs)
		if diff := s.formationDiff(job.Formation); diff[job.Type] > 0 {
			s.restartJob(job)
		}
		// A replacement pins back onto the existing volume, including over
		// the singleton cap, so waking a waiter here would take the slot
		// and then let the replacement exceed the cap. Scale-down and a
		// restart that scheduled nothing leave the slot free.
		if job.HostID != "" && job.isPersistentSingleton() && !job.spreadsAcrossHosts() && len(s.jobs) == before {
			s.wakeBlockedPersistentSingletons()
		}
	}

	// trigger a rectify for the job's formation in case we have too many
	// jobs of the given type and we need to stop some
	s.triggerRectify(job.Formation.key())
}

func (s *Scheduler) assignJobName(job *Job) {
	if job == nil || job.Name != "" {
		return
	}
	if job.metadata != nil {
		if n := strings.TrimSpace(job.metadata[host.MetaControllerName]); n != "" {
			job.Name = n
			return
		}
	}
	job.Name = ct.AllocateJobName(job.Type, s.jobs.usedNames(job.AppID))
}

func (s *Scheduler) persistJob(job *Job) {
	s.stampBuildMeta(job)
	s.assignJobName(job)
	s.persistControllerJob(job.ControllerJob())
}

func (s *Scheduler) persistVolume(vol *Volume) {
	if s.isLeader == nil || *s.isLeader {
		s.controllerPersist <- vol.store()
	}
}

// persistControllerJob triggers the ControllerPersistLoop goroutine to persist
// the job to the controller, but only if the scheduler either doesn't know the
// current leader (e.g. if this is the first scheduler to start) or it itself
// is the current leader to avoid states jumping back and forward in the
// database
func (s *Scheduler) persistControllerJob(job *ct.Job) {
	// isLeader is nil until Register(). followHost then queues every
	// historical job into controllerPersist (buffer 1000). On a cluster with
	// a large job log that blocks startup past the host-monitor repair
	// deadline, which kills the scheduler before it can register.
	if s.isLeader == nil && job.State == ct.JobStateDown {
		return
	}
	if s.isLeader == nil || *s.isLeader {
		if job.State == ct.JobStateDown {
			s.trackDownPersist(job.UUID)
		}
		s.controllerPersist <- job
	}
}

func (s *Scheduler) handleFormation(ef *ct.ExpandedFormation) (formation *Formation) {
	log := s.logger.New("fn", "handleFormation", "app.id", ef.App.ID, "release.id", ef.Release.ID, "updated", ef.UpdatedAt)

	// The env of a known formation is never taken from ef, so it runs on with the one from
	// before. No job of an unknown one starts: it would run without its secrets, or could
	// resolve a datastore that is not its own. Its running jobs stay formation-less.
	if ef.Unreadable != "" {
		if s.formations.Get(ef.App.ID, ef.Release.ID) == nil {
			log.Error("not starting jobs, a secret of the app cannot be read", "err", ef.Unreadable)
			return nil
		}
		log.Warn("a secret of the app cannot be read, keeping the one from before", "err", ef.Unreadable)
	}

	s.formationSeq++
	seq := s.formationSeq
	defer func() {
		if formation != nil {
			formation.seq = seq
		}
		// subscribe to any release services so we know when to mark
		// service jobs as running
		processes := Processes(ef.Processes)
		for _, proc := range ef.Release.Processes {
			if proc.Service == "" {
				continue
			}
			service, ok := s.services[proc.Service]
			if !ok {
				if processes.IsEmpty() {
					continue
				}
				service = NewService(proc.Service, s.serviceEvents, s.logger)
				s.services[proc.Service] = service
			}
			if processes.IsEmpty() {
				delete(service.Formations, formation.key())
				if len(service.Formations) == 0 {
					service.Close()
					delete(s.services, proc.Service)
				}
			} else {
				service.Formations[formation.key()] = struct{}{}
			}
		}

		if formation.PendingScaleRequest != nil {
			s.triggerRectify(formation.key())
		}

		// ensure the formation has the correct omni job counts
		if s.rectifyFormationOmni(formation) {
			s.triggerRectify(formation.key())
		}

		// update any formation-less jobs
		if jobs, ok := s.formationlessJobs[formation.key()]; ok {
			for _, job := range jobs {
				job.Formation = formation
			}
			s.triggerRectify(formation.key())
			delete(s.formationlessJobs, formation.key())
		}
	}()

	formation = s.formations.Get(ef.App.ID, ef.Release.ID)
	if formation == nil {
		log.Info("adding new formation", "processes", ef.Processes)
		formation = s.formations.Add(NewFormation(ef))
	} else {
		// ignore stale formation changes
		if formation.UpdatedAt.After(ef.UpdatedAt) {
			log.Warn("ignoring stale formation change", "diff", formation.UpdatedAt.Sub(ef.UpdatedAt))
			return
		}
		formation.UpdatedAt = ef.UpdatedAt
		formation.PendingScaleRequest = ef.PendingScaleRequest
		// An add-on that is attached or detached changes these and nothing else. nil is
		// from a controller that does not know them.
		if ef.DiscoverdAllow != nil {
			formation.DiscoverdAllow, formation.DiscoverdEngines = ef.DiscoverdAllow, ef.DiscoverdEngines
		}

		diff := Processes(ef.Processes).Diff(formation.OriginalProcesses)
		if diff.IsEmpty() && utils.FormationTagsEqual(formation.Tags, ef.Tags) {
			return
		}

		// do not completely scale down critical apps for which this is the only active formation
		// (this prevents for example scaling down discoverd which breaks the cluster).
		//
		// sirenia-managed databases (postgres and any sirenia plugin) are exempt: a
		// singleton sirenia deploy must scale the old release to zero so the
		// data volume is released and adopted by the new release, and that
		// scale-down is coordinated by the sirenia deployment strategy rather
		// than this gate.
		if diff.IsScaleDownOf(formation.OriginalProcesses) && formation.App.Critical() && s.activeFormationCount(formation.App.ID) < 2 && !formation.Release.IsSirenia() {
			log.Info("refusing to scale down critical app")
			return
		}

		log.Info("updating processes and tags of existing formation", "processes", ef.Processes, "tags", ef.Tags)
		formation.Tags = ef.Tags
		formation.SetProcesses(ef.Processes)
		delete(s.restartsExhausted, formation.key())
	}
	s.triggerRectify(formation.key())
	return
}

func (s *Scheduler) handleSink(sink *ct.Sink) {
	log := s.logger.New("fn", "handleSink", "sink.id", sink.ID)

	if s.keepUnreadableSink(sink) {
		return
	}
	if sink.Config == nil {
		log.Info("removing deleted sink")
		s.removeSink(sink)
		return
	}

	existing, ok := s.sinks[sink.ID]
	if !ok {
		log.Info("adding new sink", "sink.kind", sink.Kind)
		s.addSink(sink)
		return
	}

	if !reflect.DeepEqual(existing.Config, sink.Config) {
		log.Info("updating config of existing sink")
		s.addSink(sink)
	}
}

// keepUnreadableSink is true for a sink whose config the controller cannot read. That is no
// deleted sink: the hosts keep what they have.
func (s *Scheduler) keepUnreadableSink(sink *ct.Sink) bool {
	if sink.Unreadable == "" {
		return false
	}
	_, known := s.sinks[sink.ID]
	s.logger.Error("the config of a log sink cannot be read, keeping the one from before", "sink.id", sink.ID, "known", known, "err", sink.Unreadable)
	return true
}

func (s *Scheduler) removeSink(sink *ct.Sink) {
	id := sink.ID
	delete(s.sinks, id)
	if s.sinksInFlight {
		// That sync still wants the sink, and can add it to a host again.
		s.sinksAgain = true
	}
	s.fanoutHost(func(h *Host, _ map[string]*ct.Sink) {
		if err := h.RemoveSink(id); err != nil {
			// just log the error, SyncSinks will try removing the sink again
			// if it still exists on the host
			s.logger.Error("error removing sink", "host.id", h.ID, "err", err)
		}
	})
}

func (s *Scheduler) addSink(sink *ct.Sink) {
	s.sinks[sink.ID] = sink
	s.fanoutHost(func(h *Host, desired map[string]*ct.Sink) {
		want, ok := desired[sink.ID]
		if !ok {
			return
		}
		if err := h.AddSink(want); err != nil {
			// just log the error, SyncSinks will try adding the sink again
			// if it doesn't exist on the host
			s.logger.Error("error adding sink", "host.id", h.ID, "sink.id", sink.ID, "err", err)
		}
	})
}

func (s *Scheduler) triggerRectify(key utils.FormationKey) {
	s.rectifyBatch[key] = struct{}{}
	select {
	case s.rectify <- struct{}{}:
	default:
	}
}

func (s *Scheduler) stopJobOfType(f *Formation, typ string, reason string) (err error) {
	log := s.logger.New("fn", "stopJobOfType", "app.id", f.App.ID, "release.id", f.Release.ID, "job.type", typ)
	log.Info(fmt.Sprintf("stopping %s job", typ), "reason", reason)

	defer func() {
		if err != nil {
			log.Error(fmt.Sprintf("error stopping %s job", typ), "err", err)
		}
	}()

	job, err := s.findJobToStop(f, typ)
	if err != nil {
		return err
	}
	return s.stopJobReason(job, reason)
}

func (s *Scheduler) stopJob(job *Job) error {
	return s.stopJobReason(job, "")
}

type hostJobStopper interface {
	StopJobWithReason(id, reason string) error
}

func stopHostJob(client utils.HostClient, id, reason string) error {
	if strings.TrimSpace(reason) != "" {
		if c, ok := client.(hostJobStopper); ok {
			return c.StopJobWithReason(id, reason)
		}
	}
	return client.StopJob(id)
}

func (s *Scheduler) stopJobReason(job *Job, reason string) error {
	log := s.logger.New("fn", "stopJob", "job.id", job.ID, "job.type", job.Type, "job.state", job.State)
	log.Info("stopping job")

	switch job.State {
	case JobStatePending:
		// If it's a pending job with a HostID, then it has been
		// placed in the cluster but we are yet to receive a
		// "starting" event, so we need to explicitly stop it.
		if job.HostID != "" {
			break
		}

		// If it's a pending job which hasn't been placed, we
		// are either in the process of starting it, or it is
		// scheduled to start in the future.
		//
		// Jobs being actively started can just be marked as
		// stopped, causing the StartJob goroutine to fail the
		// next time it tries to place the job.
		//
		// Scheduled jobs need the restart timer cancelling, but
		// also marked as stopped so that if the timer has already
		// fired, it won't actually be placed in the cluster.
		log.Info("stopping pending job", "job.id", job.ID)
		job.State = JobStateStopped
		s.persistJob(job)
		if job.restartTimer != nil {
			job.restartTimer.Stop()
		}
		return nil
	case JobStateBlocked:
		// A blocked job never reached a host, so there is nothing to
		// stop there.
		log.Info("stopping blocked job", "job.id", job.ID)
		job.State = JobStateStopped
		s.persistJob(job)
		return nil
	case JobStateStopped:
		// job already stopped, nothing to do
		return nil
	}

	host, ok := s.hosts[job.HostID]
	if !ok {
		return fmt.Errorf("unknown host: %q", job.HostID)
	}

	// set the state to JobStateStopping in case a StartJob goroutine is
	// still trying to start the job, in which case it will get an
	// ErrJobNotPending error on the next call to PlaceJob
	if job.State != JobStateStopping {
		job.State = JobStateStopping
		s.persistJob(job)
	}

	routerBackend := s.routerBackends[job.JobID]
	go func() {
		log := log.New("host.id", job.HostID)

		if routerBackend != nil {
			log.Info("signalling job to deregister from service discovery")
			if err := host.client.DiscoverdDeregisterJob(job.JobID); err == nil {
				log.Info("waiting for routers to stop sending requests")
				select {
				case <-routerBackend.Drained:
				case <-time.After(routerDrainTimeout):
					log.Warn("timed out waiting for routers to stop sending requests")
				}
			} else {
				log.Error("error signalling job to deregister from service discovery", "err", err)
			}
		}

		log.Info("requesting host to stop job")
		if err := stopHostJob(host.client, job.JobID, reason); err != nil {
			// when an error happens, we don't know if the job actually
			// stopped or not, but just log the error instead of retrying
			// and let the next SyncJobs routine determine if another
			// attempt at stopping the job is necessary
			log.Error("error requesting host to stop job", "err", err)
		}
	}()
	return nil
}

// findJobToStop finds a job from the given formation and type which should be
// stopped, choosing pending or blocked jobs if present, and the most recently
// started job otherwise. A job that came back with its host goes before the one
// that has taken its place and serves (EDGE-113).
func (s *Scheduler) findJobToStop(f *Formation, typ string) (*Job, error) {
	var found, back *Job
	for _, job := range s.jobs.WithFormationAndType(f, typ) {
		switch job.State {
		case JobStatePending, JobStateBlocked:
			return job, nil
		case JobStateStarting, JobStateRunning:
			// if the job is on a host which is shutting down,
			// return it (it is about to stop anyway, and this
			// avoids a race where modifying the omni counts to
			// remove a shut down host could cause a subsequent
			// rectify to stop a job on an active host before the
			// shutting down host's job has stopped)
			if host, ok := s.hosts[job.HostID]; ok && host.Shutdown {
				return job, nil
			}

			// return the most recent job (which is the first in
			// the slice we are iterating over) if none of the
			// above cases match, preferring starting jobs to
			// running ones
			if found == nil || found.State == JobStateRunning && job.State == JobStateStarting {
				found = job
			}
			if back == nil && job.State == JobStateRunning && s.cameBack(job) {
				back = job
			}
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no %s jobs running", typ)
	}
	if back != nil && s.tookThePlaceOf(found, back) {
		return back, nil
	}
	return found, nil
}

func jobConfig(job *Job, hostID string) *host.Job {
	j := utils.JobConfig(job.Formation.ExpandedFormation, job.Type, hostID, job.ID)
	if job.Reason != "" {
		j.Metadata["flynn-controller.reason"] = job.Reason
	}
	if job.Name != "" {
		j.Metadata[host.MetaControllerName] = job.Name
		if j.Config.Env == nil {
			j.Config.Env = map[string]string{}
		}
		j.Config.Env["FLYNN_JOB_NAME"] = job.Name
	}
	j.Config.Volumes = make([]host.VolumeBinding, len(job.Volumes))
	for i, vol := range job.Volumes {
		j.Config.Volumes[i] = host.VolumeBinding{
			Target:       vol.Path,
			VolumeID:     vol.ID,
			Writeable:    true,
			DeleteOnStop: vol.DeleteOnStop,
		}
	}
	return j
}

func (s *Scheduler) Pause() {
	s.logger.Info("pausing scheduler")
	s.pause <- struct{}{}
	s.logger.Info("scheduler paused")
}

func (s *Scheduler) Resume() {
	s.logger.Info("resuming scheduler")
	s.resume <- struct{}{}
	s.logger.Info("scheduler resumed")
}

func (s *Scheduler) Stop() error {
	log := s.logger.New("fn", "Stop")
	log.Info("stopping scheduler loop")
	s.stopOnce.Do(func() {
		close(s.stop)
	})
	return nil
}

func (s *Scheduler) RunningJobs() map[string]*Job {
	jobs := s.InternalState().Jobs
	runningJobs := make(map[string]*Job, len(jobs))
	for id, j := range jobs {
		if j.IsRunning() {
			runningJobs[id] = j
		}
	}
	return runningJobs
}

func (s *Scheduler) restartJob(job *Job) {
	restarts := job.Restarts
	// reset the restart count if it has been running for more than 5 minutes
	if !job.StartedAt.IsZero() && job.StartedAt.Before(time.Now().Add(-5*time.Minute)) {
		restarts = 0
	}
	// a planned restart (job exceeded the job restart interval) is not a
	// crash: it never counts toward the restart limit or crash loop backoff
	planned := job.plannedRestart
	if planned {
		restarts = 0
	}
	if !planned && s.restartLimitReached(job, restarts) {
		key := job.Formation.key()
		exhausted, ok := s.restartsExhausted[key]
		if !ok {
			exhausted = make(Processes)
			s.restartsExhausted[key] = exhausted
		}
		exhausted[job.Type]++
		s.logger.Warn("process reached the cluster restart limit, leaving it stopped", "fn", "restartJob", "app.id", job.AppID, "release.id", job.ReleaseID, "job.type", job.Type, "job.id", job.ID, "restarts", restarts, "max_restarts", s.maxRestarts)
		return
	}
	backoff := s.getBackoffDuration(restarts)

	// create a new job so its state is tracked separately from the job
	// it is replacing
	newJob := &Job{
		ID:        s.generateJobUUID(),
		Type:      job.Type,
		AppID:     job.AppID,
		ReleaseID: job.ReleaseID,
		Formation: job.Formation,
		RunAt:     typeconv.TimePtr(time.Now().Add(backoff)),
		StartedAt: time.Now(),
		State:     JobStatePending,
		Restarts:  restarts + 1,
		Args:      job.Args,
		Reason:    host.JobReasonRestart,
	}
	if planned {
		newJob.Restarts = 0
	}
	s.jobs.Add(newJob)

	// persist the job so that it appears as pending in the database
	s.persistJob(newJob)

	s.logger.Info("scheduling job restart", "fn", "restartJob", "old_job.id", job.ID, "new_job.id", newJob.ID, "attempts", newJob.Restarts, "delay", backoff)
	if newJob.Restarts == uint(ct.CrashLoopEventRestarts) {
		s.logger.Warn("process is in a crash loop", "fn", "restartJob", "app.id", job.AppID, "release.id", job.ReleaseID, "job.type", job.Type, "old_job.id", job.ID, "new_job.id", newJob.ID, "attempts", newJob.Restarts, "delay", backoff)
	}
	newJob.restartTimer = time.AfterFunc(backoff, func() { s.StartJob(newJob) })
}

const (
	// backoffImmediateRestarts is how many consecutive crashes restart with no
	// delay so rolling deploys and a first crash are not slowed down.
	backoffImmediateRestarts = 5
	backoffBase              = 10 * time.Second
	backoffMax               = 5 * time.Minute
)

func (s *Scheduler) getBackoffDuration(restarts uint) time.Duration {
	return backoffDuration(restarts, random.Math.Float64())
}

// backoffDuration returns how long to wait before restarting a crashed job.
// restarts below backoffImmediateRestarts are immediate. After that the wait
// doubles from backoffBase up to backoffMax. jitterUnit in [0, 1] applies
// equal jitter so concurrent crash loops do not restart in lockstep.
func backoffDuration(restarts uint, jitterUnit float64) time.Duration {
	if restarts < backoffImmediateRestarts {
		return 0
	}
	d := backoffBase
	for i := uint(0); i < restarts-backoffImmediateRestarts; i++ {
		next := d * 2
		if next > backoffMax || next < d {
			d = backoffMax
			break
		}
		d = next
	}
	if jitterUnit < 0 {
		jitterUnit = 0
	}
	if jitterUnit > 1 {
		jitterUnit = 1
	}
	return time.Duration(float64(d)/2 + float64(d)/2*jitterUnit)
}

func (s *Scheduler) startHTTPServer(port string) {
	log := s.logger.New("fn", "startHTTPServer")

	http.HandleFunc("/debug/state", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(s.InternalState())
	})

	status.AddHandler(status.HealthyHandler)
	addr := ":" + port
	log.Info("serving HTTP requests", "addr", addr)
	err := http.ListenAndServe(":"+port, nil)
	if err != nil {
		log.Error("error serving HTTP requests", "err", err)
		s.Stop()
	}
}

func (s *Scheduler) tickSyncJobs(d time.Duration) {
	s.logger.Info("starting sync jobs ticker", "duration", d)
	go func() {
		for range time.Tick(d) {
			s.triggerSyncJobs()
		}
	}()
}

func (s *Scheduler) tickSyncFormations(d time.Duration) {
	s.logger.Info("starting sync formations ticker", "duration", d)
	go func() {
		for range time.Tick(d) {
			s.triggerSyncFormations()
		}
	}()
}

func (s *Scheduler) tickSyncSinks(d time.Duration) {
	s.logger.Info("starting sync log sinks ticker", "duration", d)
	go func() {
		for range time.Tick(d) {
			s.triggerSyncSinks()
		}
	}()
}

func (s *Scheduler) tickSyncVolumes(d time.Duration) {
	s.logger.Info("starting sync volumes ticker", "duration", d)
	go func() {
		for range time.Tick(d) {
			s.triggerSyncVolumes()
		}
	}()
}

func (s *Scheduler) tickSyncHosts(d time.Duration) {
	s.logger.Info("starting sync hosts ticker", "duration", d)
	go func() {
		for range time.Tick(d) {
			s.triggerSyncHosts()
		}
	}()
}

func (s *Scheduler) rectifyAll() {
	for key := range s.formations {
		s.triggerRectify(key)
	}
}

func (s *Scheduler) triggerSyncJobs() {
	select {
	case s.syncJobs <- struct{}{}:
	default:
	}
}

func (s *Scheduler) triggerSyncFormations() {
	select {
	case s.syncFormations <- struct{}{}:
	default:
	}
}

func (s *Scheduler) triggerSyncSinks() {
	select {
	case s.syncSinks <- struct{}{}:
	default:
	}
}

func (s *Scheduler) triggerSyncVolumes() {
	select {
	case s.syncVolumes <- struct{}{}:
	default:
	}
}

func (s *Scheduler) triggerSyncHosts() {
	select {
	case s.syncHosts <- struct{}{}:
	default:
	}
}

func (s *Scheduler) triggerHostChecks() {
	select {
	case s.hostChecks <- struct{}{}:
	default:
	}
}
