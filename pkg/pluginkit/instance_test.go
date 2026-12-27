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
