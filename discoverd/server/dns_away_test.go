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

// While flynn-host is stopped its jobs run on, but their registrations end after 10
// seconds. The apps of that host then could not resolve their databases (NEW-256).
func (s *DNSSuite) TestDNSClientKeepsItsAnswersWhileFlynnHostIsStopped(c *C) {
	stopped := &url.Error{Op: "Get", URL: "http://host", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
	client := func(meta map[string]string) []*discoverd.Instance {
		return []*discoverd.Instance{{ID: "j", Addr: "127.0.0.1:1", Proto: "tcp", Meta: meta}}
	}
	user := client(map[string]string{"class": "user", netpolicy.MetaDiscoverdAllow: "redis-lagoon-59415"})
	engine := client(map[string]string{"class": "datastore"})

	var mu sync.Mutex
	var answer error
	jobs := &localJobsFunc{fn: func(net.IP) (*discoverd.Instance, error) {
		mu.Lock()
		defer mu.Unlock()
		return nil, answer
	}}
	listed := map[string][]*discoverd.Instance{}
	srv, lookup := s.newOverlayServer(c, "127.0.0.0/8", "127.0.0.0/24", jobs, nil)
	defer srv.Close()
	base := srv.GetStore().(*DNSServerStore)
	srv.SetStore(&DNSServerStore{ServiceLeaderFn: base.ServiceLeaderFn, InstancesFn: func(service string) ([]*discoverd.Instance, error) {
		mu.Lock()
		defer mu.Unlock()
		if isNetPolicyService(service) {
			return listed[service], nil
		}
		return base.InstancesFn(service)
	}})
	host := func(err error, service string, insts []*discoverd.Instance) {
		mu.Lock()
		defer mu.Unlock()
		answer, listed = err, map[string][]*discoverd.Instance{service: insts}
	}
	own, victim, platform := "leader.redis-lagoon-59415.discoverd.", "leader.redis-victim-11111.discoverd.", "leader.postgres.discoverd."
	want := func(what string, answers ...int) {
		for i, name := range []string{own, victim, platform} {
			c.Assert(lookup(name), Equals, answers[i], Commentf("%s: %s", what, name))
		}
	}
	const yes, no = dns.RcodeSuccess, dns.RcodeNameError

	host(stopped, "", nil)
	want("a job that nobody knows", no, no, no)
	host(nil, netpolicy.ServiceUser, user)
	want("a user job", yes, no, no)
	host(stopped, "", nil)
	want("its flynn-host is stopped", yes, no, no)
	// It can start jobs, and one can have the address by now.
	host(context.DeadlineExceeded, "", nil)
	want("flynn-host hangs", no, no, no)
	host(fmt.Errorf("500"), "", nil)
	want("flynn-host has an error", no, no, no)
	host(stopped, "", nil)
	want("it is stopped", yes, no, no)
	host(nil, "", nil)
	want("it is back, and the job is gone", no, no, no)
	host(stopped, "", nil)
	want("it is stopped again", no, no, no)

	host(nil, netpolicy.ServiceData, engine)
	want("an engine", yes, yes, yes)
	host(stopped, "", nil)
	want("the flynn-host of the engine is stopped", yes, yes, yes)
	host(nil, netpolicy.ServiceUser, user)
	want("a user job has the address", yes, no, no)
	host(stopped, "", nil)
	want("and flynn-host is stopped", yes, no, no)
}

// The memory is for jobs of this host: the hosts of others can start new ones.
func (s *DNSSuite) TestDNSRemembersOnlyClientsOfThisHost(c *C) {
	listed := map[string][]*discoverd.Instance{netpolicy.ServiceSys: {{ID: "j", Addr: "127.0.0.1:1", Meta: map[string]string{"class": "system"}}}}
	jobs := &localJobsFunc{fn: func(net.IP) (*discoverd.Instance, error) { return nil, syscall.ECONNREFUSED }}
	srv, lookup := s.newOverlayServer(c, "127.0.0.0/8", "127.0.9.0/24", jobs, listed)
	defer srv.Close()
	c.Assert(lookup("leader.postgres.discoverd."), Equals, dns.RcodeSuccess)
	srv.AddClientPolicy(ClientPolicy{Overlay: mustCIDR(c, "127.0.0.0/8"), LocalSubnet: mustCIDR(c, "127.0.0.0/24"), LocalJobs: jobs})
	base := srv.GetStore().(*DNSServerStore)
	srv.SetStore(&DNSServerStore{ServiceLeaderFn: base.ServiceLeaderFn, InstancesFn: func(string) ([]*discoverd.Instance, error) { return nil, nil }})
	c.Assert(lookup("leader.postgres.discoverd."), Equals, dns.RcodeNameError)
}
