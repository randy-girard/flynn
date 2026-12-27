package main

import (
	"bytes"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/overlay"
)

// engineBackWait is how long the flynn-host of an engine must have been registered without
// the engine before the engine is gone.
const engineBackWait = 30 * time.Second

// engineLeaseWait is how long an engine stays after flannel has lost the network of its host.
// flannel drops one by mistake when discoverd shows it an old list, and publishes it again
// within 30 seconds.
const engineLeaseWait = time.Minute

// engineRecheck is when a look tells whether the host of an engine went with it: both
// registrations end 10 seconds after their last heartbeat, which are 5 seconds apart. Tests
// shorten it.
var engineRecheck = 7 * time.Second

// awayEngines keeps the registrations of the engines whose flynn-host is away (NEW-256).
// flynn-host registers an engine and renews that every few seconds. When it is stopped,
// starts again or hangs, the registration ends, but the engine runs on, and no follower is
// promoted for that. An address that is not in flynn-net-data is closed to user jobs, so
// each new connection to the engine from another host would be dropped.
//
// Every engine can write and remove any registration, also one that flynn-host signed for
// another engine or for an earlier one with the same address. So there is one entry for
// each address, only the parts with a signature count, and the newest one stays. An entry is
// made only while the flynn-host of the address is registered, and goes with the node.
type awayEngines struct {
	mu    sync.Mutex
	known map[string]*knownEngine // by IP
}

type knownEngine struct {
	inst  *discoverd.Instance
	ip    net.IP
	since int64
	host  string // public IP of its host
	// These are about the time since its registration ended.
	away bool          // its host was not registered for a time
	back time.Duration // how long its host was registered
	seen time.Time     // the last look, if its host was registered then
	lost time.Time     // since when no host has its network
}

// clusterHosts is the hosts of the cluster at one time.
type clusterHosts struct {
	leases     []hostLease
	registered map[string]bool // public IP -> its flynn-host is registered
}

// hostLease is the network that the jobs of a host get their addresses from.
type hostLease struct {
	host    string // public IP
	network *net.IPNet
}

// of is the public IP of the host whose jobs get ip, or "" when no host has that network.
func (h *clusterHosts) of(ip net.IP) string {
	for _, l := range h.leases {
		if l.network.Contains(ip) {
			return l.host
		}
	}
	return ""
}

// with is insts, the registered engines, and those that are only not registered because
// their flynn-host is away. hosts is nil when nobody could say. signed says since when an
// engine has its address, and local whether a job of this host has it.
func (a *awayEngines) with(insts []*discoverd.Instance, hosts *clusterHosts, signed func(*discoverd.Instance) (int64, bool), local func(net.IP) bool, now time.Time) []*discoverd.Instance {
	a.mu.Lock()
	defer a.mu.Unlock()
	registered := make(map[string]bool, len(insts))
	for _, inst := range insts {
		ip := overlayInstanceIP(inst)
		if ip == nil || local(ip) {
			continue
		}
		since, ok := signed(inst)
		key := ip.String()
		e := a.known[key]
		if !ok || e != nil && since < e.since {
			continue
		}
		if e != nil && since == e.since {
			registered[key] = true
			e.away, e.back, e.seen, e.lost = false, 0, time.Time{}, time.Time{}
			continue
		}
		if hosts == nil {
			continue
		}
		host := hosts.of(ip)
		if !hosts.registered[host] {
			continue
		}
		registered[key] = true
		if a.known == nil {
			a.known = make(map[string]*knownEngine)
		}
		a.known[key] = &knownEngine{
			inst:  &discoverd.Instance{Addr: net.JoinHostPort(key, netpolicy.DummyPort), Proto: "tcp", Meta: netpolicy.SignedDatastoreMeta(inst.Meta)},
			ip:    ip,
			since: since,
			host:  host,
		}
	}
	out := slices.Clone(insts)
	for key, e := range a.known {
		if registered[key] {
			continue
		}
		if hosts == nil {
			// Its host was there without it: that is no doubt about this engine.
			if e.away || e.seen.IsZero() {
				e.seen = time.Time{}
				out = append(out, e.inst)
			}
			continue
		}
		switch host := hosts.of(e.ip); {
		case host == e.host:
			e.lost = time.Time{}
		case host != "":
			delete(a.known, key)
			continue
		case e.lost.IsZero():
			e.lost = now
		case now.Sub(e.lost) >= engineLeaseWait:
			delete(a.known, key)
			continue
		}
		switch {
		case !hosts.registered[e.host]:
			e.away, e.seen = true, time.Time{}
		default:
			if !e.seen.IsZero() {
				e.back += now.Sub(e.seen)
			}
			e.seen = now
		}
		if e.back >= engineBackWait {
			delete(a.known, key)
		} else if e.away {
			out = append(out, e.inst)
		}
	}
	return out
}

// clusterHosts asks discoverd for the hosts. It is nil without an answer.
func (p *netPolicy) clusterHosts(client *discoverd.Client) *clusterHosts {
	list, err := client.Service("flynn-host").Instances()
	if err != nil && !discoverd.IsNotFound(err) {
		return nil
	}
	meta, err := client.Service("flannel").GetMeta()
	if err != nil || len(bytes.TrimSpace(meta.Data)) == 0 {
		return nil
	}
	leases, err := overlay.Leases(meta.Data)
	if err != nil {
		p.log.Error("read the networks of the hosts", "err", err)
		return nil
	}
	h := &clusterHosts{registered: make(map[string]bool, len(list))}
	for _, l := range leases {
		if _, network, err := net.ParseCIDR(l.CIDR); err == nil {
			h.leases = append(h.leases, hostLease{l.PublicIP, network})
		}
	}
	for _, inst := range list {
		if inst.Meta["shutdown"] == "" {
			h.registered[inst.Host()] = true
		}
	}
	return h
}

// engines is the engines of the cluster: the registrations in flynn-net-data and the ones
// that awayEngines keeps. No registration at all is no error.
func (p *netPolicy) engines(client *discoverd.Client) ([]*discoverd.Instance, error) {
	insts, err := client.Service(netpolicy.ServiceData).Instances()
	if err != nil && !discoverd.IsNotFound(err) {
		return nil, err
	}
	key := p.hostKey()
	signed := func(inst *discoverd.Instance) (int64, bool) {
		return netpolicy.DatastoreSigned(inst.Meta, key, overlayInstanceIP(inst))
	}
	return p.away.with(insts, p.clusterHosts(client), signed, p.isLocalIP, p.now()), nil
}

// engineEnded reports whether the address of an engine whose registration ended must leave
// the sets. If its host is still there, that may only end a few seconds later: then a second
// look puts the engine back.
func (p *netPolicy) engineEnded(client *discoverd.Client, inst *discoverd.Instance) bool {
	ip := overlayInstanceIP(inst)
	insts, err := p.engines(client)
	if err != nil || slices.ContainsFunc(insts, func(i *discoverd.Instance) bool { return ip.Equal(overlayInstanceIP(i)) }) {
		return false // the next sync says
	}
	p.recheckEngines(client)
	return true
}

// recheckEngines looks at the engines again after engineRecheck, and once more when another
// one ended before that.
func (p *netPolicy) recheckEngines(client *discoverd.Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rechecks++; p.rechecks > 1 {
		return
	}
	time.AfterFunc(engineRecheck, func() {
		p.mu.Lock()
		more := p.rechecks > 1
		p.rechecks = 0
		p.mu.Unlock()
		if more {
			p.recheckEngines(client)
		}
		p.nudgeDatastorePeers()
		if err := p.syncSet(client, netpolicy.ServiceData); err != nil {
			p.log.Error("sync ipset", "service", netpolicy.ServiceData, "err", err)
		}
	})
}
