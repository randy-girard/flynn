package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// A flynn-host registers its engines and renews that every few seconds. While it is
// stopped or hangs the engines run on, and nothing fails over to another host. The other
// hosts dropped every new connection of a user job to them (NEW-256).
func TestAnEngineStaysOpenWhileItsHostIsAway(t *testing.T) {
	inst := func(id, ip, key string) *discoverd.Instance {
		job := frobJob(id, "frobdb-harbor-48291")
		return registration(ip, job, key)
	}
	host := func(id string) *discoverd.Instance {
		return &discoverd.Instance{Addr: id + ":1113", Meta: map[string]string{"id": id}}
	}
	var mu sync.Mutex
	services := map[string][]*discoverd.Instance{}
	hostsErr := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		service := strings.Split(strings.TrimPrefix(r.URL.Path, "/services/"), "/")[0]
		insts, ok := services[service]
		switch {
		case service == "flynn-host" && hostsErr:
			httphelper.ValidationError(w, "", "no answer")
		case !ok:
			httphelper.ObjectNotFoundError(w, "service not found")
		default:
			httphelper.JSON(w, 200, insts)
		}
	}))
	defer srv.Close()
	client := discoverd.NewClientWithURL(srv.URL)

	p := testNetPolicy()
	now := time.Now()
	p.now = func() time.Time { return now }
	sets := map[string]string{}
	p.replaceSetIPs = func(set string, ips []net.IP) error {
		sets[set] = strings.Trim(fmt.Sprint(ips), "[]")
		return nil
	}
	p.replaceEnginePorts = func(set string, ports []netpolicy.EnginePort) error {
		sets["ports"] = fmt.Sprint(len(ports))
		return nil
	}
	pairs := func(_ string, list [][2]net.IP) error { sets["pairs"] = fmt.Sprint(len(list)); return nil }
	look := func(what string, engines []*discoverd.Instance, hosts []*discoverd.Instance, want string) {
		t.Helper()
		mu.Lock()
		services[netpolicy.ServiceData], services["flynn-host"] = engines, hosts
		if engines == nil {
			delete(services, netpolicy.ServiceData)
		}
		mu.Unlock()
		if err := p.syncSet(client, netpolicy.ServiceData); err != nil {
			t.Fatal(err)
		}
		if got := sets[netpolicy.ServiceData]; got != want {
			t.Fatalf("%s: engines %q, want %q", what, got, want)
		}
		if err := p.syncDatastorePeers(func() ([]*discoverd.Instance, error) { return p.engines(client) }, pairs); err != nil {
			t.Fatal(err)
		}
		if n := len(strings.Fields(want)) - strings.Count(want, "100.64.9.9"); sets["ports"] != fmt.Sprint(n) {
			t.Fatalf("%s: client ports of %s engines, want %d", what, sets["ports"], n)
		}
	}
	const one, two = "100.64.1.3", "100.64.2.3"
	e1, e2 := inst("host1-a", one, testHostKey), inst("host2-b", two, testHostKey)
	h1, h2 := host("host1"), host("host2")
	all, engines := []*discoverd.Instance{h1, h2}, []*discoverd.Instance{e1, e2}

	look("both run", engines, all, one+" "+two)
	look("an engine ends", engines[:1], all, one)
	look("it is back", engines, all, one+" "+two)

	// The registrations of a host and its engines do not end in the same second.
	look("host2 hangs: first the engine", engines[:1], all, one)
	now = now.Add(5 * time.Second)
	look("then the host", engines[:1], all[:1], one+" "+two)
	now = now.Add(time.Hour)
	look("an hour later", engines[:1], all[:1], one+" "+two)
	mu.Lock()
	hostsErr = true
	mu.Unlock()
	look("who is there is not known", engines[:1], nil, one+" "+two)
	mu.Lock()
	hostsErr = false
	mu.Unlock()

	// It comes back, and registers itself before the engines that still run.
	look("host2 is back", engines[:1], all, one+" "+two)
	now = now.Add(engineBackWait - time.Second)
	look("and registers", engines[:1], all, one+" "+two)
	look("its engine", engines, all, one+" "+two)
	look("host2 stops", engines, all[:1], one+" "+two)
	look("no engine is registered", nil, []*discoverd.Instance{h1}, two)
	look("host1 has its engine again", engines[:1], all[:1], one+" "+two)
	look("host2 is back without the engine", engines[:1], all, one+" "+two)
	now = now.Add(engineBackWait)
	look("which ended meanwhile", engines[:1], all, one)

	// A host that was removed: its network can be another host's after a day.
	look("both once more", engines, all, one+" "+two)
	look("host2 goes for good", engines[:1], all[:1], one+" "+two)
	now = now.Add(engineAwayLimit)
	look("a day later", engines[:1], all[:1], one)

	// A shutdown of flynn-host is told before it goes.
	h2.Meta["shutdown"] = "true"
	look("both, host2 shuts down", engines, all, one+" "+two)
	look("host2 has let its engine go", engines[:1], all, one+" "+two)
	delete(h2.Meta, "shutdown")
	now = now.Add(engineAwayLimit)
	look("forgotten", engines[:1], all[:1], one)

	// An engine can register what it wants. That ends with the engine.
	forged := inst("host9-c", "100.64.9.9", "another key")
	look("forged", []*discoverd.Instance{e1, forged}, all, one+" 100.64.9.9")
	look("and gone", engines[:1], all, one)
}

// The event of a registration that ended takes the address out at once, but not when the
// host went too. The host can go some seconds after its engine.
func TestAnEngineLeavesAtOnceWhenItsHostIsThere(t *testing.T) {
	defer func(d time.Duration) { engineRecheck = d }(engineRecheck)
	engineRecheck = 50 * time.Millisecond
	var hosts atomic.Value
	hosts.Store([]*discoverd.Instance{{Addr: "h2:1113", Meta: map[string]string{"id": "host2"}}})
	engine := registration("100.64.2.3", frobJob("host2-b", "frobdb-harbor-48291"), testHostKey)
	engines := []*discoverd.Instance{engine}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "flynn-host") {
			httphelper.JSON(w, 200, hosts.Load())
			return
		}
		httphelper.JSON(w, 200, engines)
	}))
	defer srv.Close()
	client := discoverd.NewClientWithURL(srv.URL)
	p := testNetPolicy()
	written := make(chan string, 10)
	p.replaceSetIPs = func(_ string, ips []net.IP) error { written <- fmt.Sprint(ips); return nil }
	if err := p.syncSet(client, netpolicy.ServiceData); err != nil || <-written != "[100.64.2.3]" {
		t.Fatal(err)
	}
	if p.engineEnded(client, engine) {
		t.Fatal("the event is older than the list, which has the engine")
	}
	engines = nil
	if !p.engineEnded(client, engine) {
		t.Fatal("the engine ended and stays in the set")
	}
	hosts.Store([]*discoverd.Instance{})
	select {
	case got := <-written:
		if got != "[100.64.2.3]" {
			t.Fatalf("its host went with it, engines %s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no second look")
	}
	if p.engineEnded(client, engine) {
		t.Fatal("its host is away and the engine leaves the set")
	}
}
