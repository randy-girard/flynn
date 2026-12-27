package server

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/randy-girard/flynn/discoverd/client"
)

// restartedStore has the addresses of its last snapshot until it has caught up.
type restartedStore struct{ caughtUp atomic.Bool }

func (s *restartedStore) CatchingUp() bool { return !s.caughtUp.Load() }

func (s *restartedStore) instance() *discoverd.Instance {
	if s.CatchingUp() {
		return &discoverd.Instance{ID: "a", Addr: "100.100.49.4:80"}
	}
	return &discoverd.Instance{ID: "a", Addr: "100.100.58.10:80"}
}

func (s *restartedStore) Instances(service string) ([]*discoverd.Instance, error) {
	if service == "new" && s.CatchingUp() {
		return nil, nil
	}
	if service != "controller" && service != "new" {
		return nil, nil
	}
	return []*discoverd.Instance{s.instance()}, nil
}

func (s *restartedStore) ServiceLeader(string) (*discoverd.Instance, error) { return s.instance(), nil }

// EDGE-79: a discoverd that was just replaced answered with addresses that other jobs have now,
// and said that a new service does not exist.
func TestDNS_CatchingUpStoreDoesNotAnswerFromSnapshot(t *testing.T) {
	old := dnsCatchUpWait
	defer func() { dnsCatchUpWait = old }()

	store := &restartedStore{}
	srv := &DNSServer{UDPAddr: "127.0.0.1:0", TCPAddr: "127.0.0.1:0"}
	srv.SetStore(store)
	if err := srv.ListenAndServe(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	lookup := func(name string, typ uint16) *dns.Msg {
		req := &dns.Msg{}
		req.SetQuestion(name, typ)
		client := dns.Client{Net: "tcp", ReadTimeout: 10 * time.Second}
		res, _, err := client.Exchange(req, srv.TCPAddr)
		if err != nil {
			t.Error(name, err)
			return &dns.Msg{}
		}
		return res
	}
	names := []string{"controller.discoverd.", "leader.controller.discoverd.", "a.controller._i.discoverd.", "_new._tcp.discoverd.", "new.discoverd."}

	dnsCatchUpWait = 50 * time.Millisecond
	for _, name := range names {
		if res := lookup(name, dns.TypeA); res.Rcode != dns.RcodeServerFailure || len(res.Answer)+len(res.Ns) != 0 {
			t.Errorf("%s while it catches up: %v", name, res)
		}
	}

	// It takes about a second. A query waits for that.
	dnsCatchUpWait = 10 * time.Second
	time.AfterFunc(200*time.Millisecond, func() { store.caughtUp.Store(true) })
	for _, name := range names {
		if name == "_new._tcp.discoverd." {
			continue // no instance has a protocol here
		}
		res := lookup(name, dns.TypeA)
		if len(res.Answer) != 1 || res.Answer[0].(*dns.A).A.String() != "100.100.58.10" {
			t.Errorf("%s after it has caught up: %v", name, res)
		}
	}
	if res := lookup("none.discoverd.", dns.TypeA); res.Rcode != dns.RcodeNameError {
		t.Errorf("a service that does not exist: %v", res)
	}
}
