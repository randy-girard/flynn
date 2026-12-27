package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/server"
	host "github.com/randy-girard/flynn/host/types"
)

// CORE-25-F1: the DNS server learns the overlay network and this host's
// subnet from the host status, and asks this host's API about unlisted local
// overlay clients.
func TestDNSClientPolicyFromHostNetwork(t *testing.T) {
	for _, tc := range []struct {
		net                  *host.NetworkConfig
		overlay, local, self string
	}{
		{&host.NetworkConfig{Subnet: "100.100.34.1/24"}, "100.100.0.0/16", "100.100.34.0/24", "100.100.34.1"},
		{&host.NetworkConfig{Subnet: "10.5.3.1/24", Overlay: "10.0.0.0/8"}, "10.0.0.0/8", "10.5.3.0/24", "10.5.3.1"},
		{&host.NetworkConfig{Subnet: ""}, "", "", ""},
		{nil, "", "", ""},
	} {
		srv := &server.DNSServer{}
		var p server.ClientPolicy
		if applyDNSClientPolicy(srv, tc.net, "192.0.2.1") {
			p = srv.ClientPolicies()[0]
		}
		if got := cidrString(p.Overlay); got != tc.overlay {
			t.Errorf("%+v: overlay %q, want %q", tc.net, got, tc.overlay)
		}
		if got := cidrString(p.LocalSubnet); got != tc.local {
			t.Errorf("%+v: local %q, want %q", tc.net, got, tc.local)
		}
		var self string
		if len(p.SelfIPs) == 1 {
			self = p.SelfIPs[0].String()
		} else if len(p.SelfIPs) > 1 {
			self = "many"
		}
		if self != tc.self {
			t.Errorf("%+v: self %q, want %q", tc.net, self, tc.self)
		}
		if (p.LocalJobs != nil) != (tc.local != "") {
			t.Errorf("%+v: jobs = %v", tc.net, p.LocalJobs)
		}
	}
}

// CORE-25-F1-F1: `flynn-host overlay:set` widens the overlay while discoverd runs. Jobs on
// hosts that join then have addresses outside the old one, and must not be system clients.
func TestDNSClientPolicyFollowsTheHostNetwork(t *testing.T) {
	srv := &server.DNSServer{}
	applyDNSClientPolicy(srv, &host.NetworkConfig{Subnet: "100.100.34.1/24"}, "192.0.2.1")
	answers := make(chan *host.HostStatus)
	changed := make(chan server.ClientPolicy)
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		watchDNSClientPolicy(srv, "192.0.2.1", time.Millisecond, func() (*host.HostStatus, error) {
			select {
			case st := <-answers:
				if st == nil {
					return nil, errors.New("flynn-host is away")
				}
				return st, nil
			case <-stop:
				return nil, errors.New("stopped")
			}
		}, stop, func(p server.ClientPolicy) { changed <- p })
		close(ended)
	}()
	for _, tc := range []struct {
		status        *host.HostStatus
		overlay, self string
		policies      int
	}{
		{&host.HostStatus{Network: &host.NetworkConfig{Subnet: "100.100.34.1/24"}}, "", "", 1},
		{nil, "", "", 1},
		{&host.HostStatus{}, "", "", 1},
		{&host.HostStatus{Network: &host.NetworkConfig{Subnet: "100.100.34.1/24", Overlay: "100.64.0.0/10"}}, "100.64.0.0/10", "100.100.34.1", 2},
		{&host.HostStatus{Network: &host.NetworkConfig{Subnet: "100.100.34.1/24", Overlay: "100.64.0.0/10"}}, "", "", 2},
		{&host.HostStatus{Network: &host.NetworkConfig{Subnet: "100.70.1.1/24", Overlay: "100.64.0.0/10"}}, "100.64.0.0/10", "100.70.1.1", 3},
	} {
		answers <- tc.status
		if tc.overlay != "" {
			select {
			case p := <-changed:
				if p.Overlay.String() != tc.overlay || p.SelfIPs[0].String() != tc.self {
					t.Errorf("%+v: %s, %v", tc.status, p.Overlay, p.SelfIPs)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%+v: nothing changed", tc.status.Network)
			}
		}
		answers <- nil // the answer before is through
		if n := len(srv.ClientPolicies()); n != tc.policies {
			t.Errorf("%+v: %d policies, want %d", tc.status, n, tc.policies)
		}
	}
	close(stop)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("it does not end")
	}
}

func cidrString(n *net.IPNet) string {
	if n == nil {
		return ""
	}
	return n.String()
}

func TestHostLocalJobsOverlayInstance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/host/netpolicy/ips/100.100.34.5":
			_ = json.NewEncoder(w).Encode(host.OverlayIP{IP: "100.100.34.5", JobID: "j1",
				Meta: map[string]string{"class": "user", "flynn-discoverd-allow": "redis-a"}})
		case "/host/netpolicy/ips/100.100.34.8":
			time.Sleep(500 * time.Millisecond)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"code":"object_not_found","message":"no job"}`))
		}
	}))
	defer srv.Close()
	jobs := newHostLocalJobs(strings.TrimPrefix(srv.URL, "http://"), 100*time.Millisecond)

	inst, err := jobs.OverlayInstance(net.ParseIP("100.100.34.5"))
	if err != nil || inst == nil || inst.Meta["class"] != "user" || inst.Meta["flynn-discoverd-allow"] != "redis-a" {
		t.Fatalf("found: %+v %v", inst, err)
	}
	if inst, err := jobs.OverlayInstance(net.ParseIP("100.100.34.6")); err != nil || inst != nil {
		t.Fatalf("unknown: %+v %v", inst, err)
	}
	start := time.Now()
	if _, err := jobs.OverlayInstance(net.ParseIP("100.100.34.8")); err == nil {
		t.Fatal("a slow host must time out with an error")
	}
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Fatalf("lookup took %s, want the 100ms timeout", d)
	}
	// The DNS server tells a flynn-host that is stopped from one that hangs (NEW-256).
	srv.Close()
	if _, err := jobs.OverlayInstance(net.ParseIP("100.100.34.5")); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("a stopped host: %v", err)
	}
}

// CORE-41: a proxy-mode DNS server keeps one ProxyStore (and so one set of
// netpolicy streams) while it stays a proxy, and closes it on promotion.
func TestSetDNSStoreReusesAndClosesProxy(t *testing.T) {
	m := &Main{peers: []string{"127.0.0.1:1"}, store: server.NewStore(t.TempDir())}
	s := &server.DNSServer{}
	m.setDNSStore(s, true)
	first, ok := s.GetStore().(*server.ProxyStore)
	if !ok || first != m.dnsProxy {
		t.Fatalf("proxy store = %T, want the Main's ProxyStore", s.GetStore())
	}
	m.setDNSStore(s, true)
	if s.GetStore() != server.DNSStore(first) {
		t.Fatal("a second demotion made a new ProxyStore")
	}
	m.setDNSStore(s, false)
	if s.GetStore() != server.DNSStore(m.store) || m.dnsProxy != nil {
		t.Fatalf("promotion: store %T, proxy %v", s.GetStore(), m.dnsProxy)
	}
}

func TestAHostThatHangsDoesNotEndThePoll(t *testing.T) {
	end := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-end }))
	defer srv.Close()
	defer close(end)
	done := make(chan error, 1)
	go func() {
		_, err := hostStatus(srv.Listener.Addr().String(), 50*time.Millisecond)()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("no error")
		}
	case <-time.After(5 * time.Second):
		t.Error("it waits for ever")
	}
}
