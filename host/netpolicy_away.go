package main

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

const (
	// engineAwayWindow is how long after an engine its host can go and take it along. Both
	// registrations end 10 seconds after their last heartbeat, which are 5 seconds apart.
	engineAwayWindow = 30 * time.Second
	// engineBackWait is how long a flynn-host that is back has to register its engines.
	engineBackWait = 30 * time.Second
	// engineAwayLimit is flannel's lease of the network of a host. After it another host
	// can have the network.
	engineAwayLimit = 24 * time.Hour
)

// engineRecheck is when a look tells whether the host of an engine went with it. Tests
// shorten it.
var engineRecheck = 7 * time.Second

// awayEngines keeps the registrations of the engines whose flynn-host is away (NEW-256).
// flynn-host registers an engine and renews that every few seconds. When it is stopped,
// starts again or hangs, the registration ends, but the engine runs on, and no follower is
// promoted for that. An address that is not in flynn-net-data is closed to user jobs, so
// each new connection to the engine from another host would be dropped.
type awayEngines struct {
	mu    sync.Mutex
	known map[string]*knownEngine // by address
}

type knownEngine struct {
	inst *discoverd.Instance
	host string
	gone time.Time // when its registration ended, or zero
	away bool      // its host was not registered after that
	back time.Time // when the host was registered again, or zero
}

// with is insts, the registered engines, and those that are only not registered because
// their host is away. hosts is nil when nobody could say which hosts are registered.
func (a *awayEngines) with(insts []*discoverd.Instance, hosts map[string]bool, keep func(*discoverd.Instance) bool, now time.Time) []*discoverd.Instance {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.known == nil {
		a.known = make(map[string]*knownEngine)
	}
	registered := make(map[string]bool, len(insts))
	for _, inst := range insts {
		if inst == nil {
			continue
		}
		registered[inst.Addr] = true
		delete(a.known, inst.Addr)
		if host, err := cluster.ExtractHostID(inst.Meta["job.id"]); err == nil && keep(inst) {
			a.known[inst.Addr] = &knownEngine{inst: inst, host: host}
		}
	}
	var kept []*discoverd.Instance
	for addr, e := range a.known {
		if registered[addr] {
			continue
		}
		if e.gone.IsZero() {
			e.gone = now
		}
		switch {
		case hosts == nil:
		case !hosts[e.host]:
			e.away, e.back = true, time.Time{}
		case e.away && e.back.IsZero():
			e.back = now
		}
		switch {
		case now.Sub(e.gone) >= engineAwayLimit,
			!e.away && now.Sub(e.gone) >= engineAwayWindow,
			!e.back.IsZero() && now.Sub(e.back) >= engineBackWait:
			delete(a.known, addr)
		case e.away || hosts == nil:
			kept = append(kept, e.inst)
		}
	}
	slices.SortFunc(kept, func(a, b *discoverd.Instance) int { return cmp.Compare(a.Addr, b.Addr) })
	return append(slices.Clone(insts), kept...)
}

// engines is the engines of the cluster: the registrations in flynn-net-data and the ones
// that awayEngines keeps. No registration at all is no error.
func (p *netPolicy) engines(client *discoverd.Client) ([]*discoverd.Instance, error) {
	insts, err := client.Service(netpolicy.ServiceData).Instances()
	if err != nil && !discoverd.IsNotFound(err) {
		return nil, err
	}
	var hosts map[string]bool
	if list, err := client.Service("flynn-host").Instances(); err == nil || discoverd.IsNotFound(err) {
		hosts = make(map[string]bool, len(list))
		for _, h := range list {
			if h.Meta["shutdown"] == "" {
				hosts[h.Meta["id"]] = true
			}
		}
	}
	key := p.hostKey()
	// An engine can register any address, but only for as long as it runs.
	signed := func(inst *discoverd.Instance) bool {
		_, ok := netpolicy.DatastoreSigned(inst.Meta, key, overlayInstanceIP(inst))
		return ok || key == ""
	}
	return p.away.with(insts, hosts, signed, p.now()), nil
}

// engineEnded reports whether an engine whose registration ended must leave the sets. If
// its host is still there, that may only end a few seconds later: then a second look puts
// the engine back.
func (p *netPolicy) engineEnded(client *discoverd.Client, inst *discoverd.Instance) bool {
	insts, err := p.engines(client)
	if err != nil || slices.ContainsFunc(insts, func(i *discoverd.Instance) bool { return i != nil && i.Addr == inst.Addr }) {
		return false // the next sync says
	}
	if p.rechecking.CompareAndSwap(false, true) {
		time.AfterFunc(engineRecheck, func() {
			p.rechecking.Store(false)
			p.nudgeDatastorePeers()
			if err := p.syncSet(client, netpolicy.ServiceData); err != nil {
				p.log.Error("sync ipset", "service", netpolicy.ServiceData, "err", err)
			}
		})
	}
	return true
}
