package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	router "github.com/randy-girard/flynn/router/types"
)

// NEW-228: the ID of a route's event was made of the times of its row. Two changes
// of one route with the same time, which the transaction gives, had the same ID, and
// the second change failed.
func TestTwoRouteEventsAtTheSameTime(t *testing.T) {
	db := smallPoolDB(t, "controller_route_event_test")
	routes := NewRouteRepo(db)
	app := lifecycleApp(t, NewAppRepo(db, "example.com", routes), nil)
	route := router.HTTPRoute{Service: app.Name + "-web", Domain: "events.example.com", DrainBackends: true}.ToRoute()
	route.ParentRef = ct.RouteParentRefPrefix + app.ID
	if err := routes.Add(route); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 2; i++ {
		if err := routes.createEvent(tx, route, ct.EventTypeRoute); err != nil {
			t.Fatalf("event %d: %v", i+1, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE object_type = 'route' AND object_id = $1`, route.ID).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d events, want 3: %v", n, err)
	}
}
