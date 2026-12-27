package iptables

import (
	"errors"
	"strings"
	"testing"
)

// The network of the jobs has no IPv6, but the kernel gives each interface a link-local
// address. A job opened every port of the other jobs and of the host with it, also an engine
// that is not attached (DATA-77): no rule of iptables sees IPv6.
func TestIPv6BetweenJobsIsBlocked(t *testing.T) {
	const drop = "-i flynnbr0 -j DROP"
	forward, input := &fakeChain{t: t, name: "FORWARD"}, &fakeChain{t: t, name: "INPUT"}
	run := func(args ...string) ([]byte, error) {
		if args[1] == "INPUT" {
			return input.run(args...)
		}
		return forward.run(args...)
	}
	// Another rule, as of the firewall of the host, comes first.
	for _, c := range []*fakeChain{forward, input} {
		if _, err := c.run("-I", c.name, "-j", "ACCEPT"); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := blockIPv6(run, "flynnbr0"); err != nil {
			t.Fatal(err)
		}
		for _, c := range []*fakeChain{forward, input} {
			if len(c.rules) != 2 || strings.Join(c.rules[0], " ") != drop {
				t.Fatalf("%s: %v", c.name, c.rules)
			}
		}
	}
	err := blockIPv6(func(args ...string) ([]byte, error) { return nil, errors.New("no table") }, "flynnbr0")
	if err == nil || !strings.Contains(err.Error(), "no table") {
		t.Errorf("a rule that cannot be added: %v", err)
	}
}
