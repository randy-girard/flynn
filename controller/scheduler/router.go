package main

import (
	"sync"
	"time"

	"github.com/inconshreveable/log15"
	routerc "github.com/randy-girard/flynn/router/client"
	"github.com/randy-girard/flynn/router/types"
)

type RouterBackend struct {
	Backend *router.Backend
	Routers map[string]struct{}
	Drained chan struct{}
}

func NewRouterBackend(backend *router.Backend) *RouterBackend {
	return &RouterBackend{
		Backend: backend,
		Routers: make(map[string]struct{}),
		Drained: make(chan struct{}),
	}
}

// routerConnected begins the routes and backends that a router has at the start of a stream,
// and router.EventTypeCurrent ends them. Only the scheduler makes it.
const routerConnected router.EventType = "connected"

type RouterEvent struct {
	RouterID string
	Type     router.EventType
	Route    *router.Route
	Backend  *router.Backend
}

// The pauses between tries to reach a router's events, and between two lines in the log
// about the same trouble.
var (
	routerRetryMin = 100 * time.Millisecond
	routerRetryMax = 5 * time.Second
	routerRemind   = time.Minute
)

type Router struct {
	ID string

	events   chan *RouterEvent
	client   routerc.Client
	logger   log15.Logger
	stop     chan struct{}
	stopOnce sync.Once

	retryMin, retryMax, remind time.Duration
}

func NewRouter(id, addr string, events chan *RouterEvent, logger log15.Logger) *Router {
	r := &Router{
		ID:     id,
		events: events,
		client: routerc.NewWithAddr(addr),
		logger: logger,
		stop:   make(chan struct{}),

		retryMin: routerRetryMin,
		retryMax: routerRetryMax,
		remind:   routerRemind,
	}
	go r.watchEvents()
	return r
}

func (r *Router) watchEvents() {
	log := r.logger.New("fn", "router.watchEvents", "router.id", r.ID)
	log.Info("connecting router event stream")
	pause, tries, logged := r.retryMin, 0, time.Time{}
	for {
		events := make(chan *router.StreamEvent)
		stream, err := r.client.StreamEvents(&router.StreamEventsOptions{
			Once: true,
			EventTypes: []router.EventType{
				router.EventTypeRouteSet,
				router.EventTypeRouteRemove,
				router.EventTypeBackendUp,
				router.EventTypeBackendDrained,
				router.EventTypeCurrent,
			},
		}, events)
		if err == nil {
			if tries > 0 {
				log.Info("connected router event stream again", "tries", tries)
			}
			began := time.Now()
			more := r.forward(events)
			stream.Close()
			go func() { // it can have one more event in its hand
				for range events {
				}
			}()
			if !more {
				return
			}
			log.Warn("router event stream disconnected", "err", stream.Err())
			if time.Since(began) > r.retryMax { // else it only seems to work
				pause, logged = r.retryMin, time.Time{}
			}
			tries = 0
		} else if tries++; time.Since(logged) >= r.remind {
			log.Error("error connecting router event stream", "err", err, "tries", tries)
			logged = time.Now()
		}
		select {
		case <-r.stop:
			return
		case <-time.After(pause):
		}
		pause = min(2*pause, r.retryMax)
	}
}

// forward sends the events of one connection to the scheduler until it ends. It returns
// false when the router is gone.
func (r *Router) forward(events chan *router.StreamEvent) bool {
	send := func(e *RouterEvent) bool {
		select {
		case r.events <- e:
			return true
		case <-r.stop:
			return false
		}
	}
	if !send(&RouterEvent{RouterID: r.ID, Type: routerConnected}) {
		return false
	}
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return true
			}
			if !send(&RouterEvent{RouterID: r.ID, Type: event.Event, Route: event.Route, Backend: event.Backend}) {
				return false
			}
		case <-r.stop:
			return false
		}
	}
}

func (r *Router) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
}

// routerRoutes knows which routers have a route for a service.
type routerRoutes struct {
	routes  map[string]map[string]string // router ID -> route ID -> service
	routers map[string]map[string]int    // service -> router ID -> its routes
}

func newRouterRoutes() *routerRoutes {
	return &routerRoutes{routes: make(map[string]map[string]string), routers: make(map[string]map[string]int)}
}

// count returns how many routers have a route for service.
func (r *routerRoutes) count(service string) int {
	return len(r.routers[service])
}

func (r *routerRoutes) set(routerID, routeID, service string) {
	if r.routes[routerID][routeID] == service {
		return
	}
	r.remove(routerID, routeID)
	if r.routes[routerID] == nil {
		r.routes[routerID] = make(map[string]string)
	}
	if r.routers[service] == nil {
		r.routers[service] = make(map[string]int)
	}
	r.routes[routerID][routeID] = service
	r.routers[service][routerID]++
}

func (r *routerRoutes) remove(routerID, routeID string) {
	service, ok := r.routes[routerID][routeID]
	if !ok {
		return
	}
	delete(r.routes[routerID], routeID)
	if len(r.routes[routerID]) == 0 {
		delete(r.routes, routerID)
	}
	if r.routers[service][routerID]--; r.routers[service][routerID] == 0 {
		delete(r.routers[service], routerID)
	}
	if len(r.routers[service]) == 0 {
		delete(r.routers, service)
	}
}

// keep removes the routes of a router that are not in ids.
func (r *routerRoutes) keep(routerID string, ids map[string]struct{}) {
	for id := range r.routes[routerID] {
		if _, ok := ids[id]; !ok {
			r.remove(routerID, id)
		}
	}
}

// routerCurrent has what a router named since its stream began.
type routerCurrent struct {
	routes, backends map[string]struct{}
}
