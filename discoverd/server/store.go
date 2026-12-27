package server

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/hashicorp/raft-boltdb"
	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/discoverd/client"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/stream"
)

const (
	// DefaultInstanceTTL is the length of time after a heartbeat from an instance before it expires.
	DefaultInstanceTTL = 10 * time.Second

	// DefaultExpiryCheckInterval is the default interval between checks for expired instances.
	DefaultExpiryCheckInterval = 1 * time.Second
)

var logger = log15.New("component", "discoverd")

// DefaultServiceConfig is the default configuration for a service when one is not specified.
var DefaultServiceConfig = &discoverd.ServiceConfig{
	LeaderType: discoverd.LeaderTypeOldest,
}

var (
	ErrUnsetService = errors.New("discoverd: service name must not be empty")

	ErrInvalidService = errors.New("discoverd: service must be lowercase alphanumeric plus dash")

	ErrSendBlocked = errors.New("discoverd: channel send failed due to blocked receiver")

	ErrListenerRequired = errors.New("discoverd: listener required")

	ErrAdvertiseRequired = errors.New("discoverd: advertised address required")

	// ErrNotLeader is returned when performing an operation on the store when
	// it is not the current cluster leader.
	ErrNotLeader = errors.New("discoverd: not leader")

	// ErrUnsettled is returned when the leader changed, or stopped, during a
	// write: it can still be applied later. Clients send it again.
	ErrUnsettled error = hh.JSONError{
		Code:    hh.ServiceUnavailableErrorCode,
		Message: "discoverd: the leader changed during the write",
		Retry:   true,
	}

	// ErrNoKnownLeader is returned when there is not a current know cluster leader.
	ErrNoKnownLeader = errors.New("discoverd: no known leader")

	// ErrLeaderWait is returned when trying to expire instances when the store
	// hasn't been leader for long enough.
	ErrLeaderWait = errors.New("discoverd: new leader, waiting for 2x TTL")

	ErrShutdown = errors.New("discoverd: shutting down")

	// ErrCatchingUp is returned to subscribers while a restarted store is
	// still re-applying raft log entries it had before the restart.
	ErrCatchingUp = errors.New("discoverd: store is catching up, retry")
)

// DefaultCatchUpTimeout bounds how long subscriptions are refused after Open
// if the store never re-applies its pre-restart log (e.g. the new leader
// truncated an uncommitted tail).
const DefaultCatchUpTimeout = 30 * time.Second

// Store represents a storage backend using the raft protocol.
type Store struct {
	mu          sync.RWMutex
	path        string // root store path
	logger      *log.Logger
	raft        *raft.Raft
	transport   *raft.NetworkTransport
	peerStore   raft.PeerStore
	stableStore *raftboltdb.BoltStore

	data        *raftData
	subscribers map[string]*list.List
	// netIdx indexes the netpolicy services of data by address for DNS
	// (CORE-41). It changes with data, under mu.
	netIdx *netIndex

	leaderCh   chan bool // channel for notifying when leadership changes
	leaderTime time.Time // time when leadership was established
	// heartbeats is the leader-local clock. It is not replicated.
	heartbeats    *heartbeatClock
	needFullSweep bool
	sweepGen      uint64

	// Entries up to replayIndex were in the local log before Open and are
	// re-applied without broadcasting; subscriptions are refused until
	// appliedIndex reaches replayIndex.
	openedAt     time.Time
	replayIndex  uint64
	appliedIndex uint64
	caughtUp     bool
	replaying    bool

	// Goroutine management
	wg      sync.WaitGroup
	closing chan struct{}

	// The underlying network listener.
	Listener net.Listener

	// The address the raft server uses to represent itself in the peer list.
	Advertise net.Addr

	// Raft settings.
	HeartbeatTimeout   time.Duration
	ElectionTimeout    time.Duration
	LeaderLeaseTimeout time.Duration
	CommitTimeout      time.Duration
	EnableSingleNode   bool

	// The writer where logs are written to.
	LogOutput io.Writer

	// The duration without a heartbeat before an instance is expired.
	InstanceTTL time.Duration

	// The interval between checks for instance expiry on the leader.
	ExpiryCheckInterval time.Duration

	// The maximum time after Open that subscriptions are refused while the
	// store re-applies its pre-restart log.
	CatchUpTimeout time.Duration

	// Returns the current time.
	// This defaults to time.Now and can be changed for mocking.
	Now func() time.Time
}

// NewStore returns an instance of Store.
func NewStore(path string) *Store {
	return &Store{
		path:        path,
		data:        newRaftData(),
		subscribers: make(map[string]*list.List),
		netIdx:      newNetIndex(),

		leaderCh:   make(chan bool),
		heartbeats: newHeartbeatClock(),

		closing: make(chan struct{}),

		HeartbeatTimeout:   1000 * time.Millisecond,
		ElectionTimeout:    1000 * time.Millisecond,
		LeaderLeaseTimeout: 500 * time.Millisecond,
		CommitTimeout:      50 * time.Millisecond,

		InstanceTTL:         DefaultInstanceTTL,
		ExpiryCheckInterval: DefaultExpiryCheckInterval,
		CatchUpTimeout:      DefaultCatchUpTimeout,

		LogOutput: os.Stderr,
		Now:       time.Now,
	}
}

// Path returns the path that the store was initialized with.
func (s *Store) Path() string { return s.path }

// Open starts the raft consensus and opens the store.
func (s *Store) Open() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Set up logging.
	s.logger = log.New(s.LogOutput, "[discoverd] ", log.LstdFlags)

	// Require listener & advertise address.
	if s.Listener == nil {
		return ErrListenerRequired
	} else if s.Advertise == nil {
		return ErrAdvertiseRequired
	}

	// Create root directory.
	if err := os.MkdirAll(s.path, 0777); err != nil {
		return err
	}

	// Create raft configuration.
	config := raft.DefaultConfig()
	config.HeartbeatTimeout = s.HeartbeatTimeout
	config.ElectionTimeout = s.ElectionTimeout
	config.LeaderLeaseTimeout = s.LeaderLeaseTimeout
	config.CommitTimeout = s.CommitTimeout
	config.LogOutput = s.LogOutput
	config.EnableSingleNode = s.EnableSingleNode
	config.ShutdownOnRemove = false
	// Hashicorp raft turns EnableSingleNode off after the first election
	// (DisableBootstrapAfterElect defaults true). A singleton then has no
	// other peers, so a later step-down aborts elections forever and the
	// store reports "no known leader" until the process is recycled.
	if s.EnableSingleNode {
		config.DisableBootstrapAfterElect = false
	}

	// Create multiplexing transport layer.
	raftLayer := newRaftLayer(s.Listener, s.Advertise)

	// Begin listening to TCP port.
	s.transport = raft.NewNetworkTransport(raftLayer, 3, 10*time.Second, os.Stderr)

	// Setup storage layers.
	s.peerStore = raft.NewJSONPeers(s.path, s.transport)
	stableStore, err := raftboltdb.NewBoltStore(filepath.Join(s.path, "raft.db"))
	if err != nil {
		return fmt.Errorf("stable store: %s", err)
	}
	s.stableStore = stableStore

	// Wrap the store in a LogCache to improve performance
	cacheStore, err := raft.NewLogCache(512, stableStore)
	if err != nil {
		stableStore.Close()
		return fmt.Errorf("log cache: %s", err)
	}

	// Create the snapshot store.
	ss, err := raft.NewFileSnapshotStore(s.path, 2, os.Stderr)
	if err != nil {
		return fmt.Errorf("snapshot store: %s", err)
	}

	replayIndex, err := cacheStore.LastIndex()
	if err != nil {
		stableStore.Close()
		return fmt.Errorf("last log index: %s", err)
	}
	s.replayIndex = replayIndex
	s.caughtUp = false

	// Create raft log.
	//
	// The mutex must be unlocked as initializing the raft store may
	// call back into methods which acquire the lock (e.g. Restore)
	s.mu.Unlock()
	r, err := raft.NewRaft(config, s, cacheStore, stableStore, ss, s.peerStore, s.transport)
	s.mu.Lock()
	if err != nil {
		return fmt.Errorf("raft: %s", err)
	}

	// make sure the store was not closed whilst the mutex was unlocked
	select {
	case <-s.closing:
		return ErrShutdown
	default:
	}

	s.raft = r
	s.openedAt = s.Now()
	if idx := r.AppliedIndex(); idx > s.appliedIndex {
		s.appliedIndex = idx
	}

	// Start goroutine to monitor leadership changes.
	s.wg.Add(1)
	go s.monitorLeaderCh()

	// Start goroutine to check for instance expiry.
	s.wg.Add(1)
	go s.expirer()

	return nil
}

func (s *Store) TriggerSnapshot() error {
	return s.raft.Snapshot().Error()
}

// LastIndex returns the highest index applied to this store. Raft answers an
// apply future from its FSM goroutine before it records the applied index, so
// raft.AppliedIndex alone can lag a write that already returned. The FSM's own
// index covers that gap; raft's covers a snapshot install.
func (s *Store) LastIndex() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.raft == nil {
		return 0
	}
	idx := s.raft.AppliedIndex()
	if s.appliedIndex > idx {
		idx = s.appliedIndex
	}
	return idx
}

// Close shuts down the transport and store.
func (s *Store) Close() (lastIdx uint64, err error) {
	// Notify goroutines of closing and wait until they finish.
	close(s.closing)
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, l := range s.subscribers {
		for el := l.Front(); el != nil; el = el.Next() {
			go el.Value.(*subscription).Close()
		}
	}
	if s.raft != nil {
		s.raft.Shutdown().Error()
		lastIdx = s.raft.LastIndex()
		s.raft = nil
	}
	if s.transport != nil {
		s.transport.Close()
		s.transport = nil
	}
	if s.stableStore != nil {
		s.stableStore.Close()
		s.stableStore = nil
	}

	return lastIdx, nil
}

// Leader returns the host of the current leader. Returns empty string if there is no leader.
// Panic if called before store is opened.
func (s *Store) Leader() string {
	if s.raft == nil {
		return ""
	}
	return s.raft.Leader()
}

// monitors the raft leader channel, updates the leader time, and resends to a local channel.
func (s *Store) monitorLeaderCh() {
	defer s.wg.Done()

	incoming := s.raft.LeaderCh()
	for {
		select {
		case <-s.closing:
			return
		case isLeader, ok := <-incoming:
			// A new leader starts from an empty clock and must not expire
			// until 2×TTL has elapsed. Missing stamps are zero, so an
			// earlier scan would drop every instance.
			s.mu.Lock()
			s.sweepGen++
			if isLeader {
				s.leaderTime = s.Now()
				s.needFullSweep = true
			} else {
				s.leaderTime = time.Time{}
				s.needFullSweep = false
			}
			s.mu.Unlock()
			s.heartbeats.clear()

			// If the incoming channel closed then close our leader channel.
			if !ok {
				close(s.leaderCh)
				return
			}

			// Resend value to store's leader channel.
			select {
			case s.leaderCh <- isLeader:
			default:
			}
		}
	}
}

// LeaderCh returns a channel that signals leadership change.
// Panic if called before store is opened.
func (s *Store) LeaderCh() <-chan bool {
	if s.raft == nil {
		ch := make(chan bool, 1)
		ch <- true
		return ch
	}
	return s.leaderCh
}

// IsLeader returns true if the store is currently the leader.
func (s *Store) IsLeader() bool { return s.raft.Leader() == s.Advertise.String() }

// AddPeer adds a peer to the raft cluster. Panic if store is not open yet.
func (s *Store) AddPeer(peer string) error {
	err := s.raft.AddPeer(peer).Error()
	if err == raft.ErrNotLeader {
		err = ErrNotLeader
	} else if err == raft.ErrKnownPeer {
		return nil
	}
	return err
}

// RemovePeer removes a peer from the raft cluster. Panic if store is not open yet.
func (s *Store) RemovePeer(peer string) error {
	err := s.raft.RemovePeer(peer).Error()
	if err == raft.ErrNotLeader {
		err = ErrNotLeader
	} else if err == raft.ErrUnknownPeer {
		return nil
	}
	return err
}

// GetPeers returns a list of peers in the raft cluster.
func (s *Store) GetPeers() ([]string, error) {
	return s.peerStore.Peers()
}

// SetPeers sets a list of peers in the raft cluster. Panic if store is not open yet.
func (s *Store) SetPeers(peers []string) error {
	err := s.raft.SetPeers(peers).Error()
	// Open() elects a single node before the caller can SetPeers; the
	// bootstrap LogAddPeer already recorded ourselves as the peer set.
	if err == raft.ErrLeader {
		return nil
	}
	return err
}

// ServiceNames returns a sorted list of existing service names.
func (s *Store) ServiceNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var a []string
	for name := range s.data.Services {
		a = append(a, name)
	}
	sort.Strings(a)

	return a
}

// AddService creates a service with a configuration.
// Returns an error if the service already exists.
func (s *Store) AddService(service string, config *discoverd.ServiceConfig) error {
	if config == nil {
		config = DefaultServiceConfig
	}

	// Serialize command.
	cmd, err := json.Marshal(&addServiceCommand{
		Service: service,
		Config:  config,
	})
	if err != nil {
		return err
	}

	if _, err := s.raftApply(addServiceCommandType, cmd); err != nil {
		return err
	}
	return err
}

func (s *Store) applyAddServiceCommand(cmd []byte) error {
	var c addServiceCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// Verify that the service doesn't already exist.
	if s.data.Services[c.Service] != nil {
		return ServiceExistsError(c.Service)
	}

	// A service of the same name that was removed may have left instances
	// or a leader behind (an older leader sends no purge). The new service
	// must not inherit them (CORE-43).
	_, hasInstances := s.data.Instances[c.Service]
	_, hasLeader := s.data.Leaders[c.Service]
	if hasInstances || hasLeader {
		s.dropServiceState(c.Service)
	}

	// Create new named service with configuration.
	s.data.Services[c.Service] = c.Config

	return nil
}

// Config returns the configuration for service.
func (s *Store) Config(service string) *discoverd.ServiceConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.Services[service]
}

// RemoveService deletes the service from the store, then purges its
// instances and leader.
//
// The remove entry keeps its original meaning, so a peer still on an older
// binary applies it as before. The purge is a separate entry type that such
// a peer rejects as unknown and skips. If the purge entry is lost (leadership
// moved between the two), the next leader's first full expiry sweep purges
// the leftovers (CORE-43).
func (s *Store) RemoveService(service string) error {
	// Serialize command.
	cmd, err := json.Marshal(&removeServiceCommand{Service: service})
	if err != nil {
		return err
	}

	if _, err := s.raftApply(removeServiceCommandType, cmd); err != nil {
		return err
	}
	if err := s.purgeServices([]string{service}); err != nil {
		logger.Warn("purge after service remove failed, the next leader sweep retries",
			"fn", "RemoveService", "service", service, "err", err)
	}
	return nil
}

func (s *Store) purgeServices(services []string) error {
	cmd, err := json.Marshal(&purgeServicesCommand{Services: services})
	if err != nil {
		return err
	}
	_, err = s.raftApply(purgeServicesCommandType, cmd)
	return err
}

// applyPurgeServicesCommand drops the instances and leader of each listed
// service that no longer exists. A service that was added again since is
// left alone. The remove entry already broadcast a down event per instance.
func (s *Store) applyPurgeServicesCommand(cmd []byte) error {
	var c purgeServicesCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}
	for _, service := range c.Services {
		if s.data.Services[service] != nil {
			continue
		}
		hadLeader := s.data.Leaders[service] != ""
		s.dropServiceState(service)
		if hadLeader {
			s.broadcast(&discoverd.Event{Service: service, Kind: discoverd.EventKindLeader})
		}
	}
	return nil
}

// dropServiceState removes the instances, leader, address index entries and
// heartbeat stamps of service. Requires s.mu.
func (s *Store) dropServiceState(service string) {
	delete(s.data.Instances, service)
	delete(s.data.Leaders, service)
	s.netIdx.clear(service)
	s.heartbeats.removeService(service)
}

// orphanedServicesLocked lists services that have instances or a leader but
// no config. Requires s.mu.
func (s *Store) orphanedServicesLocked() []string {
	seen := make(map[string]struct{})
	var a []string
	add := func(service string) {
		if _, ok := seen[service]; ok || s.data.Services[service] != nil {
			return
		}
		seen[service] = struct{}{}
		a = append(a, service)
	}
	for service := range s.data.Instances {
		add(service)
	}
	for service := range s.data.Leaders {
		add(service)
	}
	sort.Strings(a)
	return a
}

func (s *Store) applyRemoveServiceCommand(cmd []byte) error {
	var c removeServiceCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// Verify that the service exists.
	if s.data.Services[c.Service] == nil {
		return NotFoundError{Service: c.Service}
	}

	// Remove the service.
	delete(s.data.Services, c.Service)

	// Delete service meta
	delete(s.data.Metas, c.Service)
	delete(s.data.MetaWrites, c.Service)

	// Broadcast EventKindDown for all instances on the service.
	// Instance records stay until the purge entry that RemoveService
	// appends next (CORE-43). Deleting them here would make a mixed-version
	// cluster apply this command differently.
	for _, inst := range s.data.ServiceInstances(c.Service) {
		s.broadcast(&discoverd.Event{
			Service:  c.Service,
			Kind:     discoverd.EventKindDown,
			Instance: inst,
		})
	}

	return nil
}

// Instances returns a list of instances for service.
func (s *Store) Instances(service string) ([]*discoverd.Instance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.instances(service), nil
}

func (s *Store) instances(service string) []*discoverd.Instance {
	var a []*discoverd.Instance
	for _, inst := range s.data.Instances[service] {
		a = append(a, inst.Copy())
	}
	sort.Sort(instanceSlice(a))
	return a
}

func (s *Store) AddInstance(service string, inst *discoverd.Instance) error {
	// Heartbeats are leader-local, so this is checked here. raftApply checks
	// again for the path that changes Addr, Proto, or Meta.
	if !s.IsLeader() {
		return ErrNotLeader
	}

	s.mu.RLock()
	var unchanged bool
	if m := s.data.Instances[service]; m != nil {
		if prev := m[inst.ID]; prev != nil && inst.Equal(prev) {
			unchanged = true
		}
	}

	// A removed service takes no heartbeats, so the client sees it is gone
	// and its instances are not kept alive (CORE-43).
	if s.data.Services[service] == nil {
		s.mu.RUnlock()
		return NotFoundError{Service: service}
	}
	s.mu.RUnlock()

	// Equal ignores Index. An unchanged heartbeat stamps the leader clock
	// and returns before raftApply.
	if unchanged {
		s.heartbeats.stamp(instanceKey{service, inst.ID}, s.Now())
		return nil
	}

	// Serialize command.
	cmd, err := json.Marshal(&addInstanceCommand{
		Service:  service,
		Instance: inst,
	})
	if err != nil {
		return err
	}

	if _, err := s.raftApply(addInstanceCommandType, cmd); err != nil {
		return err
	}
	return nil
}

// HeartbeatBatch stamps instances the leader already has. Missing ids are
// returned and not created. Addr, Proto, and Meta are not applied here.
func (s *Store) HeartbeatBatch(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
	if !s.IsLeader() {
		return discoverd.HeartbeatBatchResult{}, ErrNotLeader
	}
	if len(stamps) > discoverd.MaxHeartbeatBatch {
		return discoverd.HeartbeatBatchResult{}, hh.JSONError{
			Code:    hh.ValidationErrorCode,
			Message: fmt.Sprintf("at most %d heartbeats per request", discoverd.MaxHeartbeatBatch),
		}
	}

	now := s.Now()
	var missing []discoverd.HeartbeatStamp
	var live []instanceKey
	seen := make(map[instanceKey]struct{}, len(stamps))

	s.mu.RLock()
	for _, st := range stamps {
		k := instanceKey{st.Service, st.ID}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		m := s.data.Instances[st.Service]
		if s.data.Services[st.Service] == nil || m == nil || m[st.ID] == nil {
			missing = append(missing, discoverd.HeartbeatStamp{Service: st.Service, ID: st.ID})
			continue
		}
		live = append(live, k)
	}
	s.mu.RUnlock()

	s.heartbeats.stampAll(live, now)
	return discoverd.HeartbeatBatchResult{Missing: missing}, nil
}

func (s *Store) applyAddInstanceCommand(cmd []byte, index uint64) error {
	var c addInstanceCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// Verify that the service exists.
	if s.data.Services[c.Service] == nil {
		return NotFoundError{Service: c.Service}
	}

	// Save the instance data.
	if s.data.Instances[c.Service] == nil {
		s.data.Instances[c.Service] = make(map[string]*discoverd.Instance)
	}

	// Check if the instance already exists.
	// If it does then copy the original index.
	// Otherwise set the index to the current log entry's index.
	prev := s.data.Instances[c.Service][c.Instance.ID]
	if prev != nil {
		c.Instance.Index = prev.Index
	} else {
		c.Instance.Index = index
	}

	// Check if the existing instance is being updated.
	updating := prev != nil && !c.Instance.Equal(prev)

	// Update entry.
	s.data.Instances[c.Service][c.Instance.ID] = c.Instance
	s.netIdx.put(c.Service, c.Instance)

	// Broadcast "up" event if new instance.
	if prev == nil {
		s.broadcast(&discoverd.Event{
			Service:  c.Service,
			Kind:     discoverd.EventKindUp,
			Instance: c.Instance,
		})
	} else if updating {
		s.broadcast(&discoverd.Event{
			Service:  c.Service,
			Kind:     discoverd.EventKindUpdate,
			Instance: c.Instance,
		})
	}

	// Update service leader, if necessary.
	s.invalidateServiceLeader(c.Service)

	// Stamp at apply time so the instance is not born without a clock entry.
	// This is memory on every peer. Leadership change clears it.
	s.heartbeats.stamp(instanceKey{c.Service, c.Instance.ID}, s.Now())

	return nil
}

func (s *Store) RemoveInstance(service, id string) error {
	// Serialize command.
	cmd, err := json.Marshal(&removeInstanceCommand{
		Service: service,
		ID:      id,
	})
	if err != nil {
		return err
	}

	if _, err := s.raftApply(removeInstanceCommandType, cmd); err != nil {
		return err
	}
	return nil
}

func (s *Store) applyRemoveInstanceCommand(cmd []byte) error {
	var c removeInstanceCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	s.heartbeats.remove(instanceKey{c.Service, c.ID})

	// Verify that the service exists.
	if s.data.Instances[c.Service] == nil {
		return NotFoundError{Service: c.Service}
	}

	// Remove instance data.
	inst := s.data.Instances[c.Service][c.ID]
	delete(s.data.Instances[c.Service], c.ID)
	s.netIdx.deregister(c.Service, c.ID)

	// Broadcast "down" event for instance.
	if inst != nil {
		s.broadcast(&discoverd.Event{
			Service:  c.Service,
			Kind:     discoverd.EventKindDown,
			Instance: inst,
		})
	}

	// Invalidate service leadership.
	s.invalidateServiceLeader(c.Service)

	return nil
}

// ServiceMeta returns the meta data for a service.
func (s *Store) ServiceMeta(service string) *discoverd.ServiceMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.serviceMeta(service)
}

func (s *Store) serviceMeta(service string) *discoverd.ServiceMeta {
	return s.data.Metas[service]
}

func (s *Store) SetServiceMeta(service string, meta *discoverd.ServiceMeta) error {
	// Serialize command.
	cmd, err := json.Marshal(&setServiceMetaCommand{
		Service: service,
		Meta:    meta,
	})
	if err != nil {
		return err
	}

	index, err := s.raftApply(setServiceMetaCommandType, cmd)
	if err != nil {
		var done writeDone
		if errors.As(err, &done) {
			meta.Index = done.index
			return nil
		}
		return err
	}
	meta.Index = index

	return nil
}

// writeDone is the answer to a metadata write that was applied before, with
// the index that it got then.
type writeDone struct{ index uint64 }

func (w writeDone) Error() string {
	return fmt.Sprintf("the write was applied at index %d", w.index)
}

func (s *Store) applySetServiceMetaCommand(cmd []byte, index uint64) error {
	var c setServiceMetaCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// Verify that the service exists.
	service := s.data.Services[c.Service]
	if service == nil {
		return NotFoundError{Service: c.Service}
	}

	curr := s.data.Metas[c.Service]
	writeID := c.Meta.WriteID
	c.Meta.WriteID = ""
	if curr != nil && writeID != "" && s.data.MetaWrites[c.Service] == writeID {
		return writeDone{curr.Index}
	}

	// If no index is provided then the meta should not be set.
	if c.Meta.Index == 0 {
		if curr != nil {
			return hh.ObjectExistsErr(fmt.Sprintf("Service metadata for %q already exists, use index=n to set", c.Service))
		}
	} else {
		if curr == nil {
			return hh.PreconditionFailedErr(fmt.Sprintf("Service metadata for %q does not exist, use index=0 to set", c.Service))
		} else if curr.Index != c.Meta.Index {
			return hh.PreconditionFailedErr(fmt.Sprintf("Service metadata for %q exists, but wrong index provided", c.Service))
		}
	}

	leaderID := c.Meta.LeaderID
	c.Meta.LeaderID = ""

	// Update the meta and set the index.
	c.Meta.Index = index
	s.data.Metas[c.Service] = c.Meta
	if writeID == "" {
		delete(s.data.MetaWrites, c.Service)
	} else {
		if s.data.MetaWrites == nil { // from the snapshot of an older version
			s.data.MetaWrites = make(map[string]string)
		}
		s.data.MetaWrites[c.Service] = writeID
	}

	if leaderID != "" {
		// If a new leader was included in the meta update, apply it
		s.data.Leaders[c.Service] = leaderID
	}

	// Broadcast EventKindServiceMeta event.
	s.broadcast(&discoverd.Event{
		Service:     c.Service,
		Kind:        discoverd.EventKindServiceMeta,
		ServiceMeta: c.Meta,
	})

	if leaderID != "" {
		// Broadcast leader update, if the new instance exists
		if inst := s.data.Instances[c.Service][leaderID]; inst != nil {
			s.broadcast(&discoverd.Event{
				Service:  c.Service,
				Kind:     discoverd.EventKindLeader,
				Instance: inst,
			})
		}
	}

	return nil
}

// SetServiceLeader manually sets the leader for a service.
func (s *Store) SetServiceLeader(service, id string) error {
	// Serialize command.
	cmd, err := json.Marshal(&setLeaderCommand{
		Service: service,
		ID:      id,
	})
	if err != nil {
		return err
	}

	if _, err := s.raftApply(setLeaderCommandType, cmd); err != nil {
		return err
	}
	return nil
}

func (s *Store) applySetLeaderCommand(cmd []byte) error {
	var c setLeaderCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// A leader for a service that does not exist would be inherited by a
	// later service of the same name (CORE-43).
	if s.data.Services[c.Service] == nil {
		return NotFoundError{Service: c.Service}
	}

	s.data.Leaders[c.Service] = c.ID

	// Notify new leadership.
	if inst := s.data.Instances[c.Service][c.ID]; inst != nil {
		s.broadcast(&discoverd.Event{
			Service:  c.Service,
			Kind:     discoverd.EventKindLeader,
			Instance: inst,
		})
	}

	return nil
}

func (s *Store) ServiceLeader(service string) (*discoverd.Instance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.serviceLeader(service), nil
}

func (s *Store) serviceLeader(service string) *discoverd.Instance {
	// Find instance ID of the leader.
	instanceID := s.data.Leaders[service]

	// Ignore if there are no instances on the service.
	m := s.data.Instances[service]
	if m == nil {
		return nil
	}
	if _, ok := m[instanceID]; !ok {
		return nil
	}

	// Return instance specified by the leader id.
	return m[instanceID]
}

// invalidateServiceLeader updates the current leader of service.
func (s *Store) invalidateServiceLeader(service string) {
	// Retrieve service config.
	c := s.data.Services[service]

	// Ignore if there is no config or the leader is manually elected.
	if c == nil || c.LeaderType == discoverd.LeaderTypeManual {
		return
	}

	// Retrieve current leader ID.
	prevLeaderID := s.data.Leaders[service]

	// Find the oldest, non-expired instance.
	var leader *discoverd.Instance
	for _, inst := range s.data.Instances[service] {
		if leader == nil || inst.Index < leader.Index {
			leader = inst
		}
	}

	// Retrieve the leader ID.
	var leaderID string
	if leader != nil {
		leaderID = leader.ID
	}

	// Set leader.
	s.data.Leaders[service] = leaderID

	// Broadcast event.
	if prevLeaderID != leaderID {
		var inst *discoverd.Instance
		if s.data.Instances[service] != nil {
			inst = s.data.Instances[service][leaderID]
		}

		s.broadcast(&discoverd.Event{
			Service:  service,
			Kind:     discoverd.EventKindLeader,
			Instance: inst,
		})
	}
}

// expirer runs in a separate goroutine and checks for instance expiration.
func (s *Store) expirer() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.ExpiryCheckInterval)
	defer ticker.Stop()

	for {
		// Wait for next check or for close signal.
		select {
		case <-s.closing:
			return
		case <-ticker.C:
		}

		// Check all instances for expiration.
		if err := s.EnforceExpiry(); err != nil && err != raft.ErrNotLeader {
			s.logger.Printf("enforce expiry: %s", err)
		}
	}
}

// EnforceExpiry checks instances for expiration and issues one Raft command
// when any are due. Steady state peeks the oldest stamp. The first scan after
// a leadership change walks every instance once, because a missing stamp is
// zero. Apply does not recheck the clock.
func (s *Store) EnforceExpiry() error {
	doomed, full, gen, err := s.collectExpired()
	if err != nil {
		return err
	}
	if len(doomed) == 0 {
		if err := s.purgeOrphans(full); err != nil {
			return err
		}
		s.finishSweep(full, gen)
		return nil
	}

	buf, err := json.Marshal(&expireInstancesCommand{Instances: doomed})
	if err != nil {
		return err
	}
	if _, err := s.raftApply(expireInstancesCommandType, buf); err != nil {
		return err
	}
	if err := s.purgeOrphans(full); err != nil {
		return err
	}
	s.finishSweep(full, gen)
	return nil
}

// purgeOrphans purges instances and leaders left by removed services, on a
// full sweep only (once per leadership or restore). They come from a remove
// applied by an older leader, a purge entry lost to a leader change, or a
// snapshot taken before CORE-43.
func (s *Store) purgeOrphans(full bool) error {
	if !full {
		return nil
	}
	s.mu.RLock()
	orphans := s.orphanedServicesLocked()
	s.mu.RUnlock()
	if len(orphans) == 0 {
		return nil
	}
	logger.Info("purging state of removed services", "fn", "EnforceExpiry", "services", strings.Join(orphans, ","))
	return s.purgeServices(orphans)
}

func (s *Store) finishSweep(full bool, gen uint64) {
	if !full {
		return
	}
	s.mu.Lock()
	if s.sweepGen == gen {
		s.needFullSweep = false
	}
	s.mu.Unlock()
}

func (s *Store) leaderMayExpire(now time.Time) error {
	if !s.IsLeader() {
		return raft.ErrNotLeader
	}
	if s.leaderTime.IsZero() || now.Sub(s.leaderTime) < 2*s.InstanceTTL {
		return ErrLeaderWait
	}
	return nil
}

func (s *Store) collectExpired() (doomed []expireInstance, full bool, gen uint64, err error) {
	now := s.Now()
	s.mu.Lock()
	if err = s.leaderMayExpire(now); err != nil {
		s.mu.Unlock()
		return nil, false, 0, err
	}
	full = s.needFullSweep
	gen = s.sweepGen
	ttl := s.InstanceTTL
	if full {
		doomed = s.expiredFullLocked(now, ttl)
		s.mu.Unlock()
		return doomed, true, gen, nil
	}
	s.mu.Unlock()

	keys := s.heartbeats.expired(now, ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.leaderMayExpire(now); err != nil {
		return nil, false, gen, err
	}
	if s.sweepGen != gen {
		return nil, false, gen, ErrLeaderWait
	}
	for _, k := range keys {
		m := s.data.Instances[k.service]
		inst := (*discoverd.Instance)(nil)
		if m != nil {
			inst = m[k.instanceID]
		}
		if inst == nil {
			s.heartbeats.remove(k)
			continue
		}
		if at, ok := s.heartbeats.get(k); ok && now.Sub(at) <= ttl {
			continue
		}
		s.markExpired(&doomed, k.service, inst)
	}
	return doomed, false, gen, nil
}

func (s *Store) expiredFullLocked(now time.Time, ttl time.Duration) []expireInstance {
	var doomed []expireInstance
	for service, m := range s.data.Instances {
		for id, inst := range m {
			k := instanceKey{service, id}
			if at, ok := s.heartbeats.get(k); ok && now.Sub(at) <= ttl {
				continue
			}
			s.markExpired(&doomed, service, inst)
		}
	}
	return doomed
}

func (s *Store) markExpired(doomed *[]expireInstance, service string, inst *discoverd.Instance) {
	logger.Info("marking instance for expiry",
		"fn", "EnforceExpiry",
		"service", service,
		"instance.id", inst.ID,
		"instance.addr", inst.Addr,
	)
	*doomed = append(*doomed, expireInstance{
		Service:    service,
		InstanceID: inst.ID,
	})
}

func (s *Store) applyExpireInstancesCommand(cmd []byte) error {
	var c expireInstancesCommand
	if err := json.Unmarshal(cmd, &c); err != nil {
		return err
	}

	// Apply does not recheck the clock. A stamp that landed after the scan
	// still loses, and the key is dropped with the instance.
	services := make(map[string]struct{})
	for _, expireInstance := range c.Instances {
		s.heartbeats.remove(instanceKey{expireInstance.Service, expireInstance.InstanceID})

		// Ignore if the service no longers exists.
		m := s.data.Instances[expireInstance.Service]
		if m == nil {
			continue
		}

		// Ignore if entry doesn't exist.
		inst, ok := m[expireInstance.InstanceID]
		if !ok {
			continue
		}

		// Remove instance.
		delete(m, expireInstance.InstanceID)
		s.netIdx.remove(expireInstance.Service, expireInstance.InstanceID)

		// Broadcast down event.
		s.broadcast(&discoverd.Event{
			Service:  expireInstance.Service,
			Kind:     discoverd.EventKindDown,
			Instance: inst,
		})

		// Keep track of services invalidated.
		services[expireInstance.Service] = struct{}{}
	}

	// Invalidate all services that had expirations.
	for service := range services {
		s.invalidateServiceLeader(service)
	}

	return nil
}

// raftApply joins typ and cmd and applies it to raft.
// This call blocks until the apply completes and returns the error.
func (s *Store) raftApply(typ byte, cmd []byte) (uint64, error) {
	s.mu.RLock()
	if s.raft == nil {
		s.mu.RUnlock()
		return 0, ErrShutdown
	}
	s.mu.RUnlock()

	// Join the command type and data into one message.
	buf := append([]byte{typ}, cmd...)

	// Apply to raft and receive an ApplyFuture back.
	f := s.raft.Apply(buf, 30*time.Second)
	if err := f.Error(); err == raft.ErrNotLeader {
		return 0, ErrNotLeader // hide underlying implementation error
	} else if err == raft.ErrLeadershipLost || err == raft.ErrEnqueueTimeout || err == raft.ErrRaftShutdown {
		return 0, ErrUnsettled
	} else if err != nil {
		return f.Index(), err
	} else if err, ok := f.Response().(error); ok {
		return f.Index(), err
	}

	return f.Index(), nil
}

func (s *Store) Apply(l *raft.Log) interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Require at least a "command type" header byte.
	if len(l.Data) == 0 {
		return errors.New("no log data found")
	}

	// Extract the command type and data.
	typ, cmd := l.Data[0], l.Data[1:]

	// Entries already in the local log before Open are history; applying
	// them must not look like live changes to subscribers.
	s.replaying = !s.caughtUp && l.Index <= s.replayIndex
	defer func() {
		s.replaying = false
		if l.Index > s.appliedIndex {
			s.appliedIndex = l.Index
		}
	}()

	// Determine the command type by the first byte.
	switch typ {
	case addServiceCommandType:
		return s.applyAddServiceCommand(cmd)
	case removeServiceCommandType:
		return s.applyRemoveServiceCommand(cmd)
	case setServiceMetaCommandType:
		return s.applySetServiceMetaCommand(cmd, l.Index)
	case setLeaderCommandType:
		return s.applySetLeaderCommand(cmd)
	case addInstanceCommandType:
		return s.applyAddInstanceCommand(cmd, l.Index)
	case removeInstanceCommandType:
		return s.applyRemoveInstanceCommand(cmd)
	case expireInstancesCommandType:
		return s.applyExpireInstancesCommand(cmd)
	case purgeServicesCommandType:
		return s.applyPurgeServicesCommand(cmd)
	default:
		return fmt.Errorf("invalid command type: %d", typ)
	}
}

// Snapshot implements raft.FSM.
func (s *Store) Snapshot() (raft.FSMSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	buf, err := json.Marshal(s.data)
	if err != nil {
		return nil, err
	}
	return &raftSnapshot{data: buf}, nil
}

// Restore implements raft.FSM.
func (s *Store) Restore(r io.ReadCloser) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data := &raftData{}
	if err := json.NewDecoder(r).Decode(data); err != nil {
		return err
	}
	s.data = data
	s.netIdx = rebuildNetIndex(data, s.netIdx)
	// The snapshot has no clock. A leader that restored must wait 2×TTL
	// again so the install cannot expire every instance.
	s.heartbeats.clear()
	s.sweepGen++
	s.needFullSweep = true
	if !s.leaderTime.IsZero() {
		s.leaderTime = s.Now()
	}
	return nil
}

// CatchingUp reports whether the store is still re-applying the raft log it
// had before Open. Until then its data is the last snapshot plus part of the
// log: a replaced discoverd answered GET instances with 404 or with controller
// addresses from before the last deploy (EDGE-69). The handler refuses those
// reads with a retryable 503 so clients fail over to a current peer.
func (s *Store) CatchingUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catchingUp()
}

// catchingUp reports whether the store is still re-applying the raft log it
// had before Open. Once caught up it stays caught up. Requires s.mu.
func (s *Store) catchingUp() bool {
	if s.caughtUp {
		return false
	}
	if s.raft == nil {
		return true
	}
	if s.appliedIndex >= s.replayIndex {
		s.caughtUp = true
		return false
	}
	if s.CatchUpTimeout > 0 && s.Now().Sub(s.openedAt) > s.CatchUpTimeout {
		logger.Warn("store did not re-apply its log before the catch-up timeout, serving subscriptions anyway",
			"fn", "catchingUp", "applied_index", s.appliedIndex, "replay_index", s.replayIndex)
		s.caughtUp = true
		return false
	}
	return true
}

// Subscribe creates a subscription to events on a given service.
//
// The current instances, leader, meta and `current` marker are snapshotted
// and the subscription registered under the store lock, so no live event is
// lost or reordered around the snapshot. They are queued on a per-subscription
// buffer sized for the snapshot plus LiveHeadroom of live events, and a
// goroutine forwards that buffer to ch outside the lock. Subscribe therefore
// never blocks, however many instances the service has or however slowly ch is
// read (CORE-23). A subscriber that falls more than LiveHeadroom live
// events behind is dropped with ErrSendBlocked, as before. ch is closed when
// the subscription ends.
func (s *Store) Subscribe(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.catchingUp() {
		close(ch)
		return &subscription{out: ch, err: ErrCatchingUp, closed: true}
	}

	var initial []*discoverd.Event
	if sendCurrent {
		// Current instances.
		if kinds.Any(discoverd.EventKindUp) {
			for _, inst := range s.instances(service) {
				initial = append(initial, &discoverd.Event{
					Service:  service,
					Kind:     discoverd.EventKindUp,
					Instance: inst,
				})
			}
		}

		// Current leader.
		if leader := s.serviceLeader(service); kinds&discoverd.EventKindLeader != 0 && leader != nil {
			initial = append(initial, &discoverd.Event{
				Service:  service,
				Kind:     discoverd.EventKindLeader,
				Instance: leader,
			})
		}

		// Current service meta data.
		if meta := s.serviceMeta(service); kinds.Any(discoverd.EventKindServiceMeta) && meta != nil {
			initial = append(initial, &discoverd.Event{
				Service:     service,
				Kind:        discoverd.EventKindServiceMeta,
				ServiceMeta: meta,
			})
		}

		// Current service marker.
		if kinds.Any(discoverd.EventKindCurrent) {
			initial = append(initial, &discoverd.Event{
				Service: service,
				Kind:    discoverd.EventKindCurrent,
			})
		}
	}

	// The queue always has room for the whole snapshot, so these sends
	// cannot block while the lock is held.
	queue := make(chan *discoverd.Event, len(initial)+LiveHeadroom)
	for _, ev := range initial {
		queue <- ev
	}

	// Create service subscription list if it doesn't exist yet.
	if _, ok := s.subscribers[service]; !ok {
		s.subscribers[service] = list.New()
	}

	// Create and add subscription.
	sub := &subscription{
		kinds:   kinds,
		ch:      queue,
		out:     ch,
		store:   s,
		service: service,
	}
	sub.el = s.subscribers[service].PushBack(sub)
	go sub.forward()

	return sub
}

// broadcast sends an event to all subscribers.
// Requires the mu lock to be obtained.
func (s *Store) broadcast(event *discoverd.Event) {
	if s.replaying {
		return
	}
	logBroadcast(event)

	// Retrieve list of subscribers for the service.
	l, ok := s.subscribers[event.Service]

	if !ok {
		return
	}

	// Iterate over each subscriber in the list.
	for el := l.Front(); el != nil; el = el.Next() {
		sub := el.Value.(*subscription)

		// Skip if event type is not subscribed to.
		if sub.kinds&event.Kind == 0 {
			continue
		}

		// Send event to subscriber.
		// If subscriber is blocked then close it.
		select {
		case sub.ch <- event:
		default:
			sub.err = ErrSendBlocked
			go sub.Close()
		}
	}
}

func logBroadcast(event *discoverd.Event) {
	log := logger.New("fn", "broadcast")
	ctx := []interface{}{
		"event", event.Kind,
		"service", event.Service,
	}
	if event.Instance != nil {
		ctx = append(ctx, []interface{}{
			"instance.id", event.Instance.ID,
			"instance.addr", event.Instance.Addr,
		}...)
	}
	if event.ServiceMeta != nil {
		ctx = append(ctx, []interface{}{"service_meta.index", event.ServiceMeta.Index, "service_meta.size", len(event.ServiceMeta.Data)}...)
	}
	log.Info(fmt.Sprintf("broadcasting %s event", event.Kind), ctx...)
}

// raftSnapshot implements raft.FSMSnapshot.
// The FSM is serialized on snapshot creation so this simply writes to the sink.
type raftSnapshot struct {
	data []byte
}

// Persist writes the snapshot to the sink.
func (ss *raftSnapshot) Persist(sink raft.SnapshotSink) error {
	// Write data to sink.
	if _, err := sink.Write(ss.data); err != nil {
		sink.Cancel()
		return err
	}

	// Close and exit.
	return sink.Close()
}

// Release implements raft.FSMSnapshot. This is a no-op.
func (ss *raftSnapshot) Release() {}

// instanceSlice represents a sortable list of instances by index.
type instanceSlice []*discoverd.Instance

func (a instanceSlice) Len() int           { return len(a) }
func (a instanceSlice) Swap(i, j int)      { a[i], a[j] = a[j], a[i] }
func (a instanceSlice) Less(i, j int) bool { return a[i].Index < a[j].Index }

// Command type header bytes.
const (
	addServiceCommandType      = byte(0)
	removeServiceCommandType   = byte(1)
	setServiceMetaCommandType  = byte(2)
	setLeaderCommandType       = byte(3)
	addInstanceCommandType     = byte(4)
	removeInstanceCommandType  = byte(5)
	expireInstancesCommandType = byte(6)
	// purgeServicesCommandType is new in CORE-43. A peer on an older binary
	// answers "invalid command type" and leaves its data as it was.
	purgeServicesCommandType = byte(7)
)

// addServiceCommand represents a command object to create a service.
type addServiceCommand struct {
	Service string
	Config  *discoverd.ServiceConfig
}

// removeServiceCommand represents a command object to delete a service.
type removeServiceCommand struct {
	Service string
}

// setServiceMetaCommand represents a command object to set meta on a service.
type setServiceMetaCommand struct {
	Service string
	Meta    *discoverd.ServiceMeta
}

// setLeaderCommand represents a command object to manually assign a leader to a service.
type setLeaderCommand struct {
	Service string
	ID      string
}

// addInstanceCommand represents a command object to add an instance.
type addInstanceCommand struct {
	Service    string
	Instance   *discoverd.Instance
	ExpiryTime time.Time
}

// removeInstanceCommand represents a command object to remove an instance.
type removeInstanceCommand struct {
	Service string
	ID      string
}

// expireInstancesCommand represents a command object to expire multiple instances.
type expireInstancesCommand struct {
	Instances []expireInstance
}

// purgeServicesCommand drops the instances and leader of removed services.
type purgeServicesCommand struct {
	Services []string
}

// expireInstance represents a single instance to expire.
type expireInstance struct {
	Service    string
	InstanceID string
}

// raftData represents the root data structure for the raft store.
type raftData struct {
	Services map[string]*discoverd.ServiceConfig `json:"services,omitempty"`
	Metas    map[string]*discoverd.ServiceMeta   `json:"metas,omitempty"`
	// MetaWrites is the ServiceMeta.WriteID of the last write of each meta.
	MetaWrites map[string]string                         `json:"meta_writes,omitempty"`
	Leaders    map[string]string                         `json:"leaders,omitempty"`
	Instances  map[string]map[string]*discoverd.Instance `json:"instances,omitempty"`
}

func newRaftData() *raftData {
	return &raftData{
		Services:  make(map[string]*discoverd.ServiceConfig),
		Metas:     make(map[string]*discoverd.ServiceMeta),
		Leaders:   make(map[string]string),
		Instances: make(map[string]map[string]*discoverd.Instance),
	}
}

// ServiceInstances returns the instances of a service in sorted order.
func (d *raftData) ServiceInstances(service string) []*discoverd.Instance {
	a := make([]*discoverd.Instance, 0, len(d.Instances[service]))
	for _, i := range d.Instances[service] {
		a = append(a, i)
	}

	sort.Sort(instanceSlice(a))
	return a
}

// subscription represents a listener to one or more kinds of events.
type subscription struct {
	kinds discoverd.EventKind
	// ch is the subscription's queue. broadcast and Subscribe write to it
	// under store.mu without blocking; forward copies it to out.
	ch chan *discoverd.Event
	// out is the subscriber's channel, closed once ch is closed and drained.
	out chan *discoverd.Event
	err error

	// the following fields are used by Close to clean up
	el      *list.Element
	store   *Store
	service string
	closed  bool
}

func (s *subscription) Err() error {
	if s.store == nil {
		return s.err
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	return s.err
}

// forward copies queued events to the subscriber's channel outside the store
// lock, and closes that channel once the subscription is closed.
func (s *subscription) forward() {
	defer close(s.out)
	for ev := range s.ch {
		s.out <- ev
	}
}

func (s *subscription) Close() error {
	go func() {
		// drain channel to prevent deadlocks
		for range s.out {
		}
	}()

	s.close()
	return nil
}

func (s *subscription) close() {
	if s.store == nil {
		// Refused subscription (ErrCatchingUp): out is already closed.
		return
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()

	if s.closed {
		return
	}

	l := s.store.subscribers[s.service]
	l.Remove(s.el)
	if l.Len() == 0 {
		delete(s.store.subscribers, s.service)
	}
	close(s.ch)

	s.closed = true
}

type NotFoundError struct {
	Service  string
	Instance string
}

func (e NotFoundError) Error() string {
	if e.Instance == "" {
		return fmt.Sprintf("discoverd: service %q not found", e.Service)
	}
	return fmt.Sprintf("discoverd: instance %s/%s not found", e.Service, e.Instance)
}

func IsNotFound(err error) bool {
	_, ok := err.(NotFoundError)
	return ok
}

type ServiceExistsError string

func (e ServiceExistsError) Error() string {
	return fmt.Sprintf("discoverd: service %q already exists", string(e))
}

func IsServiceExists(err error) bool {
	_, ok := err.(ServiceExistsError)
	return ok
}

// ValidServiceName returns nil if service is valid. Otherwise returns an error.
func ValidServiceName(service string) error {
	// Blank service names are not allowed.
	if service == "" {
		return ErrUnsetService
	}

	// Service names must consist of the characters [a-z0-9-]
	for _, r := range service {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return ErrInvalidService
		}
	}

	return nil
}

// ProxyStore implements some of the Store methods as proxy calls.
// Only the subset of methods required for DNSServer.Store are implemented.
// Heartbeats are not answered here. Expiry reads the leader clock, so a
// local answer would drop live instances. Instances and DNS stay unfiltered.
//
// NetInstance answers from event streams of the netpolicy services, opened
// on first use; Close ends them.
type ProxyStore struct {
	Peers []string

	netOnce sync.Once
	netIdx  *proxyNetIndex
}

// NetInstance implements NetPolicyIndex. A service whose stream is not
// current yet is listed over HTTP instead.
func (s *ProxyStore) NetInstance(ip net.IP) (string, *discoverd.Instance) {
	s.netOnce.Do(s.startNetIndex)
	for _, service := range netPolicyServices {
		var inst *discoverd.Instance
		if s.netIdx != nil {
			var ok bool
			if inst, ok = s.netIdx.lookup(service, ip); !ok {
				inst = scanNetInstance(s, service, ip)
			}
		} else {
			inst = scanNetInstance(s, service, ip)
		}
		if inst != nil {
			return service, inst
		}
	}
	return "", nil
}

// LastNetInstance implements NetPolicyIndex. The streams do not say whether a registration
// expired or flynn-host ended it, so here it stays in both cases.
func (s *ProxyStore) LastNetInstance(ip net.IP) (netClient, bool) {
	s.netOnce.Do(s.startNetIndex)
	if s.netIdx == nil {
		return netClient{}, false
	}
	s.netIdx.mu.RLock()
	defer s.netIdx.mu.RUnlock()
	return s.netIdx.idx.lastOf(ip)
}

func (s *ProxyStore) startNetIndex() {
	if len(s.Peers) > 0 {
		s.netIdx = startProxyNetIndex(s.Peers)
	}
}

// Close ends the netpolicy streams. NetInstance then lists services over
// HTTP.
func (s *ProxyStore) Close() {
	s.netOnce.Do(func() {})
	if s.netIdx != nil {
		s.netIdx.close()
	}
}

// Instances returns a list of instances for a service.
func (s *ProxyStore) Instances(service string) ([]*discoverd.Instance, error) {
	host := s.Peers[rand.Intn(len(s.Peers))]
	client := discoverd.NewClientWithURL("http://" + host)
	return client.Service(service).Instances()
}

// ServiceLeader returns the leader for a service.
func (s *ProxyStore) ServiceLeader(service string) (*discoverd.Instance, error) {
	host := s.Peers[rand.Intn(len(s.Peers))]
	client := discoverd.NewClientWithURL("http://" + host)
	return client.Service(service).Leader()
}

// StoreHdr is the header byte used by the multiplexer.
const StoreHdr = byte('\xff')

// raftLayer provides multiplexing for the listener.
type raftLayer struct {
	ln   net.Listener
	addr net.Addr
}

// newRaftLayer returns a new instance of raftLayer.
func newRaftLayer(ln net.Listener, addr net.Addr) *raftLayer {
	return &raftLayer{
		ln:   ln,
		addr: addr,
	}
}

// Addr returns the local address for the layer.
func (l *raftLayer) Addr() net.Addr { return l.addr }

// Dial creates a new network connection.
func (l *raftLayer) Dial(addr string, timeout time.Duration) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}

	// Write a header byte.
	_, err = conn.Write([]byte{StoreHdr})
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Accept waits for the next connection.
func (l *raftLayer) Accept() (net.Conn, error) {
	conn, err := l.ln.Accept()
	if err != nil {
		return nil, err
	}

	// Remove header byte.
	var hdr [1]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("read store header byte: %s", err)
	} else if hdr[0] != StoreHdr {
		return nil, fmt.Errorf("unexpected store header byte: 0x%02x", hdr[0])
	}

	return conn, nil
}

// Close closes the layer.
func (l *raftLayer) Close() error { return l.ln.Close() }

type instanceKey struct {
	service, instanceID string
}
