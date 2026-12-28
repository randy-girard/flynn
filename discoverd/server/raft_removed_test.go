package server_test

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/discoverd/server"
	"github.com/randy-girard/flynn/pkg/mux"
)

// muxedServer is a discoverd server as main.go builds it: raft and HTTP on one port.
func muxedServer(t *testing.T, single bool) (*Store, *server.Handler, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := mux.New(ln)
	storeLn := m.Listen([]byte{server.StoreHdr})
	httpLn := m.Listen([]byte{'C', 'D', 'G', 'H', 'O', 'P', 'T'})
	go m.Serve()
	s := NewStoreWithConfig(StoreConfig{Listener: storeLn})
	s.Advertise = ln.Addr().(*net.TCPAddr)
	s.EnableSingleNode = single
	if err := s.Open(); err != nil {
		t.Fatal(err)
	}
	h := server.NewHandler(false, nil)
	h.Store = s.Store
	start := time.Now()
	h.Now = func() time.Time { return start.Add(20 * time.Since(start)) } // so that nobody waits for raftAwayWait
	srv := &http.Server{Handler: h}
	go srv.Serve(httpLn)
	t.Cleanup(func() { srv.Close(); s.Close(); ln.Close() })
	return s, h, ln.Addr().String()
}

// EDGE-152: raft takes a server out that is reachable, as flynn-host demote --force does. The
// list of that server then has only itself. It asked nobody for a leader, went on with its old
// data, and told the clients that it is the only server.
func TestAReachableServerThatWasTakenOutOfRaft(t *testing.T) {
	a, _, addrA := muxedServer(t, true)
	a.MustWaitForLeader()
	b, hb, addrB := muxedServer(t, false)
	c, _, addrC := muxedServer(t, false)
	for _, s := range []*Store{b, c} {
		if err := a.AddPeer(s.Advertise.String()); err != nil {
			t.Fatal(err)
		}
	}
	hb.Peers = []string{addrB, "127.0.0.1:1", addrA, addrC}
	waitFor(t, "b and c follow", func() bool { return b.Leader() != "" && c.Leader() != "" })
	if err := a.AddService("db", nil); err != nil {
		t.Fatal(err)
	}
	add := func(id, addr string) {
		t.Helper()
		if err := a.AddInstance("db", &discoverd.Instance{ID: id, Addr: addr, Proto: "tcp"}); err != nil {
			t.Fatal(err)
		}
	}
	add("old", "10.0.0.1:5432")
	waitFor(t, "b has the service", func() bool { i, _ := b.Instances("db"); return len(i) == 1 })
	if err := a.RemovePeer(addrB); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b has no leader", func() bool { return b.Leader() == "" })
	add("new", "10.0.0.2:5432")

	stay := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	waitFor(t, "b sends its clients away", func() bool {
		res, err := stay.Get("http://" + addrB + "/services/db/instances")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if peers := res.Header.Get("Discoverd-Peers"); peers != "" {
			t.Fatalf("without a leader it tells the clients that %q is the list of servers", peers)
		}
		return res.StatusCode == http.StatusTemporaryRedirect
	})
	client := discoverd.NewClientWithConfig(discoverd.Config{Endpoints: []string{"http://" + addrB, "http://" + addrA, "http://" + addrC}})
	for range 10 {
		if insts, err := client.Service("db").Instances(); err != nil || len(insts) != 2 {
			t.Fatalf("a client got %d instances (%v), want the 2 of now", len(insts), err)
		}
	}
}
