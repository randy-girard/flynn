package discoverd

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// silentServer takes connections and never answers, as the address of a host that lost its
// power or its network does. It returns its URL and the number of connections so far.
func silentServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	n := new(atomic.Int32)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			t.Cleanup(func() { conn.Close() })
		}
	}()
	return "http://" + l.Addr().String(), n
}

// With one host of three away, each request picked a server at random, so a third of them
// waited for the timeout first. Two such waits in a row made a healthy Postgres primary on
// another host stop itself (seen live on 2026-12-28).
func TestTheClientStaysWithAServerThatAnswers(t *testing.T) {
	var first, second atomic.Int32
	serve := func(n *atomic.Int32) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"host":"x"}`))
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := serve(&first), serve(&second)
	// The order of the servers is random, so try often enough to start with the silent one.
	for i := 0; i < 12; i++ {
		first.Store(0)
		second.Store(0)
		silent, asked := silentServer(t)
		c := NewClientWithConfig(Config{Endpoints: []string{silent, a.URL, b.URL}})
		c.hc.Timeout = 100 * time.Millisecond
		for j := 0; j < 10; j++ {
			if _, err := c.RaftLeader(); err != nil {
				t.Fatal(err)
			}
		}
		if n := asked.Load(); n > 1 {
			t.Fatalf("round %d: %d of 10 requests waited for the server that does not answer, want 1 at most", i, n)
		}
		if first.Load() != 0 && second.Load() != 0 {
			t.Fatalf("round %d: the requests went to both servers (%d and %d), want one of them", i, first.Load(), second.Load())
		}
	}
}

// A server that stops answering loses its place.
func TestTheClientLeavesAServerThatStopsAnswering(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			<-r.Context().Done()
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer old.Close()
	c := NewClientWithConfig(Config{Endpoints: []string{old.URL}})
	c.hc.Timeout = 100 * time.Millisecond
	if _, err := c.RaftLeader(); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Write([]byte(`{}`))
	}))
	defer other.Close()
	c.updateServers([]string{old.URL, other.URL}, 1)
	up.Store(false)
	start := time.Now()
	for i := 0; i < 20; i++ {
		if _, err := c.RaftLeader(); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); n.Load() != 20 || took > time.Second {
		t.Fatalf("20 requests took %s and %d reached the server that answers, want one wait of 100ms", took, n.Load())
	}
}

// Heartbeats are writes. They went to a leader that is gone first, again and again, unless the
// new one answered with a redirect; an instance is out of discoverd after 10 seconds without one.
func TestWritesStayWithTheLeaderThatAnswers(t *testing.T) {
	for name, knows := range map[string]bool{"the old leader is known": true, "no leader is known": false} {
		t.Run(name, func(t *testing.T) {
			var follower, leader *httptest.Server
			leader = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
			t.Cleanup(leader.Close)
			follower = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, leader.URL+r.URL.Path, http.StatusTemporaryRedirect)
			}))
			t.Cleanup(follower.Close)
			for i := 0; i < 12; i++ {
				silent, asked := silentServer(t)
				c := NewClientWithConfig(Config{Endpoints: []string{silent, follower.URL, leader.URL}})
				c.hc.Timeout = 100 * time.Millisecond
				if knows {
					c.leader = silent
				}
				for j := 0; j < 10; j++ {
					if err := c.Post("/heartbeats", struct{}{}, nil); err != nil {
						t.Fatal(err)
					}
				}
				if n := asked.Load(); n > 1 {
					t.Fatalf("round %d: %d of 10 writes waited for the server that does not answer, want 1 at most", i, n)
				}
				if l, _ := c.currentPin(); l != leader.URL {
					t.Fatalf("round %d: the leader is %q, want %q", i, l, leader.URL)
				}
			}
		})
	}
}

// A first write goes to the server that answered the reads, not to one at random.
func TestAFirstWriteGoesToTheServerThatAnswers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()
	for i := 0; i < 12; i++ {
		silent, asked := silentServer(t)
		c := NewClientWithConfig(Config{Endpoints: []string{silent, srv.URL}})
		c.hc.Timeout = 100 * time.Millisecond
		if _, err := c.RaftLeader(); err != nil {
			t.Fatal(err)
		}
		before := asked.Load()
		if err := c.Post("/heartbeats", struct{}{}, nil); err != nil {
			t.Fatal(err)
		}
		if asked.Load() != before {
			t.Fatalf("round %d: the write waited for the server that does not answer", i)
		}
	}
}

// peersServer answers like a discoverd server: with the servers in raft, and its index.
func peersServer(t *testing.T, peers func() string, index string) (*httptest.Server, *atomic.Int32) {
	n := new(atomic.Int32)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Discoverd-Peers", peers())
		w.Header().Set("Discoverd-Index", index)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(s.Close)
	return s, n
}

// EDGE-152: a client had the servers of its start until its job ended, also one that is not in
// raft any more and has old data.
func TestTheClientLearnsTheCurrentServers(t *testing.T) {
	var inRaft atomic.Value
	inRaft.Store("")
	peers := func() string { return inRaft.Load().(string) }
	old, oldAsked := peersServer(t, peers, "7")
	next, nextAsked := peersServer(t, peers, "8")
	inRaft.Store(strings.TrimPrefix(next.URL, "http://"))
	c := NewClientWithConfig(Config{Endpoints: []string{old.URL}})
	c.hc.Timeout = 100 * time.Millisecond
	for i := 0; i < 5; i++ {
		if _, err := c.RaftLeader(); err != nil {
			t.Fatal(err)
		}
	}
	if o, n := oldAsked.Load(), nextAsked.Load(); o != 1 || n != 4 {
		t.Fatalf("the old server got %d requests and the new one %d, want 1 and 4", o, n)
	}

	// A write goes to the leader that took the last one, but not when it has left raft.
	inRaft.Store(strings.TrimPrefix(old.URL, "http://"))
	c = NewClientWithConfig(Config{Endpoints: []string{old.URL}})
	oldAsked.Store(0)
	nextAsked.Store(0)
	for i := 0; i < 4; i++ {
		if i == 1 {
			inRaft.Store(strings.TrimPrefix(next.URL, "http://"))
		}
		if err := c.Post("/heartbeats", struct{}{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if o, n := oldAsked.Load(), nextAsked.Load(); o != 2 || n != 2 {
		t.Fatalf("the old leader got %d writes and the new one %d, want 2 and 2", o, n)
	}
	oldAsked.Store(1)

	// The list of a server that is behind does not count.
	c.updateServers([]string{old.URL}, 6)
	if _, err := c.RaftLeader(); err != nil || oldAsked.Load() != 1 {
		t.Fatalf("err %v, the old server got %d requests", err, oldAsked.Load())
	}

	// The servers of the start stay as the last resort, and for a command that names one.
	if err := c.Ping(old.URL); err != nil {
		t.Fatal(err)
	}
	next.Close()
	oldAsked.Store(0)
	if _, err := c.RaftLeader(); err != nil || oldAsked.Load() != 1 {
		t.Fatalf("no server of the list answers: err %v, the old server got %d requests", err, oldAsked.Load())
	}
}

// A server can tell addresses that this client does not reach. It must not wait for them again
// with each request.
func TestTheClientDoesNotReachTheServersOfTheList(t *testing.T) {
	silent, asked := silentServer(t)
	own, _ := peersServer(t, func() string { return strings.TrimPrefix(silent, "http://") }, "7")
	c := NewClientWithConfig(Config{Endpoints: []string{own.URL}})
	c.hc.Timeout = 100 * time.Millisecond
	for i := 0; i < 10; i++ {
		if _, err := c.RaftLeader(); err != nil {
			t.Fatal(err)
		}
		if err := c.Post("/heartbeats", struct{}{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := asked.Load(); n < 1 || n > 2 { // the first read and the first write
		t.Fatalf("%d of 20 requests waited for the server that does not answer, want 2 at most", n)
	}
}
