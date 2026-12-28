package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/randy-girard/flynn/bootstrap/discovery"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/overlay"
)

// engineBackWait is how long the flynn-host of an engine must have been registered without
// the engine before the engine is gone, when that flynn-host did not say so. It is longer than
// the time between the ends of both registrations, and shorter than the two minutes for which
// the address is held back from other jobs (ipReleaseQuarantine).
const engineBackWait = 30 * time.Second

// engineLeaseWait is how long an engine stays after flannel has lost the network of its host.
// flannel drops one by mistake when discoverd shows it an old list, and publishes it again
// within 30 seconds.
const engineLeaseWait = time.Minute

// awayEngines keeps the registrations of the engines whose flynn-host is away (NEW-256).
// flynn-host registers an engine and renews that every few seconds. When it is stopped,
// starts again or hangs, the registration ends, but the engine runs on, and no follower is
// promoted for that. An address that is not in flynn-net-data is closed to user jobs, so
// each new connection to the engine from another host would be dropped.
//
// The registration of the flynn-host ends too, but up to 7 seconds before or after: both end
// 10 seconds after they were renewed, and each is renewed every 3 to 5 seconds. So a
// registration that ends says nothing about the engine (NEW-258). An engine is gone when its
// flynn-host signed that (netpolicy.MetaDatastoreEnded), or was there without it for
// engineBackWait: one from before that signature, or one that could not write it, or this host
// did not watch at that moment.
//
// Every engine can write and remove any registration, also one that flynn-host signed for
// another engine or for an earlier one with the same address. So there is one entry for
// each address, only the parts with a signature count, and the newest one stays. An entry is
// made only while the flynn-host of the address is registered, and goes with the node.
type awayEngines struct {
	mu    sync.Mutex
	known map[string]*knownEngine // by IP
	// last is the newest engine of each address, by IP. When it has ended, a list from a
	// discoverd that is behind can still have its registration. An end from before it is a
	// copy that somebody kept.
	last map[string]lastEngine
	// stored is what is in the file, and looked the time of the last look at all engines and
	// hosts: see netPolicy.keepEngines.
	stored []byte
	looked time.Time
}

type lastEngine struct {
	since int64
	ended bool
}

type knownEngine struct {
	inst  *discoverd.Instance
	ip    net.IP
	since int64
	host  string // public IP of its host
	// These are about the time since its registration ended.
	away bool          // its host was not registered for a time
	back time.Duration // how long its host was registered, after that if it was away
	seen time.Time     // the last look, if its host was registered then
	lost time.Time     // since when no host has its network
}

func newKnownEngine(ip net.IP, meta map[string]string, since int64, host string) *knownEngine {
	return &knownEngine{
		inst:  &discoverd.Instance{Addr: net.JoinHostPort(ip.String(), netpolicy.DummyPort), Proto: "tcp", Meta: meta},
		ip:    ip,
		since: since,
		host:  host,
	}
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
	if hosts != nil {
		a.looked = now
	}
	out := slices.DeleteFunc(slices.Clone(insts), func(inst *discoverd.Instance) bool {
		since, ok := signed(inst)
		return ok && a.isEnded(overlayInstanceIP(inst), since)
	})
	registered := make(map[string]bool, len(out))
	for _, inst := range out {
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
		a.known[key] = newKnownEngine(ip, netpolicy.SignedDatastoreMeta(inst.Meta), since, host)
	}
	for key, e := range a.known {
		if registered[key] {
			continue
		}
		if hosts == nil {
			e.seen = time.Time{}
			out = append(out, e.inst)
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
			if !e.away {
				e.away, e.back = true, 0
			}
			e.seen = time.Time{}
		default:
			if !e.seen.IsZero() {
				e.back += now.Sub(e.seen)
			}
			e.seen = now
			if e.back >= engineBackWait {
				delete(a.known, key)
				continue
			}
		}
		out = append(out, e.inst)
	}
	return out
}

// saw notes a signed registration of the engine that has ip since then, and reports whether
// that engine was the last one with the address and has ended.
func (a *awayEngines) saw(ip net.IP, since int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := ip.String()
	if last, ok := a.last[key]; !ok || since > last.since {
		a.setLast(key, lastEngine{since: since})
	}
	return a.isEnded(ip, since)
}

// end forgets the engine that had ip since then, and reports whether it did. An engine of
// another host counts only when this one saw it, and no newer one with the address: every
// engine can write the end of an earlier one over the registration of the one that runs.
func (a *awayEngines) end(ip net.IP, since int64, own bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := ip.String()
	if last, ok := a.last[key]; !own && (!ok || since < last.since) {
		return false
	}
	a.setLast(key, lastEngine{since: since, ended: true})
	delete(a.known, key)
	return true
}

// The caller of setLast and isEnded has the lock.
func (a *awayEngines) setLast(key string, last lastEngine) {
	if a.last == nil {
		a.last = make(map[string]lastEngine)
	}
	a.last[key] = last
}

func (a *awayEngines) isEnded(ip net.IP, since int64) bool {
	return a.last[ip.String()] == lastEngine{since: since, ended: true}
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
	insts = slices.DeleteFunc(insts, p.engineOver)
	key := p.hostKey()
	signed := func(inst *discoverd.Instance) (int64, bool) {
		if inst.Meta[netpolicy.MetaDatastoreEnded] != "" {
			return 0, false // an end that does not count says nothing
		}
		return netpolicy.DatastoreSigned(inst.Meta, key, overlayInstanceIP(inst))
	}
	insts = p.away.with(insts, p.clusterHosts(client), signed, p.isLocalIP, p.now())
	p.keepEngines()
	return insts, nil
}

// storedEngine is an entry of enginesFile, by the IP of the engine. Meta has the signature of
// its flynn-host, so an entry that somebody changed does not count.
type storedEngine struct {
	Meta map[string]string `json:"meta"`
	Host string            `json:"host"`
	Back time.Duration     `json:"back,omitempty"`
}

// loadEngines reads what this flynn-host knew before it was stopped (CORE-104). An engine whose
// own flynn-host is away now has no registration, and is only known from here.
//
// Nobody looked since then. An engine can have ended right after the last look, and another job
// can have its address when ipReleaseQuarantine is over. So an older file opens nothing, and in
// a newer one the time without a look counts like one in which the flynn-host of the engine was
// there without it.
func (p *netPolicy) loadEngines() {
	if p.enginesFile == "" {
		return
	}
	raw, err := os.ReadFile(p.enginesFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var stored map[string]storedEngine
	var looked time.Time
	if err == nil {
		err = json.Unmarshal(raw, &stored)
	}
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(p.enginesFile); err == nil {
			looked = info.ModTime()
		}
	}
	if err != nil {
		p.log.Error("read the known datastore engines; one whose flynn-host is away stays closed until that is back", "file", p.enginesFile, "err", err)
		return
	}
	age := p.now().Sub(looked)
	if age < 0 || age >= ipReleaseQuarantine {
		if len(stored) > 0 {
			p.log.Info("the known datastore engines are too old; one whose flynn-host is away stays closed until that is back", "file", p.enginesFile, "age", age)
		}
		return
	}
	p.away.restore(stored, p.hostKey(), looked, age)
}

// keepEngines writes the known engines when they are not the ones in the file. The time of the
// file is the one of the last look.
func (p *netPolicy) keepEngines() {
	if p.enginesFile == "" {
		return
	}
	if err := p.away.store(p.enginesFile); err != nil {
		p.log.Error("store the known datastore engines", "file", p.enginesFile, "err", err)
	}
}

func (a *awayEngines) restore(stored map[string]storedEngine, key string, looked time.Time, age time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.looked = looked
	for addr, e := range stored {
		ip := net.ParseIP(addr)
		since, ok := netpolicy.DatastoreSigned(e.Meta, key, ip)
		if ip == nil || !ok {
			continue
		}
		if a.known == nil {
			a.known = make(map[string]*knownEngine)
		}
		known := newKnownEngine(ip, e.Meta, since, e.Host)
		// away, because back must not begin again when its flynn-host goes away now.
		known.away, known.back = true, e.Back+age
		a.known[ip.String()] = known
		a.setLast(ip.String(), lastEngine{since: since})
	}
}

func (a *awayEngines) store(file string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	stored := make(map[string]storedEngine, len(a.known))
	for addr, e := range a.known {
		stored[addr] = storedEngine{Meta: e.inst.Meta, Host: e.host, Back: e.back}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, a.stored) {
		if err := discovery.WriteFile(file, raw); err != nil {
			return err
		}
		a.stored = raw
	}
	if a.looked.IsZero() {
		return nil // then there is no engine in it
	}
	return os.Chtimes(file, a.looked, a.looked)
}

// engineOver reports whether inst is the registration of an engine that has ended, as its
// flynn-host signed here or before.
func (p *netPolicy) engineOver(inst *discoverd.Instance) bool {
	ip := overlayInstanceIP(inst)
	if ip == nil {
		return false
	}
	key := p.hostKey()
	if since, ok := netpolicy.DatastoreEnded(inst.Meta, key, ip); ok {
		return p.away.end(ip, since, false)
	}
	since, ok := netpolicy.DatastoreSigned(inst.Meta, key, ip)
	return ok && p.away.saw(ip, since)
}

// engineEnded reports whether the address of an engine whose registration ended must leave
// the sets at once.
func (p *netPolicy) engineEnded(client *discoverd.Client, inst *discoverd.Instance) bool {
	ip := overlayInstanceIP(inst)
	insts, err := p.engines(client)
	// Without an answer the next sync says.
	return err == nil && !slices.ContainsFunc(insts, func(i *discoverd.Instance) bool { return ip.Equal(overlayInstanceIP(i)) })
}
