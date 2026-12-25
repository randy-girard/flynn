package tenantbackup

import (
	"context"
	"os"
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
// runs each in its own goroutine. FLYNN_BACKUP_SCHEDULE=off disables it.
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

// DeleteResourceBackups runs DeleteAll for the resource whose ExternalID
// (or ID) is ref: the id a provider's DELETE receives. A ref no resource
// has is not an error (nothing was ever backed up under it).
func DeleteResourceBackups(ctx context.Context, resources []*ct.Resource, ref string, in Input) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	for _, res := range resources {
		if res == nil || (res.ExternalID != ref && res.ID != ref) {
			continue
		}
		in.Target = Target{ResourceID: res.ID, OwnerAccount: res.OwnerAccount}
		return DeleteAll(ctx, in)
	}
	return nil
}
