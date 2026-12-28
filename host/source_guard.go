package main

import (
	"fmt"
	"net"
	"slices"

	"github.com/inconshreveable/log15"
	"github.com/opencontainers/runc/libcontainer/configs"
	"github.com/randy-girard/flynn/host/portguard"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// guardPorts lets a job send only with the address that it got (portguard). The interface is
// there once libcontainer has started the container, and containerinit runs nothing of the
// job before watch resumes it, so call it in between.
//
// An error means that the job must not run: it can send with a forged address and so get
// past every isolation rule. A job without the capabilities for that runs without the guard.
func (l *LibcontainerBackend) guardPorts(log log15.Logger, job *host.Job, cfg *configs.Config) error {
	class := netpolicy.ClassifyJob(job)
	if l.EnableDHCP && class == netpolicy.ClassSystem {
		return nil // virtual machines in the job have addresses of their own
	}
	attach := l.attachGuard
	if attach == nil {
		attach = portguard.Attach
	}
	for _, n := range cfg.Networks {
		if n == nil || n.Type != "veth" {
			continue
		}
		mac, err := net.ParseMAC(n.MacAddress)
		if err == nil {
			var ip net.IP
			if ip, _, err = net.ParseCIDR(n.Address); err == nil {
				err = attach(n.HostInterfaceName, mac, ip)
			}
		}
		if err == nil {
			continue
		}
		log.Error("cannot tie the job's interface to its address", "job.id", job.ID, "veth", n.HostInterfaceName, "err", err)
		if class != netpolicy.ClassSystem && canForgeAddress(cfg) {
			return fmt.Errorf("the job could send with the address of another one: %w", err)
		}
	}
	return nil
}

// canForgeAddress reports whether the processes of a container can send with an address that
// is not theirs.
func canForgeAddress(cfg *configs.Config) bool {
	return cfg.Capabilities != nil &&
		(slices.Contains(cfg.Capabilities.Bounding, "CAP_NET_ADMIN") || slices.Contains(cfg.Capabilities.Bounding, "CAP_NET_RAW"))
}

// guardRunningJobs is guardPorts for the jobs that run already when flynn-host starts: an
// earlier version started them without the guard. A tenant's build that cannot get it is
// stopped.
func (l *LibcontainerBackend) guardRunningJobs(log log15.Logger, containers []*Container, stop func(id string) error) {
	for _, c := range containers {
		if c.job == nil || c.job.Config.HostNetwork || c.container == nil {
			continue
		}
		cfg := c.container.Config()
		if err := l.guardPorts(log, c.job, &cfg); err != nil {
			log.Error("stopping a job that could forge its address", "job.id", c.job.ID, "err", err)
			if err := stop(c.job.ID); err != nil {
				log.Error("error stopping a job that could forge its address", "job.id", c.job.ID, "err", err)
			}
		}
	}
}
