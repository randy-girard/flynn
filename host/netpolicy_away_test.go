package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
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

const engineOne, engineTwo = "100.64.1.3", "100.64.2.3"

// engineAt is the registration of an engine of app that has ip since the given time.
func engineAt(ip, app string, since int64) *discoverd.Instance {
	p := testNetPolicy()
	p.hostKey = func() string { return testHostKey }
	return p.instance(pendingIP{job: frobJob("host-"+app, app), ip: net.ParseIP(ip), since: time.UnixMilli(since)})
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
	c.register(e1)
	c.want("an engine ends", 0, engineOne)
	c.register(e1, e2)
	c.want("it is back", 0, engineOne, engineTwo)

	// The registrations of a host and its engines do not end in the same second.
	c.register(e1)
	c.want("host2 hangs: first the engine", 0, engineOne)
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
	c.register(e1)
	c.want("the engine ends", 0, engineOne)

	// An answer that is missing says nothing about host2.
	c.register(e1, e2)
	c.want("it runs again", 0, engineOne, engineTwo)
	c.register(e1)
	c.hostsErr = true
	c.want("who is there is not known", 0, engineOne, engineTwo)
	c.hostsErr = false
	c.want("host2 is there", 0, engineOne)

	// The same registration comes back, as after trouble with discoverd.
	c.register(e1, e2)
	c.want("it runs once more", 0, engineOne, engineTwo)
	c.register(e1)
	c.up(1)
	c.want("host2 is not registered", 0, engineOne, engineTwo)
	c.up(1, 2)
	c.register(e1, e2)
	c.want("both are", 0, engineOne, engineTwo)
	c.register(e1)
	c.want("the engine ends for good", 0, engineOne)
	c.register(e1, e2)
	c.want("a new one", 0, engineOne, engineTwo)
	c.up(1)
	c.want("host2 stops", 0, engineOne, engineTwo)
	c.register()
	c.want("no engine is registered", 0, engineTwo)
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
	c.up(1)
	c.want("host2 crashes", 0, engineTwo)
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

// An engine that ended while its host was there is gone. That nobody can say later who is there
// changes nothing.
func TestAnEngineThatEndedDoesNotComeBack(t *testing.T) {
	c := newAwayCluster(t, 1, 2)
	c.register(engineAt(engineTwo, "frobdb-harbor-48291", 1000))
	c.want("it runs", 0, engineTwo)
	c.register()
	c.want("it ends", 0)
	c.hostsErr = true
	c.want("who is there is not known", time.Second)
	c.want("for an hour", time.Hour)
	c.hostsErr = false
	c.want("host2 is there", 0)
	c.up(1)
	c.want("and stops later", time.Second)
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
	down(e1)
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

// The event of a registration that ended takes the address out at once, but not when the
// host went too. The host can go some seconds after its engine.
func TestAnEngineLeavesAtOnceWhenItsHostIsThere(t *testing.T) {
	defer func(d time.Duration) { engineRecheck = d }(engineRecheck)
	engineRecheck = 100 * time.Millisecond
	engine, other := engineAt(engineTwo, "frobdb-harbor-48291", 1000), engineAt("100.64.2.4", "frobdb-ridge-11111", 1000)
	c := newAwayCluster(t, 1, 2)
	c.register(engine, other)
	c.want("both run", 0, engineTwo, "100.64.2.4")
	if c.p.engineEnded(c.client, engine) {
		t.Fatal("the event is older than the list, which has the engine")
	}
	junk := engine.Clone()
	junk.Addr = engineTwo + ":7"
	if c.p.engineEnded(c.client, junk) {
		t.Fatal("somebody's copy of the registration ended, not the engine")
	}
	c.register(other)
	if !c.p.engineEnded(c.client, engine) {
		t.Fatal("the engine ended and stays in the set")
	}
	for len(c.p.dataPeersChanged) > 0 {
		<-c.p.dataPeersChanged
	}
	// Another one ends just before the first look, and their host after that.
	time.Sleep(70 * time.Millisecond)
	c.register()
	if !c.p.engineEnded(c.client, other) {
		t.Fatal("the other engine ended and stays in the set")
	}
	time.Sleep(60 * time.Millisecond)
	c.mu.Lock()
	c.sets[netpolicy.ServiceData] = "" // watch takes the addresses out
	c.mu.Unlock()
	c.up(1)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c.mu.Lock()
		got := c.sets[netpolicy.ServiceData]
		c.mu.Unlock()
		if got == engineTwo+" 100.64.2.4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("their host went with them, engines %q", got)
		}
	}
	if len(c.p.dataPeersChanged) != 1 {
		t.Fatal("their peers are not looked at again")
	}
	if c.p.engineEnded(c.client, engine) {
		t.Fatal("its host is away and the engine leaves the set")
	}
}
