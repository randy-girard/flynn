package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/overlay"
)

// sinkAddrsFor is how long an answer of discoverd about the hosts counts for the log sinks.
const sinkAddrsFor = 15 * time.Second

// sinkAddrs is the addresses of the cluster that a log sink of a user never connects to
// (logmux.AppSink), besides all that are not public. A host with a public address lets its
// peers in where it stops the internet, and this host is a peer.
//
// It does not know an address that no host has registered. A second public address of another
// host is open to this one on every port, because the firewall there allows a peer by the address
// that it comes from (hostfw.UFWBackend). At a load balancer in front of the cluster a sink is a
// client like any other in the internet. The operator has to add both to FLYNN_JOB_EGRESS_DENY.
type sinkAddrs struct {
	self   string // the address with which this host is registered
	deny   string // FLYNN_JOB_EGRESS_DENY
	client func() *discoverd.Client
	now    func() time.Time

	mtx  sync.Mutex
	at   time.Time
	list []netip.Prefix
}

func (a *sinkAddrs) get() ([]netip.Prefix, error) {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	if a.list != nil && a.now().Sub(a.at) < sinkAddrsFor {
		return a.list, nil
	}
	at := a.now()
	list, err := a.read()
	if err != nil {
		return nil, err
	}
	a.list, a.at = list, at
	return list, nil
}

func (a *sinkAddrs) read() ([]netip.Prefix, error) {
	deny, err := iptables.EgressDenyCIDRs(a.deny)
	if err != nil {
		return nil, err
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, addr := range own {
		if n, ok := addr.(*net.IPNet); ok {
			deny = append(deny, n.IP.String())
		}
	}
	deny = append(deny, a.self)

	client := a.client()
	hosts, err := client.Service("flynn-host").Instances()
	if err != nil {
		return nil, fmt.Errorf("asking discoverd for the hosts: %s", err)
	}
	if len(hosts) == 0 {
		return nil, errors.New("discoverd knows no host")
	}
	for _, inst := range hosts {
		deny = append(deny, inst.Host())
	}
	meta, err := client.Service("flannel").GetMeta()
	if err != nil {
		return nil, fmt.Errorf("asking discoverd for the networks of the hosts: %s", err)
	}
	leases, err := overlay.Leases(meta.Data)
	if err != nil {
		return nil, err
	}
	for _, l := range leases {
		deny = append(deny, l.PublicIP, l.CIDR)
	}

	list := make([]netip.Prefix, 0, len(deny))
	for _, s := range deny {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			ip, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("an address of the cluster is not good: %s", err)
			}
			p = netip.PrefixFrom(ip.WithZone(""), ip.BitLen())
		}
		list = append(list, p.Masked())
	}
	return list, nil
}
