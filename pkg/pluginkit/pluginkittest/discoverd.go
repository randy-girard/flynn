// Package pluginkittest has fakes for the tests of the plugins.
package pluginkittest

import (
	"errors"
	"sync"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// Discoverd is a pluginkit.LockBackend. Like the real one it keeps the index of
// an instance's first registration until the instance is gone.
type Discoverd struct {
	// OnCall, if set, runs before each "instances" and "close" call. Set it
	// while no other goroutine uses the Discoverd.
	OnCall func(call string)

	mu    sync.Mutex
	index uint64
	insts map[string]map[string]*discoverd.Instance
	down  bool
	stale []*discoverd.Instance
	lag   int
	// closed has the instances that no longer send heartbeats.
	closed map[string]bool
	metas  map[string]discoverd.ServiceMeta
	writes int
}

func (d *Discoverd) Register(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down {
		return nil, errors.New("discoverd unavailable")
	}
	if inst.Proto == "" || inst.Addr == "" {
		return nil, errors.New("discoverd: invalid instance")
	}
	inst = clone(inst)
	d.put(service, inst)
	return &registration{d: d, service: service, inst: inst}, nil
}

type registration struct {
	d       *Discoverd
	service string
	inst    *discoverd.Instance
}

func (r *registration) Addr() string { return r.inst.Addr }

func (r *registration) SetClient(*discoverd.Client) {}

// SetMeta registers the instance again, which brings an expired one back.
func (r *registration) SetMeta(meta map[string]string) error {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if r.d.down {
		return errors.New("discoverd unavailable")
	}
	r.inst.Meta = meta
	r.d.put(r.service, clone(r.inst))
	return nil
}

// Close ends the heartbeats. While discoverd is down the instance stays there
// until it expires.
func (r *registration) Close() error {
	r.d.called("close")
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if r.d.closed == nil {
		r.d.closed = map[string]bool{}
	}
	r.d.closed[r.service+"/"+key(r.inst)] = true
	if !r.d.down {
		delete(r.d.insts[r.service], key(r.inst))
	}
	return nil
}

func clone(inst *discoverd.Instance) *discoverd.Instance {
	return &discoverd.Instance{Addr: inst.Addr, Proto: inst.Proto, Meta: inst.Meta, Index: inst.Index}
}

func key(inst *discoverd.Instance) string { return inst.Proto + "-" + inst.Addr }

func (d *Discoverd) put(service string, inst *discoverd.Instance) {
	if d.insts == nil {
		d.insts = map[string]map[string]*discoverd.Instance{}
	}
	if d.insts[service] == nil {
		d.insts[service] = map[string]*discoverd.Instance{}
	}
	d.index++
	inst.Index = d.index
	if prev := d.insts[service][key(inst)]; prev != nil {
		inst.Index = prev.Index
	}
	d.insts[service][key(inst)] = inst
	delete(d.closed, service+"/"+key(inst))
}

func (d *Discoverd) called(call string) {
	if d.OnCall != nil {
		d.OnCall(call)
	}
}

func (d *Discoverd) Instances(service string) ([]*discoverd.Instance, error) {
	d.called("instances")
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down {
		return nil, errors.New("discoverd unavailable")
	}
	if d.lag > 0 {
		d.lag--
		return d.stale, nil
	}
	var out []*discoverd.Instance
	for _, inst := range d.insts[service] {
		out = append(out, clone(inst))
	}
	return out, nil
}

// SetDown makes every call fail, or work again.
func (d *Discoverd) SetDown(down bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.down = down
}

// Lag makes the next n reads answer with insts, as a server does that has not
// applied the latest writes. A server that is cut off from the others answers
// like that for as long as it is, also with instances that have expired.
func (d *Discoverd) Lag(n int, insts ...*discoverd.Instance) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lag, d.stale = n, insts
}

// Expire removes the instances of the job at addr, as discoverd does without
// heartbeats. The returned func is the job's next heartbeat: it registers them
// again, with new indexes.
func (d *Discoverd) Expire(service, addr string) (back func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var gone []*discoverd.Instance
	for k, inst := range d.insts[service] {
		if inst.Addr == addr {
			gone = append(gone, inst)
			delete(d.insts[service], k)
		}
	}
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, inst := range gone {
			if !d.closed[service+"/"+key(inst)] {
				d.put(service, clone(inst))
			}
		}
	}
}

// Meta is the meta of a service (pluginkit.SightingStore). It stays when the
// instances of the service go.
func (d *Discoverd) Meta(service string) *ServiceMeta { return &ServiceMeta{d, service} }

// MetaWrites is how often the meta of any service was written.
func (d *Discoverd) MetaWrites() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.writes
}

type ServiceMeta struct {
	d       *Discoverd
	service string
}

func (m *ServiceMeta) GetMeta() (*discoverd.ServiceMeta, error) {
	m.d.mu.Lock()
	defer m.d.mu.Unlock()
	if m.d.down {
		return nil, errors.New("discoverd unavailable")
	}
	meta, ok := m.d.metas[m.service]
	if !ok {
		return nil, httphelper.JSONError{Code: httphelper.ObjectNotFoundErrorCode, Message: "service meta not found"}
	}
	return &meta, nil
}

func (m *ServiceMeta) SetMeta(meta *discoverd.ServiceMeta) error {
	m.d.mu.Lock()
	defer m.d.mu.Unlock()
	if m.d.down {
		return errors.New("discoverd unavailable")
	}
	if m.d.metas[m.service].Index != meta.Index {
		return httphelper.PreconditionFailedErr("wrong index provided")
	}
	if m.d.metas == nil {
		m.d.metas = map[string]discoverd.ServiceMeta{}
	}
	m.d.index++
	m.d.writes++
	meta.Index = m.d.index
	m.d.metas[m.service] = *meta
	return nil
}
