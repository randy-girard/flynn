//go:build !race

// discoverd keeps its raft log in boltdb, which the pointer checks of the race
// detector refuse.

package pluginkit

import (
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/discoverd/server"
	"github.com/randy-girard/flynn/pkg/random"
)

// realDiscoverd is a one-node discoverd in this process.
func realDiscoverd(t *testing.T) *discoverd.Client {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := server.NewStore(t.TempDir())
	h := server.NewHandler(false, nil)
	h.Store = s
	srv := httptest.NewUnstartedServer(h)
	// A real one has raft and HTTP on one port: a client looks for the leader there.
	s.Listener, s.Advertise = ln, srv.Listener.Addr()
	s.HeartbeatTimeout, s.ElectionTimeout, s.LeaderLeaseTimeout = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	s.CommitTimeout = 5 * time.Millisecond
	s.EnableSingleNode = true
	s.LogOutput = io.Discard
	if err := s.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	select {
	case <-s.LeaderCh():
	case <-time.After(30 * time.Second):
		t.Fatal("no raft leader")
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return discoverd.NewClientWithURL(srv.URL)
}

func TestLocksWithDiscoverd(t *testing.T) {
	t.Setenv("EXTERNAL_IP", "10.1.0.1")
	t.Setenv("PORT", "8080")
	t.Setenv("FLYNN_JOB_ID", "host-job")
	client := realDiscoverd(t)
	service := "locks-" + random.Hex(4)
	a := NewLocks(service, client)
	if again := NewLocks(service, discoverd.NewClientWithURL("http://192.0.2.1")); again != a {
		t.Fatal("two registrations of one address are one for discoverd")
	}
	b := NewLocksWith(service, discoverdLocks{client}, "10.1.0.2:8080", 5*time.Second, 10*time.Millisecond)
	if held, err := a.Held(); err != nil || len(held) != 0 {
		t.Fatalf("before the first lock: %v %v", held, err)
	}
	k, err := a.Acquire("db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Acquire("db"); !errors.Is(err, ErrLocked) {
		t.Fatalf("held by the other job: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := k.Check(); err != nil {
			t.Fatal(err)
		}
	}
	insts, err := client.Service(service).Instances()
	if err != nil || len(insts) != 1 || insts[0].Addr != "10.1.0.1:8080" || insts[0].Meta["FLYNN_JOB_ID"] != "host-job" {
		t.Fatalf("instances %+v %v", insts, err)
	}
	k.Release()
	other, err := b.Acquire("db")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	defer other.Release()
	if err := k.Check(); !errors.Is(err, ErrLockLost) {
		t.Fatalf("a released lock: %v", err)
	}
}

func TestLocksNeedAnAddress(t *testing.T) {
	t.Setenv("EXTERNAL_IP", "")
	l := NewLocksWith("no-address-locks", discoverdLocks{realDiscoverd(t)}, ":3000", time.Second, time.Millisecond)
	if _, err := l.Acquire("db"); err == nil {
		t.Fatal("every job would have the address :3000")
	}
}
