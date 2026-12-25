// Package pluginkittest has fakes for the tests of the plugins.
package pluginkittest

import (
	"errors"
	"sync"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// Discoverd is a pluginkit.LockBackend. Like the real one it keeps the index of
// an instance's first registration until the instance is gone.
type Discoverd struct {
	mu    sync.Mutex
	index uint64
	insts map[string]map[string]*discoverd.Instance
	down  bool
	stale []*discoverd.Instance
	lag   int
}

func (d *Discoverd) Register(service string, inst *discoverd.Instance) (func(), error) {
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
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.insts[service], key(inst))
	}, nil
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
}

func (d *Discoverd) Instances(service string) ([]*discoverd.Instance, error) {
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
// applied the latest writes.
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
			d.put(service, inst)
		}
	}
}
