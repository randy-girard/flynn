package main

import (
	"sync"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

type emptyDiscoverd struct{}

func (emptyDiscoverd) Service(string) discoverd.Service                  { return noInstances{} }
func (emptyDiscoverd) AddService(string, *discoverd.ServiceConfig) error { return nil }

// The service of a route without drain_backends told nobody about its backends, also after
// the route got it: the scheduler waited 10 seconds for each new job until the router
// started again (EDGE-95).
func TestAServiceFollowsItsBackendsOnceARouteDrains(t *testing.T) {
	var mtx sync.RWMutex
	closed, services, wm := false, map[string]*service{}, NewWatchManager()
	bind := func(drain bool) *service {
		svc, err := bindListenerService(&mtx, &closed, services, wm, emptyDiscoverd{}, "web", drain)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	svc := bind(false)
	defer func() { mtx.Lock(); svc.Close(); mtx.Unlock() }()
	if svc.stream != nil {
		t.Error("the service follows its backends without drain_backends")
	}
	svc.TrackRequestStart("10.0.0.1:80")
	if bind(true) != svc {
		t.Fatal("the service was made again")
	}
	if svc.stream == nil {
		t.Fatal("the service does not follow its backends")
	}
	follows := svc.stream
	if bind(true); svc.stream != follows {
		t.Error("the service follows its backends twice")
	}
	if bind(false); svc.stream != follows {
		t.Error("the service forgot its backends")
	}
	// The request began before the route had drain_backends.
	if n := svc.reqs["10.0.0.1:80"]; n != 1 {
		t.Errorf("%d requests at the backend, want 1", n)
	}
	svc.TrackRequestDone("10.0.0.1:80")
	if n := svc.reqs["10.0.0.1:80"]; n != 0 {
		t.Errorf("%d requests at the backend, want 0", n)
	}
}
