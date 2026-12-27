package iptables

import (
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// NEW-44: a plugin CLI job with a per-job token is a user job that may also
// open the controller, which proxies its plugin API calls. It is in both
// flynn-net-user and UserPluginAPISet; the controller's overlay IPs are in
// ControllerServiceSet. Everything else stays dropped for it, and a plain
// user job still cannot open the controller.
func TestPluginAPIJobsReachOnlyTheController(t *testing.T) {
	chain := installed(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge))
	plugin := []string{netpolicy.ServiceUser, UserPluginAPISet}
	user := []string{netpolicy.ServiceUser}
	ctl := []string{netpolicy.ServiceSys, BuildServiceSet, ControllerServiceSet}
	for _, tc := range []struct {
		name string
		p    packet
		want string
	}{
		{"plugin job → controller", packet{src: plugin, dst: ctl, dstIP: "100.64.12.5", dport: "80"}, "ACCEPT"},
		{"plugin job → controller udp", packet{src: plugin, dst: ctl, dstIP: "100.64.12.5", proto: "udp", dport: "80"}, "DROP"},
		{"plugin job → plugin api", packet{src: plugin, dst: []string{netpolicy.ServiceSys}, dstIP: "100.64.12.9", dport: "80"}, "DROP"},
		{"plugin job → blobstore", packet{src: plugin, dst: []string{netpolicy.ServiceSys, BuildServiceSet}, dstIP: "100.64.13.9", dport: "80"}, "DROP"},
		{"plugin job → datastore admin", packet{src: plugin, dst: []string{netpolicy.ServiceData}, pairs: []string{UserEngineSet}, dstIP: "100.64.14.2", dport: "6380"}, "DROP"},
		{"plugin job → datastore data", packet{src: plugin, dst: []string{netpolicy.ServiceData}, pairs: []string{UserEngineSet}, dstIP: "100.64.14.2", dport: "6379"}, "ACCEPT"},
		{"plugin job → node", packet{src: plugin, dst: []string{NodeSet}, dstIP: "192.168.57.21", dport: "443"}, "DROP"},
		{"user job → controller", packet{src: user, dst: ctl, dstIP: "100.64.12.5", dport: "80"}, "DROP"},
	} {
		if got := verdict(t, chain, tc.p); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	for _, set := range []string{UserPluginAPISet, ControllerServiceSet} {
		found := false
		for _, s := range JobIsolationSets() {
			found = found || s == set
		}
		if !found {
			t.Errorf("%s is not created by EnableJobIsolation", set)
		}
	}
}
