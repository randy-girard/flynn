package main

import (
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/pprof"
	"github.com/randy-girard/flynn/pkg/sse"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/router/proxy"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/context"
)

type API struct {
	router *Router
}

// apiHandler serves the router API. /events (every route and backend),
// /metrics and /debug need the cluster key; the health check is public.
func apiHandler(rtr *Router, keys []string) http.Handler {
	api := &API{router: rtr}
	r := httprouter.New()

	r.HandlerFunc("GET", status.Path, status.HealthyHandler.ServeHTTP)

	r.GET("/events", httphelper.WrapHandler(api.StreamEvents))
	r.GET("/metrics", httphelper.WrapHandler(api.GetMetrics))
	r.GET("/state", httphelper.WrapHandler(api.GetState))

	r.HandlerFunc("GET", "/debug/*path", pprof.Handler.ServeHTTP)

	return httphelper.ContextInjector("router", httphelper.NewRequestLogger(appliancehttp.RequireKeys(keys, r)))
}

func (api *API) StreamEvents(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	log, _ := ctxhelper.LoggerFromContext(ctx)

	httpListener := api.router.ListenerFor("http")
	tcpListener := api.router.ListenerFor("tcp")

	httpEvents := make(chan *router.Event, 32)
	tcpEvents := make(chan *router.Event, 32)
	sseEvents := make(chan *router.StreamEvent)
	httpListener.Watch(httpEvents, true)
	tcpListener.Watch(tcpEvents, true)
	defer httpListener.Unwatch(httpEvents)
	defer tcpListener.Unwatch(tcpEvents)

	reqTypes := strings.Split(req.URL.Query().Get("types"), ",")
	eventTypes := make(map[router.EventType]struct{}, len(reqTypes))
	for _, typ := range reqTypes {
		eventTypes[router.EventType(typ)] = struct{}{}
	}

	done := make(chan struct{})
	defer close(done)
	var current atomic.Int32
	sendEvents := func(events chan *router.Event) {
		for {
			select {
			case e := <-events:
				if _, ok := eventTypes[e.Event]; !ok {
					continue
				}
				if e.Event == router.EventTypeCurrent && current.Add(1) != 2 {
					continue // the other listener is not at its end yet
				}
				select {
				case sseEvents <- &router.StreamEvent{
					Event:   e.Event,
					Route:   e.Route,
					Backend: e.Backend,
					Error:   e.Error,
				}:
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}
	go sendEvents(httpEvents)
	go sendEvents(tcpEvents)
	sse.ServeStream(w, sseEvents, log)
}

func (api *API) GetMetrics(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	if req.URL.Query().Get("samples") == "1" {
		httphelper.JSON(w, 200, proxy.SnapshotWithSamples())
		return
	}
	httphelper.JSON(w, 200, proxy.Snapshot())
}

func (api *API) GetState(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	state := router.State{Goroutines: runtime.NumGoroutine()}
	if l, ok := api.router.HTTP.(*HTTPListener); ok {
		state.HTTP = l.state()
	}
	if l, ok := api.router.TCP.(*TCPListener); ok {
		state.TCP = l.state()
	}
	httphelper.JSON(w, 200, state)
}

func (s *HTTPListener) state() router.ListenerState {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return router.ListenerState{
		Services:           len(s.services),
		Routes:             len(s.routes),
		Watchers:           s.wm.count(),
		Domains:            len(s.domains),
		AppCounters:        s.caps.count(),
		BackendConnections: proxy.BackendConnections(),
	}
}

func (l *TCPListener) state() router.ListenerState {
	l.mtx.RLock()
	defer l.mtx.RUnlock()
	return router.ListenerState{Services: len(l.services), Routes: len(l.routes), Watchers: l.wm.count()}
}
