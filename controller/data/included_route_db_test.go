package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	router "github.com/randy-girard/flynn/router/types"
)

// EDGE-59: "flynn-host domain:apps" stores a domain for new apps. The apps that are
// there keep their address, and that one stays the included route.
func TestCreateAppUsesAppDomainOverride(t *testing.T) {
	db := smallPoolDB(t, "controllertest_app_domain")
	routes := NewRouteRepo(db)
	apps, tenancy := NewAppRepo(db, "cluster.example", routes), NewTenancyRepo(db)
	create := func(name string) *ct.App {
		app := &ct.App{Name: name}
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
		return app
	}
	// list is what GET /apps/:id/routes does. It returns the included one.
	list := func(app *ct.App, want string, n int) {
		t.Helper()
		rows, err := routes.List(ct.RouteParentRefPrefix + app.ID)
		if err == nil {
			rows, err = apps.EnsureIncludedRoute(app, rows)
		}
		if err != nil || len(rows) != n {
			t.Fatalf("%s: %d routes, want %d, %v", app.Name, len(rows), n, err)
		}
		included := ""
		for _, r := range rows {
			one, err := apps.IsIncludedRoute(app, r)
			if err != nil || one != r.Included {
				t.Errorf("%s: %s is included: %v alone, %v in the list, %v", app.Name, r.Domain, one, r.Included, err)
			}
			if r.Included {
				included += r.Domain
			}
		}
		if included != want {
			t.Errorf("%s: included %q, want %q", app.Name, included, want)
		}
	}
	old := create("old")
	if err := tenancy.SetAppDomain("apps.example"); err != nil {
		t.Fatal(err)
	}
	shop := create("shop")
	list(shop, "shop.apps.example", 1)
	list(old, "old.cluster.example", 1)
	// The address of the cluster is then a route like each other.
	extra := (&router.HTTPRoute{ParentRef: ct.RouteParentRefPrefix + shop.ID, Domain: "shop.cluster.example", Service: "shop-web", DrainBackends: true}).ToRoute()
	if err := routes.AddOwned(extra, shop); err != nil {
		t.Fatal(err)
	}
	list(shop, "shop.apps.example", 2)

	if err := tenancy.SetAppDomain(""); err != nil {
		t.Fatal(err)
	}
	list(old, "old.cluster.example", 1)
	list(shop, "shop.cluster.example", 2)
	list(create("late"), "late.cluster.example", 1)

	// Without DEFAULT_ROUTE_DOMAIN too.
	if err := tenancy.SetAppDomain("apps.example"); err != nil {
		t.Fatal(err)
	}
	apps = NewAppRepo(db, "", routes)
	list(create("bare"), "bare.apps.example", 1)
}
