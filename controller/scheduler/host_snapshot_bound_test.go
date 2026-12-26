package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	. "github.com/randy-girard/flynn/controller/testutils"
	"github.com/randy-girard/flynn/controller/utils"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/stream"
)

// hostStreamCluster sends the hosts of each connection in turn, and the marker
// that ends the current list only on connection number marker.
type hostStreamCluster struct {
	*FakeCluster
	hosts    [][]string
	marker   int32
	gap      time.Duration // before each host
	connects int32
}

type hostStream struct {
	once sync.Once
	ch   chan *discoverd.Event
	stop chan struct{}
}

func (s *hostStream) Close() error {
	s.once.Do(func() { close(s.stop) })
	return nil
}

func (s *hostStream) Err() error { return nil }

func (c *hostStreamCluster) StreamHostEvents(ch chan *discoverd.Event) (stream.Stream, error) {
	n := atomic.AddInt32(&c.connects, 1)
	st := &hostStream{ch: ch, stop: make(chan struct{})}
	go func() {
		defer close(ch)
		if int(n) <= len(c.hosts) {
			for _, id := range c.hosts[n-1] {
				time.Sleep(c.gap)
				ch <- &discoverd.Event{Kind: discoverd.EventKindUp, Instance: &discoverd.Instance{Meta: map[string]string{"id": id}}}
			}
		}
		if n == c.marker {
			ch <- &discoverd.Event{Kind: discoverd.EventKindCurrent}
		}
		<-st.stop
	}()
	return st, nil
}

func hostStreamScheduler(c *hostStreamCluster, giveUp time.Duration) *Scheduler {
	l := log15.New()
	l.SetHandler(log15.DiscardHandler())
	s := NewScheduler(c, NewFakeControllerClient(), newFakeDiscoverd(true), l)
	s.snapshotTimeout, s.snapshotGiveUp = 60*time.Millisecond, giveUp
	return s
}

func streamHosts(s *Scheduler) chan struct{} {
	returned := make(chan struct{})
	go func() {
		s.streamHostEvents()
		close(returned)
	}()
	return returned
}

// NEW-83: discoverd accepts the host stream and never sends the marker. The
// scheduler waited for it for good: it did not start its loop and did not exit.
func TestStreamHostEventsReconnectsAndExitsWhenTheListNeverArrives(t *testing.T) {
	c := &hostStreamCluster{FakeCluster: newTestCluster(nil)}
	s := hostStreamScheduler(c, 400*time.Millisecond)
	exited := make(chan struct{})
	var once sync.Once
	s.exit = func() { once.Do(func() { close(exited) }) }
	returned := streamHosts(s)
	select {
	case <-exited:
	case <-returned:
		t.Fatal("streamHostEvents returned without a current host list")
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler still waits for the host list")
	}
	if n := atomic.LoadInt32(&c.connects); n < 2 {
		t.Fatalf("connected %d time(s), want a reconnect after the deadline", n)
	}
}

// The hosts that came before the marker are followed, and to follow many hosts
// can take longer than the deadline of one connection.
func TestStreamHostEventsFollowsTheHostsOfTheFirstList(t *testing.T) {
	hosts := map[string]utils.HostClient{}
	ids := []string{"h1", "h2", "h3", "h4", "h5"}
	for _, id := range ids {
		hosts[id] = NewFakeHostClient(id, true)
	}
	c := &hostStreamCluster{FakeCluster: newTestCluster(hosts), hosts: [][]string{ids}, marker: 1, gap: 25 * time.Millisecond}
	s := hostStreamScheduler(c, 3*time.Second)
	s.exit = func() { t.Error("exit called although hosts kept coming") }
	select {
	case <-streamHosts(s):
	case <-time.After(5 * time.Second):
		t.Fatal("streamHostEvents did not return")
	}
	if n := atomic.LoadInt32(&c.connects); n != 1 {
		t.Errorf("connected %d times, want 1: each host is progress", n)
	}
	if len(s.hosts) != len(ids) {
		t.Errorf("%d hosts are followed, want %d", len(s.hosts), len(ids))
	}
}
