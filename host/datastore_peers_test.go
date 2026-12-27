package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/iptables"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/sse"
)

const testHostKey = "host-key"

func testNetPolicy() *netPolicy {
	p := newNetPolicy(log15.New())
	p.hostKey = func() string { return testHostKey }
	p.setOverlay("100.64.0.0/16", true)
	return p
}

// registration is what the flynn-host of another node registers for job.
func registration(ip string, job *host.Job, key string) *discoverd.Instance {
	p := newNetPolicy(log15.New())
	p.hostKey = func() string { return key }
	return p.instance(pendingIP{job: job, ip: net.ParseIP(ip), since: time.UnixMilli(1000)})
}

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
	p := testNetPolicy()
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
	p.replaceSetIPs = func(s string, ips []net.IP) error {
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
	p := testNetPolicy()
	p.pending["local-kafka"] = pendingIP{job: dataJob("local-kafka", "app-a"), ip: net.ParseIP("100.64.1.3")}
	called := false
	replace := func(string, [][2]net.IP) error { called = true; return nil }
	p.replaceSetIPs = func(string, []net.IP) error { called = true; return nil }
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
	p := testNetPolicy()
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
	p := testNetPolicy()
	p.replaceSetIPs = func(string, []net.IP) error { return nil }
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
	reg := func(ip string, job *host.Job) *discoverd.Instance { return registration(ip, job, testHostKey) }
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
	p := testNetPolicy()
	var sets []string
	p.replaceSetIPs = func(set string, _ []net.IP) error { sets = append(sets, set); return errors.New("system") }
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

// Every engine has the key of discoverd, and a tenant can influence what an
// engine runs. So an engine can write any registration, also over that of
// another one. It has no host key: only the ports that a flynn-host signed for
// this address count, and only an address of a job.
func TestSyncDatastorePeersIgnoresForgedRegistrations(t *testing.T) {
	const good = "100.64.2.3"
	frob := frobJob("frob", "frobdb-harbor-48291")
	forge := func(addr string, meta map[string]string) *discoverd.Instance {
		out := registration(good, frob, testHostKey)
		out.Addr = addr
		for k, v := range meta {
			out.Meta[k] = v
		}
		return out
	}
	for name, tc := range map[string]struct {
		inst  *discoverd.Instance
		ports string
		// known is whether the address may be an engine at all.
		known bool
	}{
		"signed by a host":             {registration(good, frob, testHostKey), good + ":7654", true},
		"a node, no signature":         {&discoverd.Instance{Addr: "192.168.50.11:1", Meta: map[string]string{netpolicy.MetaDatastoreApp: "x", netpolicy.MetaDatastorePorts: "22,1113,5000"}}, "", false},
		"a node, signed":               {registration("192.168.50.11", frob, testHostKey), "", false},
		"no signature":                 {forge(good+":1", map[string]string{netpolicy.MetaDatastoreSig: ""}), "", true},
		"signed with another key":      {registration(good, frob, "discoverd-key"), "", true},
		"signed with no key":           {registration(good, frob, ""), "", true},
		"the admin port added":         {forge(good+":1", map[string]string{netpolicy.MetaDatastorePorts: "7654,7655"}), "", true},
		"signature of another address": {forge("100.64.2.4:1", nil), "", true},
		"signature of another app":     {forge(good+":1", map[string]string{netpolicy.MetaDatastoreApp: "y"}), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			p := testNetPolicy()
			p.pending["local"] = pendingIP{job: dataJob("local", "id-of-frobdb-harbor-48291"), ip: net.ParseIP("100.64.1.3")}
			p.replaceSetIPs = func(string, []net.IP) error { return nil }
			var ports []string
			p.replaceEnginePorts = func(_ string, list []netpolicy.EnginePort) error {
				for _, e := range list {
					ports = append(ports, net.JoinHostPort(e.IP.String(), strconv.Itoa(e.Port)))
				}
				return nil
			}
			paired := false
			if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return []*discoverd.Instance{tc.inst}, nil },
				func(_ string, pairs [][2]net.IP) error { paired = len(pairs) > 0; return nil }); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(ports, " "); got != tc.ports {
				t.Errorf("user jobs may open %q, want %q", got, tc.ports)
			}
			if ip := p.engineIP(tc.inst); (ip != nil) != tc.known {
				t.Errorf("address in %s: %v, want %v", netpolicy.ServiceData, ip, tc.known)
			}
			// A pair opens every port to the engines of the same app.
			if want := tc.known && tc.inst.Meta[netpolicy.MetaDatastoreApp] == "id-of-frobdb-harbor-48291"; paired != want {
				t.Errorf("paired with an engine of the app: %v, want %v", paired, want)
			}
		})
	}
	// Without a key of its own this host cannot check a signature.
	p := testNetPolicy()
	p.hostKey = func() string { return "" }
	p.replaceSetIPs = func(string, []net.IP) error { return nil }
	p.replaceEnginePorts = func(_ string, list []netpolicy.EnginePort) error {
		if len(list) != 0 {
			t.Errorf("no host key: %v", list)
		}
		return nil
	}
	for _, key := range []string{"", testHostKey} {
		inst := registration(good, frob, key)
		if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return []*discoverd.Instance{inst}, nil }, func(string, [][2]net.IP) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

// A pair opens every port between two engines, also those that ask for no password.
// An engine can write a registration with its own address and another app, or with
// the address of another engine and its own app (EDGE-29). What a flynn-host signed
// for an address counts more than what anybody wrote.
func TestAnEngineCannotJoinAnotherApp(t *testing.T) {
	const (
		local  = "100.64.1.3" // engine of the victim on this host
		peer   = "100.64.2.3" // engine of the victim on another host
		evil   = "100.64.2.9"
		pgIP   = "100.64.4.3"
		victim = "app-victim"
	)
	pg := dataJob("pg", "pg")
	pg.Metadata["flynn-controller.app_name"] = "postgres"
	signed := func(ip string, job *host.Job) *discoverd.Instance { return registration(ip, job, testHostKey) }
	// The engine that had the address before was the victim's.
	old := func(ip string, job *host.Job) *discoverd.Instance {
		p := testNetPolicy()
		inst := p.instance(pendingIP{job: job, ip: net.ParseIP(ip), since: time.UnixMilli(999)})
		inst.Addr = ip + ":2"
		return inst
	}
	written := func(ip string, meta map[string]string) *discoverd.Instance {
		return &discoverd.Instance{Addr: ip + ":2", Meta: meta}
	}
	claim := func(ip, app string) *discoverd.Instance {
		return written(ip, map[string]string{"class": "datastore", netpolicy.MetaDatastoreApp: app})
	}
	const pairs = local + ">" + peer + " " + peer + ">" + local
	for name, tc := range map[string]struct {
		forged *discoverd.Instance
	}{
		"nothing":                            {nil},
		"its address, the app of the victim": {claim(evil, victim)},
		"its address, no app":                {written(evil, map[string]string{"class": "datastore"})},
		"an engine of the victim, its app":   {claim(peer, "app-evil")},
		"a local engine, its app":            {claim(local, "app-evil")},
		"the platform postgres, its app":     {claim(pgIP, "app-evil")},
		"an engine of the victim as the platform's": {written(peer, map[string]string{
			netpolicy.MetaDatastoreApp: victim, netpolicy.MetaDatastoreSystem: "true"})},
		"an old signature for its address": {old(evil, dataJob("gone", victim))},
		"an old signature, a new time": {func() *discoverd.Instance {
			i := old(evil, dataJob("gone", victim))
			i.Meta[netpolicy.MetaDatastoreSince] = "9999"
			return i
		}()},
	} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, first %v", name, first), func(t *testing.T) {
				insts := []*discoverd.Instance{
					signed(peer, dataJob("peer", victim)), signed(evil, dataJob("evil", "app-evil")), signed(pgIP, pg),
				}
				if tc.forged != nil {
					insts = append(insts, tc.forged)
					if first {
						slices.Reverse(insts)
					}
				}
				p := testNetPolicy()
				p.pending["local"] = pendingIP{job: dataJob("local", victim), ip: net.ParseIP(local)}
				if got, system := syncedPeers(t, p, insts); got != pairs || system != pgIP {
					t.Errorf("pairs %s, want %s; platform %s, want %s", got, pairs, system, pgIP)
				}
			})
		}
	}
}

// During a rolling update there are hosts that do not sign. Their engines keep
// their peers, and the log names each of them once.
func TestUnsignedEnginesKeepTheirPeersAndAreLogged(t *testing.T) {
	const local, peer, other = "100.64.1.3", "100.64.2.3", "100.64.3.3"
	const both = local + ">" + peer + " " + peer + ">" + local
	p := testNetPolicy()
	var logged []string
	p.log.SetHandler(log15.FuncHandler(func(r *log15.Record) error {
		logged = append(logged, fmt.Sprint(r.Lvl, r.Ctx))
		return nil
	}))
	p.pending["local"] = pendingIP{job: dataJob("local", "a"), ip: net.ParseIP(local)}
	for i, tc := range []struct {
		insts []*discoverd.Instance
		pairs string
		logs  int
	}{
		{[]*discoverd.Instance{registration(peer, dataJob("peer", "a"), ""), registration(other, dataJob("other", "b"), testHostKey)}, both, 1},
		{[]*discoverd.Instance{registration(peer, dataJob("peer", "a"), ""), registration(other, dataJob("other", "b"), testHostKey)}, both, 0},
		// The host got the new version.
		{[]*discoverd.Instance{registration(peer, dataJob("peer", "a"), testHostKey)}, both, 0},
		{[]*discoverd.Instance{registration(peer, dataJob("peer", "a"), "another key")}, both, 1},
		{[]*discoverd.Instance{registration(peer, dataJob("peer", "b"), "another key")}, "", 1},
	} {
		logged = nil
		if got, _ := syncedPeers(t, p, tc.insts); got != tc.pairs {
			t.Errorf("%d: pairs %q, want %q", i, got, tc.pairs)
		}
		if len(logged) != tc.logs || tc.logs == 1 && !strings.Contains(logged[0], peer) {
			t.Errorf("%d: logged %q, want %d", i, logged, tc.logs)
		}
	}
	// A host without a key can check nothing, so it has nothing to tell.
	p.hostKey = func() string { return "" }
	logged = nil
	if got, _ := syncedPeers(t, p, []*discoverd.Instance{registration(peer, dataJob("peer", "a"), testHostKey)}); got != both || len(logged) != 0 {
		t.Errorf("no key: pairs %q, logged %q", got, logged)
	}
}

// The signature has the time at which the engine got its address, and that does not
// change while it runs.
func TestTrackSignsEveryEngine(t *testing.T) {
	p := testNetPolicy()
	p.addSetIP = func(string, net.IP) error { return nil }
	var inst *discoverd.Instance
	hb := &metaHeartbeater{}
	p.registerInstance = func(_ string, i *discoverd.Instance) (discoverd.Heartbeater, error) { inst = i; return hb, nil }
	ip, before := net.ParseIP("100.64.1.3"), time.Now().UnixMilli()
	if err := p.Track(dataJob("kafka", "a"), ip); err != nil {
		t.Fatal(err)
	}
	if since, ok := netpolicy.DatastoreSigned(inst.Meta, testHostKey, ip); !ok || since < before || since > time.Now().UnixMilli() {
		t.Fatalf("signed %v since %d: %v", ok, since, inst.Meta)
	}
	time.Sleep(2 * time.Millisecond)
	p.registerPending(netpolicy.ServiceData)
	if len(hb.sent) != 0 {
		t.Fatalf("registered again: %v", hb.sent)
	}
	if err := p.Track(userJob("web"), net.ParseIP("100.64.1.4")); err != nil {
		t.Fatal(err)
	}
	if inst.Meta[netpolicy.MetaDatastoreSig] != "" {
		t.Fatalf("a user job is signed as an engine: %v", inst.Meta)
	}
}

// syncedPeers is the peer pairs and the platform engines that p finds in insts.
func syncedPeers(t *testing.T, p *netPolicy, insts []*discoverd.Instance) (pairs, system string) {
	t.Helper()
	var got, sys []string
	p.replaceEnginePorts = func(string, []netpolicy.EnginePort) error { return nil }
	p.replaceSetIPs = func(_ string, ips []net.IP) error {
		for _, ip := range ips {
			sys = append(sys, ip.String())
		}
		return nil
	}
	if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return insts, nil }, func(_ string, list [][2]net.IP) error {
		for _, pr := range list {
			got = append(got, pr[0].String()+">"+pr[1].String())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	sort.Strings(sys)
	return strings.Join(got, " "), strings.Join(sys, " ")
}

// Before flannel has told the host its network no address can be checked. The
// sets of the flynn-host that ran before stay as they are.
func TestSyncDatastorePeersWaitsForTheNetwork(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.hostKey = func() string { return testHostKey }
	called := 0
	p.replaceSetIPs = func(string, []net.IP) error { called++; return nil }
	p.replaceEnginePorts = func(string, []netpolicy.EnginePort) error { called++; return nil }
	sync := func() {
		t.Helper()
		if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return nil, nil }, func(string, [][2]net.IP) error { called++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if sync(); called != 0 {
		t.Fatal("a set was replaced before the network is known")
	}
	p.setOverlay("100.64.0.0/16", true)
	select {
	case <-p.dataPeersChanged:
	default:
		t.Fatal("the network must start a sync")
	}
	if sync(); called != 3 {
		t.Fatalf("sets replaced: %d", called)
	}
	// overlay:set can widen the network. A wrong one changes nothing.
	at := func(ip string) bool { return p.engineIP(&discoverd.Instance{Addr: ip + ":1"}) != nil }
	if p.setOverlay("nonsense", true); at("100.65.2.3") || !at("100.64.17.1") {
		t.Fatal("addresses of the first network")
	}
	p.setOverlay("100.64.0.0/10", true)
	if !at("100.65.2.3") || at("192.168.50.11") {
		t.Fatal("addresses of the wider network")
	}
}

// A flannel from before the report of its network leaves the host with a guess,
// which is too small when the network is wider than /16. Every rule that closes
// an engine needs its address in flynn-net-data, so the guess must not take one
// out. It opens no port outside of it.
func TestAGuessedNetworkTakesNoEngineOut(t *testing.T) {
	p := newNetPolicy(log15.New())
	p.hostKey = func() string { return testHostKey }
	p.setOverlay("100.64.0.0/16", false)
	p.replaceSetIPs = func(string, []net.IP) error { return nil }
	var got []string
	p.replaceEnginePorts = func(_ string, list []netpolicy.EnginePort) error {
		for _, e := range list {
			got = append(got, e.IP.String())
		}
		return nil
	}
	inside, outside := registration("100.64.2.3", frobJob("a", "frobdb-harbor-48291"), testHostKey), registration("100.65.2.3", frobJob("b", "frobdb-inlet-48291"), testHostKey)
	if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return []*discoverd.Instance{inside, outside}, nil }, func(string, [][2]net.IP) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "100.64.2.3" {
		t.Errorf("open ports at %v", got)
	}
	if p.engineIP(outside) == nil {
		t.Error("the engine is in no set, so user jobs can open its admin port")
	}
}

func TestOverlayIsToldOnlyByFlannel(t *testing.T) {
	for in, want := range map[string]struct {
		network string
		told    bool
	}{
		"":               {"100.64.0.0/16", false},
		"nonsense":       {"100.64.0.0/16", false},
		"fd00::/64":      {"100.64.0.0/16", false},
		"100.64.0.0/10":  {"100.64.0.0/10", true},
		"100.64.0.0/16 ": {"100.64.0.0/16", true},
	} {
		if network, told := overlayNetwork("100.64.1.1/24", in); network != want.network || told != want.told {
			t.Errorf("%q: %s %v, want %v", in, network, told, want)
		}
	}
}

type metaHeartbeater struct {
	fakeHeartbeater
	sent []map[string]string
	err  error
}

func (m *metaHeartbeater) SetMeta(meta map[string]string) error {
	if m.err == nil {
		m.sent = append(m.sent, meta)
	}
	return m.err
}

// The host key can change while an engine runs, and a host can get its first key
// after the engine was started.
func TestPortsAreSignedAgainAfterANewHostKey(t *testing.T) {
	key, hb := "", &metaHeartbeater{}
	p := testNetPolicy()
	p.hostKey = func() string { return key }
	p.addSetIP = func(string, net.IP) error { return nil }
	p.registerInstance = func(_ string, inst *discoverd.Instance) (discoverd.Heartbeater, error) { return hb, nil }
	ip := net.ParseIP("100.64.1.3")
	if err := p.Track(frobJob("frob", "frobdb-harbor-48291"), ip); err != nil {
		t.Fatal(err)
	}
	p.registerPending(netpolicy.ServiceData)
	if len(hb.sent) != 0 {
		t.Fatalf("nothing changed: %v", hb.sent)
	}
	key, hb.err = "first", errors.New("no leader")
	p.registerPending(netpolicy.ServiceData)
	hb.err = nil
	for _, next := range []string{"first", "second"} {
		key = next
		hb.sent = nil
		p.registerPending(netpolicy.ServiceData)
		p.registerPending(netpolicy.ServiceData)
		if len(hb.sent) != 1 || len(netpolicy.DatastorePortsFromMeta(hb.sent[0], next, ip)) != 1 {
			t.Fatalf("key %s: %v", next, hb.sent)
		}
	}
}

// Other hosts and the sync loop read the ports of the job from Track on.
func TestRunAssignsThePortsBeforeTrack(t *testing.T) {
	src, err := os.ReadFile("libcontainer_backend.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(src), ") Run(job *host.Job, runConfig *RunConfig")
	assign, track := strings.Index(body, "assignListenPorts("), strings.Index(body, "netpol.Track(")
	if assign < 0 || assign > track {
		t.Fatal("Run must assign the listen ports before Track publishes them")
	}
	job := frobJob("frob", "frobdb-harbor-48291")
	job.Config.Ports[0].Port = 0
	if err := assignListenPorts(job); err != nil {
		t.Fatal(err)
	}
	if got := netpolicy.OverlayInstanceMeta(job)[netpolicy.MetaDatastorePorts]; got != strconv.Itoa(host.DefaultListenPort) {
		t.Fatalf("published ports = %q", got)
	}
	job.Config.Ports[0].Proto = "sctp"
	if err := assignListenPorts(job); err == nil {
		t.Fatal("unknown protocol")
	}
}

// flynn-net-data is filled from the events of the service and from its whole
// list. No way in is open for an address that no job can have.
func TestTheEngineSetHasOnlyOverlayAddresses(t *testing.T) {
	job := frobJob("frob", "frobdb-harbor-48291")
	insts := []*discoverd.Instance{registration("192.168.50.11", job, testHostKey), registration("100.64.2.3", job, testHostKey)}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
			http.NotFound(w, r)
			return
		default:
		}
		if strings.HasSuffix(r.URL.Path, "/instances") {
			httphelper.JSON(w, 200, insts)
			return
		}
		events := make(chan *discoverd.Event, 3)
		for _, inst := range insts {
			events <- &discoverd.Event{Service: netpolicy.ServiceData, Kind: discoverd.EventKindUp, Instance: inst}
		}
		events <- &discoverd.Event{Service: netpolicy.ServiceData, Kind: discoverd.EventKindCurrent}
		go func() { <-done; close(events) }()
		sse.ServeStream(w, events, nil)
	}))
	defer srv.Close()
	defer close(done)
	type write struct {
		set, ips string
		whole    bool
	}
	writes := make(chan write, 20)
	host := func(p *netPolicy) *discoverd.Client {
		p.addSetIP = func(set string, ip net.IP) error { writes <- write{set, ip.String(), false}; return nil }
		p.replaceSetIPs = func(set string, ips []net.IP) error {
			writes <- write{set, strings.Trim(fmt.Sprint(ips), "[]"), true}
			return nil
		}
		return discoverd.NewClientWithURL(srv.URL)
	}
	want := func(what string, list ...write) {
		t.Helper()
		for _, w := range list {
			select {
			case got := <-writes:
				if got != w {
					t.Fatalf("%s: %+v, want %+v", what, got, w)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: nothing was written, want %+v", what, w)
			}
		}
	}

	p := testNetPolicy()
	p.client = host(p)
	go p.watch(netpolicy.ServiceData)
	want("watch", write{netpolicy.ServiceData, "100.64.2.3", false}, write{netpolicy.ServiceData, "100.64.2.3", true})
	p.mu.Lock()
	p.client = nil // the end of watch
	p.mu.Unlock()

	// The other classes are as before: a job in no set would be under no rule.
	p = testNetPolicy()
	if err := p.syncSet(host(p), netpolicy.ServiceSys); err != nil {
		t.Fatal(err)
	}
	want("system", write{netpolicy.ServiceSys, "192.168.50.11 100.64.2.3", true})

	// Nothing is taken out before the network is known, and then all at once.
	p = newNetPolicy(log15.New())
	p.client = host(p)
	if err := p.syncSet(p.client, netpolicy.ServiceData); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 0 {
		t.Fatalf("network not known: %+v", <-writes)
	}
	p.setOverlay("100.64.0.0/16", true)
	want("network", write{netpolicy.ServiceData, "100.64.2.3", true})
}

// overlay:set widens the network of a running host.
func TestOverlaySetReachesTheEngineSets(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	l := &LibcontainerBackend{LibcontainerConfig: &LibcontainerConfig{}, netpol: testNetPolicy()}
	h := &Host{backend: l, status: &host.HostStatus{Network: &host.NetworkConfig{Subnet: "100.64.1.1/24"}}}
	wide := &discoverd.Instance{Addr: "100.65.2.3:1"}
	if l.netpol.engineIP(wide) != nil {
		t.Fatal("outside of the first network")
	}
	// There is no flannel.1 here. The rules and the sets do not wait for it.
	_, err := h.ApplyOverlayNetwork("100.64.0.0/10")
	if l.netpol.engineIP(wide) == nil {
		t.Fatalf("the sets still have the first network: %v", err)
	}
}

func TestTheBackendSignsWithTheKeyOfTheHost(t *testing.T) {
	l := &LibcontainerBackend{netpol: newNetPolicy(log15.New())}
	h := &Host{authKey: "first"}
	l.SetHost(h)
	if got := l.netpol.hostKey(); got != "first" {
		t.Fatalf("key %q", got)
	}
	h.setAuthKey("second")
	if got := l.netpol.hostKey(); got != "second" {
		t.Fatalf("key %q", got)
	}
}
