package discoverd

import (
	"net"
	"net/http"
	"net/http/httptest"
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
