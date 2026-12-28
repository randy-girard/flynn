package main

import (
	"errors"
	"fmt"
	"io/ioutil"
	"maps"
	"math"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/inconshreveable/log15"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// netPolicy tracks overlay IPs in discoverd (cluster-wide) and mirrors them
// into ipsets so iptables can isolate user jobs on every host.
type pendingIP struct {
	job *host.Job
	ip  net.IP
	// since is when this flynn-host learned that the job has the address.
	since time.Time
	// services is the add-ons of a user job (netpolicy.AttachedDatastores).
	services []string
}

type netPolicy struct {
	log log15.Logger

	mu       sync.Mutex
	local    map[string]discoverd.Heartbeater // job ID → heartbeat
	pending  map[string]pendingIP
	inflight map[string]struct{} // job IDs with a registration in progress
	client   *discoverd.Client
	// sent is the metadata of each registration in local, or what an engine wrote over it.
	sent map[string]map[string]string
	// overlay is the network of all jobs, or nil before the network is set up.
	// overlayTold is whether flannel reported it (overlayNetwork).
	overlay     *net.IPNet
	overlayTold bool
	// hostKey is the key of the host API. Every flynn-host has it, and no
	// engine (netpolicy.MetaDatastoreSig).
	hostKey func() string
	// unsigned is the registrations of engines without a signature that are in
	// the log already. Only syncDatastorePeers uses it.
	unsigned map[string]bool

	// addSetIP, delSetIP, replaceSetPairs and registerInstance are the ones of
	// iptables and the discoverd client's AddServiceAndRegisterInstance; tests
	// replace them.
	addSetIP         func(set string, ip net.IP) error
	delSetIP         func(set string, ip net.IP) error
	replaceSetPairs  func(set string, pairs [][2]net.IP) error
	registerInstance func(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error)

	// dataPeersChanged asks syncDatastorePeersLoop to rebuild the
	// datastore peer pair set (a local engine started or stopped, or a
	// flynn-net-data instance changed).
	dataPeersChanged chan struct{}
	// replaceSetIPs is iptables.ReplaceSetIPs for the platform Postgres
	// set; tests replace it.
	replaceSetIPs func(set string, ips []net.IP) error
	// away has the engines of the hosts whose flynn-host is away.
	away awayEngines
	now  func() time.Time
	// enginesFile keeps them for the next start. Empty keeps nothing.
	enginesFile string
	// replaceEnginePorts is iptables.ReplaceSetPorts for the client ports of
	// the engines that Flynn has no port list for; tests replace it.
	replaceEnginePorts func(set string, ports []netpolicy.EnginePort) error
	// userEngines is which user jobs may open which engines.
	userEngines userEngines
}

func newNetPolicy(log log15.Logger) *netPolicy {
	return &netPolicy{
		log:      log.New("component", "netpolicy"),
		local:    make(map[string]discoverd.Heartbeater),
		sent:     make(map[string]map[string]string),
		pending:  make(map[string]pendingIP),
		inflight: make(map[string]struct{}),
		addSetIP: iptables.AddSetIP,
		delSetIP: iptables.DelSetIP,
		hostKey:  func() string { return "" },
		now:      time.Now,

		dataPeersChanged:   make(chan struct{}, 1),
		replaceSetIPs:      iptables.ReplaceSetIPs,
		replaceSetPairs:    iptables.ReplaceSetPairs,
		replaceEnginePorts: iptables.ReplaceSetPorts,
		userEngines: userEngines{
			replace: iptables.ReplaceUserEngines,
			drop:    iptables.DropUserEngines,
			close:   iptables.CloseDatastores,
		},
	}
}

// nudgeDatastorePeers asks for a peer set rebuild without blocking.
func (p *netPolicy) nudgeDatastorePeers() {
	select {
	case p.dataPeersChanged <- struct{}{}:
	default:
	}
}

func (p *netPolicy) Start(client *discoverd.Client) {
	if client == nil {
		return
	}
	p.mu.Lock()
	if p.client != nil {
		p.mu.Unlock()
		return
	}
	p.client = client
	p.loadEngines()
	if p.registerInstance == nil {
		p.registerInstance = client.AddServiceAndRegisterInstance
	}
	pending := make([]pendingIP, 0, len(p.pending))
	for _, e := range p.pending {
		pending = append(pending, e)
	}
	p.mu.Unlock()

	for _, e := range pending {
		p.register(e)
	}
	for _, svc := range iptables.IsolationSets() {
		go p.watch(svc)
	}
	go p.syncDatastorePeersLoop(client)
	watchServiceSets(client, p.log)
}

// syncDatastorePeersLoop keeps iptables.DataPeerSet current: on every
// nudge and every 15 seconds as a backstop.
func (p *netPolicy) syncDatastorePeersLoop(client *discoverd.Client) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := p.syncDatastorePeersOnce(client); err != nil {
			p.log.Error("sync datastore peer ipset", "err", err)
		}
		select {
		case <-p.dataPeersChanged:
		case <-ticker.C:
		}
	}
}

func (p *netPolicy) syncDatastorePeersOnce(client *discoverd.Client) error {
	return p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return p.engines(client) }, p.replaceSetPairs)
}

// syncDatastorePeers replaces the datastore peer pair set, the platform
// Postgres set, the client port set and what the user jobs of this host may open
// (iptables.UserEngineSet) from the flynn-net-data registrations
// plus this host's own engines. A failed lookup leaves the live sets alone, and so
// does a host whose network is not set up; a missing service (no engines
// registered yet) uses the local engines only.
func (p *netPolicy) syncDatastorePeers(lookup func() ([]*discoverd.Instance, error), replace func(string, [][2]net.IP) error) error {
	if !p.hasOverlay() {
		return nil
	}
	insts, err := lookup()
	if err != nil && !discoverd.IsNotFound(err) {
		return err
	}
	var peers []netpolicy.DatastorePeer
	p.mu.Lock()
	for _, e := range p.pending {
		if e.job == nil || e.ip == nil || netpolicy.ClassifyJob(e.job) != netpolicy.ClassDatastore {
			continue
		}
		peers = append(peers, netpolicy.DatastorePeer{IP: e.ip, App: netpolicy.DatastoreJobApp(e.job), Known: true, System: netpolicy.DatastoreJobSystem(e.job), Signed: true, Since: math.MaxInt64, Ports: netpolicy.DatastoreClientPorts(e.job), Services: netpolicy.DatastoreServices(e.job)})
	}
	p.mu.Unlock()
	key := p.hostKey()
	unsigned := map[string]bool{}
	for _, inst := range insts {
		ip := p.engineIP(inst)
		if ip == nil {
			continue
		}
		app, known := netpolicy.DatastoreAppFromMeta(inst.Meta)
		peer := netpolicy.DatastorePeer{IP: ip, App: app, Known: known, System: netpolicy.DatastoreSystemFromMeta(inst.Meta)}
		peer.Since, peer.Signed = netpolicy.DatastoreSigned(inst.Meta, key, ip)
		if key != "" && !peer.Signed {
			reg := fmt.Sprintf("%s app %q platform %t", inst.Addr, app, peer.System)
			unsigned[reg] = true
			if !p.unsigned[reg] {
				p.log.Warn("the registration of a datastore engine is not signed by a flynn-host with the key of this one: its host is older or has another key, or something else wrote it", "addr", inst.Addr, "app", app, "platform", peer.System, "job.id", inst.Meta["job.id"])
			}
		}
		// This host knows the ports of its own jobs. A registration with
		// the address of one can be of an engine that had it before.
		if p.inOverlay(ip) && !p.isLocalIP(ip) {
			peer.Ports = netpolicy.DatastorePortsFromMeta(inst.Meta, key, ip)
		}
		p.userEngines.services(&peer, inst.Meta, key)
		peers = append(peers, peer)
	}
	p.unsigned = unsigned
	peers = netpolicy.BelievedPeers(peers)
	// Ports and jobs before the return below: an engine that is gone must lose its
	// entries also when another set fails.
	portErr := errors.Join(p.replaceEnginePorts(iptables.DataPortSet, netpolicy.EnginePorts(peers)), p.syncUserEngines(peers))
	// Pairs first: a new platform peer must be paired before it is in the
	// drop set, or its own peers would lose it.
	if err := replace(iptables.DataPeerSet, netpolicy.DatastorePeerPairs(peers)); err != nil {
		return errors.Join(err, portErr)
	}
	return errors.Join(p.replaceSetIPs(iptables.DataSystemSet, netpolicy.SystemDatastoreIPs(peers)), portErr)
}

// Track puts a job's overlay IP into its class's ipset and registers it in
// discoverd so every host's set learns it. For user and build jobs the ipset
// add must succeed: every isolation rule matches the set, so a job whose IP
// is missing would run with no firewall restriction. The caller fails the
// job start on error. A failed discoverd registration is retried from
// resyncLoop.
func (p *netPolicy) Track(job *host.Job, ip net.IP) error {
	return p.track(job, ip, p.addSetIPRetry)
}

func (p *netPolicy) track(job *host.Job, ip net.IP, add func(set string, ip net.IP) error) error {
	if job == nil || ip == nil || job.Config.HostNetwork {
		return nil
	}
	class := netpolicy.ClassifyJob(job)
	set := netpolicy.ServiceForClass(class)
	if err := add(set, ip); err != nil {
		p.log.Error("ipset add", "set", set, "ip", ip, "err", err)
		// An engine runs the SQL of a tenant: outside its set it reaches the host. The
		// platform Postgres runs none, and the cluster needs it more than its isolation.
		if class == netpolicy.ClassUser || class == netpolicy.ClassBuild ||
			class == netpolicy.ClassDatastore && !netpolicy.DatastoreJobSystem(job) {
			return fmt.Errorf("isolating job %s: %w", job.ID, err)
		}
	}
	// A plugin API job (NEW-44) may also open the controller. Missing from
	// this set it only loses that one allowance, so a failure is logged.
	if class == netpolicy.ClassUser && netpolicy.PluginAPIJob(job) {
		if err := p.addSetIP(iptables.UserPluginAPISet, ip); err != nil {
			p.log.Error("ipset add", "set", iptables.UserPluginAPISet, "ip", ip, "err", err)
		}
	}
	p.mu.Lock()
	e := pendingIP{job: job, ip: ip, since: time.Now(), services: netpolicy.AttachedDatastores(job)}
	p.pending[job.ID] = e
	p.mu.Unlock()
	if class == netpolicy.ClassUser {
		if err := p.userJobChanged(ip); err != nil {
			p.log.Error("open the attached datastores", "job.id", job.ID, "ip", ip, "err", err)
			return fmt.Errorf("opening the datastores of job %s: %w", job.ID, err)
		}
	}
	if class == netpolicy.ClassDatastore {
		p.nudgeDatastorePeers()
	}
	p.register(e)
	return nil
}

// addSetIPRetry adds ip to set, and tries again twice. A job that is in no set has no
// network until the next sync (iptables.DropUnknownJobs).
func (p *netPolicy) addSetIPRetry(set string, ip net.IP) (err error) {
	for _, wait := range []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond} {
		time.Sleep(wait)
		if err = p.addSetIP(set, ip); err == nil {
			return nil
		}
	}
	return err
}

// registerPending retries discoverd registration for tracked jobs of one
// netpolicy service that are not registered yet. Without it a single failed
// registration (leader election, timeout) left the IP unknown to other hosts
// and to discoverd DNS for the job's whole life. An engine whose metadata has
// changed is registered again: a new host key gives it a new signature, or another engine
// wrote over its registration.
func (p *netPolicy) registerPending(service string) {
	p.mu.Lock()
	var todo, registered []pendingIP
	for id, e := range p.pending {
		if netpolicy.ServiceForClass(netpolicy.ClassifyJob(e.job)) != service {
			continue
		}
		if _, ok := p.local[id]; !ok {
			todo = append(todo, e)
		} else if service == netpolicy.ServiceData {
			registered = append(registered, e)
		}
	}
	p.mu.Unlock()
	for _, e := range todo {
		p.register(e)
	}
	for _, e := range registered {
		meta := p.instance(e).Meta
		p.mu.Lock()
		hb, same := p.local[e.job.ID], maps.Equal(meta, p.sent[e.job.ID])
		p.mu.Unlock()
		if hb == nil || same {
			continue
		}
		if err := hb.SetMeta(meta); err != nil {
			p.log.Error("update overlay ip (will retry)", "service", service, "ip", e.ip, "err", err)
			continue
		}
		p.mu.Lock()
		if p.local[e.job.ID] == hb {
			p.sent[e.job.ID] = meta
		}
		p.mu.Unlock()
	}
}

// instance is the registration of the overlay IP of a job.
func (p *netPolicy) instance(e pendingIP) *discoverd.Instance {
	meta := netpolicy.OverlayInstanceMeta(e.job)
	if netpolicy.ClassifyJob(e.job) == netpolicy.ClassDatastore {
		netpolicy.SignDatastore(meta, p.hostKey(), e.ip, e.since)
	}
	return &discoverd.Instance{
		Addr:  net.JoinHostPort(e.ip.String(), netpolicy.DummyPort),
		Proto: "tcp",
		Meta:  meta,
	}
}

// overlayNetwork is the network of all jobs. told is whether flannel reported it.
// If not, it is a guess from the subnet of this host.
func overlayNetwork(subnet, reported string) (network string, told bool) {
	network = iptables.ExclusionCIDR(subnet, reported)
	_, n, err := net.ParseCIDR(strings.TrimSpace(reported))
	return network, err == nil && n.String() == network
}

// setOverlay sets the network of all jobs, at the start and when overlay:set
// changes it, and syncs the sets that need it.
func (p *netPolicy) setOverlay(overlay string, told bool) {
	_, network, err := net.ParseCIDR(overlay)
	if err != nil {
		p.log.Error("overlay network", "overlay", overlay, "err", err)
		return
	}
	p.mu.Lock()
	p.overlay, p.overlayTold = network, told
	client := p.client
	p.mu.Unlock()
	p.nudgeDatastorePeers()
	if client != nil {
		go func() {
			if err := p.syncSet(client, netpolicy.ServiceData); err != nil {
				p.log.Error("sync ipset", "service", netpolicy.ServiceData, "err", err)
			}
		}()
	}
}

func (p *netPolicy) hasOverlay() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.overlay != nil
}

func (p *netPolicy) inOverlay(ip net.IP) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return ip != nil && p.overlay != nil && p.overlay.Contains(ip)
}

// engineIP is the address of a flynn-net-data registration, or nil when no job
// can have it. An engine can register any address, and an address in
// flynn-net-data can be open to user jobs on the ports of the six engines: a node, or
// a server beside the cluster, must not get in. A job of another class that has
// the address is left to the firewall (iptables.OtherClassDropRules).
//
// A guessed network can be too small. It must not take an engine out, because the
// rules that close its other ports need the address too.
func (p *netPolicy) engineIP(inst *discoverd.Instance) net.IP {
	ip := overlayInstanceIP(inst)
	p.mu.Lock()
	told := p.overlay != nil && p.overlayTold
	p.mu.Unlock()
	if told && !p.inOverlay(ip) {
		return nil
	}
	return ip
}

// setIP is the address of a registration for the ipset of service.
func (p *netPolicy) setIP(service string, inst *discoverd.Instance) net.IP {
	if service == netpolicy.ServiceData {
		return p.engineIP(inst)
	}
	return overlayInstanceIP(inst)
}

func (p *netPolicy) register(e pendingIP) {
	job, ip := e.job, e.ip
	if job == nil || ip == nil {
		return
	}
	p.mu.Lock()
	registerInstance := p.registerInstance
	_, done := p.local[job.ID]
	_, busy := p.inflight[job.ID]
	if done || busy || registerInstance == nil {
		p.mu.Unlock()
		return
	}
	p.inflight[job.ID] = struct{}{}
	p.mu.Unlock()
	class := netpolicy.ClassifyJob(job)
	svc := netpolicy.ServiceForClass(class)
	inst := p.instance(e)
	hb, err := registerInstance(svc, inst)
	p.mu.Lock()
	delete(p.inflight, job.ID)
	if err != nil {
		p.mu.Unlock()
		p.log.Error("register overlay ip (will retry)", "service", svc, "ip", ip, "err", err)
		return
	}
	if _, tracked := p.pending[job.ID]; !tracked {
		// Untracked while registering: do not leak the heartbeat.
		p.mu.Unlock()
		p.unregister(hb, inst.Meta, ip)
		return
	}
	p.local[job.ID] = hb
	p.sent[job.ID] = inst.Meta
	p.mu.Unlock()
}

// trackRunning is Track for a job that ran on while flynn-host was away. When it cannot be
// isolated at once, it is tried again after each wait, and after so many tries the job is
// stopped: until then it runs without isolation. Both are tried again for as long as the
// job runs, also when stop reports no error: Stop has none if containerinit hangs up. The
// channel is closed at the end.
func (p *netPolicy) trackRunning(job *host.Job, ip net.IP, wait time.Duration, tries int, running func() bool, stop func() error) <-chan struct{} {
	done := make(chan struct{})
	if p.track(job, ip, p.addSetIP) == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		for i := 2; ; i++ {
			time.Sleep(wait)
			if !running() {
				return
			}
			if p.track(job, ip, p.addSetIP) == nil {
				if !running() { // it ended in between
					p.Untrack(job, ip)
				}
				return
			}
			if i < tries {
				continue
			}
			p.log.Error("stopping a running job that cannot be isolated", "job.id", job.ID, "ip", ip)
			if err := stop(); err != nil {
				p.log.Error("error stopping a job that cannot be isolated", "job.id", job.ID, "err", err)
			}
		}
	}()
	return done
}

func (p *netPolicy) Untrack(job *host.Job, ip net.IP) {
	if job == nil {
		return
	}
	class := netpolicy.ClassifyJob(job)
	if ip != nil {
		_ = p.delSetIP(netpolicy.ServiceForClass(class), ip)
		if netpolicy.PluginAPIJob(job) {
			_ = p.delSetIP(iptables.UserPluginAPISet, ip)
		}
	}
	p.mu.Lock()
	hb, e := p.local[job.ID], p.pending[job.ID]
	delete(p.local, job.ID)
	delete(p.sent, job.ID)
	delete(p.pending, job.ID)
	p.mu.Unlock()
	if class == netpolicy.ClassUser && ip != nil {
		// Track and the next sync try again.
		if err := p.userJobChanged(ip); err != nil {
			p.log.Error("close the attached datastores", "job.id", job.ID, "ip", ip, "err", err)
		}
	}
	if hb != nil {
		p.unregister(hb, p.instance(e).Meta, ip)
	}
	if class == netpolicy.ClassDatastore {
		p.nudgeDatastorePeers()
	}
}

// unregister ends the registration of a job that has ended. For an engine it signs that
// first: the other hosts keep one whose registration only ends (awayEngines).
func (p *netPolicy) unregister(hb discoverd.Heartbeater, meta map[string]string, ip net.IP) {
	key := p.hostKey()
	if ended := netpolicy.EndedDatastoreMeta(meta, key, ip); ended != nil {
		if since, ok := netpolicy.DatastoreEnded(ended, key, ip); ok {
			p.away.end(ip, since, true)
			p.keepEngines()
		}
		if err := hb.SetMeta(ended); err != nil {
			p.log.Error("tell the other hosts that a datastore engine has ended; they keep its address for up to a minute", "ip", ip, "err", err)
		}
	}
	_ = hb.Close()
}

// noteOwnEngine notes what the registration of an engine of this host is now, so that
// registerPending repairs it when something else wrote it: heartbeats have only its id. A newer
// signature is of the flynn-host that takes over from this one in an update.
func (p *netPolicy) noteOwnEngine(inst *discoverd.Instance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, e := range p.pending {
		if p.local[id] == nil || inst.Addr != net.JoinHostPort(e.ip.String(), netpolicy.DummyPort) {
			continue
		}
		if since, ok := netpolicy.DatastoreSigned(inst.Meta, p.hostKey(), e.ip); !ok || since <= e.since.UnixMilli() {
			p.sent[id] = inst.Meta
		}
	}
}

func (p *netPolicy) watch(service string) {
	for {
		p.mu.Lock()
		client := p.client
		p.mu.Unlock()
		if client == nil {
			return
		}
		events := make(chan *discoverd.Event)
		stream, err := client.Service(service).Watch(events)
		if err != nil {
			p.log.Error("watch", "service", service, "err", err)
			time.Sleep(time.Second)
			continue
		}
		// Watch starts with EventUp for each current instance, then
		// EventKindCurrent. Flushing the ipset on every Up races with
		// Track(): Instances() can lag the event, ReplaceSetIPs drops the
		// local redis/postgres IP, and nothing adds it back (3-node
		// upgrade-2 redis PING timeout). Apply Up/Down incrementally;
		// only Current does a full replace, unioned with local jobs.
		// After a crash-style VM reboot, Current can fire before
		// appliances re-register; missed Ups leave tenant postgres/redis
		// IPs out of flynn-net-data and user jobs time out on :5432/:6379.
		stop := make(chan struct{})
		go p.resyncLoop(client, service, stop)
		for ev := range events {
			if ev != nil {
				p.handleEvent(client, service, ev)
			}
		}
		close(stop)
		stream.Close()
		time.Sleep(time.Second)
	}
}

// handleEvent applies one event of the watch of service to its set.
func (p *netPolicy) handleEvent(client *discoverd.Client, service string, ev *discoverd.Event) {
	kind := ev.Kind
	if service == netpolicy.ServiceData {
		if kind == discoverd.EventKindUp || kind == discoverd.EventKindUpdate {
			p.noteOwnEngine(ev.Instance)
		}
		if p.engineOver(ev.Instance) {
			kind = discoverd.EventKindDown
		}
		p.nudgeDatastorePeers()
	}
	switch kind {
	case discoverd.EventKindUp, discoverd.EventKindUpdate:
		if ip := p.setIP(service, ev.Instance); ip != nil {
			if err := p.addSetIP(service, ip); err != nil {
				p.log.Error("ipset add", "set", service, "ip", ip, "err", err)
			}
			if service == netpolicy.ServiceUser && netpolicy.PluginAPIInstance(ev.Instance.Meta) {
				if err := p.addSetIP(iptables.UserPluginAPISet, ip); err != nil {
					p.log.Error("ipset add", "set", iptables.UserPluginAPISet, "ip", ip, "err", err)
				}
			}
		}
	case discoverd.EventKindDown:
		if service == netpolicy.ServiceData && !p.engineEnded(client, ev.Instance) {
			return
		}
		if ip := overlayInstanceIP(ev.Instance); ip != nil && !p.isLocalIP(ip) {
			_ = p.delSetIP(service, ip)
			if service == netpolicy.ServiceUser {
				_ = p.delSetIP(iptables.UserPluginAPISet, ip)
			}
		}
	case discoverd.EventKindCurrent:
		if err := p.syncSet(client, service); err != nil {
			p.log.Error("sync ipset", "service", service, "err", err)
		}
	}
}

func (p *netPolicy) resyncLoop(client *discoverd.Client, service string, stop <-chan struct{}) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			p.registerPending(service)
			if err := p.syncSet(client, service); err != nil {
				p.log.Error("periodic sync ipset", "service", service, "err", err)
			}
		}
	}
}

func overlayInstanceIP(inst *discoverd.Instance) net.IP {
	if inst == nil {
		return nil
	}
	return netpolicy.InstanceHost(inst.Addr)
}

func (p *netPolicy) isLocalIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.pending {
		if e.ip != nil && e.ip.Equal(ip) {
			return true
		}
	}
	return false
}

func (p *netPolicy) localIPs(service string) []net.IP {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ips []net.IP
	for _, e := range p.pending {
		if e.job == nil || e.ip == nil {
			continue
		}
		if netpolicy.ServiceForClass(netpolicy.ClassifyJob(e.job)) == service {
			ips = append(ips, e.ip)
		}
	}
	return ips
}

func (p *netPolicy) syncSet(client *discoverd.Client, service string) error {
	if service == netpolicy.ServiceData && !p.hasOverlay() {
		return nil // setOverlay syncs it
	}
	lookup := client.Service(service).Instances
	if service == netpolicy.ServiceData {
		lookup = func() ([]*discoverd.Instance, error) { return p.engines(client) }
	}
	insts, err := lookup()
	if err != nil {
		if discoverd.IsNotFound(err) {
			if service == netpolicy.ServiceUser {
				if err := p.replaceSetIPs(iptables.UserPluginAPISet, p.localPluginAPIIPs()); err != nil {
					return err
				}
			}
			return p.replaceSetIPs(service, p.localIPs(service))
		}
		return err
	}
	addrs := make([]net.IP, 0, len(insts))
	for _, inst := range insts {
		if ip := p.setIP(service, inst); ip != nil {
			addrs = append(addrs, ip)
		}
	}
	if service == netpolicy.ServiceUser {
		plugin := iptables.UnionIPs(pluginAPIInstanceIPs(insts), p.localPluginAPIIPs())
		if err := p.replaceSetIPs(iptables.UserPluginAPISet, plugin); err != nil {
			return err
		}
	}
	return p.replaceSetIPs(service, iptables.UnionIPs(addrs, p.localIPs(service)))
}

// pluginAPIInstanceIPs is the overlay IPs of the flynn-net-user instances
// marked as plugin API jobs (NEW-44).
func pluginAPIInstanceIPs(insts []*discoverd.Instance) []net.IP {
	var ips []net.IP
	for _, inst := range insts {
		if inst == nil || !netpolicy.PluginAPIInstance(inst.Meta) {
			continue
		}
		if ip := overlayInstanceIP(inst); ip != nil {
			ips = append(ips, ip)
		}
	}
	return ips
}

// localPluginAPIIPs is this host's plugin API job IPs.
func (p *netPolicy) localPluginAPIIPs() []net.IP {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ips []net.IP
	for _, e := range p.pending {
		if e.ip != nil && netpolicy.ClassifyJob(e.job) == netpolicy.ClassUser && netpolicy.PluginAPIJob(e.job) {
			ips = append(ips, e.ip)
		}
	}
	return ips
}

func enableBridgeNetfilter() error {
	path := "/proc/sys/net/bridge/bridge-nf-call-iptables"
	if _, err := os.Stat(path); err != nil {
		_ = exec.Command("modprobe", "br_netfilter").Run()
	}
	if err := ioutil.WriteFile(path, []byte("1\n"), 0644); err != nil {
		return fmt.Errorf("enable br_netfilter: %w", err)
	}
	return nil
}
