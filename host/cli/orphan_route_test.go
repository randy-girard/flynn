package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	router "github.com/randy-girard/flynn/router/types"
)

type fakeOrphanAPI struct {
	routes  []*router.Route
	err     error
	path    string
	deleted []string
}

func (f *fakeOrphanAPI) Get(path string, out interface{}) error {
	f.path = path
	if f.err == nil {
		*(out.(*[]*router.Route)) = f.routes
	}
	return f.err
}

func (f *fakeOrphanAPI) Delete(path string, _ interface{}) error {
	f.deleted = append(f.deleted, path)
	return f.err
}

func TestOrphanRouteCommands(t *testing.T) {
	for verb, args := range map[string][]string{"orphans": nil, "remove": {"http/r1"}} {
		if commands["route:"+verb] == nil {
			t.Fatalf("missing route:%s", verb)
		}
		name, got, _ := ResolveCommand("route", append([]string{verb}, args...))
		if name != "route:"+verb || len(got) != len(args) {
			t.Fatalf("route %s got %q %q", verb, name, got)
		}
		parseHostCLI(t, "route:"+verb, append([]string{"route:" + verb}, args...))
	}
}

// CORE-27-F1: no app has these routes, so no other command shows or removes them.
func TestOrphanRoutesAreListed(t *testing.T) {
	api := &fakeOrphanAPI{routes: []*router.Route{
		{ID: "r1", Type: "http", Domain: "old.example.com", Path: "/admin/", Service: "shop-web"},
		{ID: "r2", Type: "tcp", Port: 5432, Service: "gone-db", ParentRef: "controller/apps/a1"},
	}}
	var out bytes.Buffer
	if err := listOrphanRoutes(&out, api); err != nil {
		t.Fatal(err)
	}
	if api.path != "/cluster/orphan-routes" {
		t.Fatalf("path %q", api.path)
	}
	lines := strings.Split(out.String(), "\n")
	for i, want := range [][]string{
		{"ID", "ROUTE", "SERVICE", "APP"},
		{"http/r1", "old.example.com/admin/", "shop-web", "none"},
		{"tcp/r2", "tcp:5432", "gone-db", "a1 (deleted)"},
		{"flynn-host route:remove"},
	} {
		line := strings.Join(lines[i:], "\n")
		if i < 3 {
			line = lines[i]
		}
		for _, w := range want {
			if !strings.Contains(line, w) {
				t.Errorf("missing %q in line %d of:\n%s", w, i, out.String())
			}
		}
	}

	out.Reset()
	if err := listOrphanRoutes(&out, &fakeOrphanAPI{}); err != nil || !strings.Contains(out.String(), "Every route belongs to an app.") {
		t.Fatalf("%v: %s", err, out.String())
	}
	if err := listOrphanRoutes(&out, &fakeOrphanAPI{err: errors.New("down")}); err == nil || !strings.Contains(err.Error(), "down") {
		t.Fatalf("got %v", err)
	}
}

func TestOrphanRouteIsRemoved(t *testing.T) {
	api := &fakeOrphanAPI{}
	var out bytes.Buffer
	if err := removeOrphanRoute(&out, api, "http/r1"); err != nil {
		t.Fatal(err)
	}
	if len(api.deleted) != 1 || api.deleted[0] != "/routes/http/r1" || out.String() != "Route http/r1 removed.\n" {
		t.Fatalf("%q %q", api.deleted, out.String())
	}
	for _, id := range []string{"r1", "http/", "udp/r1", "http/../apps", "http/r1/x", ""} {
		if err := removeOrphanRoute(&out, api, id); err == nil || !strings.Contains(err.Error(), "route:orphans") {
			t.Errorf("%q: got %v", id, err)
		}
	}
	if len(api.deleted) != 1 {
		t.Fatalf("a wrong id was sent: %q", api.deleted)
	}
	api.err = errors.New("the app shop has this route")
	if err := removeOrphanRoute(&out, api, "tcp/r2"); err != api.err {
		t.Fatalf("got %v", err)
	}
}
