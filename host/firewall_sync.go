package main

import (
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/bootstrap/discovery"
	controller "github.com/randy-girard/flynn/controller/client"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/host/cli"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/hostfw"
	"github.com/randy-girard/flynn/pkg/instanceport"
	"github.com/randy-girard/flynn/pkg/iptables"
	router "github.com/randy-girard/flynn/router/types"
)

// startHostFirewall keeps the firewall open for the other hosts. Until discoverd
// says who they are, these are seedPeers, or the known peers of a host that
// joined with a discovery token.
func startHostFirewall(hostID, selfIP string, seedPeers []string, known *discovery.Peers, log log15.Logger, jobs func() []instanceport.Job) {
	if log == nil {
		log = log15.New("component", "hostfw")
	}
	if err := hostfw.ApplySeedPeers(seedPeers); err != nil {
		log.Warn("firewall seed peers", "err", err)
	}
	go func() {
		for {
			if known != nil {
				seedPeers = known.IPs()
			}
			live := syncHostFirewall(hostID, selfIP, seedPeers, log, jobs)
			if known != nil {
				known.Learn(live)
			}
			time.Sleep(15 * time.Second)
		}
	}()
}

// syncHostFirewall returns the hosts that it opened the firewall for.
func syncHostFirewall(hostID, selfIP string, seedPeers []string, log log15.Logger, jobs func() []instanceport.Job) []string {
	extra := hostfw.LoadExtra(hostfw.StatePath())
	livePeers := liveFirewallPeers(selfIP)
	if len(livePeers) == 0 {
		livePeers = seedPeers
	}
	ports, ok := syncRoutePorts(log, liveFirewallPorts, iptables.ReplaceRoutePorts)
	if !ok {
		have, err := (hostfw.UFWBackend{}).List()
		if err != nil {
			log.Warn("firewall keep exposes", "err", err)
		} else {
			ports = hostfw.ExposePorts(have)
			ok = true
		}
	}
	if ok {
		desired := hostfw.MergeDesired(selfIP, extra, livePeers, ports)
		if err := hostfw.Reconcile(hostfw.UFWBackend{}, desired); err != nil {
			log.Warn("firewall reconcile", "err", err)
		}
	}
	if jobs != nil {
		ports := hostfw.InstancePorts(hostID, jobs())
		if err := hostfw.ReconcileInstancePorts(hostfw.UFWBackend{}, ports); err != nil {
			log.Warn("firewall instance ports", "err", err)
		}
	}
	if err := iptables.ReplaceSetIPs(iptables.NodeSet, iptables.NodeIPs(selfIP, livePeers)); err != nil {
		log.Warn("node ipset", "err", err)
	}
	return livePeers
}

// instanceJobsFromActive reads instance id and port from jobs running on this host.
func instanceJobsFromActive(hostID string, active map[string]*host.ActiveJob) []instanceport.Job {
	if len(active) == 0 {
		return nil
	}
	var jobs []instanceport.Job
	for _, aj := range active {
		if aj == nil || aj.Job == nil {
			continue
		}
		if aj.Status != host.StatusRunning && aj.Status != host.StatusStarting {
			continue
		}
		j, ok := instanceport.ParseJob(hostID, aj.Job.Metadata, aj.Job.Config.Env)
		if !ok {
			continue
		}
		jobs = append(jobs, j)
	}
	return jobs
}

func liveFirewallPeers(selfIP string) []string {
	instances, err := discoverd.NewService("flynn-host").Instances()
	if err != nil {
		return nil
	}
	addrs := make([]string, 0, len(instances))
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		addrs = append(addrs, inst.Addr)
	}
	return hostfw.NormalizePeers(addrs, selfIP)
}

// syncRoutePorts opens the ports of the live TCP routes on the nodes to the jobs of this
// host, and returns them. Without an answer of the controller they stay as they are.
func syncRoutePorts(log log15.Logger, live func(log15.Logger) ([]int, bool), replace func([]int) error) ([]int, bool) {
	ports, ok := live(log)
	if ok {
		if err := replace(ports); err != nil {
			log.Warn("route port ipset", "err", err)
		}
	}
	return ports, ok
}

func liveFirewallPorts(log log15.Logger) ([]int, bool) {
	client, err := cli.ClusterController()
	if err != nil {
		if log != nil {
			log.Warn("firewall controller", "err", err)
		}
		return nil, false
	}
	return listRoutePorts(log, client)
}

func listRoutePorts(log log15.Logger, client interface {
	RouteList() ([]*router.Route, error)
}) ([]int, bool) {
	// The port of a route is needed too when its certificate cannot be read.
	controller.MarkUnreadable(client)
	routes, err := client.RouteList()
	if err != nil {
		if log != nil {
			log.Warn("firewall route list", "err", err)
		}
		return nil, false
	}
	return hostfw.TCPPortsFromRoutes(routes), true
}
