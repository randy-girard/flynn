package tenantbackup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// Logger is the part of log15.Logger the scheduler uses.
type Logger interface {
	Error(msg string, ctx ...interface{})
	Warn(msg string, ctx ...interface{})
}

// Scheduler runs the daily tenant backups of one plugin. Every API process
// registers in the discoverd service Service; only its leader runs passes,
// once on becoming leader and then every Tick. A pass admits the due
// resources (at most HostCap per host, with backoff after a failure) and
// runs each in its own goroutine. It also deletes the backups that deleted
// resources of Provider still have. FLYNN_BACKUP_SCHEDULE=off disables it.
type Scheduler struct {
	// Service is the discoverd lease name, such as "kafka-backup".
	Service string
	// Resources lists the plugin's controller resources.
	Resources func() ([]*ct.Resource, error)
	// Host maps a resource to the host its dump runs on. ok false means it
	// is not a backup source (a follower, the shared appliance).
	Host func(*ct.Resource) (host string, ok bool)
	// Run takes one backup of a resource id.
	Run func(resourceID string) (Result, error)
	// Statuses is the catalog keyed by resource id. Nil reads it from the
	// controller (NewHTTPStatus().StatusMap).
	Statuses func() (map[string]Status, error)
	// Provider is the plugin's controller provider name, such as "kafka".
	// Empty leaves the backups of deleted resources alone.
	Provider string
	// Catalog and Blobs are the stores those backups are deleted from. Nil
	// is NewHTTPStatus() and NewHTTPBlobs().
	Catalog StatusStore
	Blobs   BlobStore
	// Discoverd is the client for the lease. Nil is discoverd.NewClient()
	// with DISCOVERD_AUTH_KEY.
	Discoverd func() *discoverd.Client
	// Addr is the address registered for the lease. Empty is ":$PORT"
	// (":3000" when PORT is unset).
	Addr string
	Log  Logger

	leader   atomic.Bool
	isLeader func() bool
	inflight sync.Map

	sweeping atomic.Bool
	// sweepRetry is when a resource whose delete failed is tried again.
	// Only the running sweep uses it.
	sweepRetry map[string]time.Time
}

// Start runs the lease loop in the background unless
// FLYNN_BACKUP_SCHEDULE=off.
func (s *Scheduler) Start() {
	if s == nil || os.Getenv("FLYNN_BACKUP_SCHEDULE") == "off" {
		return
	}
	go s.leaseLoop()
}

// Leader reports whether this process holds the lease.
func (s *Scheduler) Leader() bool {
	if s == nil {
		return false
	}
	if s.isLeader != nil {
		return s.isLeader()
	}
	return s.leader.Load()
}

// SetLeader replaces the lease check. Tests use it instead of discoverd.
func (s *Scheduler) SetLeader(f func() bool) { s.isLeader = f }

func (s *Scheduler) errorf(msg string, ctx ...interface{}) {
	if s.Log != nil {
		s.Log.Error(msg, ctx...)
	}
}

func (s *Scheduler) discoverd() *discoverd.Client {
	if s.Discoverd != nil {
		return s.Discoverd()
	}
	c := discoverd.NewClient()
	if k := strings.TrimSpace(os.Getenv("DISCOVERD_AUTH_KEY")); k != "" {
		c.Key = k
	}
	return c
}

func (s *Scheduler) addr() string {
	if s.Addr != "" {
		return s.Addr
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	return ":" + port
}

func (s *Scheduler) leaseLoop() {
	addr := s.addr()
	for {
		dc := s.discoverd()
		hb, err := dc.AddServiceAndRegister(s.Service, addr)
		if err != nil {
			s.errorf("tenant backup lease", "service", s.Service, "err", err)
			time.Sleep(time.Second)
			continue
		}
		self := hb.Addr()
		leaders := make(chan *discoverd.Instance)
		stream, err := dc.Service(s.Service).Leaders(leaders)
		if err != nil {
			s.errorf("tenant backup lease leaders", "service", s.Service, "err", err)
			_ = hb.Close()
			time.Sleep(time.Second)
			continue
		}
		ticker := time.NewTicker(Tick)
		for stopped := false; !stopped; {
			select {
			case inst, ok := <-leaders:
				if !ok {
					s.leader.Store(false)
					stopped = true
					break
				}
				if inst == nil {
					continue
				}
				isLeader := inst.Addr == self
				s.leader.Store(isLeader)
				if isLeader {
					go s.Pass(time.Now().UTC())
				}
			case now := <-ticker.C:
				if s.Leader() {
					s.Pass(now.UTC())
				}
			}
		}
		ticker.Stop()
		_ = hb.Close()
		if stream != nil {
			_ = stream.Close()
		}
		time.Sleep(time.Second)
	}
}

// Pass runs one scheduling pass when this process is the leader. A list
// error is logged, not swallowed: a pass that silently does nothing looks
// exactly like a healthy one.
func (s *Scheduler) Pass(now time.Time) {
	if s == nil || !s.Leader() || s.Resources == nil || s.Run == nil {
		return
	}
	resources, err := s.Resources()
	if err != nil {
		s.errorf("list resources for tenant backup", "service", s.Service, "err", err)
		return
	}
	statuses := s.Statuses
	if statuses == nil {
		statuses = NewHTTPStatus().StatusMap
	}
	list, err := statuses()
	if err != nil {
		s.errorf("list tenant backup status", "service", s.Service, "err", err)
		return
	}
	running := map[string]bool{}
	s.inflight.Range(func(key, _ any) bool {
		if id, ok := key.(string); ok {
			running[id] = true
		}
		return true
	})
	s.sweep(now, resources, list, running)
	for _, id := range Plan(now, resources, list, running, s.Host) {
		if _, loaded := s.inflight.LoadOrStore(id, true); loaded {
			continue
		}
		go func(resourceID string) {
			defer s.inflight.Delete(resourceID)
			res, err := s.Run(resourceID)
			if err != nil {
				s.errorf("scheduled tenant backup", "err", err, "resource", resourceID)
			}
			if len(res.Skipped) > 0 && s.Log != nil {
				s.Log.Warn("scheduled tenant backup skipped databases", "skipped", res.Skipped, "resource", resourceID)
			}
		}(id)
	}
}

// Plan returns the resource ids a pass starts now: due (with backoff after
// a failure), not already running (in this process or by a fresh catalog
// heartbeat) or being restored, and at most HostCap per host. host false skips a resource.
func Plan(now time.Time, resources []*ct.Resource, statuses map[string]Status, running map[string]bool, host func(*ct.Resource) (string, bool)) []string {
	var cands []Candidate
	for _, res := range resources {
		if res == nil || res.ID == "" {
			continue
		}
		h := ""
		if host != nil {
			var ok bool
			if h, ok = host(res); !ok {
				continue
			}
		}
		st := statuses[res.ID]
		cands = append(cands, Candidate{
			ResourceID: res.ID,
			HostID:     h,
			Due:        DueFor(st, now, res.ID, ResourceCreated(res)),
			Running:    running[res.ID] || RunningFresh(st, now) || RestoringFresh(st, now),
		})
	}
	return Admit(cands, HostCap)
}

// ResourceCreated is the resource's creation time, zero when unknown.
func ResourceCreated(res *ct.Resource) time.Time {
	if res == nil || res.CreatedAt == nil {
		return time.Time{}
	}
	return *res.CreatedAt
}

// DeleteResourceBackups runs DeleteForDeprovision for the resource whose ExternalID
// (or ID) is ref: the id a provider's DELETE receives. A ref no resource
// has is not an error (nothing was ever backed up under it).
func DeleteResourceBackups(ctx context.Context, resources []*ct.Resource, ref string, in Input) error {
	return DeleteNamedResourceBackups(ctx, resources, ref, "", "", in)
}

// ErrSharedName is a delete by the name of an instance that several resources
// name, as after a switchover. It does not say whose backups go, so all stay.
var ErrSharedName = errors.New("tenant backups kept: several resources name this instance")

// DeleteNamedResourceBackups is DeleteResourceBackups for a provider that also
// takes the name of an instance: without a resource that has the id ref, it is
// the only one whose env nameEnv is app.
func DeleteNamedResourceBackups(ctx context.Context, resources []*ct.Resource, ref, nameEnv, app string, in Input) error {
	ref, app = strings.TrimSpace(ref), strings.TrimSpace(app)
	var found *ct.Resource
	named := 0
	for _, res := range resources {
		if res == nil {
			continue
		}
		if ref != "" && (res.ExternalID == ref || res.ID == ref) {
			found, named = res, 1
			break
		}
		if app != "" && strings.TrimSpace(res.Env[nameEnv]) == app {
			found = res
			named++
		}
	}
	switch named {
	case 0:
		return nil
	case 1:
		in.Target = Target{ResourceID: found.ID, OwnerAccount: found.OwnerAccount}
		return DeleteForDeprovision(ctx, in)
	}
	return ErrSharedName
}

// Served is what an instance's release says about its place in a failover.
type Served struct {
	App    string // the instance's own app
	Name   string // the service name it serves: App, or one it took over
	Role   string
	Leader string // of a follower or a retired primary: an app or a ref read takes
}

// ServingInstance is the primary that serves the instance name a resource
// has, which is the one to back up and restore. That is the resource's own
// instance, or, after a failover that kept the service name, the promoted one:
// the resource still names the old primary, and a platform replica has no
// resource. For any other follower or retired primary it is ErrFollower.
func ServingInstance[T any](name string, read func(ref string) (T, error), served func(T) Served) (T, error) {
	var none T
	seen := map[string]bool{}
	for next := strings.TrimSpace(name); next != "" && !seen[next]; {
		seen[next] = true
		inst, err := read(next)
		if err != nil {
			return none, err
		}
		at := served(inst)
		if PrimaryRole(at.Role) {
			if at.App == name || at.Name == name {
				return inst, nil
			}
			break
		}
		next = strings.TrimSpace(at.Leader)
	}
	return none, ErrFollower
}

// ErrStillDeleting is a deprovision whose backups are still being deleted.
var ErrStillDeleting = errors.New("the resource's tenant backups are still being deleted in the background")

// deprovisionWait is how long a provider's DELETE waits for the backups to
// be deleted. The controller waits 10 seconds for its answer.
const deprovisionWait = 5 * time.Second

// DeleteForDeprovision is DeleteAll for a provider's DELETE. After
// deprovisionWait it returns ErrStillDeleting and goes on in the background,
// also when ctx ends. What it cannot delete, a later pass of the Scheduler
// does. A backup from after the call stays: if the deprovision fails, the
// resource is still backed up.
func DeleteForDeprovision(ctx context.Context, in Input) error {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan error, 1)
	last := Timestamp(in.now())
	go func() { done <- deleteUpTo(context.WithoutCancel(ctx), in, last) }()
	t := time.NewTimer(deprovisionWait)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return ErrStillDeleting
	}
}

// anyName is the policy for deleting: a stored name was checked when it was
// stored, and ObjectKey refuses one that is a path.
var anyName = PolicyFuncs{Valid: func(string) error { return nil }}

// sweep deletes, in the background and one after another, the backups of
// deleted resources of s.Provider and then their status rows. A resource
// with a backup or restore in progress waits for a later pass, one whose
// delete failed for sweepRetryAfter.
func (s *Scheduler) sweep(now time.Time, live []*ct.Resource, statuses map[string]Status, running map[string]bool) {
	if s.Provider == "" {
		return
	}
	isLive := map[string]bool{}
	for _, res := range live {
		if res != nil {
			isLive[res.ID] = true
		}
	}
	var gone []Status
	for id, st := range statuses {
		if id == "" || st.Provider != s.Provider || st.ResourceDeletedAt.IsZero() || isLive[id] || running[id] || RunningFresh(st, now) || RestoringFresh(st, now) {
			continue
		}
		st.ResourceID = id
		gone = append(gone, st)
	}
	if len(gone) == 0 || !s.sweeping.CompareAndSwap(false, true) {
		return
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i].ResourceID < gone[j].ResourceID })
	go func() {
		defer s.sweeping.Store(false)
		in := Input{Policy: anyName, Status: s.Catalog, Blobs: s.Blobs}
		if in.Status == nil {
			in.Status = NewHTTPStatus()
		}
		if in.Blobs == nil {
			in.Blobs = NewHTTPBlobs()
		}
		retry := map[string]time.Time{}
		for _, st := range gone {
			if at := s.sweepRetry[st.ResourceID]; now.Before(at) {
				retry[st.ResourceID] = at
				continue
			}
			in.Target = Target{ResourceID: st.ResourceID, OwnerAccount: st.OwnerAccount}
			err := DeleteAll(context.Background(), in)
			if err == nil {
				err = in.Status.Forget(st.ResourceID)
			}
			if err != nil {
				retry[st.ResourceID] = now.Add(sweepRetryAfter)
				s.errorf("delete the tenant backups of a deleted resource", "service", s.Service, "err", err, "resource", st.ResourceID)
			}
		}
		s.sweepRetry = retry
	}()
}

// sweepRetryAfter is the wait after a failed delete.
const sweepRetryAfter = time.Hour

// Sweeping reports whether leftovers are being deleted.
func (s *Scheduler) Sweeping() bool { return s.sweeping.Load() }

// NoInstance is the error of a resource that has no instance of its own.
type NoInstance string

func (e NoInstance) Error() string { return string(e) }

// Siblings are the IDs of the other resources in list whose instance, as app
// tells it, is the one of target. Only a resource that surely has none, or is
// a follower, is left out. When app cannot tell, the answer is an error: a
// backup of that resource could start during the restore.
func Siblings(list []*ct.Resource, target Target, app func(*ct.Resource) (string, error)) ([]string, error) {
	var ids []string
	for _, res := range list {
		if res == nil || res.ID == target.ResourceID {
			continue
		}
		name, err := app(res)
		if none := NoInstance(""); errors.As(err, &none) || errors.Is(err, ErrFollower) || errors.Is(err, ct.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot tell whether the resource %s has the same instance, try again: %w", res.ID, err)
		}
		if name == target.App {
			ids = append(ids, res.ID)
		}
	}
	return ids, nil
}
