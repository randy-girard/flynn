package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// attachedCluster is a discoverd and the flynn-hosts that register their engines in it. The
// jobs of host 1 have the addresses 100.64.1.0/24, and so on.
type attachedCluster struct {
	*testing.T
	client *discoverd.Client
	hosts  map[int]*attachedHost

	mu      sync.Mutex
	engines map[string]*discoverd.Instance // by address
	fails   bool
}

// clusterSize is how many hosts have a network and a flynn-host. A test needs only those
// whose jobs it looks at.
const clusterSize = 3

// attachedHost is a flynn-host and what its kernel has. The kernel has it also when
// flynn-host starts again.
type attachedHost struct {
	c      *attachedCluster
	p      *netPolicy
	access []netpolicy.EngineAccess
	// open is whether the rules are there that let every job open every engine.
	open     bool
	writes   int
	closes   int
	closeErr error
	writeErr error
}

func newAttachedCluster(t *testing.T, hosts ...int) *attachedCluster {
	c := &attachedCluster{T: t, hosts: map[int]*attachedHost{}, engines: map[string]*discoverd.Instance{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.fails {
			httphelper.ValidationError(w, "", "no answer")
			return
		}
		switch r.URL.Path {
		case "/services/" + netpolicy.ServiceData + "/instances":
			if len(c.engines) == 0 {
				httphelper.ObjectNotFoundError(w, "service not found")
				return
			}
			httphelper.JSON(w, 200, slices.Collect(maps.Values(c.engines)))
		case "/services/flynn-host/instances":
			var hosts []*discoverd.Instance
			for n := 1; n <= clusterSize; n++ {
				hosts = append(hosts, &discoverd.Instance{Addr: fmt.Sprintf("192.0.2.%d:1113", n)})
			}
			httphelper.JSON(w, 200, hosts)
		case "/services/flannel/meta":
			subnets := map[string]any{}
			for n := 1; n <= clusterSize; n++ {
				subnets[fmt.Sprintf("100.64.%d.0-24", n)] = map[string]string{"PublicIP": fmt.Sprintf("192.0.2.%d", n)}
			}
			data, _ := json.Marshal(map[string]any{"config": map[string]string{"Network": "100.64.0.0/16"}, "subnets": subnets})
			httphelper.JSON(w, 200, &discoverd.ServiceMeta{Data: data})
		default:
			httphelper.ObjectNotFoundError(w, "service not found")
		}
	}))
	t.Cleanup(srv.Close)
	c.client = discoverd.NewClientWithURL(srv.URL)
	for _, n := range hosts {
		c.hosts[n] = &attachedHost{c: c}
		c.hosts[n].start()
		c.hosts[n].p.jobsRestored()
	}
	return c
}

// start is a flynn-host that starts, with the kernel as the one before left it.
func (h *attachedHost) start() {
	p := newNetPolicy(testNetPolicy().log)
	p.hostKey = func() string { return testHostKey }
	none := func(string, net.IP) error { return nil }
	p.addSetIP, p.delSetIP = none, none
	p.replaceSetIPs = func(string, []net.IP) error { return nil }
	p.replaceSetPairs = func(string, [][2]net.IP) error { return nil }
	p.replaceEnginePorts = func(string, []netpolicy.EnginePort) error { return nil }
	p.registerInstance = func(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
		hb := &clusterHeartbeat{c: h.c, inst: inst, engine: service == netpolicy.ServiceData}
		return hb, hb.SetMeta(inst.Meta)
	}
	p.userEngines.replace = func(access []netpolicy.EngineAccess) error {
		if h.writeErr != nil {
			return h.writeErr
		}
		h.access, h.writes = access, h.writes+1
		return nil
	}
	p.userEngines.drop = func(job net.IP) error {
		h.access = slices.DeleteFunc(slices.Clone(h.access), func(a netpolicy.EngineAccess) bool {
			return a.From.IsSingleIP() && a.From.Addr().String() == job.String()
		})
		return nil
	}
	p.userEngines.close = func() error {
		h.closes++
		if h.closeErr == nil {
			h.open = false
		}
		return h.closeErr
	}
	p.setOverlay("100.64.0.0/16", true)
	h.p = p
}

// clusterHeartbeat is a registration in the discoverd of the cluster.
type clusterHeartbeat struct {
	fakeHeartbeater
	c      *attachedCluster
	inst   *discoverd.Instance
	engine bool
}

func (b *clusterHeartbeat) SetMeta(meta map[string]string) error {
	if b.engine {
		inst := b.inst.Clone()
		inst.Meta = meta
		b.c.write(inst)
	}
	return nil
}

func (b *clusterHeartbeat) Close() error {
	if b.engine {
		b.c.mu.Lock()
		defer b.c.mu.Unlock()
		delete(b.c.engines, b.inst.Addr)
	}
	return nil
}

// write is a registration of an engine that somebody writes. Each flynn-host hears of it.
func (c *attachedCluster) write(inst *discoverd.Instance) {
	c.mu.Lock()
	c.engines[inst.Addr] = inst
	c.mu.Unlock()
	for _, h := range c.hosts {
		if h.p != nil {
			h.p.engineOver(inst)
		}
	}
}

func (c *attachedCluster) of(ip string) *attachedHost {
	n := net.ParseIP(ip).To4()[2]
	return c.hosts[int(n)]
}

// run starts a job, on the host that has its address.
func (c *attachedCluster) run(job *host.Job, ip string) *host.Job {
	c.Helper()
	if err := c.of(ip).p.Track(job, net.ParseIP(ip)); err != nil {
		c.Fatal(err)
	}
	return job
}

func (c *attachedCluster) stop(job *host.Job, ip string) { c.of(ip).p.Untrack(job, net.ParseIP(ip)) }

// sync is what each flynn-host does when an engine changes, and every 15 seconds.
func (c *attachedCluster) sync() {
	c.Helper()
	for _, h := range c.hosts {
		if err := h.p.syncDatastorePeersOnce(c.client); err != nil && !c.fails {
			c.Fatal(err)
		}
	}
}

// want checks what the job with this address can open.
func (c *attachedCluster) want(what, job string, engines ...string) {
	c.Helper()
	var got []string
	for _, a := range c.of(job).access {
		if a.From.Contains(netip.MustParseAddr(job)) {
			got = append(got, a.To.String())
		}
	}
	if !slices.Equal(got, engines) {
		c.Errorf("%s: job %s opens %v, want %v", what, job, got, engines)
	}
}

// appJob is a job of a user app to which the add-ons are attached.
func appJob(id string, addons ...string) *host.Job {
	job := userJob(id)
	netpolicy.StampDiscoverdAllow(job.Metadata, addons, addons)
	return job
}

// instanceJob is an engine of the instance with this name.
func instanceJob(id, name string, env ...string) *host.Job {
	job := dataJob(id, "id-of-"+name)
	job.Metadata["flynn-controller.app_name"] = name
	job.Config.Env = map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		job.Config.Env[k] = v
	}
	return job
}

const (
	kafkaA, redisA, redisB = "kafka-inlet-48291", "redis-lagoon-59415", "redis-harbor-48291"
)

// DATA-77: only an app with the add-on can open its engine, whoever knows the address.
func TestOnlyAttachedAppsOpenAnEngine(t *testing.T) {
	c := newAttachedCluster(t, 1, 2, 3)
	c.run(instanceJob("e1", redisA), "100.64.2.1")
	c.run(instanceJob("e2", redisB), "100.64.1.1")
	// Three brokers: the driver finds them by their addresses.
	for n := 1; n <= 3; n++ {
		c.run(instanceJob(fmt.Sprintf("k%d", n), kafkaA), fmt.Sprintf("100.64.%d.5", n))
	}
	c.run(appJob("a1", redisA), "100.64.1.11")
	c.run(appJob("a2", redisB, kafkaA), "100.64.1.12")
	c.run(appJob("other"), "100.64.1.13")
	thief := appJob("thief")
	thief.Config.Env = map[string]string{"FLYNN_REDIS": redisA, "REDIS_URL": "redis://:x@leader." + redisA + ".discoverd:6379", "X_SERVICE_ALIAS": redisA}
	c.run(thief, "100.64.2.14")
	build := appJob("build", redisA)
	build.Metadata["flynn-controller.type"] = "slugbuilder"
	c.run(build, "100.64.2.15")
	// flynn run, a release phase, a scheduled task and a plugin command are one-off jobs.
	for i, typ := range []string{"run", "release", "runner", "console"} {
		job := appJob("one-off-"+typ, redisA)
		job.Metadata["flynn-controller.type"] = typ
		c.run(job, fmt.Sprintf("100.64.3.%d", 20+i))
	}
	c.sync()
	c.want("attached", "100.64.1.11", "100.64.2.1")
	c.want("two add-ons", "100.64.1.12", "100.64.1.1", "100.64.1.5", "100.64.2.5", "100.64.3.5")
	c.want("not attached", "100.64.1.13")
	c.want("a name in its own env", "100.64.2.14")
	c.want("a build", "100.64.2.15")
	for i := range 4 {
		c.want("one-off job", fmt.Sprintf("100.64.3.%d", 20+i), "100.64.2.1")
	}
	for n, h := range c.hosts {
		for _, a := range h.access {
			if from := a.From.Addr().As4(); int(from[2]) != n {
				t.Errorf("host %d has the job %s of another host", n, a.From)
			}
		}
	}
}

// Whatever leader.<name>.discoverd answers must be open to the jobs that may ask for it.
func TestAttachedJobsFollowTheEngine(t *testing.T) {
	c := newAttachedCluster(t, 1, 2, 3)
	const job, follows = "100.64.1.11", "100.64.1.12"
	primary := c.run(instanceJob("p", redisA, "FLYNN_REDIS="+redisA, "FLYNN_REDIS_ROLE=primary"), "100.64.2.1")
	follower := c.run(instanceJob("f", redisB, "FLYNN_REDIS="+redisB, "FLYNN_REDIS_ROLE=follower", "FLYNN_REDIS_LEADER="+redisA), "100.64.3.1")
	c.sync()
	// A job that starts now can connect at once, without waiting for a sync.
	c.run(appJob("a", redisA), job)
	c.run(appJob("reader", redisB), follows)
	c.want("the primary", job, "100.64.2.1")
	c.want("the follower", follows, "100.64.3.1")

	// It starts again on its host, with a new address.
	c.stop(primary, "100.64.2.1")
	primary = c.run(primary, "100.64.2.2")
	c.sync()
	c.want("after a restart of the engine", job, "100.64.2.2")

	// Failover: the primary is gone, and the follower starts again and answers on its name.
	c.stop(primary, "100.64.2.2")
	c.stop(follower, "100.64.3.1")
	c.sync()
	c.want("no engine", job)
	c.run(instanceJob("f2", redisB, "FLYNN_REDIS="+redisB, "FLYNN_REDIS_ROLE=primary", "FLYNN_REDIS_SERVICE_ALIAS="+redisA), "100.64.3.2")
	c.sync()
	c.want("after a failover", job, "100.64.3.2")
	c.want("attached to the promoted one", follows, "100.64.3.2")

	// Another node, as after a scale.
	c.run(instanceJob("f3", redisB, "FLYNN_REDIS_SERVICE_ALIAS="+redisA), "100.64.2.3")
	c.sync()
	c.want("after a scale", job, "100.64.2.3", "100.64.3.2")
}

// The registration of an engine ends when its flynn-host is stopped, and the engine runs on
// (NEW-256, NEW-258). It must stay open to the apps that have it, and to no other.
func TestAnAttachedEngineStaysOpenWhileItsHostIsAway(t *testing.T) {
	c := newAttachedCluster(t, 1)
	const job, other = "100.64.1.11", "100.64.1.12"
	c.write(registration("100.64.2.1", instanceJob("e", redisB, "FLYNN_REDIS_SERVICE_ALIAS="+redisA), testHostKey))
	c.sync()
	c.mu.Lock()
	clear(c.engines)
	c.mu.Unlock()
	c.run(appJob("a", redisA), job)
	c.run(appJob("o"), other)
	c.sync()
	c.want("attached", job, "100.64.2.1")
	c.want("not attached", other)
}

// The address of a job that ended goes to a job of another app.
func TestANewJobHasNothingOfTheOneBefore(t *testing.T) {
	c := newAttachedCluster(t, 1)
	const ip = "100.64.1.11"
	c.run(instanceJob("e1", redisA), "100.64.1.1")
	c.run(instanceJob("e2", redisB), "100.64.1.2")
	c.sync()
	old := c.run(appJob("a", redisA), ip)
	c.want("the first job", ip, "100.64.1.1")
	c.stop(old, ip)
	c.want("when it ended", ip)
	c.run(appJob("b"), ip)
	c.want("another app", ip)
	c.stop(old, ip)
	c.run(appJob("c", redisB), ip)
	c.want("an app with another add-on", ip, "100.64.1.2")

	// The set cannot be written: the new job does not start, and later it is right.
	h := c.hosts[1]
	c.stop(appJob("c"), ip)
	h.writeErr = errors.New("ipset: kernel error")
	if err := h.p.Track(appJob("d", redisA), net.ParseIP(ip)); err == nil {
		t.Error("a job starts with the engines of another one, or without its own")
	}
	c.stop(appJob("d"), ip)
	h.writeErr = nil
	c.run(appJob("e", redisB), ip)
	c.want("after an error", ip, "100.64.1.2")
}

// The kernel keeps the set while flynn-host starts again. Jobs run on, and until discoverd
// answers nobody knows which engines there are.
func TestARestartOfFlynnHostCutsOffNoJob(t *testing.T) {
	c := newAttachedCluster(t, 1, 2)
	const attached, gone = "100.64.1.11", "100.64.1.12"
	engine := c.run(instanceJob("e", redisA), "100.64.2.1")
	c.sync()
	job := c.run(appJob("a", redisA), attached)
	c.run(appJob("b", redisA), gone)
	h := c.hosts[1]

	h.start()
	c.fails = true
	c.sync()
	c.want("before its jobs are known", attached, "100.64.2.1")
	c.fails = false
	c.sync() // discoverd is there first
	c.want("before its jobs are known", attached, "100.64.2.1")
	c.fails = true
	c.run(job, attached)
	h.p.jobsRestored()
	c.sync()
	c.want("before discoverd answers", attached, "100.64.2.1")
	// This one ended meanwhile, and a job of another app gets its address.
	h.start()
	c.run(job, attached)
	h.p.jobsRestored()
	c.run(appJob("new"), gone)
	c.want("a new job before discoverd answers", gone)
	c.want("the other job then", attached, "100.64.2.1")

	c.fails = false
	c.sync()
	c.want("at the end", attached, "100.64.2.1")

	// Later, without discoverd: what was known counts, also for a new job.
	c.fails = true
	c.sync()
	c.run(appJob("c", redisA), "100.64.1.13")
	c.want("a new job without discoverd", "100.64.1.13", "100.64.2.1")
	c.want("a job without discoverd", attached, "100.64.2.1")
	c.fails = false
	c.stop(engine, "100.64.2.1")
	c.sync()
	c.want("when the engine ended", attached)
}

// withoutServices is the registration of a flynn-host from before DATA-77.
func withoutServices(inst *discoverd.Instance) *discoverd.Instance {
	old := inst.Clone()
	delete(old.Meta, netpolicy.MetaDatastoreServices)
	delete(old.Meta, netpolicy.MetaDatastoreServicesSig)
	return old
}

// An update: the hosts have different versions for a time, and the jobs run on. Some are
// from before the stamp of the controller.
func TestAnUpdateCutsOffNoAttachedApp(t *testing.T) {
	c := newAttachedCluster(t)
	const attached, unstamped, other = "100.64.1.11", "100.64.1.12", "100.64.1.13"
	h := &attachedHost{c: c, open: true}
	c.hosts[1] = h
	h.start()
	// The other hosts still have the old version.
	c.write(withoutServices(registration("100.64.2.1", instanceJob("e2", redisB), testHostKey)))
	// And this one is from before the signatures.
	c.write(withoutServices(registration("100.64.3.1", instanceJob("e3", kafkaA), "")))
	c.sync()
	if !h.open {
		t.Fatal("closed before the jobs that run are known")
	}
	old := userJob("old")
	old.Config.Env = map[string]string{"REDIS_URL": "redis://:x@leader." + redisA + ".discoverd:6379"}
	c.run(old, unstamped)
	c.run(appJob("a", redisA, redisB), attached)
	c.run(appJob("o"), other)
	c.run(instanceJob("e1", redisA), "100.64.1.1")
	h.p.jobsRestored()
	if !h.open {
		t.Fatal("closed before the engines are known")
	}
	c.fails = true
	c.sync()
	if !h.open {
		t.Fatal("closed without an answer of discoverd")
	}
	c.fails = false
	h.writeErr = errors.New("ipset: kernel error")
	if err := h.p.syncDatastorePeersOnce(c.client); err == nil || !h.open {
		t.Fatalf("error %v, open %v: closed without the set", err, h.open)
	}
	h.writeErr, h.closeErr = nil, errors.New("xtables lock")
	if err := h.p.syncDatastorePeersOnce(c.client); err == nil || h.closes != 1 {
		t.Fatalf("error %v after %d tries", err, h.closes)
	}
	h.closeErr = nil
	for range 3 {
		c.sync()
	}
	if h.open || h.closes != 2 {
		t.Fatalf("open %v after %d tries: the rules are not for each sync", h.open, h.closes)
	}
	// The engines of the old hosts are open to every job, as before.
	c.want("attached", attached, "100.64.2.1", "100.64.3.1", "100.64.1.1")
	c.want("attached, from before the stamp", unstamped, "100.64.2.1", "100.64.3.1", "100.64.1.1")
	c.want("not attached", other, "100.64.2.1", "100.64.3.1")

	// Both are updated.
	c.write(registration("100.64.2.1", instanceJob("e2", redisB), testHostKey))
	c.write(registration("100.64.3.1", instanceJob("e3", kafkaA), testHostKey))
	c.sync()
	c.want("attached, all hosts updated", attached, "100.64.1.1", "100.64.2.1")
	c.want("attached, from before the stamp, all hosts updated", unstamped, "100.64.1.1")
	c.want("not attached, all hosts updated", other)
}

// Every engine can write any registration. None opens the engine of another app.
func TestAForgedRegistrationOpensNoEngine(t *testing.T) {
	const victim, thief = "100.64.2.1", "100.64.1.11"
	real := registration(victim, instanceJob("v", redisA), testHostKey)
	forge := func(change func(map[string]string)) *discoverd.Instance {
		inst := real.Clone()
		inst.Meta = maps.Clone(real.Meta)
		change(inst.Meta)
		return inst
	}
	mine := registration(victim, instanceJob("v", redisB), "another key")
	for name, inst := range map[string]*discoverd.Instance{
		"its own name":                   forge(func(m map[string]string) { m[netpolicy.MetaDatastoreServices] = redisB }),
		"its own name, signed by it":     forge(func(m map[string]string) { maps.Copy(m, mine.Meta) }),
		"as a flynn-host of before":      withoutServices(real),
		"as a flynn-host of long before": forge(func(m map[string]string) { clear(m); m["class"] = "datastore" }),
	} {
		c := newAttachedCluster(t, 1)
		c.write(real)
		c.run(appJob("t", redisB), thief)
		c.run(appJob("a", redisA), "100.64.1.12")
		c.sync()
		c.want("the fixture", "100.64.1.12", victim)
		c.write(inst)
		c.sync()
		c.want(name, thief)
		c.want(name+", attached", "100.64.1.12", victim)
	}
}
