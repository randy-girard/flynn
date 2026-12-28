package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// awayCluster is the discoverd of a cluster and one of its flynn-hosts. Host 1 has the jobs
// 100.64.1.0/24 and the public IP 192.0.2.1, and so on.
type awayCluster struct {
	*testing.T
	client *discoverd.Client
	p      *netPolicy
	now    time.Time
	mu     sync.Mutex
	// engines and hosts are what is registered, leases the hosts that have a network.
	engines  []*discoverd.Instance
	hosts    []*discoverd.Instance
	leases   []int
	moved    int // host 0 has the network of this one
	hostsErr bool
	// enginesErr is for the engines what hostsErr is for the hosts.
	enginesErr bool
	sets       map[string]string
}

func newAwayCluster(t *testing.T, hosts ...int) *awayCluster {
	c := &awayCluster{T: t, p: testNetPolicy(), now: time.Now(), sets: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		var insts []*discoverd.Instance
		switch r.URL.Path {
		case "/services/flannel/meta":
			subnets := map[string]any{}
			for _, n := range c.leases {
				if n == 0 {
					subnets[fmt.Sprintf("100.64.%d.0-24", c.moved)] = map[string]string{"PublicIP": "192.0.2.100"}
					continue
				}
				subnets[fmt.Sprintf("100.64.%d.0-24", n)] = map[string]string{"PublicIP": fmt.Sprintf("192.0.2.%d", n)}
			}
			data, _ := json.Marshal(map[string]any{"config": map[string]string{"Network": "100.64.0.0/16"}, "subnets": subnets})
			httphelper.JSON(w, 200, &discoverd.ServiceMeta{Data: data})
			return
		case "/services/flynn-host/instances":
			if c.hostsErr {
				httphelper.ValidationError(w, "", "no answer")
				return
			}
			insts = c.hosts
		case "/services/" + netpolicy.ServiceData + "/instances":
			if c.enginesErr {
				httphelper.ValidationError(w, "", "no answer")
				return
			}
			insts = c.engines
		}
		if insts == nil {
			httphelper.ObjectNotFoundError(w, "service not found")
			return
		}
		httphelper.JSON(w, 200, insts)
	}))
	t.Cleanup(srv.Close)
	c.client = discoverd.NewClientWithURL(srv.URL)
	c.p.now = func() time.Time { return c.now }
	c.p.replaceSetIPs = func(set string, ips []net.IP) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		var s []string
		for _, ip := range ips {
			s = append(s, ip.String())
		}
		slices.Sort(s)
		c.sets[set] = strings.Join(s, " ")
		return nil
	}
	c.p.replaceEnginePorts = func(set string, ports []netpolicy.EnginePort) error {
		c.sets["ports"] = fmt.Sprint(len(ports))
		return nil
	}
	c.follow()
	c.leases = hosts
	c.up(hosts...)
	return c
}

// up registers the flynn-hosts, and no others.
func (c *awayCluster) up(hosts ...int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hosts = nil
	for _, n := range hosts {
		c.hosts = append(c.hosts, &discoverd.Instance{Addr: fmt.Sprintf("192.0.2.%d:1113", n), Meta: map[string]string{"id": fmt.Sprintf("host%d", n)}})
	}
}

func (c *awayCluster) register(engines ...*discoverd.Instance) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.engines = engines
}

// want looks after d. engines is what must be in the set.
func (c *awayCluster) want(what string, d time.Duration, engines ...string) {
	c.Helper()
	c.now = c.now.Add(d)
	if err := c.p.syncSet(c.client, netpolicy.ServiceData); err != nil {
		c.Fatal(err)
	}
	c.mu.Lock()
	got := c.sets[netpolicy.ServiceData]
	c.mu.Unlock()
	if want := strings.Join(engines, " "); got != want {
		c.Fatalf("%s: engines %q, want %q", what, got, want)
	}
}

// pairs is the engines that may open each other on every port.
func (c *awayCluster) pairs() (n int) {
	c.Helper()
	lookup := func() ([]*discoverd.Instance, error) { return c.p.engines(c.client) }
	if err := c.p.syncDatastorePeers(lookup, func(_ string, list [][2]net.IP) error { n = len(list); return nil }); err != nil {
		c.Fatal(err)
	}
	return n
}

// follow makes the sets follow the events too, not only the looks at the whole list.
func (c *awayCluster) follow() {
	change := func(set string, ip net.IP, in bool) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		s := slices.DeleteFunc(strings.Fields(c.sets[set]), func(s string) bool { return s == ip.String() })
		if in {
			s = append(s, ip.String())
		}
		slices.Sort(s)
		c.sets[set] = strings.Join(s, " ")
		return nil
	}
	c.p.addSetIP = func(set string, ip net.IP) error { return change(set, ip, true) }
	c.p.delSetIP = func(set string, ip net.IP) error { return change(set, ip, false) }
}

// event is what discoverd tells of the registration of an engine.
func (c *awayCluster) event(kind discoverd.EventKind, inst *discoverd.Instance) {
	c.p.handleEvent(c.client, netpolicy.ServiceData, &discoverd.Event{Kind: kind, Instance: inst})
}

// expire is the registration of an engine that ends because nobody renewed it, or because
// something else than its flynn-host removed it.
func (c *awayCluster) expire(inst *discoverd.Instance) {
	c.mu.Lock()
	c.engines = slices.DeleteFunc(slices.Clone(c.engines), func(i *discoverd.Instance) bool { return i.Addr == inst.Addr })
	c.mu.Unlock()
	c.event(discoverd.EventKindDown, inst)
}

// over is the registration of an engine that has ended, as its flynn-host leaves it.
func over(inst *discoverd.Instance) *discoverd.Instance {
	ended := inst.Clone()
	ended.Meta = netpolicy.EndedDatastoreMeta(inst.Meta, testHostKey, overlayInstanceIP(inst))
	return ended
}

// end is an engine that ends while its flynn-host is there.
func (c *awayCluster) end(inst *discoverd.Instance) {
	ended := over(inst)
	c.mu.Lock()
	for i, e := range c.engines {
		if e.Addr == inst.Addr {
			c.engines = slices.Clone(c.engines)
			c.engines[i] = ended
		}
	}
	c.mu.Unlock()
	c.event(discoverd.EventKindUpdate, ended)
	c.expire(ended)
}

// open is the engines in the set now, without a look.
func (c *awayCluster) open() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sets[netpolicy.ServiceData]
}

const engineOne, engineTwo = "100.64.1.3", "100.64.2.3"

// engineAt is the registration of an engine of app that has ip since the given time.
func engineAt(ip, app string, since int64) *discoverd.Instance {
	p := testNetPolicy()
	p.hostKey = func() string { return testHostKey }
	return p.instance(pendingIP{job: frobJob("host-"+app, app), ip: net.ParseIP(ip), since: time.UnixMilli(since)})
}

// The order of a stop of 52 seconds on a live cluster: the registration of the engine ends some
// seconds before the one of its flynn-host. Every second in between a new connection to the
// database was dropped (NEW-258).
func TestAnEngineIsOpenInEverySecondOfAStop(t *testing.T) {
	const app = "frobdb-harbor-48291"
	e1, e2 := engineAt(engineOne, app, 1000), engineAt(engineTwo, app, 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(e1, e2)
	c.want("both run", 0, engineOne, engineTwo)
	for second := range 120 {
		c.now = c.now.Add(time.Second)
		switch second {
		case 6:
			c.expire(e2)
		case 13:
			c.up(1)
		case 52:
			c.up(1, 2)
		case 55:
			e2 = engineAt(engineTwo, app, 5000)
			c.register(e1, e2)
			c.event(discoverd.EventKindUp, e2)
		}
		if got, want := c.open(), engineOne+" "+engineTwo; got != want {
			t.Fatalf("second %d after the stop: engines %q, want %q", second, got, want)
		}
		if n := c.pairs(); n != 2 || c.sets["ports"] != "2" {
			t.Fatalf("second %d after the stop: %d pairs, client ports of %s engines", second, n, c.sets["ports"])
		}
		if second%15 == 10 {
			c.want(fmt.Sprintf("the look in second %d after the stop", second), 0, engineOne, engineTwo)
		}
	}
}

// A flynn-host registers its engines and renews that every few seconds. While it is
// stopped or hangs the engines run on, and nothing fails over to another host. The other
// hosts dropped every new connection of a user job to them (NEW-256).
func TestAnEngineStaysOpenWhileItsHostIsAway(t *testing.T) {
	const app = "frobdb-harbor-48291"
	e1, e2 := engineAt(engineOne, app, 1000), engineAt(engineTwo, app, 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(e1, e2)
	c.want("both run", 0, engineOne, engineTwo)
	if n := c.pairs(); n != 2 || c.sets["ports"] != "2" {
		t.Fatalf("%d pairs, client ports of %s engines", n, c.sets["ports"])
	}
	c.end(e2)
	c.want("an engine ends", 0, engineOne)
	e2 = engineAt(engineTwo, app, 1100)
	c.register(e1, e2)
	c.want("another one starts", 0, engineOne, engineTwo)

	// The registrations of a host and its engines do not end in the same second.
	c.register(e1)
	c.want("host2 hangs: first the engine", 0, engineOne, engineTwo)
	c.up(1)
	c.want("then the host", 5*time.Second, engineOne, engineTwo)
	c.want("two days later", 48*time.Hour, engineOne, engineTwo)
	if n := c.pairs(); n != 2 || c.sets["ports"] != "2" {
		t.Fatalf("host2 is away: %d pairs, client ports of %s engines", n, c.sets["ports"])
	}
	c.hostsErr = true
	c.want("who is there is not known", 0, engineOne, engineTwo)
	c.hostsErr = false

	// It comes back, and registers itself before the engines that still run.
	c.up(1, 2)
	c.want("host2 is back", 0, engineOne, engineTwo)
	c.want("and registers", engineBackWait-time.Second, engineOne, engineTwo)
	e2 = engineAt(engineTwo, app, 5000)
	c.register(e1, e2)
	c.want("its engine", 0, engineOne, engineTwo)
	c.want("an hour", time.Hour, engineOne, engineTwo)
	c.end(e2)
	c.want("the engine ends", 0, engineOne)

	// The same registration comes back, as after trouble with discoverd.
	e2 = engineAt(engineTwo, app, 6000)
	c.register(e1, e2)
	c.want("another one starts", 0, engineOne, engineTwo)
	c.register(e1)
	c.up(1)
	c.want("host2 is not registered", 0, engineOne, engineTwo)
	c.up(1, 2)
	c.register(e1, e2)
	c.want("both are", 0, engineOne, engineTwo)
	c.up(1)
	c.want("host2 stops", 0, engineOne, engineTwo)
	c.end(e1)
	c.want("the engine of host1 ends, and none is registered", 0, engineTwo)
	e1 = engineAt(engineOne, app, 7000)
	c.register(e1)
	c.up(1, 2)
	c.want("host2 is back without the engine", 0, engineOne, engineTwo)
	c.want("which ended meanwhile", engineBackWait, engineOne)

	// A shutdown of flynn-host is told before it goes.
	c.register(e1, e2)
	c.want("both once more", 0, engineOne, engineTwo)
	c.hosts[1].Meta["shutdown"] = "true"
	c.want("host2 shuts down", 0, engineOne, engineTwo)
	c.register(e1)
	c.want("host2 has let its engine go", 0, engineOne, engineTwo)
}

// An engine whose flynn-host was there for 30 seconds without it is gone, however often
// that starts again.
func TestAnEngineOfAHostThatStartsOverAndOver(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.register(engineAt(engineTwo, "frobdb-harbor-48291", 1000))
	c.want("it runs", 0, engineTwo)
	c.register()
	c.want("its registration ends first", 0, engineTwo)
	c.want("and the one of host2", engineBackWait-time.Second, engineTwo)
	c.up(1)
	c.want("host2 crashed", 0, engineTwo)
	for range 3 {
		c.up(1, 2)
		c.want("and starts", 15*time.Second, engineTwo)
		c.want("for a while", 9*time.Second, engineTwo)
		c.up(1)
		c.want("and crashes", time.Second, engineTwo)
	}
	c.up(1, 2)
	c.want("it starts once more", 15*time.Second, engineTwo)
	c.want("without the engine", 4*time.Second)
}

// The node is gone when flannel has given its network back, or to another one. flannel can drop
// a network by mistake and publishes it again within 30 seconds.
func TestAnEngineGoesWithItsNode(t *testing.T) {
	for what, leases := range map[string][]int{"gone": {1}, "none left": {}} {
		c := newAwayCluster(t, 1, 2)
		c.register(engineAt(engineTwo, "frobdb-harbor-48291", 1000))
		c.want("it runs", 0, engineTwo)
		c.register()
		c.up(1)
		c.want("host2 has no power", 0, engineTwo)
		c.leases = leases
		c.want("its network is "+what, 40*time.Second, engineTwo)
		c.leases = []int{1, 2}
		c.want("its network is back", 10*time.Second, engineTwo)
		c.leases = leases
		c.want("its network is "+what, 40*time.Second, engineTwo)
		c.want("for longer", engineLeaseWait-time.Second, engineTwo)
		c.want("for good", time.Second)
	}
	c := newAwayCluster(t, 1, 2)
	c.register(engineAt(engineTwo, "frobdb-harbor-48291", 1000))
	c.want("it runs", 0, engineTwo)
	c.register()
	c.up(1)
	c.leases = []int{1, 0}
	c.moved = 2
	c.want("host 0 has its network", 0)
}

// An engine is gone as soon as its flynn-host says so, whatever comes after that: a discoverd
// that is behind can still list it, and every engine can write its registration again.
func TestAnEngineThatEndedDoesNotComeBack(t *testing.T) {
	const app = "frobdb-harbor-48291"
	engine, other := engineAt(engineTwo, app, 1000), engineAt(engineOne, app, 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(engine, other)
	c.want("both run", 0, engineOne, engineTwo)
	for _, kind := range []discoverd.EventKind{discoverd.EventKindUpdate, discoverd.EventKindDown} {
		c.register(engine, other)
		c.event(kind, over(engine))
		if got := c.open(); got != engineOne {
			t.Fatalf("it ended, and the list is behind: engines %q", got)
		}
		if n := c.pairs(); n != 0 {
			t.Fatalf("it ended, and is in %d pairs", n)
		}
		c.want("the list is still behind", time.Second, engineOne)
		c.event(discoverd.EventKindUp, engine)
		if got := c.open(); got != engineOne {
			t.Fatalf("its registration is there again: engines %q", got)
		}
	}
	// The end can come while a look has the list in its hands.
	signed := func(*discoverd.Instance) (int64, bool) { return 1000, true }
	hosts := c.p.clusterHosts(c.client)
	got := c.p.away.with([]*discoverd.Instance{engine, other}, hosts, signed, c.p.isLocalIP, c.now)
	if n := len(c.p.away.known); n != 1 || len(got) != 1 || got[0].Addr != other.Addr {
		t.Fatalf("%d engines are known, want the other one, and the look finds %v", n, got)
	}
	c.register(over(engine), other)
	c.want("the list has the end", time.Second, engineOne)
	c.register(other)
	c.hostsErr = true
	c.want("who is there is not known", time.Second, engineOne)
	c.hostsErr = false
	c.up(1)
	c.want("host2 stops later", time.Second, engineOne)

	// The next engine that gets the address, and the end of the last one once more.
	c.up(1, 2)
	next := engineAt(engineTwo, app, 200_000)
	c.register(next, other)
	c.event(discoverd.EventKindUp, next)
	if got := c.open(); got != engineOne+" "+engineTwo {
		t.Fatalf("the next engine started: engines %q", got)
	}
	c.want("the next engine runs", time.Second, engineOne, engineTwo)
	c.event(discoverd.EventKindDown, over(engine))
	c.event(discoverd.EventKindUpdate, over(engine))
	if got := c.open(); got != engineOne+" "+engineTwo {
		t.Fatalf("somebody writes the old end again: engines %q", got)
	}
	c.want("somebody wrote the old end again", time.Second, engineOne, engineTwo)
	c.expire(next)
	c.up(1)
	c.event(discoverd.EventKindUp, over(engine))
	c.want("and once more while host2 is away", time.Second, engineOne, engineTwo)
}

// Every engine can keep the signed end of an earlier engine with the address and write it over
// the registration of the one that runs. The heartbeats of flynn-host do not repair that.
func TestAnOldEndDoesNotEndTheNextEngine(t *testing.T) {
	first, second := engineAt(engineTwo, "frobdb-attack-22222", 1000), engineAt(engineTwo, "frobdb-victim-11111", 2000)
	c := newAwayCluster(t, 1, 2)
	c.register(first)
	c.want("the first engine runs", 0, engineTwo)
	c.end(first)
	c.want("it ended", 0)
	c.register(second)
	c.want("the second one has its address", 0, engineTwo)
	c.register(over(first))
	c.event(discoverd.EventKindUpdate, over(first))
	for range 6 {
		c.want("the first one wrote its end over it", 15*time.Second, engineTwo)
	}
	if e := c.p.away.known[engineTwo]; e != nil && e.since != 2000 {
		t.Fatalf("the first engine is known again: %+v", e)
	}
	// A flynn-host that starts now has never seen the second engine.
	last := c.p.away.last
	c.p.away = awayEngines{}
	c.event(discoverd.EventKindUp, over(first))
	c.want("nobody knows who has the address", time.Second, engineTwo)
	c.p.away.last = last

	// The registration of the first one, without its end, does not make that end count.
	c.register(first)
	c.want("the first one wrote its registration over it", time.Second, engineTwo)
	c.register(over(first))
	c.event(discoverd.EventKindUpdate, over(first))
	c.want("and then its end", time.Second, engineTwo)
	c.register(second)
	c.want("its registration is back", time.Second, engineTwo)
	c.end(second)
	c.want("the second one ended", 0)
	// The old end does not make a copy of the second registration count again.
	c.event(discoverd.EventKindUp, over(first))
	c.event(discoverd.EventKindDown, over(first))
	c.register(second)
	c.event(discoverd.EventKindUp, second)
	if got := c.open(); got != "" {
		t.Fatalf("somebody wrote the registration of the second one again: engines %q", got)
	}
	c.want("and it stays there", time.Second)
}

// The event of a registration is enough to know the engine: the old end can come before the
// first look, or while nobody can say which hosts are there.
func TestAnOldEndBeforeTheFirstLook(t *testing.T) {
	first, second := engineAt(engineTwo, "frobdb-attack-22222", 1000), engineAt(engineTwo, "frobdb-victim-11111", 2000)
	c := newAwayCluster(t, 1, 2)
	c.register(first)
	c.want("the first engine runs", 0, engineTwo)
	c.end(first)
	c.event(discoverd.EventKindUp, second)
	c.register(over(first))
	c.event(discoverd.EventKindUpdate, over(first))
	if got := c.open(); got != engineTwo {
		t.Fatalf("the first engine wrote its end over the second one: engines %q", got)
	}
	c.want("a look", time.Second, engineTwo)
}

// An engine can write over the registration of another one, and heartbeats do not repair that.
// The flynn-host of the engine sees it, and writes it again.
func TestAFlynnHostRepairsTheRegistrationOfItsEngine(t *testing.T) {
	job, ip := frobJob("host1-a", "frobdb-harbor-48291"), net.ParseIP(engineOne)
	c := newAwayCluster(t, 1, 2)
	hb := &metaHeartbeater{}
	var mine *discoverd.Instance
	c.p.registerInstance = func(_ string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
		mine = inst.Clone()
		return hb, nil
	}
	if err := c.p.Track(job, ip); err != nil {
		t.Fatal(err)
	}
	c.p.registerPending(netpolicy.ServiceData)
	if len(hb.sent) != 0 {
		t.Fatalf("nothing changed, and it wrote %v", hb.sent)
	}
	old := engineAt(engineOne, "frobdb-attack-22222", 1000)
	c.p.away.end(ip, 1000, true) // it ran on this host too
	for _, forged := range []*discoverd.Instance{old, over(old), {Addr: mine.Addr}} {
		hb.sent = nil
		c.event(discoverd.EventKindUpdate, forged)
		c.p.registerPending(netpolicy.ServiceData)
		if len(hb.sent) != 1 || !maps.Equal(hb.sent[0], mine.Meta) {
			t.Fatalf("something wrote %v over it, and it wrote %v", forged.Meta, hb.sent)
		}
		c.event(discoverd.EventKindUpdate, mine)
		c.p.registerPending(netpolicy.ServiceData)
		if len(hb.sent) != 1 {
			t.Fatalf("it is repaired, and it wrote %v", hb.sent[1:])
		}
	}
	// A copy at another port, and the flynn-host that takes over from this one in an update.
	hb.sent = nil
	other := old.Clone()
	other.Addr = engineOne + ":7"
	next := engineAt(engineOne, "frobdb-harbor-48291", time.Now().Add(time.Second).UnixMilli())
	c.event(discoverd.EventKindUp, other)
	c.event(discoverd.EventKindUpdate, next)
	c.p.registerPending(netpolicy.ServiceData)
	if len(hb.sent) != 0 {
		t.Fatalf("it wrote %v", hb.sent)
	}
	// The end that it signs is the one of its engine, whatever is in discoverd.
	c.event(discoverd.EventKindUpdate, over(old))
	c.p.Untrack(job, ip)
	since, _ := netpolicy.DatastoreSigned(mine.Meta, testHostKey, ip)
	if len(hb.sent) != 1 {
		t.Fatalf("it ended: %v", hb.sent)
	}
	if at, ok := netpolicy.DatastoreEnded(hb.sent[0], testHostKey, ip); !ok || at != since {
		t.Fatalf("it signed an end %v, since %d and not %d", ok, at, since)
	}
}

// Only a flynn-host can say that an engine has ended. One from before NEW-258 does not say so,
// and one that has lost discoverd cannot: then the engine is gone after 30 seconds.
func TestAnEngineWhoseEndNobodySigned(t *testing.T) {
	engine := engineAt(engineTwo, "frobdb-harbor-48291", 1000)
	forged := engine.Clone()
	forged.Meta = netpolicy.EndedDatastoreMeta(engine.Meta, "another key", net.ParseIP(engineTwo))
	c := newAwayCluster(t, 1, 2)
	c.register(engine)
	c.want("it runs", 0, engineTwo)
	c.event(discoverd.EventKindUpdate, forged)
	c.expire(forged)
	if got := c.open(); got != engineTwo {
		t.Fatalf("something else removed the registration: engines %q", got)
	}
	c.want("host2 is there", 15*time.Second, engineTwo)
	c.want("for longer", 14*time.Second, engineTwo)
	c.want("than any host needs to register it again", time.Second)
	// A look is 15 seconds after the last one, and the registration ends after 10.
	if gone := 10*time.Second + engineBackWait + 2*15*time.Second; gone >= ipReleaseQuarantine {
		t.Fatalf("the address is open for %s, and another job gets it after %s", gone, ipReleaseQuarantine)
	}
}

// Two hosts stop at the same time, and discoverd can take the hosts first. The registrations
// of both come back at different times.
func TestTwoHostsStopAtOnce(t *testing.T) {
	const app, engineThree = "frobdb-harbor-48291", "100.64.3.3"
	e2, e3 := engineAt(engineTwo, app, 1000), engineAt(engineThree, app, 1000)
	c := newAwayCluster(t, 1, 2, 3)
	c.register(e2, e3)
	c.want("both run", 0, engineTwo, engineThree)
	c.expire(e2)
	c.want("the engine of host2 is first", 2*time.Second, engineTwo, engineThree)
	c.up(1, 2)
	c.want("then host3", 2*time.Second, engineTwo, engineThree)
	c.expire(e3)
	c.want("and its engine", time.Second, engineTwo, engineThree)
	c.up(1)
	c.want("then host2", time.Second, engineTwo, engineThree)
	c.up(1, 3)
	c.want("host3 is back", time.Minute, engineTwo, engineThree)
	c.want("without its engine", engineBackWait, engineTwo)
	c.up(1, 2, 3)
	c.register(e2)
	c.want("host2 is back", time.Second, engineTwo)
	c.end(e2)
	if got := c.open(); got != "" {
		t.Fatalf("the engine of host2 ended: engines %q", got)
	}
}

// A flynn-host that starts between the ends of both registrations knows neither, and one that
// starts before that knows the engine.
func TestAFlynnHostThatStartsWhileAnotherOneStops(t *testing.T) {
	engine := engineAt(engineTwo, "frobdb-harbor-48291", 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(engine)
	c.event(discoverd.EventKindUp, engine)
	c.want("it starts after host2 stopped", 0, engineTwo)
	c.expire(engine)
	c.up(1)
	c.want("host2 is away", time.Minute, engineTwo)
	c.p.away = awayEngines{}
	c.want("it starts again", 0)
}

// A time without an answer is not a time that the host was there, and nobody is remembered then.
func TestAwayEnginesWithoutAnAnswer(t *testing.T) {
	engine := engineAt(engineTwo, "frobdb-harbor-48291", 1000)
	c := newAwayCluster(t, 1, 2)
	c.hostsErr = true
	c.register(engine)
	c.want("it runs", 0, engineTwo)
	c.register()
	c.want("it ends", 0)

	c.hostsErr = false
	c.register(engine)
	c.want("it runs again", 0, engineTwo)
	c.register()
	c.up() // discoverd says not found
	c.want("no flynn-host is registered", 0, engineTwo)
	c.up(1, 2)
	c.want("they are back", 0, engineTwo)
	c.hostsErr = true
	c.want("who is there is not known", 10*time.Second, engineTwo)
	c.want("for an hour", time.Hour, engineTwo)
	c.hostsErr = false
	c.want("host2 is there", 0, engineTwo)
	c.want("without the engine", engineBackWait)

	c.enginesErr = true
	if c.p.engineEnded(c.client, engine) {
		t.Fatal("discoverd did not answer, and the engine leaves the set")
	}
}

// The events of discoverd and the loop of the peers use the same list.
func TestAnEngineOfAHostThatIsAwayStaysInTheSets(t *testing.T) {
	const app = "frobdb-harbor-48291"
	e1, e2 := engineAt(engineOne, app, 1000), engineAt(engineTwo, app, 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(e1, e2)
	c.want("both run", 0, engineOne, engineTwo)
	var gone []string
	c.p.delSetIP = func(set string, ip net.IP) error { gone = append(gone, set+" "+ip.String()); return nil }
	down := func(inst *discoverd.Instance) {
		c.p.handleEvent(c.client, netpolicy.ServiceData, &discoverd.Event{Kind: discoverd.EventKindDown, Instance: inst})
	}
	c.up(1)
	c.register(e1)
	down(e2)
	if len(gone) != 0 {
		t.Fatalf("host2 is away, and %v left the set", gone)
	}
	var pairs [][2]net.IP
	c.p.replaceSetPairs = func(_ string, list [][2]net.IP) error { pairs = list; return nil }
	if err := c.p.syncDatastorePeersOnce(c.client); err != nil || len(pairs) != 2 {
		t.Fatalf("host2 is away: pairs %v, %v", pairs, err)
	}
	c.up(1, 2)
	c.register(e2)
	down(over(e1))
	if want := netpolicy.ServiceData + " " + engineOne; len(gone) != 1 || gone[0] != want {
		t.Fatalf("the engine of host1 ended, and %q left the set, want %q", gone, want)
	}
}

// Every engine can write what it wants into discoverd, and can keep what flynn-host signed
// for another one. That must not outlive the registration, and must not push out the engine
// that has the address now.
func TestAwayEnginesBelieveOnlyTheNewestSignature(t *testing.T) {
	const victim, attacker = "frobdb-victim-11111", "frobdb-attack-22222"
	mine := engineAt(engineOne, attacker, 1500)
	v, old := engineAt(engineTwo, victim, 2000), engineAt(engineTwo, attacker, 1000)
	unsigned := v.Clone()
	delete(unsigned.Meta, netpolicy.MetaDatastoreSig)

	c := newAwayCluster(t, 1, 2)
	c.register(v, mine)
	c.want("both run", 0, engineOne, engineTwo)
	c.up(1)
	for _, forged := range []*discoverd.Instance{old, unsigned} {
		c.register(mine, forged)
		c.want("host2 is away, and the address has another registration", time.Second, engineOne, engineTwo)
		if n := c.pairs(); n != 0 {
			t.Fatalf("the engine of %s may open the one of %s", attacker, victim)
		}
		c.register(mine)
		c.want("which is taken away", time.Second, engineOne, engineTwo)
		if n := c.pairs(); n != 0 {
			t.Fatalf("the engine of %s may still open the one of %s", attacker, victim)
		}
	}
	c.up(1, 2)
	c.want("host2 is back", time.Second, engineOne, engineTwo)
	c.want("without the engine", engineBackWait, engineOne)

	// A copy of a signature is worth nothing when its flynn-host does not say so too.
	c.up(1)
	c.register(mine, old)
	c.want("a registration while the host is away", time.Second, engineOne, engineTwo)
	c.register(mine)
	c.want("and gone", time.Second, engineOne)

	// Whatever else is in it is not kept, nor is it kept twice.
	c.up(1, 2)
	c.register(mine, v)
	c.want("the engine is back", 0, engineOne, engineTwo)
	for i := range 50 {
		copied := v.Clone()
		copied.Addr = fmt.Sprintf("%s:p%d", engineTwo, i)
		copied.Meta["junk"], copied.Meta["job.id"] = strings.Repeat("x", 1<<10), "nosuchhost-x"
		c.register(mine, copied)
		c.want("a copy with another port", 0, engineOne, engineTwo)
	}
	if n := len(c.p.away.known); n != 2 {
		t.Fatalf("%d entries", n)
	}
	c.register(mine, old)
	c.want("an older one, and its host is there", 0, engineOne, engineTwo)
	if e := c.p.away.known[engineTwo]; e.since != 2000 {
		t.Fatal("the older signature counts")
	}
	if e := c.p.away.known[engineTwo]; e.inst.Addr != v.Addr || e.inst.Meta["junk"] != "" || e.inst.Meta["job.id"] != "" {
		t.Fatalf("kept %+v", e.inst)
	}
}

// A cluster without a host key has no signatures, and keeps nothing. Nor does a host keep
// an engine of its own: it knows its jobs.
func TestAwayEnginesOfTheHostItself(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	own := frobJob("host1-a", "frobdb-harbor-48291")
	c.p.pending["host1-a"] = pendingIP{job: own, ip: net.ParseIP(engineOne)}
	c.register(engineAt(engineOne, "frobdb-harbor-48291", 1000), engineAt(engineTwo, "frobdb-harbor-48291", 1000))
	c.want("both run", 0, engineOne, engineTwo)
	delete(c.p.pending, "host1-a")
	c.register()
	c.up()
	c.want("no host is registered for a moment", 0, engineTwo)

	c = newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return "" }
	c.register(engineAt(engineTwo, "frobdb-harbor-48291", 1000))
	c.want("no key", 0, engineTwo)
	c.register()
	c.up(1)
	c.want("gone", 0)
}

// What an event says of one registration must not take out an engine that runs.
func TestTheEventOfARegistrationThatEnded(t *testing.T) {
	engine := engineAt(engineTwo, "frobdb-harbor-48291", 1000)
	unsigned := engineAt("100.64.2.4", "frobdb-ridge-11111", 1000)
	delete(unsigned.Meta, netpolicy.MetaDatastoreSig)
	c := newAwayCluster(t, 1, 2)
	c.register(engine, unsigned)
	c.want("both run", 0, engineTwo, "100.64.2.4")
	c.event(discoverd.EventKindDown, engine)
	if got := c.open(); got != engineTwo+" 100.64.2.4" {
		t.Fatalf("the event is older than the list, which has the engine: engines %q", got)
	}
	junk := engine.Clone()
	junk.Addr = engineTwo + ":7"
	c.event(discoverd.EventKindDown, junk)
	if got := c.open(); got != engineTwo+" 100.64.2.4" {
		t.Fatalf("somebody's copy of the registration ended, not the engine: engines %q", got)
	}
	// Nothing tells whether an engine without a signature is one.
	c.expire(unsigned)
	if got := c.open(); got != engineTwo {
		t.Fatalf("a registration without a signature ended: engines %q", got)
	}
	c.end(engine)
	if got := c.open(); got != "" {
		t.Fatalf("the engine ended: engines %q", got)
	}
}

// clusterHeartbeater is a registration of a flynn-host in the discoverd of an awayCluster.
type clusterHeartbeater struct {
	fakeHeartbeater
	c    *awayCluster
	inst *discoverd.Instance
	err  error // of SetMeta
}

func (h *clusterHeartbeater) SetMeta(meta map[string]string) error {
	if h.err != nil {
		return h.err
	}
	h.inst = h.inst.Clone()
	h.inst.Meta = meta
	h.c.register(h.inst)
	h.c.event(discoverd.EventKindUpdate, h.inst)
	return nil
}

func (h *clusterHeartbeater) Close() error {
	h.c.expire(h.inst)
	return h.fakeHeartbeater.Close()
}

// The other hosts close the address of an engine as soon as its flynn-host has let it go, and
// keep it when that could not tell them. No other job of that flynn-host says that it has ended.
func TestAFlynnHostTellsThatItsEngineEnded(t *testing.T) {
	job := frobJob("host2-a", "frobdb-harbor-48291")
	c := newAwayCluster(t, 1, 2)
	var hb *clusterHeartbeater
	var early func()
	host2 := testNetPolicy()
	host2.addSetIP = func(string, net.IP) error { return nil }
	host2.delSetIP = host2.addSetIP
	host2.registerInstance = func(_ string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
		hb = &clusterHeartbeater{c: c, inst: inst}
		c.register(inst)
		c.event(discoverd.EventKindUp, inst)
		c.want("the engine starts", time.Second, engineTwo)
		if early != nil {
			early()
		}
		return hb, nil
	}
	start := func() {
		t.Helper()
		if err := host2.Track(job, net.ParseIP(engineTwo)); err != nil {
			t.Fatal(err)
		}
	}
	start()
	host2.Untrack(job, net.ParseIP(engineTwo))
	if got := c.open(); got != "" || !hb.closed {
		t.Fatalf("the engine ended: engines %q, closed %v", got, hb.closed)
	}
	c.want("and does not come back", time.Second)

	time.Sleep(2 * time.Millisecond) // the next one has the address since another time
	early = func() { host2.Untrack(job, net.ParseIP(engineTwo)) }
	start()
	if got := c.open(); got != "" || !hb.closed {
		t.Fatalf("the engine ended before it was registered: engines %q, closed %v", got, hb.closed)
	}

	time.Sleep(2 * time.Millisecond)
	early = nil
	start()
	hb.err = fmt.Errorf("no leader")
	host2.Untrack(job, net.ParseIP(engineTwo))
	if got := c.open(); got != engineTwo || !hb.closed {
		t.Fatalf("host2 could not tell: engines %q, closed %v", got, hb.closed)
	}
	if !host2.away.last[engineTwo].ended {
		t.Fatal("host2 itself does not know that its engine ended")
	}
	c.want("host2 is there without it", 0, engineTwo)
	c.want("for 30 seconds", engineBackWait)

	for what, j := range map[string]*host.Job{"no host key": job, "a user job": userJob("host2-b")} {
		p, m := testNetPolicy(), &metaHeartbeater{}
		if j == job {
			p.hostKey = func() string { return "" }
		}
		p.addSetIP, p.delSetIP = host2.addSetIP, host2.delSetIP
		p.registerInstance = func(string, *discoverd.Instance) (discoverd.Heartbeater, error) { return m, nil }
		if err := p.Track(j, net.ParseIP(engineTwo)); err != nil {
			t.Fatal(err)
		}
		p.Untrack(j, net.ParseIP(engineTwo))
		if len(m.sent) != 0 || !m.closed {
			t.Fatalf("%s: sent %v, closed %v", what, m.sent, m.closed)
		}
	}
}

// restart is the flynn-host that runs after this one stopped: it knows what is in the file.
func (c *awayCluster) restart() {
	c.Helper()
	old := c.p
	p := testNetPolicy()
	p.hostKey, p.now, p.enginesFile = old.hostKey, old.now, old.enginesFile
	p.replaceSetIPs, p.replaceEnginePorts = old.replaceSetIPs, old.replaceEnginePorts
	c.p = p
	c.follow()
	c.mu.Lock()
	c.sets = map[string]string{}
	c.mu.Unlock()
	p.loadEngines()
}

// CORE-104: the address of an engine stays open on a flynn-host that starts while the one of
// the engine is away.
func TestAnEngineOfAHostThatIsAwayIsKnownAfterAStart(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return testHostKey }
	c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
	one, two := engineAt(engineOne, "one", 1000), engineAt(engineTwo, "two", 1000)
	c.register(one, two)
	c.want("both run", 0, engineOne, engineTwo)

	c.up(2)
	c.expire(one)
	c.restart()
	c.want("host 1 is away", 0, engineOne, engineTwo)
	c.want("for long", time.Hour, engineOne, engineTwo)

	// Its end counts, though this flynn-host never saw the engine registered.
	c.up(1, 2)
	c.register(one, two)
	c.end(one)
	c.want("the engine has ended", 0, engineTwo)
	c.restart()
	c.want("it is not in the file any more", 0, engineTwo)
	c.event(discoverd.EventKindUp, one)
	c.want("a copy of its registration opens nothing", 0, engineTwo)
}

func TestAStoredEngineThatIsGone(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return testHostKey }
	c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
	one := engineAt(engineOne, "one", 1000)
	c.register(one)
	c.want("it runs", 0, engineOne)

	// It ended while this flynn-host was not there to see that.
	c.register()
	c.restart()
	c.want("its flynn-host is there", 0, engineOne)
	c.want("without the engine", engineBackWait, "")
	c.restart()
	c.want("it stays away", 0, "")
}

// Nobody looked while this flynn-host was off. An engine can have ended just after the last look,
// and ipReleaseQuarantine later its flynn-host gives the address to another job.
func TestAStoredEngineIsOnlyGoodForSomeTime(t *testing.T) {
	const looks = time.Minute // without a change of the engines
	for what, tc := range map[string]struct {
		off  time.Duration
		up   []int // whose flynn-host is there afterwards
		open bool
	}{
		"a restart":                       {10 * time.Second, []int{1, 2}, true},
		"a restart, its host is away":     {10 * time.Second, []int{2}, true},
		"a reboot":                        {engineBackWait, []int{1, 2}, false},
		"a reboot, its host is away":      {ipReleaseQuarantine - time.Second, []int{2}, true},
		"longer than the address is held": {ipReleaseQuarantine, []int{2}, false},
		"days":                            {72 * time.Hour, []int{1, 2}, false},
		"the clock went back":             {-time.Minute, []int{2}, false},
	} {
		t.Run(what, func(t *testing.T) {
			c := newAwayCluster(t, 1, 2)
			c.p.hostKey = func() string { return testHostKey }
			c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
			c.register(engineAt(engineOne, "one", 1000))
			c.want("it runs", 0, engineOne)
			c.want("nothing changes", looks, engineOne)

			c.register()
			c.up(tc.up...)
			c.now = c.now.Add(tc.off)
			c.restart()
			if !tc.open {
				c.want("after the start", 0, "")
				return
			}
			c.want("after the start", 0, engineOne)
			// The time that it was off counts, also when the host of the engine goes away later.
			c.up(2)
			c.want("its host is away", time.Second, engineOne)
			c.up(1, 2)
			if tc.off < engineBackWait {
				c.want("its host is back", 0, engineOne)
				c.want("for 30 seconds in all", engineBackWait-tc.off-time.Second, engineOne)
				c.now = c.now.Add(time.Second)
			}
			c.want("without the engine", 0, "")
		})
	}
}

// A look without an answer about the hosts does not say that the engine is there.
func TestAStoredEngineAfterLooksWithoutHosts(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return testHostKey }
	c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
	c.register(engineAt(engineOne, "one", 1000))
	c.want("it runs", 0, engineOne)
	c.register()
	c.hostsErr = true
	c.want("discoverd does not name the hosts", ipReleaseQuarantine, engineOne)
	c.hostsErr = false
	c.up(2)
	c.restart()
	c.want("after a start", 0, "")

	// Nor does the first look after a start, which writes the file again.
	c.now = time.Now().Add(20*time.Second - ipReleaseQuarantine)
	c.up(1, 2)
	c.register(engineAt(engineOne, "one", 2000))
	c.want("the next one runs", 0, engineOne)
	c.register()
	c.hostsErr = true
	c.restart()
	c.want("discoverd does not name the hosts", 0, engineOne)
	c.hostsErr = false
	c.up(2)
	c.now = c.now.Add(ipReleaseQuarantine)
	c.restart()
	c.want("after another start", 0, "")
}

// A flynn-host that starts again and again must not begin to count each time.
func TestAStoredEngineKeepsItsTime(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return testHostKey }
	c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
	c.register(engineAt(engineOne, "one", 1000))
	c.want("it runs", 0, engineOne)
	c.register()
	c.want("it has ended", 0, engineOne)
	for range 2 {
		c.want("not long ago", 10*time.Second, engineOne)
		c.restart()
		c.want("after a start", 0, engineOne)
	}
	c.want("for 30 seconds", 10*time.Second, "")
}

func TestStoredEnginesNeedTheirSignature(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.p.hostKey = func() string { return testHostKey }
	c.p.enginesFile = filepath.Join(t.TempDir(), "engines.json")
	c.register(engineAt(engineOne, "one", 1000))
	c.want("it runs", 0, engineOne)
	c.up(2)
	c.register()
	raw, err := os.ReadFile(c.p.enginesFile)
	if err != nil {
		t.Fatal(err)
	}
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(c.p.enginesFile, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(c.p.enginesFile, c.now, c.now); err != nil {
			t.Fatal(err)
		}
	}
	for what, data := range map[string]string{
		"another address": strings.ReplaceAll(string(raw), engineOne, "100.64.1.9"),
		"half a file":     string(raw[:len(raw)/2]),
		"no file":         "",
	} {
		write([]byte(data))
		c.restart()
		c.want(what, 0, "")
	}
	write(raw)
	c.restart()
	c.want("the file as it was", 0, engineOne)
	write(raw)
	c.p.hostKey = func() string { return "another key" }
	c.restart()
	c.want("another key", 0, "")
}
