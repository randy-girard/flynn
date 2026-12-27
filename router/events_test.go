package main

import (
	"fmt"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/cache"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/stream"
	routerc "github.com/randy-girard/flynn/router/client"
	"github.com/randy-girard/flynn/router/types"
)

func eventRouter(t *testing.T) (*HTTPListener, *TCPListener, routerc.Client) {
	h := &HTTPListener{wm: NewWatchManager()}
	h.Watcher = h.wm
	l := &TCPListener{wm: NewWatchManager()}
	l.Watcher = l.wm
	srv := httptest.NewServer(apiHandler(&Router{HTTP: h, TCP: l}, []string{"k1"}))
	t.Cleanup(srv.Close)
	return h, l, routerc.NewWithAddrKey(srv.Listener.Addr().String(), "k1")
}

func routeEvent(typ router.EventType, id, service string) *router.Event {
	return &router.Event{Event: typ, ID: id, Route: &router.Route{ID: id, Service: service, LegacyTLSKey: "secret", DrainBackends: id != "tcp/1"}}
}

func backendEvent(typ router.EventType, id, service string) *router.Event {
	return &router.Event{Event: typ, Backend: &router.Backend{JobID: id, Service: service, Addr: "10.0.0.1:80"}}
}

func describe(e *router.StreamEvent) string {
	switch {
	case e.Route != nil:
		drain := ""
		if !e.Route.DrainBackends {
			drain = " without drain"
		}
		return fmt.Sprintf("%s %s of %s%s%s", e.Event, e.Route.ID, e.Route.Service, e.Route.LegacyTLSKey, drain)
	case e.Backend != nil:
		return fmt.Sprintf("%s %s of %s", e.Event, e.Backend.JobID, e.Backend.Service)
	}
	return string(e.Event)
}

// EDGE-96: the scheduler learns on each connect which routes and backends there are, and
// from the marker which ones it missed the end of.
func TestTheEventStreamBeginsWithWhatThereIs(t *testing.T) {
	h, l, c := eventRouter(t)
	for _, e := range []*router.Event{
		routeEvent(router.EventTypeRouteSet, "http/1", "web"),
		backendEvent(router.EventTypeBackendUp, "job1", "web"),
		routeEvent(router.EventTypeRouteSet, "http/2", "web"),
		routeEvent(router.EventTypeRouteSet, "http/3", "gone"),
		backendEvent(router.EventTypeBackendUp, "job2", "gone"),
		backendEvent(router.EventTypeBackendUp, "job3", "web"),
		backendEvent(router.EventTypeBackendDown, "job3", "web"), // drained
		backendEvent(router.EventTypeBackendDrained, "job3", "web"),
		backendEvent(router.EventTypeBackendUp, "job4", "web"),
		backendEvent(router.EventTypeBackendDown, "job4", "web"), // has requests in flight
		routeEvent(router.EventTypeRouteSet, "http/4", "moved"),
		backendEvent(router.EventTypeBackendDown, "job2", "gone"),
		backendEvent(router.EventTypeBackendDrained, "job2", "gone"),
		routeEvent(router.EventTypeRouteRemove, "http/3", "gone"),
		routeEvent(router.EventTypeRouteRemove, "http/2", "web"), // http/1 still leads to web and its backend
		routeEvent(router.EventTypeRouteSet, "http/4", "api"),
	} {
		h.wm.Send(e)
	}
	l.wm.Send(routeEvent(router.EventTypeRouteSet, "tcp/1", "db"))
	events := make(chan *router.StreamEvent)
	stream, err := c.StreamEvents(&router.StreamEventsOptions{EventTypes: []router.EventType{
		router.EventTypeRouteSet, router.EventTypeRouteRemove, router.EventTypeBackendUp, router.EventTypeCurrent,
	}}, events)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	got := map[string]int{}
	for end := time.After(5 * time.Second); got["current"] == 0; {
		select {
		case e := <-events:
			got[describe(e)]++
		case <-end:
			t.Fatalf("no marker after %v", got)
		}
	}
	want := map[string]int{"set http/1 of web": 1, "backend-up job1 of web": 1, "backend-up job4 of web": 1, "set http/4 of api": 1, "set tcp/1 of db without drain": 1, "current": 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	h.wm.Send(routeEvent(router.EventTypeRouteRemove, "http/1", "web"))
	select {
	case e := <-events:
		if e.Event != router.EventTypeRouteRemove {
			t.Errorf("%s", describe(e))
		}
	case <-time.After(5 * time.Second):
		t.Error("no event after the marker")
	}
}

// A set that overtakes a remove leaves a route that is gone.
func TestEventsKeepTheirOrder(t *testing.T) {
	m := NewWatchManager()
	ch := make(chan *router.Event)
	m.Watch(ch, true)
	defer m.Unwatch(ch)
	if e := <-ch; e.Event != router.EventTypeCurrent {
		t.Fatalf("%v", e)
	}
	const n = 2000
	for i := 0; i < n; i++ {
		m.Send(routeEvent(router.EventTypeRouteSet, fmt.Sprint(i), "web"))
	}
	for i := 0; i < n; i++ {
		if e := <-ch; e.ID != fmt.Sprint(i) {
			t.Fatalf("%s came at %d", e.ID, i)
		}
	}
}

// A backend whose registration lapsed for a moment is drained while it is up again.
func TestADrainOfABackendThatIsBackIsNotSent(t *testing.T) {
	m := NewWatchManager()
	ch := make(chan *router.Event, 9)
	m.Watch(ch, false)
	defer m.Unwatch(ch)
	for _, typ := range []router.EventType{router.EventTypeBackendUp, router.EventTypeBackendDown, router.EventTypeBackendUp, router.EventTypeBackendDrained, router.EventTypeBackendDown, router.EventTypeBackendDrained} {
		m.Send(backendEvent(typ, "job1", "web"))
	}
	var got []string
	for len(got) < 5 {
		select {
		case e := <-ch:
			got = append(got, string(e.Event))
		case <-time.After(2 * time.Second):
			t.Fatalf("%v", got)
		}
	}
	if s := strings.Join(got, " "); s != "backend-up backend-down backend-up backend-down backend-drained" {
		t.Error(s)
	}
}

// The scheduler waits 10 s before it stops a job that a router does not say is drained. A
// service that its last route left said nothing.
func TestTheLastRouteOfAServiceDrainsItsBackends(t *testing.T) {
	m := NewWatchManager()
	ch := make(chan *router.Event, 9)
	m.Watch(ch, false)
	defer m.Unwatch(ch)
	next := func() string {
		select {
		case e := <-ch:
			return describe(&router.StreamEvent{Event: e.Event, Route: e.Route, Backend: e.Backend})
		case <-time.After(200 * time.Millisecond):
			return "nothing"
		}
	}
	sc, err := cache.New(noInstances{})
	if err != nil {
		t.Fatal(err)
	}
	s := newService("web", sc, m, true)
	up := func(kind discoverd.EventKind, id string) {
		s.handleBackendEvent(&discoverd.Event{Kind: kind, Instance: &discoverd.Instance{Addr: id + ":80", Meta: map[string]string{"FLYNN_JOB_ID": id}}})
	}
	up(discoverd.EventKindUp, "busy")
	up(discoverd.EventKindUp, "idle")
	up(discoverd.EventKindUp, "gone")
	up(discoverd.EventKindDown, "gone")
	for _, want := range []string{"backend-up busy of web", "backend-up idle of web", "backend-up gone of web", "backend-down gone of web", "backend-drained gone of web"} {
		if got := next(); got != want {
			t.Fatalf("%s, want %s", got, want)
		}
	}
	s.TrackRequestStart("busy:80")
	s.Close()
	got := []string{next(), next(), next()}
	sort.Strings(got)
	if want := "[backend-down busy of web backend-down idle of web backend-drained idle of web]"; fmt.Sprint(got) != want {
		t.Errorf("got %v, want %v", got, want)
	}
	if e := next(); e != "nothing" {
		t.Errorf("%s with a request in flight", e)
	}
	s.TrackRequestDone("busy:80")
	if e := next(); e != "backend-drained busy of web" {
		t.Errorf("%s after the last request", e)
	}
	up(discoverd.EventKindUp, "late") // it was on its way
	if e := next(); e != "nothing" {
		t.Errorf("%s of a closed service", e)
	}
}

// noInstances is a service of discoverd without instances.
type noInstances struct{ discoverd.Service }

func (noInstances) Watch(ch chan *discoverd.Event) (stream.Stream, error) {
	s := stream.New()
	go func() { ch <- &discoverd.Event{Kind: discoverd.EventKindCurrent} }()
	return s, nil
}

func TestAClosedEventStreamLeavesNoGoroutine(t *testing.T) {
	h, _, c := eventRouter(t)
	h.wm.Send(routeEvent(router.EventTypeRouteSet, "http/1", "web"))
	count := func() (n int) {
		buf := make([]byte, 1<<20)
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "(*API).StreamEvents") || strings.Contains(g, "watchSub") {
				n++
			}
		}
		return n
	}
	before := count()
	for i := 0; i < 5; i++ {
		events := make(chan *router.StreamEvent)
		stream, err := c.StreamEvents(nil, events)
		if err != nil {
			t.Fatal(err)
		}
		<-events
		stream.Close()
	}
	for end := time.Now().Add(5 * time.Second); count() > before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d goroutines stay", count()-before)
		}
	}
}
