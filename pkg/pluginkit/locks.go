package pluginkit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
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
)

// LockBackend is the part of discoverd that Locks uses. Tests use
// pluginkittest.Discoverd.
type LockBackend interface {
	// Register adds inst and keeps it alive until the returned func.
	Register(service string, inst *discoverd.Instance) (func(), error)
	Instances(service string) ([]*discoverd.Instance, error)
}

// Locks makes the API jobs of a plugin exclude each other when they change a
// resource (scale, upgrade, failover, repair). A job registers an instance for
// the resource; the oldest one holds the lock, the rule discoverd uses for its
// leaders. The lock belongs to the job that does the work: it survives a change
// of the plugin's leader, needs no time limit, and goes with the job's
// heartbeats (about 10 seconds) when the job dies.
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

// NewLocks returns the locks that all jobs of a plugin share under service,
// for example "clickhouse-plugin-locks".
func NewLocks(service string, client *discoverd.Client) *Locks {
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	return NewLocksWith(service, discoverdLocks{client}, ":"+port, 10*time.Second, 200*time.Millisecond)
}

// NewLocksWith is NewLocks for tests. addr is the address of this job, wait is
// how long Acquire and Check ask a discoverd that does not answer.
func NewLocksWith(service string, backend LockBackend, addr string, wait, poll time.Duration) *Locks {
	return &Locks{service: service, backend: backend, addr: addr, wait: wait, poll: poll, held: map[string]*Lock{}}
}

// Lock is a held lock.
type Lock struct {
	l        *Locks
	resource string
	token    string
	index    uint64
	drop     func()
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
	drop, err := l.backend.Register(l.service, &discoverd.Instance{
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
	k.drop = drop
	// A discoverd server may lag, but one that shows this registration also
	// shows every older one.
	mine, oldest, err := k.look(func(mine, _ *discoverd.Instance) bool { return mine != nil })
	if err == nil && mine == nil {
		err = errors.New("discoverd does not show the registration")
	}
	if err != nil {
		k.Release()
		return nil, fmt.Errorf("lock %s: %w", resource, err)
	}
	if oldest != mine {
		k.Release()
		return nil, ErrLocked
	}
	k.index = mine.Index
	return k, nil
}

// Check tells whether this job still holds the lock. It fails when discoverd
// does not answer. A job that was gone from discoverd and came back has lost
// the lock for good, also when nobody holds it now.
func (k *Lock) Check() error {
	// A server that lags can miss this registration, or still show an older one
	// that is gone. It never shows a new index too early.
	mine, oldest, err := k.look(func(mine, oldest *discoverd.Instance) bool {
		return mine != nil && (mine == oldest || mine.Index != k.index)
	})
	if err != nil {
		return fmt.Errorf("lock %s: %w", k.resource, err)
	}
	if mine == nil || mine != oldest || mine.Index != k.index {
		return ErrLockLost
	}
	return nil
}

// look returns this job's registration and the oldest one of the resource, as
// soon as discoverd answers and enough says that the answer will do.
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
		if err == nil && enough(mine, oldest) || time.Now().After(deadline) {
			return mine, oldest, err
		}
		time.Sleep(k.l.poll)
	}
}

// Release gives the lock back. It can be called more than once.
func (k *Lock) Release() {
	k.once.Do(func() {
		// The registration goes first: this process must not acquire again while
		// the old one still stands.
		k.drop()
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

func (d discoverdLocks) Register(service string, inst *discoverd.Instance) (func(), error) {
	hb, err := d.client.AddServiceAndRegisterInstance(service, inst)
	if err != nil {
		return nil, err
	}
	return func() { _ = hb.Close() }, nil
}

func (d discoverdLocks) Instances(service string) ([]*discoverd.Instance, error) {
	insts, err := d.client.Service(service).Instances()
	if httphelper.IsObjectNotFoundError(err) {
		return nil, nil // Nobody has taken a lock yet.
	}
	return insts, err
}
