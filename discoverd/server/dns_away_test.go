package server

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"sync"
	"syscall"

	. "github.com/flynn/go-check"
	"github.com/miekg/dns"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// awayStore has the registrations in an index, as the stores of discoverd do, and is the
// flynn-host of the clients.
type awayStore struct {
	*DNSServerStore
	mu     sync.Mutex
	idx    *netIndex
	inst   *discoverd.Instance // what flynn-host answers
	answer error
}

func (s *awayStore) NetInstance(ip net.IP) (string, *discoverd.Instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idx.first(ip)
}

func (s *awayStore) LastNetInstance(ip net.IP) (netClient, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idx.lastOf(ip)
}

func (s *awayStore) OverlayInstance(net.IP) (*discoverd.Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inst, s.answer
}

// host sets what flynn-host answers.
func (s *awayStore) host(err error, inst *discoverd.Instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer, s.inst = err, inst
}

// starts registers a job with the address of the DNS client.
func (s *awayStore) starts(service string, meta map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idx.put(service, &discoverd.Instance{ID: "j", Addr: "127.0.0.1:1", Proto: "tcp", Meta: meta})
}

// expires ends the registration, as when nobody renews it.
func (s *awayStore) expires(service string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idx.remove(service, "j")
}

const (
	awayOwn, awayVictim = "leader.redis-lagoon-59415.discoverd.", "leader.redis-victim-11111.discoverd."
	awayPlatform        = "leader.postgres.discoverd."
	yes, no             = dns.RcodeSuccess, dns.RcodeNameError
)

var (
	hostStopped = &url.Error{Op: "Get", URL: "http://host", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
	awayUser    = map[string]string{"class": "user", netpolicy.MetaDiscoverdAllow: "redis-lagoon-59415"}
	awayOther   = map[string]string{"class": "user", netpolicy.MetaDiscoverdAllow: "redis-victim-11111"}
	awaySystem  = map[string]string{"class": "system"}
	awayEngine  = map[string]string{"class": "datastore"}
)

// awayServer is a DNS server whose client is a job of its host. want asks for the
// database of the client, the one of another tenant and the one of the platform.
func (s *DNSSuite) awayServer(c *C) (store *awayStore, want func(what string, answers ...int), stop func()) {
	store = &awayStore{idx: newNetIndex()}
	srv, lookup := s.newOverlayServer(c, "127.0.0.0/8", "127.0.0.0/24", store, nil)
	store.DNSServerStore = srv.GetStore().(*DNSServerStore)
	srv.SetStore(store)
	return store, func(what string, answers ...int) {
		for i, name := range []string{awayOwn, awayVictim, awayPlatform} {
			c.Check(lookup(name), Equals, answers[i], Commentf("%s: %s", what, name))
		}
	}, func() { srv.Close() }
}

// While flynn-host is stopped its jobs run on, but their registrations end after 10
// seconds. The apps of that host then could not resolve their databases (NEW-256).
func (s *DNSSuite) TestDNSClientKeepsItsAnswersWhileFlynnHostIsStopped(c *C) {
	store, want, stop := s.awayServer(c)
	defer stop()

	store.host(hostStopped, nil)
	want("a job that nobody knows", no, no, no)
	store.host(nil, nil)
	store.starts(netpolicy.ServiceUser, awayUser)
	want("a user job", yes, no, no)
	store.expires(netpolicy.ServiceUser)
	store.host(hostStopped, nil)
	want("its flynn-host is stopped", yes, no, no)
	// It can start jobs, and one can have the address by now.
	store.host(context.DeadlineExceeded, nil)
	want("flynn-host hangs", no, no, no)
	store.host(fmt.Errorf("500"), nil)
	want("flynn-host has an error", no, no, no)
	store.host(hostStopped, nil)
	want("it is stopped", yes, no, no)
	store.host(nil, nil)
	want("it is back, and the job is gone", no, no, no)
	store.host(hostStopped, nil)
	want("it is stopped again", no, no, no)

	store.host(nil, nil)
	store.starts(netpolicy.ServiceData, awayEngine)
	want("an engine", yes, yes, yes)
	store.expires(netpolicy.ServiceData)
	store.host(hostStopped, nil)
	want("the flynn-host of the engine is stopped", yes, yes, yes)
	store.host(nil, nil)
	store.starts(netpolicy.ServiceUser, awayUser)
	want("a user job has the address", yes, no, no)
	store.expires(netpolicy.ServiceUser)
	store.host(hostStopped, nil)
	want("and flynn-host is stopped", yes, no, no)
}

// The next job gets an address about two minutes after the last one ended, and may not ask
// anything before flynn-host stops. It got the answers of the last one.
func (s *DNSSuite) TestDNSClientIsTheLastJobThatGotTheAddress(c *C) {
	for _, first := range []struct {
		service string
		meta    map[string]string
	}{{netpolicy.ServiceSys, awaySystem}, {netpolicy.ServiceData, awayEngine}, {netpolicy.ServiceUser, awayOther}} {
		platform := yes
		if first.service == netpolicy.ServiceUser {
			platform = no
		}
		store, want, stop := s.awayServer(c)
		store.starts(first.service, first.meta)
		want("the first job", platform, yes, platform)
		store.expires(first.service)
		store.starts(netpolicy.ServiceUser, awayUser)
		store.expires(netpolicy.ServiceUser)
		store.host(hostStopped, nil)
		want("the second one, after "+first.service, yes, no, no)
		stop()

		// Its registration failed, and flynn-host answered for it.
		store, want, stop = s.awayServer(c)
		store.starts(first.service, first.meta)
		store.expires(first.service)
		store.host(nil, &discoverd.Instance{Addr: "127.0.0.1:1", Meta: awayUser})
		want("flynn-host answers for it", yes, no, no)
		store.host(hostStopped, nil)
		want("not registered, after "+first.service, yes, no, no)
		stop()
	}
}

// The memory is for jobs of this host: the hosts of others can start new ones.
func (s *DNSSuite) TestDNSRemembersOnlyClientsOfThisHost(c *C) {
	store := &awayStore{idx: newNetIndex(), answer: hostStopped}
	srv, lookup := s.newOverlayServer(c, "127.0.0.0/8", "127.0.9.0/24", store, nil)
	defer srv.Close()
	store.DNSServerStore = srv.GetStore().(*DNSServerStore)
	srv.SetStore(store)
	store.starts(netpolicy.ServiceSys, awaySystem)
	c.Assert(lookup(awayPlatform), Equals, yes)
	store.expires(netpolicy.ServiceSys)
	c.Assert(lookup(awayPlatform), Equals, no)
	srv.AddClientPolicy(ClientPolicy{Overlay: mustCIDR(c, "127.0.0.0/8"), LocalSubnet: mustCIDR(c, "127.0.0.0/24"), LocalJobs: store})
	c.Assert(lookup(awayPlatform), Equals, yes)
}

// The engine of a plugin that Flynn does not know is one because flynn-host registered its
// address. While that flynn-host is away it still is, for the apps of all hosts.
func (s *DNSSuite) TestAnEngineOfAPluginResolvesWhileItsFlynnHostIsStopped(c *C) {
	store, _, stop := s.awayServer(c)
	defer stop()
	d := dnsAPI{&DNSServer{}}
	d.SetStore(store)
	engine := &discoverd.Instance{ID: "e", Addr: "127.0.0.1:7654"}
	c.Assert(d.isEngine(engine), Equals, false)
	store.starts(netpolicy.ServiceData, nil)
	c.Assert(d.isEngine(engine), Equals, true)
	store.expires(netpolicy.ServiceData)
	c.Assert(d.isEngine(engine), Equals, true)
	store.starts(netpolicy.ServiceUser, awayUser)
	store.expires(netpolicy.ServiceUser)
	c.Assert(d.isEngine(engine), Equals, false) // a job of a tenant had the address after it
	store.starts(netpolicy.ServiceData, map[string]string{netpolicy.MetaDatastoreSystem: "true"})
	store.expires(netpolicy.ServiceData)
	c.Assert(d.isEngine(engine), Equals, false)
}

// The index keeps the newest registration of an address after it expired, not after
// flynn-host took it back, and not for every address that somebody makes up.
func (s *DNSSuite) TestNetIndexRemembersTheLastRegistration(c *C) {
	defer func(n int) { maxLastClients = n }(maxLastClients)
	x := newNetIndex()
	at := func(id, ip string) *discoverd.Instance { return &discoverd.Instance{ID: id, Addr: ip + ":1"} }
	last := func(ip string) string {
		l, ok := x.lastOf(net.ParseIP(ip))
		c.Assert(ok, Equals, l.inst != nil)
		if !ok {
			return ""
		}
		return l.service + " " + l.inst.ID
	}
	x.put(netpolicy.ServiceSys, at("a", "100.64.1.5"))
	x.put(netpolicy.ServiceUser, at("b", "100.64.1.5"))
	// A registration that is only renewed is not the newest one.
	x.put(netpolicy.ServiceSys, at("a", "100.64.1.5"))
	c.Assert(last("100.64.1.5"), Equals, netpolicy.ServiceUser+" b")
	x.remove(netpolicy.ServiceSys, "a")
	x.remove(netpolicy.ServiceUser, "b")
	c.Assert(last("100.64.1.5"), Equals, netpolicy.ServiceUser+" b")
	x.clear(netpolicy.ServiceUser)
	c.Assert(last("100.64.1.5"), Equals, netpolicy.ServiceUser+" b")
	x.deregister(netpolicy.ServiceSys, "a") // an old one
	c.Assert(last("100.64.1.5"), Equals, netpolicy.ServiceUser+" b")

	x.put(netpolicy.ServiceUser, at("b", "100.64.1.5"))
	x.deregister(netpolicy.ServiceUser, "b")
	c.Assert(last("100.64.1.5"), Equals, "")

	// A snapshot of Raft has only what is registered now.
	x.put(netpolicy.ServiceUser, at("b", "100.64.1.5"))
	x.remove(netpolicy.ServiceUser, "b")
	x.put(netpolicy.ServiceSys, at("c", "100.64.1.6"))
	d := &raftData{Instances: map[string]map[string]*discoverd.Instance{
		netpolicy.ServiceUser: {"d": at("d", "100.64.1.6")},
		netpolicy.ServiceSys:  {"c": at("c", "100.64.1.6")},
	}}
	x = rebuildNetIndex(d, x)
	c.Assert(last("100.64.1.5"), Equals, netpolicy.ServiceUser+" b")
	c.Assert(last("100.64.1.6"), Equals, netpolicy.ServiceUser+" d")

	maxLastClients = 2
	x.put(netpolicy.ServiceUser, at("e", "100.64.1.7"))
	c.Assert(last("100.64.1.7"), Equals, netpolicy.ServiceUser+" e")
	c.Assert(last("100.64.1.5"), Equals, "")
}
