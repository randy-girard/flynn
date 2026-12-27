package pluginkit

import (
	"errors"
	"slices"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestIsInstance(t *testing.T) {
	isolated := func(name string) bool { return strings.HasPrefix(name, "redis-") }
	system := map[string]string{"flynn-system-app": "true"}
	for name, c := range map[string]struct {
		app  *ct.App
		want bool
	}{
		"an instance":           {&ct.App{Name: "redis-cove-11111", Meta: system}, true},
		"an app of a tenant":    {&ct.App{Name: "redis-evil-33333"}, false},
		"one that says no":      {&ct.App{Name: "redis-evil-33333", Meta: map[string]string{"flynn-system-app": "false"}}, false},
		"some other system app": {&ct.App{Name: "router", Meta: system}, false},
		"no app":                {nil, false},
	} {
		if got := IsInstance(c.app, isolated); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestWithOldNames(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	own := WithOldNames("db", func(n string) bool { return n == "db-cove-11111" })
	for name, want := range map[string]bool{
		"db-cove-11111": true, "db-" + id: true, "db-cove-22222": false, "db-x-" + id: false, "xx-" + id: false, "db-" + strings.Repeat("a", 36): false, "db-" + id + "-retired1": false, "": false,
	} {
		if own(name) != want {
			t.Errorf("%q: %v", name, own(name))
		}
	}
}

type oneApp struct {
	app *ct.App
	err error
}

func (c oneApp) GetApp(string) (*ct.App, error) { return c.app, c.err }

func TestInstanceApp(t *testing.T) {
	isolated := func(n string) bool { return n == "db-cove-11111" }
	own := &ct.App{Name: "db-cove-11111", Meta: map[string]string{"flynn-system-app": "true"}}
	if app, err := InstanceApp(oneApp{app: own}, "db-cove-11111", isolated); err != nil || app != own {
		t.Errorf("the instance: %v, %v", app, err)
	}
	evil := &ct.App{Name: "db-cove-11111", Meta: map[string]string{"owner": "a tenant"}}
	if app, err := InstanceApp(oneApp{app: evil}, "db-cove-11111", isolated); app != nil || !errors.Is(err, ErrNoInstance) || !strings.Contains(err.Error(), "db-cove-11111") {
		t.Errorf("a tenant's app: %v, %v", app, err)
	}
	for _, c := range []oneApp{{err: ct.ErrNotFound}, {err: errors.New("no")}, {}} {
		app, err := InstanceApp(c, "db-cove-11111", isolated)
		if app != nil || err == nil || errors.Is(err, ErrNoInstance) || c.err != nil && err != c.err {
			t.Errorf("%v: %v, %v", c.err, app, err)
		}
	}
}

type someApps map[string]*ct.App

func (c someApps) GetApp(name string) (*ct.App, error) {
	if name == "db-unread-11111" {
		return nil, errors.New("no")
	}
	if app := c[name]; app != nil {
		return app, nil
	}
	return nil, ct.ErrNotFound
}

func TestAppsToDelete(t *testing.T) {
	isolated := func(n string) bool { return strings.HasPrefix(n, "db-") && !strings.Contains(n, "-retired") }
	c := someApps{}
	for name, meta := range map[string]map[string]string{
		"db-cove-11111":          {"flynn-system-app": "true"},
		"db-cove-11111-retired1": {"flynn-system-app": "true"},
		"db-fake-11111-retired1": {"owner": "a tenant"},
		"db-evil-33333":          {"owner": "a tenant"},
		"shop":                   {},
		"router":                 {"flynn-system-app": "true"},
	} {
		c[name] = &ct.App{Name: name, Meta: meta}
	}
	names := []string{"shop", "gone", "router", "db-fake-11111-retired1", "db-cove-11111-retired1", "db-gone-11111", "db-unread-11111", "db-cove-11111"}
	got, err := AppsToDelete(c, names, isolated)
	if want := names[4:]; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
	if got, err = AppsToDelete(c, []string{"db-cove-11111", "db-evil-33333"}, isolated); got != nil || !errors.Is(err, ErrNoInstance) || !strings.Contains(err.Error(), "db-evil-33333") {
		t.Errorf("a tenant's app: %v, %v", got, err)
	}
}

// byRef is someApps by ID too. It records what is deleted.
type byRef struct {
	someApps
	deleted []string
}

func (c *byRef) GetApp(ref string) (*ct.App, error) {
	for _, app := range c.someApps {
		if app.ID == ref {
			return app, nil
		}
	}
	return c.someApps.GetApp(ref)
}

func (c *byRef) DeleteApp(ref string) (*ct.AppDeletion, error) {
	c.deleted = append(c.deleted, ref)
	return nil, nil
}

// The name of an app that is to be deleted can be a tenant's by then.
func TestAppToDelete(t *testing.T) {
	isolated := func(n string) bool { return strings.HasPrefix(n, "db-") && !strings.Contains(n, "-retired") }
	system, tenant := map[string]string{"flynn-system-app": "true"}, map[string]string{"owner": "a tenant"}
	c := &byRef{someApps: someApps{}}
	add := func(name, id string, meta map[string]string) {
		c.someApps[name] = &ct.App{ID: id, Name: name, Meta: meta}
	}
	add("db-cove-11111", "own", system)
	add("db-cove-11111-retired1", "aside", system)
	names := []string{"shop", "db-cove-11111-retired1", "db-late-11111", "db-unread-11111", "db-cove-11111"}
	refs, err := InstancesToDelete(c, names, isolated)
	want := []AppToDelete{{names[1], "aside"}, {names[2], ""}, {names[3], ""}, {names[4], "own"}}
	if err != nil || !slices.Equal(refs, want) {
		t.Fatalf("got %v, %v, want %v", refs, err, want)
	}

	add("db-late-11111", "evil", tenant)
	late, unread, own := refs[1], refs[2], refs[3]
	for _, try := range []func(AppToDelete) error{
		func(a AppToDelete) error { return a.Delete(c, isolated) },
		func(a AppToDelete) error { _, err := a.Read(c, isolated); return err },
	} {
		if err := try(late); !errors.Is(err, ErrNoInstance) || !strings.Contains(err.Error(), late.Name) {
			t.Errorf("a tenant's app: %v", err)
		}
		if err := try(unread); err == nil || errors.Is(err, ErrNoInstance) {
			t.Errorf("an app that cannot be read: %v", err)
		}
		if err := try(AppToDelete{Name: "db-gone-11111"}); !errors.Is(err, ct.ErrNotFound) {
			t.Errorf("an app that is gone: %v", err)
		}
	}
	add("db-cove-11111", "evil", tenant)
	c.someApps["elsewhere"] = &ct.App{ID: "own", Name: "elsewhere"} // Renamed meanwhile.
	add("db-late-11111", "late", system)
	add("db-late-11111-retired1-22", "late-aside", system)
	for _, a := range []AppToDelete{own, late, {Name: "db-late-11111-retired1-22"}} {
		if err := a.Delete(c, isolated); err != nil {
			t.Errorf("%v: %v", a, err)
		}
	}
	if app, err := own.Read(c, isolated); err != nil || app.Name != "elsewhere" {
		t.Errorf("read by ID: %v, %v", app, err)
	}
	if want := []string{"own", "late", "late-aside"}; !slices.Equal(c.deleted, want) {
		t.Errorf("deleted %v, want %v", c.deleted, want)
	}
	if _, err := (AppToDelete{Name: "db", ID: "x"}).Read(oneApp{}, isolated); err == nil {
		t.Error("no app and no error")
	}
}
