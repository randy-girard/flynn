package iptables

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// DATA-77: an exposed add-on is open to everybody on the port of its TCP route, so also to
// the jobs of the cluster, whose hostname leads to a node. Every other port of the nodes
// stays closed to them.
func TestJobsOpenTheExposedPortsOfTheNodes(t *testing.T) {
	forward := installed(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge))
	input := installed(HostIsolationInputRules())
	for _, tc := range []struct {
		class   string
		exposed bool
		proto   string
		want    string
	}{
		{netpolicy.ServiceUser, true, "tcp", "ACCEPT"},
		{netpolicy.ServiceBuild, true, "tcp", "ACCEPT"},
		{netpolicy.ServiceUser, true, "udp", "DROP"},
		{netpolicy.ServiceUser, false, "tcp", "DROP"},
		{netpolicy.ServiceBuild, false, "tcp", "DROP"},
		// An engine runs the SQL of a tenant and is no app. It opens discoverd of the nodes only.
		{netpolicy.ServiceData, true, "tcp", "DROP"},
	} {
		var ports []string
		if tc.exposed {
			ports = []string{RoutePortSet}
		}
		p := packet{src: []string{tc.class}, dst: append([]string{NodeSet}, ports...), proto: tc.proto, dstIP: "192.0.2.2", dport: "10001"}
		if got := verdict(t, forward, p); got != tc.want {
			t.Errorf("%+v, another node: got %q", tc, got)
		}
		// This host is not in a set there.
		p.dst = ports
		if got := verdict(t, input, p); got != tc.want {
			t.Errorf("%+v, its own node: got %q", tc, got)
		}
		// The port of a route opens nothing on the overlay.
		p.dst, p.dstIP = append([]string{netpolicy.ServiceUser}, ports...), "100.64.2.9"
		if got := verdict(t, forward, p); got != "DROP" {
			t.Errorf("%+v, a job: got %q", tc, got)
		}
		p.dst, p.dstIP = append([]string{netpolicy.ServiceData}, ports...), "100.64.14.2"
		if got := verdict(t, forward, p); got != "DROP" {
			t.Errorf("%+v, an engine: got %q", tc, got)
		}
	}
}

func TestReplaceRoutePorts(t *testing.T) {
	k := &fakeIPSetKernel{
		t:       t,
		live:    RoutePortSet,
		sets:    map[string]map[string]bool{RoutePortSet: {"10001": true, "10002": true}},
		mustHas: []string{"10001"},
	}
	defer stubIPSetExec(t, k.run)()
	// No route can have another port than these. A wrong one must open no service of a node.
	if err := ReplaceRoutePorts([]int{10001, 3005, 29999, 22, 53, 80, 443, 1111, 1113, 5000, 9999, 30000, 65535, 0, -1}); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(k.sets[RoutePortSet])); strings.Join(got, " ") != "10001 29999 3005" || len(k.sets) != 1 {
		t.Fatalf("live set %v, sets %v", got, k.sets)
	}
	// The rules need it with the same type before the first route.
	k.calls = nil
	if err := EnsurePortSets(JobIsolationPortSets()...); err != nil || !slices.Contains(k.calls, "create "+RoutePortSet+" bitmap:port range 3000-29999 -exist") {
		t.Errorf("%v %q", err, k.calls)
	}
}
