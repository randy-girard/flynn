package main

import (
	"sync"

	"github.com/randy-girard/flynn/router/types"
)

type Watcher interface {
	Watch(ch chan *router.Event, sendCurrent bool)
	Unwatch(ch chan *router.Event)
}

func NewWatchManager() *WatchManager {
	return &WatchManager{
		watchers: make(map[chan *router.Event]*watchSub),
		routes:   make(map[string]*router.Route),
		backends: make(map[string]map[string]*router.Backend),
		draining: make(map[string]*router.Backend),
	}
}

// WatchManager gives every watcher the events in the order of the calls of Send. It never
// waits for a watcher.
type WatchManager struct {
	mtx      sync.Mutex
	watchers map[chan *router.Event]*watchSub
	routes   map[string]*router.Route // by ID, without certificates
	backends map[string]map[string]*router.Backend
	draining map[string]*router.Backend // by job ID: down, with requests in flight
}

// Watch sends the events from now on to ch. With sendCurrent, the routes and backends that
// there are come before them, and then EventTypeCurrent. A backend that drains is one of
// them: the watcher waits for the event at its end.
func (m *WatchManager) Watch(ch chan *router.Event, sendCurrent bool) {
	sub := &watchSub{ch: ch, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if sendCurrent {
		for id, route := range m.routes {
			sub.queue = append(sub.queue, &router.Event{Event: router.EventTypeRouteSet, ID: id, Route: route})
		}
		for _, backend := range m.draining {
			sub.queue = append(sub.queue, &router.Event{Event: router.EventTypeBackendUp, Backend: backend})
		}
		for _, backends := range m.backends {
			for _, backend := range backends {
				sub.queue = append(sub.queue, &router.Event{Event: router.EventTypeBackendUp, Backend: backend})
			}
		}
		sub.add(&router.Event{Event: router.EventTypeCurrent})
	}
	m.watchers[ch] = sub
	go sub.run()
}

func (m *WatchManager) Unwatch(ch chan *router.Event) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if sub := m.watchers[ch]; sub != nil {
		delete(m.watchers, ch)
		close(sub.done)
	}
}

func (m *WatchManager) Send(event *router.Event) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	events := []*router.Event{event}
	switch b, r := event.Backend, event.Route; event.Event {
	case router.EventTypeBackendUp:
		if m.backends[b.Service] == nil {
			m.backends[b.Service] = make(map[string]*router.Backend)
		}
		m.backends[b.Service][b.JobID] = b
		delete(m.draining, b.JobID)
	case router.EventTypeBackendDown:
		m.draining[b.JobID] = b
		delete(m.backends[b.Service], b.JobID)
		if len(m.backends[b.Service]) == 0 {
			delete(m.backends, b.Service)
		}
	case router.EventTypeBackendDrained:
		if m.backends[b.Service][b.JobID] != nil {
			return // it came back while its last requests ended
		}
		delete(m.draining, b.JobID)
	case router.EventTypeRouteSet:
		if r != nil {
			m.routes[r.ID] = &router.Route{ID: r.ID, Type: r.Type, Service: r.Service, ParentRef: r.ParentRef}
		}
	case router.EventTypeRouteRemove:
		if r == nil {
			break
		}
		delete(m.routes, r.ID)
		if m.hasRoute(r.Service) {
			break
		}
		events = events[:0]
		for _, backend := range m.backends[r.Service] {
			events = append(events, &router.Event{Event: router.EventTypeBackendDown, Backend: backend})
		}
		events = append(events, event)
		delete(m.backends, r.Service)
	}
	for _, sub := range m.watchers {
		sub.add(events...)
	}
}

func (m *WatchManager) count() int {
	if m == nil {
		return 0
	}
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return len(m.watchers)
}

func (m *WatchManager) hasRoute(service string) bool {
	for _, route := range m.routes {
		if route.Service == service {
			return true
		}
	}
	return false
}

type watchSub struct {
	ch   chan *router.Event
	done chan struct{}
	wake chan struct{}

	mtx   sync.Mutex
	queue []*router.Event
}

func (s *watchSub) add(events ...*router.Event) {
	s.mtx.Lock()
	s.queue = append(s.queue, events...)
	s.mtx.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *watchSub) run() {
	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		}
		s.mtx.Lock()
		events := s.queue
		s.queue = nil
		s.mtx.Unlock()
		for _, event := range events {
			select {
			case s.ch <- event:
			case <-s.done:
				return
			}
		}
	}
}
