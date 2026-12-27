package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/router/types"
)

// routerAPI is the event stream of a router. Each text in streams is one connection, and the
// last one stays open. An empty text is a refusal.
func routerAPI(t *testing.T, streams ...string) (addr string, tries func() int) {
	var mtx sync.Mutex
	n, end := 0, make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mtx.Lock()
		events := streams[min(n, len(streams)-1)]
		n++
		last := n >= len(streams)
		mtx.Unlock()
		if events == "" {
			http.Error(w, "no key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range strings.Split(events, ", ") {
			f := append(strings.Fields(e), "", "")
			ev := &router.StreamEvent{Event: router.EventType(f[0])}
			switch {
			case strings.HasPrefix(f[0], "backend"):
				ev.Backend = &router.Backend{JobID: f[1], Service: f[2]}
			case f[1] != "":
				ev.Route = &router.Route{ID: f[1], Service: f[2], DrainBackends: true}
			}
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		w.(http.Flusher).Flush()
		if last {
			select {
			case <-end:
			case <-req.Context().Done():
			}
		}
	}))
	t.Cleanup(func() { close(end); srv.Close() })
	return srv.Listener.Addr().String(), func() int { mtx.Lock(); defer mtx.Unlock(); return n }
}

func routerScheduler() (*Scheduler, chan *log15.Record) {
	records := make(chan *log15.Record, 1000)
	logger := log15.New()
	logger.SetHandler(log15.ChannelHandler(records))
	return NewScheduler(nil, nil, nil, logger), records
}

func routerService(kind discoverd.EventKind, id, addr string) *discoverd.Event {
	return &discoverd.Event{Kind: kind, Instance: &discoverd.Instance{Addr: addr, Meta: map[string]string{"FLYNN_JOB_ID": id}}}
}

// handleUntil gives the scheduler the events of its routers until done.
func handleUntil(t *testing.T, s *Scheduler, done func() bool) {
	t.Helper()
	for end := time.After(5 * time.Second); !done(); {
		select {
		case e := <-s.routerStreamEvents:
			s.HandleRouterStreamEvent(e)
		case <-end:
			t.Fatalf("routes %v, backends %v", s.routes.routes, s.routerBackends)
		}
	}
}

// EDGE-96
func TestRouterStreamReconnectReplacesRouterRoutes(t *testing.T) {
	addr, tries := routerAPI(t,
		"set r1 web, set r2 api, set r3 web, backend-up j1 web, backend-up j2 api, current, set r4 late",
		"set r1 web, set r5 new, backend-up j1 web, backend-up j3 web, current")
	s, _ := routerScheduler()
	s.HandleRouterServiceEvent(routerService(discoverd.EventKindUp, "router1", addr))
	defer s.routers["router1"].Close()
	handleUntil(t, s, func() bool { return s.routes.count("late") == 1 })
	if s.routes.count("web") != 1 || s.routes.count("api") != 1 || len(s.routerBackends) != 2 {
		t.Fatalf("routes %v, backends %v", s.routes.routes, s.routerBackends)
	}
	drained := s.routerBackends["j2"].Drained
	// another router leads to api too
	s.routers["router2"] = &Router{stop: make(chan struct{})}
	s.HandleRouterStreamEvent(&RouterEvent{RouterID: "router2", Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r2", Service: "api", DrainBackends: true}})
	handleUntil(t, s, func() bool { return tries() == 2 && s.routes.count("new") == 1 && len(s.routersCurrent) == 0 })
	if got := fmt.Sprint(s.routes.routes); got != "map[router1:map[r1:web r5:new] router2:map[r2:api]]" {
		t.Errorf("routes %s", got)
	}
	if s.routes.count("late") != 0 || s.routes.count("api") != 1 {
		t.Errorf("routers %v", s.routes.routers)
	}
	select {
	case <-drained:
	default:
		t.Error("a job waits for the router to drain j2, which it does not have")
	}
	if len(s.routerBackends) != 2 || s.routerBackends["j1"] == nil || s.routerBackends["j3"] == nil {
		t.Errorf("backends %v", s.routerBackends)
	}
}

// A router from before the marker says only what changes.
func TestAnOldRouterKeepsItsRoutes(t *testing.T) {
	addr, _ := routerAPI(t, "set r1 web, backend-up j1 web", "backend-up j1 web, set r2 api")
	s, _ := routerScheduler()
	s.HandleRouterServiceEvent(routerService(discoverd.EventKindUp, "router1", addr))
	defer s.routers["router1"].Close()
	handleUntil(t, s, func() bool { return s.routes.count("api") == 1 })
	if s.routes.count("web") != 1 || len(s.routerBackends) != 1 {
		t.Errorf("routes %v, backends %v", s.routes.routes, s.routerBackends)
	}
}

// Each new job of a service waited 10 s for the routers that an update had replaced.
func TestNoJobWaitsForARouterThatIsGone(t *testing.T) {
	s, _ := routerScheduler()
	set := func(id string, e *RouterEvent) {
		e.RouterID = id
		s.HandleRouterStreamEvent(e)
	}
	for _, id := range []string{"old", "new"} {
		s.routers[id] = &Router{stop: make(chan struct{})}
		set(id, &RouterEvent{Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r1", Service: "web", DrainBackends: true}})
		set(id, &RouterEvent{Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r2", Service: "web", DrainBackends: true}})
	}
	set("new", &RouterEvent{Type: router.EventTypeRouteRemove, Route: &router.Route{ID: "r2", Service: "web"}})
	if n := s.routes.count("web"); n != 2 {
		t.Errorf("%d routers after one of two routes went", n)
	}
	job := &Job{ID: "5e1ab1e5-0000-4000-8000-000000000001", JobID: "host-5e1ab1e5-0000-4000-8000-000000000001", State: JobStateStarting, Formation: &Formation{}}
	s.jobs[job.ID] = job
	set("new", &RouterEvent{Type: router.EventTypeBackendUp, Backend: &router.Backend{JobID: job.JobID, Service: "web"}})
	if job.State != JobStateStarting {
		t.Fatalf("%s while a router has not seen it", job.State)
	}
	s.HandleRouterServiceEvent(routerService(discoverd.EventKindDown, "old", ""))
	if job.State != JobStateRunning {
		t.Errorf("%s: it waits for a router that is gone", job.State)
	}
	set("old", &RouterEvent{Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r1", Service: "web"}})
	if n := s.routes.count("web"); n != 1 {
		t.Errorf("%d routers", n)
	}
}

// A router does not follow the backends of a route without drain_backends, so it never says
// that one is up. The controller and auth of the platform have such routes.
func TestNoJobWaitsForARouteWithoutDrain(t *testing.T) {
	s, _ := routerScheduler()
	s.routers["router1"] = &Router{stop: make(chan struct{})}
	job := &Job{ID: "5e1ab1e5-0000-4000-8000-000000000001", Type: "web"}
	job.JobID = "host-" + job.ID
	job.Formation = &Formation{ExpandedFormation: &ct.ExpandedFormation{Release: &ct.Release{Processes: map[string]ct.ProcessType{"web": {Service: "web"}}}}}
	s.jobs[job.ID] = job
	for _, tc := range []struct {
		drain bool
		want  JobState
	}{{false, JobStateRunning}, {true, JobStateStarting}, {false, JobStateRunning}} {
		job.State = JobStateStarting
		s.HandleRouterStreamEvent(&RouterEvent{RouterID: "router1", Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r1", Service: "web", DrainBackends: tc.drain}})
		s.HandleServiceEvent(&discoverd.Event{Kind: discoverd.EventKindUp, Service: "web", Instance: &discoverd.Instance{Meta: map[string]string{"FLYNN_JOB_ID": job.JobID}}})
		if job.State != tc.want {
			t.Errorf("drain_backends %v: the job is %s, want %s", tc.drain, job.State, tc.want)
		}
	}
	for _, service := range []string{"web", "api"} {
		s.HandleRouterStreamEvent(&RouterEvent{RouterID: "router1", Type: router.EventTypeRouteSet, Route: &router.Route{ID: "r1", Service: service, DrainBackends: true}})
	}
	if s.routes.count("web") != 0 || s.routes.count("api") != 1 {
		t.Errorf("after the route moved from web to api: %v", s.routes.routers)
	}
}

// EDGE-95
func TestRouterWatchBacksOffOnRefusal(t *testing.T) {
	defer func(a, b, c time.Duration) { routerRetryMin, routerRetryMax, routerRemind = a, b, c }(routerRetryMin, routerRetryMax, routerRemind)
	routerRetryMin, routerRetryMax, routerRemind = 5*time.Millisecond, 80*time.Millisecond, 400*time.Millisecond
	addr, tries := routerAPI(t, "")
	s, records := routerScheduler()
	s.HandleRouterServiceEvent(routerService(discoverd.EventKindUp, "router1", addr))
	time.Sleep(time.Second)
	s.routers["router1"].Close()
	n := tries()
	if n < 5 || n > 17 { // 5 to get to 80 ms, then 11 at most
		t.Errorf("%d tries in a second", n)
	}
	errs := 0
	for len(records) > 0 {
		if r := <-records; r.Lvl == log15.LvlError {
			errs++
		}
	}
	if errs < 2 || errs > 3 {
		t.Errorf("%d errors in the log", errs)
	}
	time.Sleep(200 * time.Millisecond)
	if more := tries() - n; more > 1 {
		t.Errorf("%d tries after the router was removed", more)
	}
}
