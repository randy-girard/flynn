package iptables

import "testing"

// CORE-102: a build job can send with a source address that no rule knows.
func TestAnUnknownSourceOpensNothing(t *testing.T) {
	unknown := UnknownJobDropRules(testBridgeName)
	forward := installed(append(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge), unknown[0]))
	input := installed(append(HostIsolationInputRules(), unknown[1]))
	for _, p := range []packet{
		{dst: []string{"flynn-net-data"}, dstIP: "100.64.14.2", dport: "5432"},
		{dst: []string{"flynn-net-data", DataSystemSet}, dstIP: "100.64.14.3", dport: "5432"},
		{dst: []string{"flynn-net-sys"}, dstIP: "100.64.12.8", dport: "80"},
		{dst: []string{NodeSet}, dstIP: "192.168.57.21", dport: "22"},
		{dstIP: "140.82.112.3", dport: "443"},
	} {
		if got := verdict(t, forward, p); got != "DROP" {
			t.Errorf("unknown → %s:%s: got %q", p.dstIP, p.dport, got)
		}
		// From another host: that one has looked at the source.
		p.from = "flannel.1"
		if got := verdict(t, forward, p); got == "DROP" {
			t.Errorf("unknown → %s:%s of another host is dropped", p.dstIP, p.dport)
		}
		p.from, p.state = "", "ESTABLISHED"
		if got := verdict(t, forward, p); got == "DROP" {
			t.Errorf("an answer to %s is dropped", p.dstIP)
		}
	}
	for _, port := range []string{"22", "53", "1113"} {
		if got := verdict(t, input, packet{dstIP: testBridge, dport: port}); got != "DROP" {
			t.Errorf("unknown → port %s of the host: got %q", port, got)
		}
	}
	if got := verdict(t, input, packet{from: "eth0", dstIP: "192.168.57.20", dport: "22"}); got == "DROP" {
		t.Error("SSH from outside is dropped")
	}
	for _, set := range IsolationSets() {
		p := packet{src: []string{set}, dstIP: "140.82.112.3", dport: "443"}
		if got := verdict(t, [][]string{unknown[0], unknown[1]}, p); got != "" {
			t.Errorf("a job in %s: got %q", set, got)
		}
	}
}
