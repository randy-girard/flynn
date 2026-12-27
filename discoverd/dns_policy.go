package main

import (
	"context"
	"net"
	"net/http"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/discoverd/server"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// hostLookupTimeout bounds one DNS query's wait on the local flynn-host. A
// lookup that times out fails closed.
const hostLookupTimeout = time.Second

// applyDNSClientPolicy gives the DNS server what it needs to tell user jobs
// from system jobs when a client's overlay IP is in no netpolicy service
// (CORE-25-F1): the overlay network, this host's subnet of it, the bridge
// address host-network jobs query from, and this host's API. Without a host
// network nothing is set, and every client stays a system client.
//
// It is asked again while the server runs, see watchDNSClientPolicy: a network that is
// set already is not added twice. It reports whether it added one.
func applyDNSClientPolicy(s *server.DNSServer, netcfg *host.NetworkConfig, hostIP string) bool {
	if netcfg == nil || netcfg.Subnet == "" {
		return false
	}
	bridge, local, err := net.ParseCIDR(netcfg.Subnet)
	if err != nil {
		return false
	}
	_, overlay, err := net.ParseCIDR(iptables.ExclusionCIDR(netcfg.Subnet, netcfg.Overlay))
	if err != nil {
		return false
	}
	if now := s.ClientPolicies(); len(now) > 0 && now[0].Overlay.String() == overlay.String() &&
		now[0].LocalSubnet.String() == local.String() && now[0].SelfIPs[0].Equal(bridge) {
		return false
	}
	s.AddClientPolicy(server.ClientPolicy{
		Overlay:     overlay,
		LocalSubnet: local,
		SelfIPs:     []net.IP{bridge},
		LocalJobs:   newHostLocalJobs(hostIP+":1113", hostLookupTimeout),
	})
	return true
}

// networkPollInterval is how often the network of the host is read again.
const networkPollInterval = 15 * time.Second

// hostStatus returns the call that asks the host at addr for its status. A flynn-host that
// hangs must not end watchDNSClientPolicy, so it gives up after timeout.
func hostStatus(addr string, timeout time.Duration) func() (*host.HostStatus, error) {
	return cluster.NewHost("", addr, &http.Client{Timeout: timeout}, nil).GetStatus
}

// watchDNSClientPolicy follows the network of the host until stop is closed.
// `flynn-host overlay:set` widens the overlay while discoverd runs, and new hosts then get
// subnets outside the old one: their jobs were system clients here (CORE-25-F1-F1).
func watchDNSClientPolicy(s *server.DNSServer, hostIP string, every time.Duration, status func() (*host.HostStatus, error), stop <-chan struct{}, changed func(server.ClientPolicy)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		// flynn-host can be away for a moment, for example during an update.
		if st, err := status(); err == nil && st != nil && applyDNSClientPolicy(s, st.Network, hostIP) {
			changed(s.ClientPolicies()[0])
		}
	}
}

// hostLocalJobs answers server.LocalJobs from GET /host/netpolicy/ips/:ip on
// the local flynn-host, with the host auth key from FLYNN_HOST_AUTH_KEY.
type hostLocalJobs struct {
	host    *cluster.Host
	timeout time.Duration
}

func newHostLocalJobs(addr string, timeout time.Duration) *hostLocalJobs {
	return &hostLocalJobs{host: cluster.NewHost("", addr, nil, nil), timeout: timeout}
}

func (j *hostLocalJobs) OverlayInstance(ip net.IP) (*discoverd.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), j.timeout)
	defer cancel()
	res, err := j.host.GetOverlayIP(ctx, ip.String())
	if err != nil || res == nil {
		return nil, err
	}
	return &discoverd.Instance{
		Addr:  net.JoinHostPort(res.IP, netpolicy.DummyPort),
		Proto: "tcp",
		Meta:  res.Meta,
	}, nil
}
