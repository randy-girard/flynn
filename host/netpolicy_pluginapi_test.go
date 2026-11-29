package main

import (
	"net"
	"testing"

	"github.com/inconshreveable/log15"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

func pluginAPIJob(id string) *host.Job {
	j := userJob(id)
	j.Metadata[netpolicy.MetaJobPluginAPI] = "plugin-app-id"
	return j
}

// NEW-44: a plugin API job's IP goes into the user set and the plugin API
// set, so the rule that lets it open the controller matches it on this host.
func TestTrackPutsPluginAPIJobsInTheirSet(t *testing.T) {
	p := newNetPolicy(log15.New())
	added := map[string][]string{}
	p.addSetIP = func(set string, ip net.IP) error {
		added[ip.String()] = append(added[ip.String()], set)
		return nil
	}
	p.registerInstance = func(string, *discoverd.Instance) (discoverd.Heartbeater, error) {
		return &fakeHeartbeater{}, nil
	}
	if err := p.Track(pluginAPIJob("p1"), net.ParseIP("100.64.0.8")); err != nil {
		t.Fatal(err)
	}
	if err := p.Track(userJob("u1"), net.ParseIP("100.64.0.9")); err != nil {
		t.Fatal(err)
	}
	if got := added["100.64.0.8"]; len(got) != 2 || got[0] != netpolicy.ServiceUser || got[1] != iptables.UserPluginAPISet {
		t.Fatalf("plugin job sets = %v", got)
	}
	if got := added["100.64.0.9"]; len(got) != 1 || got[0] != netpolicy.ServiceUser {
		t.Fatalf("user job sets = %v", got)
	}
	local := p.localPluginAPIIPs()
	if len(local) != 1 || !local[0].Equal(net.ParseIP("100.64.0.8")) {
		t.Fatalf("local plugin api IPs = %v", local)
	}
}

// Other hosts learn plugin API jobs from the flynn-net-user registrations
// that carry MetaPluginAPI.
func TestPluginAPIInstanceIPs(t *testing.T) {
	got := pluginAPIInstanceIPs([]*discoverd.Instance{
		{Addr: "100.64.1.2:1", Meta: map[string]string{"class": "user", netpolicy.MetaPluginAPI: "true"}},
		{Addr: "100.64.1.3:1", Meta: map[string]string{"class": "user"}},
		{Addr: "100.64.1.4:1", Meta: map[string]string{"class": "user", netpolicy.MetaPluginAPI: "false"}},
		nil,
	})
	if len(got) != 1 || !got[0].Equal(net.ParseIP("100.64.1.2")) {
		t.Fatalf("plugin api IPs = %v", got)
	}
}

func TestServiceSetsCoverTheController(t *testing.T) {
	for _, s := range serviceSets() {
		if s.set == iptables.ControllerServiceSet {
			if len(s.services) != 1 || s.services[0] != netpolicy.PluginAPIService {
				t.Fatalf("controller set services = %v", s.services)
			}
			return
		}
	}
	t.Fatal("no controller service set")
}
