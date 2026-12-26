package pluginkit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/random"
)

// The states of a Run. A resource without a run has the state "".
const (
	RunRunning = "running"
	RunDone    = "done"
	RunFailed  = "failed"
)

// Run is a change of a resource that takes longer than a request may, such as a
// scale.
type Run struct {
	State    string `json:"state"`
	Target   int    `json:"target"`
	Previous int    `json:"previous"`
	// Message is a warning while the run goes on, and the reason when it failed.
	Message string    `json:"message,omitempty"`
	Started time.Time `json:"started"`
}

const (
	runResourceMeta = "FLYNN_RUN_RESOURCE"
	runJobMeta      = "FLYNN_RUN_JOB"
	runMeta         = "FLYNN_RUN"

	runMessageMax = 1000
	// runShareWait is how long Start and end wait for discoverd.
	runShareWait  = 5 * time.Second
	runShareRetry = time.Second
)

// Runs tells every API job of a plugin how the last run of a resource goes. A
// request for it can reach another job than the one that does the work, so the
// jobs share it through discoverd. It goes with the heartbeats of its job: a run
// whose job died has the state "".
//
// Runs does not keep two runs of a resource apart. The caller holds the lock of
// the resource (Locks) for as long as a run goes.
type Runs struct {
	service string
	backend LockBackend
	addr    string
	keep    time.Duration
	job     string

	mu  sync.Mutex
	own map[string]*ownRun
}

type ownRun struct {
	resource string
	run      Run // Runs.mu
	version  int // Runs.mu, counts the changes of run

	share sync.Mutex
	hb    discoverd.Heartbeater
}

// NewRuns returns the runs that all jobs of a plugin share under service, for
// example "clickhouse-plugin-scales". A process makes one: discoverd cannot tell
// two registrations of one address apart. An ended run is kept for an hour.
func NewRuns(service string, client *discoverd.Client) *Runs {
	return NewRunsWith(service, discoverdLocks{client}, jobAddr(), time.Hour)
}

// NewRunsWith is NewRuns for tests, one per job. Without a backend only this
// process knows its runs.
func NewRunsWith(service string, backend LockBackend, addr string, keep time.Duration) *Runs {
	return &Runs{service: service, backend: backend, addr: addr, keep: keep, job: random.Hex(16), own: map[string]*ownRun{}}
}

// jobAddr is the address of this job without the IP, which discoverd's client adds.
func jobAddr() string {
	if port := os.Getenv("PORT"); port != "" {
		return ":" + port
	}
	return ":3000"
}

// Start notes that run goes on now. The caller calls end once, with RunDone or
// RunFailed. Neither fails: the work matters more than the news about it.
func (r *Runs) Start(resource string, run Run) (end func(state, message string)) {
	run.State, run.Started = RunRunning, time.Now().UTC()
	r.mu.Lock()
	o := r.own[resource]
	if o == nil {
		o = &ownRun{resource: resource}
		r.own[resource] = o
	}
	r.mu.Unlock()
	r.set(o, run)
	return func(state, message string) {
		run.State, run.Message = state, message
		version := r.set(o, run)
		time.AfterFunc(r.keep, func() { r.forget(o, version) })
	}
}

func (r *Runs) set(o *ownRun, run Run) (version int) {
	if len(run.Message) > runMessageMax {
		run.Message = strings.ToValidUTF8(run.Message[:runMessageMax], "")
	}
	r.mu.Lock()
	r.own[o.resource] = o
	o.run = run
	o.version++
	version = o.version
	r.mu.Unlock()
	tried := make(chan struct{})
	go func() {
		ok := r.publish(o, version)
		close(tried)
		for deadline := time.Now().Add(r.keep); !ok && time.Now().Before(deadline); ok = r.publish(o, version) {
			time.Sleep(runShareRetry)
		}
	}()
	select {
	case <-tried:
	case <-time.After(runShareWait):
	}
	return version
}

// publish shares o as it is in version. It is true when there is nothing left to do.
func (r *Runs) publish(o *ownRun, version int) bool {
	o.share.Lock()
	defer o.share.Unlock()
	r.mu.Lock()
	run, current := o.run, o.version == version
	r.mu.Unlock()
	if !current || r.backend == nil {
		return true
	}
	raw, err := json.Marshal(run)
	if err != nil {
		return true
	}
	meta := map[string]string{runResourceMeta: o.resource, runJobMeta: r.job, runMeta: string(raw)}
	if o.hb != nil {
		return o.hb.SetMeta(meta) == nil
	}
	sum := sha256.Sum256([]byte(o.resource))
	hb, err := r.backend.Register(r.service, &discoverd.Instance{
		Addr: r.addr,
		// As in Locks: the id is made of proto and address.
		Proto: "run" + hex.EncodeToString(sum[:8]),
		Meta:  meta,
	})
	if err != nil {
		return false
	}
	o.hb = hb
	return true
}

func (r *Runs) forget(o *ownRun, version int) {
	o.share.Lock()
	defer o.share.Unlock()
	r.mu.Lock()
	current := o.version == version
	if current {
		o.version++
		delete(r.own, o.resource)
	}
	r.mu.Unlock()
	if current && o.hb != nil {
		_ = o.hb.Close()
		o.hb = nil
	}
}

// Get returns the last run of resource. The state is "" when there is none. An
// error means that nobody can tell.
func (r *Runs) Get(resource string) (Run, error) {
	var insts []*discoverd.Instance
	var err error
	if r.backend != nil {
		insts, err = r.backend.Instances(r.service)
	}
	var last Run
	r.mu.Lock()
	if o := r.own[resource]; o != nil {
		last = o.run
	}
	r.mu.Unlock()
	if last.State == RunRunning {
		return last, nil
	}
	if err != nil {
		return Run{}, fmt.Errorf("read how the last change of %s goes: %w", resource, err)
	}
	for _, inst := range insts {
		// What this job shares can be older than what it knows.
		if inst.Meta[runResourceMeta] != resource || inst.Meta[runJobMeta] == r.job {
			continue
		}
		var run Run
		if json.Unmarshal([]byte(inst.Meta[runMeta]), &run) != nil {
			continue
		}
		if (run.State == RunRunning) != (last.State == RunRunning) {
			if run.State == RunRunning {
				last = run
			}
			continue
		}
		if run.Started.After(last.Started) {
			last = run
		}
	}
	return last, nil
}
