package main

import (
	"errors"
	"fmt"
	"io/ioutil"
	"net"
	"os"
	"os/exec"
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
}

type netPolicy struct {
	log log15.Logger

	mu       sync.Mutex
	local    map[string]discoverd.Heartbeater // job ID → heartbeat
	pending  map[string]pendingIP
	inflight map[string]struct{} // job IDs with a registration in progress
	client   *discoverd.Client

	// addSetIP and registerInstance are iptables.AddSetIP and the discoverd
	// client's AddServiceAndRegisterInstance; tests replace them.
	addSetIP         func(set string, ip net.IP) error
	registerInstance func(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error)

	// dataPeersChanged asks syncDatastorePeersLoop to rebuild the
	// datastore peer pair set (a local engine started or stopped, or a
	// flynn-net-data instance changed).
	dataPeersChanged chan struct{}
	// replaceSystemIPs is iptables.ReplaceSetIPs for the platform Postgres
	// set; tests replace it.
	replaceSystemIPs func(set string, ips []net.IP) error
	// replaceEnginePorts is iptables.ReplaceSetPorts for the client ports of
	// the engines that Flynn has no port list for; tests replace it.
	replaceEnginePorts func(set string, ports []netpolicy.EnginePort) error
}

func newNetPolicy(log log15.Logger) *netPolicy {
	return &netPolicy{
		log:      log.New("component", "netpolicy"),
		local:    make(map[string]discoverd.Heartbeater),
		pending:  make(map[string]pendingIP),
		inflight: make(map[string]struct{}),
		addSetIP: iptables.AddSetIP,

		dataPeersChanged:   make(chan struct{}, 1),
		replaceSystemIPs:   iptables.ReplaceSetIPs,
		replaceEnginePorts: iptables.ReplaceSetPorts,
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
	if p.registerInstance == nil {
		p.registerInstance = client.AddServiceAndRegisterInstance
	}
	pending := make([]pendingIP, 0, len(p.pending))
	for _, e := range p.pending {
		pending = append(pending, e)
	}
	p.mu.Unlock()

	for _, e := range pending {
		p.register(e.job, e.ip)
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
	lookup := func() ([]*discoverd.Instance, error) {
		return client.Service(netpolicy.ServiceData).Instances()
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := p.syncDatastorePeers(lookup, iptables.ReplaceSetPairs); err != nil {
			p.log.Error("sync datastore peer ipset", "err", err)
		}
		select {
		case <-p.dataPeersChanged:
		case <-ticker.C:
		}
	}
}

// syncDatastorePeers replaces the datastore peer pair set, the platform
// Postgres set and the client port set from the flynn-net-data registrations
// plus this host's own engines. A failed
// lookup leaves the live sets alone; a missing service (no engines
// registered yet) uses the local engines only.
func (p *netPolicy) syncDatastorePeers(lookup func() ([]*discoverd.Instance, error), replace func(string, [][2]net.IP) error) error {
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
		peers = append(peers, netpolicy.DatastorePeer{IP: e.ip, App: netpolicy.DatastoreJobApp(e.job), Known: true, System: netpolicy.DatastoreJobSystem(e.job), Ports: netpolicy.DatastoreClientPorts(e.job)})
	}
	p.mu.Unlock()
	for _, inst := range insts {
		ip := overlayInstanceIP(inst)
		if ip == nil {
			continue
		}
		app, known := netpolicy.DatastoreAppFromMeta(inst.Meta)
		peer := netpolicy.DatastorePeer{IP: ip, App: app, Known: known, System: netpolicy.DatastoreSystemFromMeta(inst.Meta)}
		// This host knows the ports of its own jobs. A registration with
		// the address of one can be of an engine that had it before.
		if !p.isLocalIP(ip) {
			peer.Ports = netpolicy.DatastorePortsFromMeta(inst.Meta)
		}
		peers = append(peers, peer)
	}
	// Ports before the return below: an engine that is gone must lose its
	// entry also when another set fails.
	portErr := p.replaceEnginePorts(iptables.DataPortSet, netpolicy.EnginePorts(peers))
	// Pairs first: a new platform peer must be paired before it is in the
	// drop set, or its own peers would lose it.
	if err := replace(iptables.DataPeerSet, netpolicy.DatastorePeerPairs(peers)); err != nil {
		return errors.Join(err, portErr)
	}
	return errors.Join(p.replaceSystemIPs(iptables.DataSystemSet, netpolicy.SystemDatastoreIPs(peers)), portErr)
}

// Track puts a job's overlay IP into its class's ipset and registers it in
// discoverd so every host's set learns it. For user and build jobs the ipset
// add must succeed: every isolation rule matches the set, so a job whose IP
// is missing would run with no firewall restriction. The caller fails the
// job start on error. A failed discoverd registration is retried from
// resyncLoop.
func (p *netPolicy) Track(job *host.Job, ip net.IP) error {
	if job == nil || ip == nil || job.Config.HostNetwork {
		return nil
	}
	class := netpolicy.ClassifyJob(job)
	set := netpolicy.ServiceForClass(class)
	if err := p.addSetIP(set, ip); err != nil {
		p.log.Error("ipset add", "set", set, "ip", ip, "err", err)
		if class == netpolicy.ClassUser || class == netpolicy.ClassBuild {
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
	p.pending[job.ID] = pendingIP{job: job, ip: ip}
	p.mu.Unlock()
	if class == netpolicy.ClassDatastore {
		p.nudgeDatastorePeers()
	}
	p.register(job, ip)
	return nil
}

// registerPending retries discoverd registration for tracked jobs of one
// netpolicy service that are not registered yet. Without it a single failed
// registration (leader election, timeout) left the IP unknown to other hosts
// and to discoverd DNS for the job's whole life.
func (p *netPolicy) registerPending(service string) {
	p.mu.Lock()
	var todo []pendingIP
	for id, e := range p.pending {
		if _, ok := p.local[id]; ok {
			continue
		}
		if netpolicy.ServiceForClass(netpolicy.ClassifyJob(e.job)) != service {
			continue
		}
		todo = append(todo, e)
	}
	p.mu.Unlock()
	for _, e := range todo {
		p.register(e.job, e.ip)
	}
}

func (p *netPolicy) register(job *host.Job, ip net.IP) {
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
	inst := &discoverd.Instance{
		Addr:  net.JoinHostPort(ip.String(), netpolicy.DummyPort),
		Proto: "tcp",
		Meta:  netpolicy.OverlayInstanceMeta(job),
	}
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
		_ = hb.Close()
		return
	}
	p.local[job.ID] = hb
	p.mu.Unlock()
}

func (p *netPolicy) Untrack(job *host.Job, ip net.IP) {
	if job == nil {
		return
	}
	class := netpolicy.ClassifyJob(job)
	if ip != nil {
		_ = iptables.DelSetIP(netpolicy.ServiceForClass(class), ip)
		if netpolicy.PluginAPIJob(job) {
			_ = iptables.DelSetIP(iptables.UserPluginAPISet, ip)
		}
	}
	p.mu.Lock()
	hb := p.local[job.ID]
	delete(p.local, job.ID)
	delete(p.pending, job.ID)
	p.mu.Unlock()
	if hb != nil {
		_ = hb.Close()
	}
	if class == netpolicy.ClassDatastore {
		p.nudgeDatastorePeers()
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
			if ev == nil {
				continue
			}
			if service == netpolicy.ServiceData {
				p.nudgeDatastorePeers()
			}
			switch ev.Kind {
			case discoverd.EventKindUp, discoverd.EventKindUpdate:
				if ip := overlayInstanceIP(ev.Instance); ip != nil {
					if err := iptables.AddSetIP(service, ip); err != nil {
						p.log.Error("ipset add", "set", service, "ip", ip, "err", err)
					}
					if service == netpolicy.ServiceUser && netpolicy.PluginAPIInstance(ev.Instance.Meta) {
						if err := iptables.AddSetIP(iptables.UserPluginAPISet, ip); err != nil {
							p.log.Error("ipset add", "set", iptables.UserPluginAPISet, "ip", ip, "err", err)
						}
					}
				}
			case discoverd.EventKindDown:
				if ip := overlayInstanceIP(ev.Instance); ip != nil && !p.isLocalIP(ip) {
					_ = iptables.DelSetIP(service, ip)
					if service == netpolicy.ServiceUser {
						_ = iptables.DelSetIP(iptables.UserPluginAPISet, ip)
					}
				}
			case discoverd.EventKindCurrent:
				if err := p.syncSet(client, service); err != nil {
					p.log.Error("sync ipset", "service", service, "err", err)
				}
			}
		}
		close(stop)
		stream.Close()
		time.Sleep(time.Second)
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
	insts, err := client.Service(service).Instances()
	if err != nil {
		if discoverd.IsNotFound(err) {
			if service == netpolicy.ServiceUser {
				if err := iptables.ReplaceSetIPs(iptables.UserPluginAPISet, p.localPluginAPIIPs()); err != nil {
					return err
				}
			}
			return iptables.ReplaceSetIPs(service, p.localIPs(service))
		}
		return err
	}
	addrs := make([]net.IP, 0, len(insts))
	for _, inst := range insts {
		if ip := overlayInstanceIP(inst); ip != nil {
			addrs = append(addrs, ip)
		}
	}
	if service == netpolicy.ServiceUser {
		plugin := iptables.UnionIPs(pluginAPIInstanceIPs(insts), p.localPluginAPIIPs())
		if err := iptables.ReplaceSetIPs(iptables.UserPluginAPISet, plugin); err != nil {
			return err
		}
	}
	return iptables.ReplaceSetIPs(service, iptables.UnionIPs(addrs, p.localIPs(service)))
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
