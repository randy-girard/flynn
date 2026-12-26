package pluginkit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

var (
	// ErrLocked is the answer of Acquire while a job, this one included, holds
	// the lock.
	ErrLocked = errors.New("another change of this resource is running")
	// ErrLockLost is the answer of Check when this job was out of contact with
	// discoverd for so long that another job could take the lock.
	ErrLockLost = errors.New("this job lost its lock on the resource, another change may be running")
)

const (
	lockResourceMeta = "FLYNN_LOCK_RESOURCE"
	lockTokenMeta    = "FLYNN_LOCK_TOKEN"
	lockCheckMeta    = "FLYNN_LOCK_CHECK"
)

// LockBackend is the part of discoverd that Locks uses. Tests use
// pluginkittest.Discoverd.
type LockBackend interface {
	// Register adds inst and keeps it alive until Close.
	Register(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error)
	Instances(service string) ([]*discoverd.Instance, error)
}

// Locks makes the API jobs of a plugin exclude each other when they change a
// resource (scale, upgrade, failover, repair). A job registers an instance for
// the resource; the oldest one holds the lock, the rule discoverd uses for its
// leaders. The lock belongs to the job that does the work: it survives a change
// of the plugin's leader, needs no time limit, and goes with the job's
// heartbeats when the job dies (10 seconds; about 30 when discoverd had to elect
// a new leader or was down itself).
//
// The same expiry hits a live job that cannot reach discoverd. So the holder
// calls Check before each step that must not run twice.
type Locks struct {
	service    string
	backend    LockBackend
	addr       string
	wait, poll time.Duration

	mu   sync.Mutex
	held map[string]*Lock
}

var (
	processLocksMtx sync.Mutex
	processLocks    = map[string]*Locks{}
)

// NewLocks returns the locks that all jobs of a plugin share under service,
// for example "clickhouse-plugin-locks". Every call in a process returns the
// same Locks: discoverd cannot tell two registrations of one address apart.
func NewLocks(service string, client *discoverd.Client) *Locks {
	processLocksMtx.Lock()
	defer processLocksMtx.Unlock()
	if l := processLocks[service]; l != nil {
		return l
	}
	l := NewLocksWith(service, discoverdLocks{client}, jobAddr(), 10*time.Second, 200*time.Millisecond)
	processLocks[service] = l
	return l
}

// NewLocksWith is NewLocks for tests, one per job. addr is the address of the
// job, wait is how long Acquire and Check ask again when discoverd gives an
// error or an old state. A single request that hangs can take longer: Acquire
// gives up after about a minute.
func NewLocksWith(service string, backend LockBackend, addr string, wait, poll time.Duration) *Locks {
	return &Locks{service: service, backend: backend, addr: addr, wait: wait, poll: poll, held: map[string]*Lock{}}
}

// Lock is a held lock.
type Lock struct {
	l        *Locks
	resource string
	token    string
	index    uint64
	hb       discoverd.Heartbeater
	meta     map[string]string
	checkMtx sync.Mutex
	once     sync.Once
}

// Acquire takes the lock of resource or returns ErrLocked.
func (l *Locks) Acquire(resource string) (*Lock, error) {
	k := &Lock{l: l, resource: resource, token: random.Hex(16)}
	l.mu.Lock()
	if l.held[resource] != nil {
		l.mu.Unlock()
		return nil, ErrLocked
	}
	l.held[resource] = k
	l.mu.Unlock()
	sum := sha256.Sum256([]byte(resource))
	hb, err := l.backend.Register(l.service, &discoverd.Instance{
		Addr: l.addr,
		// An instance id is made of proto and address, and one job can hold the
		// locks of several resources. A proto is a-z and 0-9.
		Proto: "lock" + hex.EncodeToString(sum[:8]),
		Meta:  map[string]string{lockResourceMeta: resource, lockTokenMeta: k.token},
	})
	if err != nil {
		l.forget(k)
		return nil, fmt.Errorf("lock %s: %w", resource, err)
	}
	k.hb = hb
	// A discoverd server may lag, but one that shows this registration also
	// shows every older one.
	mine, oldest, err := k.look(func(mine, _ *discoverd.Instance) bool { return mine != nil })
	if err != nil {
		k.Release()
		return nil, fmt.Errorf("lock %s: %w", resource, err)
	}
	if oldest != mine {
		k.Release()
		return nil, ErrLocked
	}
	k.index, k.meta = mine.Index, mine.Meta
	return k, nil
}

// AcquireAll takes the locks of all resources, or none of them. An empty name
// and a repeated one are skipped. check is Check for each lock, release can be
// called more than once.
func (l *Locks) AcquireAll(resources ...string) (check func() error, release func(), err error) {
	held := map[string]*Lock{}
	release = func() {
		for _, k := range held {
			k.Release()
		}
	}
	for _, resource := range resources {
		if resource == "" || held[resource] != nil {
			continue
		}
		k, err := l.Acquire(resource)
		if err != nil {
			release()
			if errors.Is(err, ErrLocked) {
				err = fmt.Errorf("%s: %w", resource, err)
			}
			return nil, nil, err
		}
		held[resource] = k
	}
	return func() error {
		for _, k := range held {
			if err := k.Check(); err != nil {
				return err
			}
		}
		return nil
	}, release, nil
}

// Check tells whether this job still holds the lock. After a nil answer no other
// job can get it for about 10 seconds, so the next step should start at once.
// Check fails when discoverd does not answer. A job that was gone from discoverd
// and came back has lost the lock for good, also when nobody holds it now.
func (k *Lock) Check() error {
	k.checkMtx.Lock()
	defer k.checkMtx.Unlock()
	// Any discoverd server answers a read, also one that is cut off and still
	// shows this registration after it has expired. A write goes through the
	// raft leader and a majority, and starts the 10 seconds again. The answer
	// counts once it contains the write.
	meta := maps.Clone(k.meta)
	meta[lockCheckMeta] = random.Hex(8)
	deadline := time.Now().Add(k.l.wait)
	err := k.hb.SetMeta(meta)
	for err != nil && time.Now().Before(deadline) {
		time.Sleep(k.l.poll)
		err = k.hb.SetMeta(meta)
	}
	if err != nil {
		return fmt.Errorf("lock %s: %w", k.resource, err)
	}
	mine, oldest, err := k.look(func(mine, _ *discoverd.Instance) bool {
		return mine != nil && mine.Meta[lockCheckMeta] == meta[lockCheckMeta]
	})
	if err != nil {
		return fmt.Errorf("lock %s: %w", k.resource, err)
	}
	if mine != oldest || mine.Index != k.index {
		return ErrLockLost
	}
	return nil
}

// look returns this job's registration and the oldest one of the resource, as
// soon as discoverd answers and enough says that the answer will do. Without
// such an answer it returns an error.
func (k *Lock) look(enough func(mine, oldest *discoverd.Instance) bool) (mine, oldest *discoverd.Instance, err error) {
	deadline := time.Now().Add(k.l.wait)
	for {
		var insts []*discoverd.Instance
		insts, err = k.l.backend.Instances(k.l.service)
		mine, oldest = nil, nil
		for _, inst := range insts {
			if inst.Meta[lockResourceMeta] != k.resource {
				continue
			}
			if inst.Meta[lockTokenMeta] == k.token {
				mine = inst
			}
			if oldest == nil || inst.Index < oldest.Index {
				oldest = inst
			}
		}
		if err == nil && enough(mine, oldest) {
			return mine, oldest, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("discoverd does not show the registration")
			}
			return nil, nil, err
		}
		time.Sleep(k.l.poll)
	}
}

// Index is higher than that of every lock of the resource before this one, whichever
// job had it: discoverd counts, and no clock does.
func (k *Lock) Index() uint64 { return k.index }

// Release gives the lock back. It can be called more than once.
func (k *Lock) Release() {
	k.once.Do(func() {
		// The registration goes first: this process must not acquire again while
		// the old one still stands.
		_ = k.hb.Close()
		k.l.forget(k)
	})
}

func (l *Locks) forget(k *Lock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, k.resource)
}

// Held returns the resources that some job has locked.
func (l *Locks) Held() (map[string]bool, error) {
	insts, err := l.backend.Instances(l.service)
	if err != nil {
		return nil, fmt.Errorf("list locks: %w", err)
	}
	held := map[string]bool{}
	for _, inst := range insts {
		held[inst.Meta[lockResourceMeta]] = true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for resource := range l.held {
		held[resource] = true
	}
	return held, nil
}

type discoverdLocks struct{ client *discoverd.Client }

func (d discoverdLocks) Register(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
	if strings.HasPrefix(inst.Addr, ":") && os.Getenv("EXTERNAL_IP") == "" {
		return nil, errors.New("EXTERNAL_IP is not set, so the jobs cannot be told apart")
	}
	return d.client.AddServiceAndRegisterInstance(service, inst)
}

func (d discoverdLocks) Instances(service string) ([]*discoverd.Instance, error) {
	insts, err := d.client.Service(service).Instances()
	if httphelper.IsObjectNotFoundError(err) {
		return nil, nil // Nobody has taken a lock yet.
	}
	return insts, err
}
