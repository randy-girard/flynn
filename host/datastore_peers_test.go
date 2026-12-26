package main

import (
	"errors"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

func dataJob(id, app string) *host.Job {
	return &host.Job{ID: id, Metadata: map[string]string{
		"flynn-system-app":           "true",
		"flynn-datastore":            "true",
		"flynn-controller.app":       app,
		"flynn-controller.app_name":  "kafka-" + app,
		"flynn-controller.type":      "kafka",
		"flynn-controller.formation": "true",
	}}
}

// TestSyncDatastorePeersPairsSameAppEngines (EDGE-29): the peer set pairs
// engines of the same app, from discoverd registrations and from this
// host's own datastore jobs (which may not be registered yet). Other
// classes' local jobs are ignored.
func TestSyncDatastorePeersPairsSameAppEngines(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.pending["local-kafka"] = pendingIP{job: dataJob("local-kafka", "app-a"), ip: net.ParseIP("100.64.1.3")}
	p.pending["local-web"] = pendingIP{job: &host.Job{ID: "local-web", Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "web"}}, ip: net.ParseIP("100.64.1.4")}
	lookup := func() ([]*discoverd.Instance, error) {
		return []*discoverd.Instance{
			{Addr: "100.64.2.3:1", Meta: map[string]string{"class": "datastore", netpolicy.MetaDatastoreApp: "app-a"}},
			{Addr: "100.64.3.3:1", Meta: map[string]string{"class": "datastore", netpolicy.MetaDatastoreApp: "app-b"}},
			{Addr: "100.64.4.3:1", Meta: map[string]string{"class": "datastore", netpolicy.MetaDatastoreApp: "pg", netpolicy.MetaDatastoreSystem: "true"}},
		}, nil
	}
	var set string
	var got []string
	var sysIPs []string
	p.replaceEnginePorts = func(string, []netpolicy.EnginePort) error { return nil }
	p.replaceSystemIPs = func(s string, ips []net.IP) error {
		if s != iptables.DataSystemSet {
			t.Fatalf("system set = %q", s)
		}
		for _, ip := range ips {
			sysIPs = append(sysIPs, ip.String())
		}
		return nil
	}
	replace := func(s string, pairs [][2]net.IP) error {
		set = s
		for _, pr := range pairs {
			got = append(got, pr[0].String()+">"+pr[1].String())
		}
		sort.Strings(got)
		return nil
	}
	if err := p.syncDatastorePeers(lookup, replace); err != nil {
		t.Fatal(err)
	}
	if set != iptables.DataPeerSet {
		t.Fatalf("replaced %q, want %s", set, iptables.DataPeerSet)
	}
	want := "100.64.1.3>100.64.2.3 100.64.2.3>100.64.1.3"
	if strings.Join(got, " ") != want {
		t.Fatalf("pairs = %v, want %s", got, want)
	}
	if strings.Join(sysIPs, " ") != "100.64.4.3" {
		t.Fatalf("system datastore IPs = %v", sysIPs)
	}
}

// TestSyncDatastorePeersKeepsLiveSetOnLookupError: a failed discoverd
// lookup must not replace the set with only the local engines, which would
// cut same-app peers on other hosts off from each other.
func TestSyncDatastorePeersKeepsLiveSetOnLookupError(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.pending["local-kafka"] = pendingIP{job: dataJob("local-kafka", "app-a"), ip: net.ParseIP("100.64.1.3")}
	called := false
	replace := func(string, [][2]net.IP) error { called = true; return nil }
	p.replaceSystemIPs = func(string, []net.IP) error { called = true; return nil }
	p.replaceEnginePorts = func(string, []netpolicy.EnginePort) error { called = true; return nil }
	if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return nil, errors.New("leader election") }, replace); err == nil {
		t.Fatal("want the lookup error")
	}
	if called {
		t.Fatal("live set replaced after a failed lookup")
	}
	// No flynn-net-data service yet (fresh cluster): local engines only.
	notFound := func() ([]*discoverd.Instance, error) {
		return nil, httphelper.JSONError{Code: httphelper.ObjectNotFoundErrorCode}
	}
	if err := p.syncDatastorePeers(notFound, replace); err != nil || !called {
		t.Fatalf("not-found must replace from local jobs: err=%v called=%v", err, called)
	}
}

// TestTrackNudgesDatastorePeerSync: a new local engine is paired at once,
// not on the next 15-second resync.
func TestTrackNudgesDatastorePeerSync(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.addSetIP = func(string, net.IP) error { return nil }
	if err := p.Track(dataJob("local-kafka", "app-a"), net.ParseIP("100.64.1.3")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.dataPeersChanged:
	default:
		t.Fatal("Track of a datastore engine must nudge the peer set sync")
	}
}

// frobJob is an engine of a plugin that Flynn has no port list for. Clients open
// 7654; the admin API is on 7655.
func frobJob(id, name string) *host.Job {
	j := dataJob(id, "id-of-"+name)
	j.Metadata["flynn-controller.app_name"] = name
	j.Config.Ports = []host.Port{
		{Port: 7654, Proto: "tcp", Service: &host.Service{Name: name}},
		{Port: 7655, Proto: "tcp", Service: &host.Service{Name: name + "-admin"}},
	}
	return j
}

// TestSyncDatastorePeersFillsTheClientPorts (NEW-161): user jobs may open the
// client port of an engine that Flynn has no port list for. The set comes from
// this host's own engines and from the registrations of other hosts, and an
// entry goes when the instance moves.
func TestSyncDatastorePeersFillsTheClientPorts(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.replaceSystemIPs = func(string, []net.IP) error { return nil }
	var got []string
	p.replaceEnginePorts = func(set string, ports []netpolicy.EnginePort) error {
		if set != iptables.DataPortSet {
			t.Fatalf("set = %q", set)
		}
		got = nil
		for _, e := range ports {
			got = append(got, net.JoinHostPort(e.IP.String(), strconv.Itoa(e.Port)))
		}
		return nil
	}
	pairs := func(string, [][2]net.IP) error { return nil }
	reg := func(ip string, job *host.Job) *discoverd.Instance {
		return &discoverd.Instance{Addr: ip + ":1", Meta: netpolicy.OverlayInstanceMeta(job)}
	}
	var insts []*discoverd.Instance
	sync := func() string {
		t.Helper()
		if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return insts, nil }, pairs); err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}
	pg := dataJob("pg", "pg")
	pg.Metadata["flynn-controller.app_name"] = "postgres"
	pg.Config.Ports = []host.Port{{Port: 5433, Proto: "tcp", Service: &host.Service{Name: "postgres"}}}

	p.pending["local"] = pendingIP{job: frobJob("local", "frobdb-harbor-48291"), ip: net.ParseIP("100.64.1.3")}
	p.pending["web"] = pendingIP{job: userJob("web"), ip: net.ParseIP("100.64.1.4")}
	insts = []*discoverd.Instance{
		reg("100.64.1.3", frobJob("local", "frobdb-harbor-48291")),
		reg("100.64.2.3", frobJob("other", "frobdb-ridge-11111")),
		reg("100.64.3.3", dataJob("kafka", "app-b")),
		reg("100.64.4.3", pg),
		// An older flynn-host names no ports.
		{Addr: "100.64.5.3:1", Meta: map[string]string{"class": "datastore", netpolicy.MetaDatastoreApp: "x"}},
		// The address of a job of this host that is no engine: the
		// registration of an engine that had it before.
		reg("100.64.1.4", frobJob("gone", "frobdb-mesa-22222")),
	}
	if s := sync(); s != "100.64.1.3:7654 100.64.2.3:7654" {
		t.Fatalf("ports = %s", s)
	}
	// The local engine moved to another host.
	delete(p.pending, "local")
	insts = []*discoverd.Instance{reg("100.64.2.9", frobJob("moved", "frobdb-harbor-48291"))}
	if s := sync(); s != "100.64.2.9:7654" {
		t.Fatalf("ports after a move = %s", s)
	}
	// A built-in engine got the address of an engine that is gone, whose
	// registration has not expired yet.
	p.pending["redis"] = pendingIP{job: dataJob("redis", "r"), ip: net.ParseIP("100.64.2.9")}
	if s := sync(); s != "" {
		t.Fatalf("ports of a reused address = %s", s)
	}
	insts = nil
	if s := sync(); s != "" {
		t.Fatalf("ports with no engine = %s", s)
	}
}

// A set that cannot be replaced does not keep the other sets from being
// replaced.
func TestSyncDatastorePeersReplacesEverySet(t *testing.T) {
	p := newNetPolicy(log15.New())
	var sets []string
	p.replaceSystemIPs = func(set string, _ []net.IP) error { sets = append(sets, set); return errors.New("system") }
	p.replaceEnginePorts = func(set string, _ []netpolicy.EnginePort) error { sets = append(sets, set); return errors.New("ports") }
	err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return nil, nil },
		func(set string, _ [][2]net.IP) error { sets = append(sets, set); return nil })
	if err == nil || !strings.Contains(err.Error(), "ports") || !strings.Contains(err.Error(), "system") {
		t.Fatalf("err = %v", err)
	}
	if want := []string{iptables.DataPortSet, iptables.DataPeerSet, iptables.DataSystemSet}; !slices.Equal(sets, want) {
		t.Fatalf("sets = %v, want %v", sets, want)
	}
	err = p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return nil, nil },
		func(string, [][2]net.IP) error { return errors.New("pairs") })
	if err == nil || !strings.Contains(err.Error(), "ports") || !strings.Contains(err.Error(), "pairs") {
		t.Fatalf("err = %v", err)
	}
}
