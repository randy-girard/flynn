package pluginkit

import (
	"errors"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// users is a controller with the apps that can use the instance db-cove-11111.
type users struct {
	apps []*ct.App
	env  map[string]map[string]string
	err  error
}

func (c *users) AppList() ([]*ct.App, error) { return c.apps, c.err }
func (c *users) ResourceListAll() ([]*ct.Resource, error) {
	return nil, errors.New("the destroy has the list")
}
func (c *users) GetAppRelease(id string) (*ct.Release, error) {
	if env, ok := c.env[id]; ok {
		return &ct.Release{ID: "rel-" + id, Env: env}, nil
	}
	return nil, ct.ErrNotFound
}

func (c *users) add(id, owner string, meta, env map[string]string) {
	c.apps = append(c.apps, &ct.App{ID: id, Name: id + "-app", OwnerAccount: owner, Meta: meta})
	c.env[id] = env
}

// The controller takes the deletion of an instance that an app names, and refuses it
// later (DATA-89).
func TestUsedElsewhere(t *testing.T) {
	const db = "db-cove-11111"
	keys := AddOns{AppKey: "FLYNN_DB", IDKey: "FLYNN_RESOURCE_ID"}
	names := map[string]string{"FLYNN_DB": db}
	copied := map[string]string{"MY_URL": "db://u:p@leader." + db + ".discoverd:1/x"}
	system := map[string]string{"flynn-system-app": "true"}
	res := func(id string, apps ...string) *ct.Resource {
		return &ct.Resource{ID: id, ExternalID: "/clusters/ext-" + id, Env: names, Apps: apps}
	}
	moved := func(id string, apps ...string) *ct.Resource {
		r := res(id, apps...)
		r.Env = map[string]string{"FLYNN_DB": "db-pond-22222"}
		return r
	}
	for name, c := range map[string]struct {
		id   string
		list []*ct.Resource
		prep func(*users)
		says string // "" when the instance can go
	}{
		"only its app":                           {id: "/clusters/ext-r1", list: []*ct.Resource{res("r1", "shop")}},
		"an app that is not attached":            {id: "/clusters/ext-r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("copycat", "", nil, copied) }, says: "copycat-app"},
		"the same in the first branch":           {id: "r1", list: []*ct.Resource{res("r1")}, prep: func(c *users) { c.add("copycat", "", nil, names) }, says: "copycat-app"},
		"an app of a tenant that names it":       {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("evil", "user:x", nil, copied) }},
		"a follower or another platform app":     {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("follower", "", system, names) }},
		"an app that is being deleted":           {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("going", "", map[string]string{ct.AppMetaDeleting: "now"}, names) }},
		"its deletion failed once":               {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("going", "", map[string]string{ct.AppMetaDeletionError: "x"}, names) }},
		"an app of another add-on":               {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "blog")}, prep: func(c *users) { c.add("blog", "user:x", nil, names) }, says: "blog-app"},
		"its app has another add-on of it":       {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "shop")}, says: "shop-app"},
		"the other add-on is destroyed already":  {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "shop")}, prep: func(c *users) { c.apps[0].Meta = map[string]string{"flynn-system-app": "true", MetaDestroyed: "r2"} }},
		"by the name of the instance":            {id: db, list: []*ct.Resource{res("r1", "shop"), nil}},
		"by the name, with two add-ons":          {id: db, list: []*ct.Resource{res("r1", "shop"), res("r2", "blog")}, says: "shop-app"},
		"a failover moved its add-on":            {id: "r1", list: []*ct.Resource{moved("r1", "shop")}, prep: func(c *users) { c.apps[1].OwnerAccount = "" }},
		"and an add-on of it stays with its app": {id: "r1", list: []*ct.Resource{moved("r1", "shop"), res("r2", "shop")}, prep: func(c *users) { c.apps[1].OwnerAccount = "" }, says: "shop-app"},
		"the add-on is gone already":             {id: "r9", prep: func(c *users) { c.env["shop"] = nil }},
		"the instance is gone already":           {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.apps[0].Name = "db-other"; c.add("copycat", "", nil, names) }},
		"the apps cannot be listed":              {id: "r1", prep: func(c *users) { c.err = errors.New("no database") }, says: "no database"},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("db", "", system, names)
		ctl.apps[0].Name = db
		ctl.add("shop", "user:o", nil, names)
		if c.prep != nil {
			c.prep(ctl)
		}
		err := keys.Destroy(c.list, c.id).UsedElsewhere(ctl, db)
		if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
		}
		if used := (*InUseError)(nil); errors.As(err, &used) != (err != nil && ctl.err == nil) {
			t.Errorf("%s: the kind of %v", name, err)
		}
		// The controller tries another ID of the add-on after such an answer.
		if err != nil && (strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "404")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// queue is byRef with the controller client's plain DELETE.
type queue struct {
	byRef
	path string
	err  error
}

func (c *queue) Delete(path string, _ interface{}) error { c.path = path; return c.err }

// A destroy does not wait for the end of the deletion: its caller gives up before.
func TestRequestOfADeletion(t *testing.T) {
	isolated := func(n string) bool { return strings.HasPrefix(n, "db-") }
	system := map[string]string{"flynn-system-app": "true"}
	apps := someApps{"db-cove-11111": {ID: "own", Name: "db-cove-11111", Meta: system}, "db-evil-33333": {ID: "evil", Name: "db-evil-33333"}}
	own := AppToDelete{Name: "db-cove-11111", ID: "own"}
	c := &queue{byRef: byRef{someApps: apps}}
	if err := own.Request(c, isolated); err != nil || c.path != "/apps/own" || len(c.deleted) != 0 {
		t.Errorf("%v, asked for %q, waited for %v", err, c.path, c.deleted)
	}
	c.path, c.err = "", ct.ErrNotFound
	if err := own.Request(c, isolated); err != nil {
		t.Errorf("an app that is gone: %v", err)
	}
	if err := (AppToDelete{Name: "db-gone-11111"}).Request(c, isolated); err != nil || c.path != "/apps/own" {
		t.Errorf("an app that was gone before: %v, asked for %q", err, c.path)
	}
	c.path, c.err = "", errors.New("the app is locked")
	if err := own.Request(c, isolated); err == nil || !strings.Contains(err.Error(), "the app is locked") || !strings.Contains(err.Error(), own.Name) {
		t.Errorf("refused: %v", err)
	}
	c.path = ""
	if err := (AppToDelete{Name: "db-evil-33333"}).Request(c, isolated); !errors.Is(err, ErrNoInstance) || c.path != "" {
		t.Errorf("a tenant's app: %v, asked for %q", err, c.path)
	}
	plain := &byRef{someApps: apps}
	if err := own.Request(plain, isolated); err != nil || len(plain.deleted) != 1 {
		t.Errorf("a client without the plain DELETE: %v, deleted %v", err, plain.deleted)
	}
}
