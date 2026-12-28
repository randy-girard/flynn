package main

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
)

// CORE-90: where the log sink of a user never connects to.
func TestSinkAddrs(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.up(1, 3) // host 2 has a network only, host 3 is registered only
	c.hosts[1].Meta["shutdown"] = "true"
	now := time.Now()
	a := &sinkAddrs{
		self:   "203.0.113.7",
		deny:   "198.51.100.0/24, 203.0.113.9",
		client: func() *discoverd.Client { return c.client },
		now:    func() time.Time { return now },
	}
	has := func(what string, want bool, addrs ...string) {
		t.Helper()
		list, err := a.get()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for _, addr := range addrs {
			ip := netip.MustParseAddr(addr)
			if got := slices.ContainsFunc(list, func(p netip.Prefix) bool { return p.Contains(ip) }); got != want {
				t.Errorf("%s: %s is of the cluster: %v, want %v", what, addr, got, want)
			}
		}
	}
	has("the cluster", true,
		"203.0.113.7",            // this host, as the others know it
		"127.0.0.1",              // an address of an interface of this host
		"192.0.2.1", "192.0.2.2", // hosts with a network
		"192.0.2.3",                // a host that shuts down
		"100.64.1.9", "100.64.2.9", // jobs
		"198.51.100.4", "203.0.113.9", // the list of the operator
	)
	has("others", false, "192.0.2.4", "8.8.8.8", "203.0.113.8")

	c.up(1, 4)
	has("a new host, a moment later", false, "192.0.2.4")
	now = now.Add(sinkAddrsFor)
	has("a new host", true, "192.0.2.4")

	// Without an answer nobody connects, also when the last list is still there.
	now = now.Add(sinkAddrsFor)
	c.hostsErr = true
	if list, err := a.get(); err == nil {
		t.Errorf("discoverd does not say who the hosts are: %v", list)
	}
	c.hostsErr = false
	c.leases = nil
	c.hosts = nil
	if list, err := a.get(); err == nil {
		t.Errorf("no host is registered, not even this one: %v", list)
	}
	c.up(1)
	a.deny = "198.51.100.0/40"
	if _, err := a.get(); err == nil || !strings.Contains(err.Error(), "198.51.100.0/40") {
		t.Errorf("a bad list of the operator: %v", err)
	}
}
