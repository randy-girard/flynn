package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	router "github.com/randy-girard/flynn/router/types"
)

// CORE-112: the certificate of one route does not decrypt. The router keeps that route as it was,
// never serves it without its certificate, and gets the routes of the other apps.
func TestARouteThatCannotBeReadStaysAsItWas(t *testing.T) {
	for _, routeType := range []string{"http", "tcp"} {
		route := func(id, unreadable string) *router.Route {
			return &router.Route{ID: id, Type: routeType, Domain: id + ".example.com", Path: "/", Unreadable: unreadable}
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/events":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case r.Header.Get(ct.UnreadableHeader) != "true":
				http.Error(w, "one route cannot be read", http.StatusInternalServerError)
			default:
				const reason = "cannot decrypt certificates.key"
				json.NewEncoder(w).Encode([]*router.Route{route("known", reason), route("new", reason), route("good", "")})
			}
		}))
		defer srv.Close()
		client, err := controller.NewClient(srv.URL, "test-key")
		if err != nil {
			t.Fatal(err)
		}
		h := newTreeHandler("known", "deleted")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start, done := make(chan struct{}), make(chan error, 1)
		go func() { done <- NewSyncer(newControllerStore(client), routeType).Sync(ctx, h, start) }()
		select {
		case <-start:
		case err := <-done:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("no sync")
		}
		cancel()
		<-done
		if !slices.Equal(h.sets, []string{"good"}) || !slices.Equal(h.removes, []string{"deleted"}) {
			t.Errorf("%s: set %v and removed %v, want good and deleted", routeType, h.sets, h.removes)
		}
	}
}
