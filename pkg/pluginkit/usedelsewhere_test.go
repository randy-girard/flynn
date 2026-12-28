package pluginkit

import (
	"errors"
	"maps"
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
		r.Env = map[string]string{"FLYNN_DB": "db-pond-22222", "DB_URL": copied["MY_URL"]}
		return r
	}
	for name, c := range map[string]struct {
		id   string
		list []*ct.Resource
		prep func(*users)
		says string // "" when the instance can go
	}{
		"only its app":                          {id: "/clusters/ext-r1", list: []*ct.Resource{res("r1", "shop")}},
		"an app that is not attached":           {id: "/clusters/ext-r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("copycat", "", nil, copied) }, says: "app of another account"},
		"the same in the first branch":          {id: "r1", list: []*ct.Resource{res("r1")}, prep: func(c *users) { c.add("copycat", "", nil, names) }, says: "copycat-app"},
		"an app of a tenant that names it":      {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("evil", "user:x", nil, copied) }},
		"a follower or another platform app":    {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("follower", "", system, names) }},
		"an app that is being deleted":          {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("going", "", map[string]string{ct.AppMetaDeleting: "now"}, names) }},
		"its deletion failed once":              {id: "r1", list: []*ct.Resource{res("r1", "shop")}, prep: func(c *users) { c.add("going", "", map[string]string{ct.AppMetaDeletionError: "x"}, names) }},
		"an app of another add-on":              {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "blog")}, prep: func(c *users) { c.add("blog", "user:x", nil, names) }, says: "app of another account"},
		"its app has another add-on of it":      {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "shop")}, says: "shop-app"},
		"the other add-on is destroyed already": {id: "r1", list: []*ct.Resource{res("r1", "shop"), res("r2", "shop")}, prep: func(c *users) { c.apps[0].Meta = map[string]string{"flynn-system-app": "true", MetaDestroyed: "r2"} }},
		"by the name of the instance":           {id: db, list: []*ct.Resource{res("r1", "shop"), nil}},
		"by the name, with two add-ons":         {id: db, list: []*ct.Resource{res("r1", "shop"), res("r2", "blog")}, says: "shop-app"},
		"a failover moved its add-on": {id: "r1", list: []*ct.Resource{moved("r1", "shop")}, prep: func(c *users) {
			c.apps[1].OwnerAccount = ""
			c.env["shop"] = map[string]string{"DB_URL": copied["MY_URL"]}
		}},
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

// The clients take the variables of the destroyed add-on from its app, and no others. One
// that the user made stays, so the controller refuses the deletion (DATA-89).
func TestUsedElsewhereByAVariableOfItsOwn(t *testing.T) {
	const db = "redis-cove-11111"
	keys := AddOns{AppKey: "FLYNN_REDIS", IDKey: "FLYNN_RESOURCE_ID"}
	url := "redis://:pw@leader." + db + ".discoverd:6379"
	row := map[string]string{"FLYNN_REDIS": db, "REDIS_URL": url, "REDIS_HOST": "leader." + db + ".discoverd", "REDIS_PASSWORD": "pw"}
	for name, c := range map[string]struct {
		env   map[string]string // what the user added
		owner string            // of the app
		meta  map[string]string // of the app
		list  []*ct.Resource    // the other add-ons
		says  []string          // nil when the instance can go
		not   string
	}{
		"only what the add-on gave":     {},
		"a URL that the clients take":   {env: map[string]string{"CACHE_URL": url}},
		"a host":                        {env: map[string]string{"DB_HOST": "leader." + db + ".discoverd"}, says: []string{"shop-app", "DB_HOST", "of its own", "flynn -a shop-app env:unset DB_HOST"}, not: "other add-on"},
		"a DSN and a JDBC URL":          {env: map[string]string{"MY_DSN": url + "/1", "SPRING_DATASOURCE": "jdbc:redis://leader." + db + ".discoverd/x"}, says: []string{"env:unset MY_DSN SPRING_DATASOURCE`"}},
		"a name that no shell may see":  {env: map[string]string{"a;reboot": "leader." + db + ".discoverd"}, says: []string{"a;reboot"}, not: "env:unset"},
		"an app of a tenant":            {owner: "user:o", env: map[string]string{"DB_HOST": "leader." + db + ".discoverd"}, says: []string{"of its own", "flynn -a shop-app env:unset DB_HOST"}},
		"the app is being deleted":      {meta: map[string]string{ct.AppMetaDeleting: "now"}, env: map[string]string{"DB_HOST": "leader." + db + ".discoverd"}},
		"its deletion was refused once": {meta: map[string]string{ct.AppMetaDeletionError: "x"}, env: map[string]string{"DB_HOST": "leader." + db + ".discoverd"}},
		"an add-on of another database": {list: []*ct.Resource{{ID: "r2", Apps: []string{"shop"}, Env: map[string]string{"FLYNN_REDIS": "redis-pond-22222"}}}},
		"another add-on of it":          {list: []*ct.Resource{{ID: "r2", Apps: []string{"shop"}, Env: row}}, says: []string{"shop-app", "add-on r2", "apps:delete"}, not: "env:unset"},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("db", "", map[string]string{"flynn-system-app": "true"}, map[string]string{"FLYNN_REDIS": db})
		ctl.apps[0].Name = db
		env := maps.Clone(row)
		maps.Copy(env, c.env)
		ctl.add("shop", c.owner, c.meta, env)
		list := append([]*ct.Resource{{ID: "r1", ExternalID: "x1", Env: row, Apps: []string{"shop"}}}, c.list...)
		for _, id := range []string{"x1", db} {
			if id == db && len(c.list) > 0 {
				continue
			}
			err := keys.Destroy(list, id).UsedElsewhere(ctl, db)
			if (err == nil) != (c.says == nil) {
				t.Errorf("%s, by %s: %v, want %q", name, id, err, c.says)
			}
			for _, part := range c.says {
				if err != nil && !strings.Contains(err.Error(), part) {
					t.Errorf("%s, by %s: no %q in %v", name, id, part, err)
				}
			}
			if err != nil && c.not != "" && strings.Contains(err.Error(), c.not) {
				t.Errorf("%s, by %s: %q in %v", name, id, c.not, err)
			}
		}
	}
}

// The CLI refuses env:unset of a variable that an add-on of the app can have given.
func TestUsedElsewhereNamesACommandThatWorks(t *testing.T) {
	const db = "postgresql-cove-11111"
	url := "postgres://u:p@leader." + db + ".discoverd/x"
	row := &ct.Resource{ID: "r1", Apps: []string{"shop"}, Env: map[string]string{"FLYNN_POSTGRES": db, "DATABASE_URL": url}}
	other := &ct.Resource{ID: "r2", Apps: []string{"preview"}, Env: map[string]string{"FLYNN_POSTGRES": "postgresql-pond-22222"}}
	for name, c := range map[string]struct {
		env  map[string]string
		list []*ct.Resource
		says string
	}{
		"a copy of the whole env": {map[string]string{"DATABASE_URL": url, "FLYNN_POSTGRESQL_NAVY_URL": url}, nil, "First run `flynn -a preview-app env:unset DATABASE_URL FLYNN_POSTGRESQL_NAVY_URL`."},
		"with a database of its own": {map[string]string{"MY_URL": url, "FLYNN_POSTGRESQL_NAVY_URL": url}, []*ct.Resource{other},
			"First run `flynn -a preview-app env:unset MY_URL` and `flynn -a preview-app release:update <(echo '{\"env\": {\"FLYNN_POSTGRESQL_NAVY_URL\": \"\"}}')`."},
		"only that": {map[string]string{"FLYNN_POSTGRESQL_NAVY_URL": url}, []*ct.Resource{other},
			"First run `flynn -a preview-app release:update <(echo '{\"env\": {\"FLYNN_POSTGRESQL_NAVY_URL\": \"\"}}')`."},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("db", "", map[string]string{"flynn-system-app": "true"}, row.Env)
		ctl.apps[0].Name = db
		ctl.add("shop", "", nil, maps.Clone(row.Env))
		ctl.add("preview", "", nil, c.env)
		err := AddOns{AppKey: "FLYNN_POSTGRES"}.Destroy(append([]*ct.Resource{row}, c.list...), "r1").UsedElsewhere(ctl, db)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %s", name, err, c.says)
		}
	}
}

// A tenant does not learn the names of the apps of others.
func TestUsedElsewhereNamesNoAppOfAnotherAccount(t *testing.T) {
	const db = "db-cove-11111"
	names := map[string]string{"FLYNN_DB": db}
	for i, row := range []*ct.Resource{
		{ID: "r1", Env: names, OwnerAccount: "user:o"},
		{ID: "r1", Env: names, Apps: []string{"shop"}},
		{ID: "r1", Env: names, Apps: []string{"shop"}}, // apps:info shows the answer then.
	} {
		for owner, want := range map[string]string{"": "an app of another account", "user:o": "mine-app"} {
			ctl := &users{env: map[string]map[string]string{}}
			ctl.add("db", owner, map[string]string{"flynn-system-app": "true"}, names)
			ctl.apps[0].Name = db
			ctl.add("shop", "user:o", nil, nil)
			if i == 2 {
				ctl.apps[1].Meta = map[string]string{ct.AppMetaDeleting: "now"}
			}
			ctl.add("mine", owner, nil, map[string]string{"SECRET_PLAN": db})
			err := AddOns{AppKey: "FLYNN_DB"}.Destroy([]*ct.Resource{row, {ID: "r9", OwnerAccount: "user:p"}}, "r1").UsedElsewhere(ctl, db)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), want) || owner == "" && (strings.Contains(err.Error(), "mine") || strings.Contains(err.Error(), "SECRET_PLAN")) {
				t.Errorf("the owner %q: %v", owner, err)
			}
		}
	}
}

// The promoted primary serves the name of the old one, so the controller deletes the old
// one although an app has that name in its env. Not when the promoted one goes too.
func TestUsedElsewhereWhileThePromotedOneServesTheName(t *testing.T) {
	const old, now = "db-cove-11111", "db-pond-22222"
	system := map[string]string{"flynn-system-app": "true"}
	moved := func(id string) *ct.Resource { return &ct.Resource{ID: id, Env: map[string]string{"FLYNN_DB": now}} }
	for name, c := range map[string]struct {
		alias string
		list  []*ct.Resource
		free  bool
	}{
		"it serves the name":     {old, []*ct.Resource{moved("r1"), moved("r2")}, true},
		"it goes too":            {old, []*ct.Resource{moved("r1")}, false},
		"it does not serve it":   {"", []*ct.Resource{moved("r1"), moved("r2")}, false},
		"it serves another name": {"db-reef-33333", []*ct.Resource{moved("r1"), moved("r2")}, false},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("old", "", system, map[string]string{"FLYNN_DB": old, "FLYNN_DB_ROLE": "follower", "FLYNN_DB_LEADER": now})
		ctl.add("now", "", system, map[string]string{"FLYNN_DB": now, "FLYNN_DB_ROLE": "primary", "FLYNN_DB_SERVICE_ALIAS": c.alias})
		ctl.add("fol", "", system, map[string]string{"FLYNN_DB": "db-fern-44444", "FLYNN_DB_LEADER": old}) // The plugin refuses for it.
		ctl.apps[0].Name, ctl.apps[1].Name, ctl.apps[2].Name = old, now, "db-fern-44444"
		c.list = append(c.list, &ct.Resource{ID: "r3", Env: map[string]string{"FLYNN_DB": "db-fern-44444"}})
		ctl.add("copycat", "", nil, map[string]string{"MY_HOST": "leader." + old + ".discoverd"})
		if err := (AddOns{AppKey: "FLYNN_DB"}).Destroy(c.list, "r1").UsedElsewhere(ctl, old); (err == nil) != c.free {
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

// After a failover the variables have the name of the first primary. The last destroy of
// the promoted one asks for them, and says which.
func TestUsedElsewhereByTheNameThatItServes(t *testing.T) {
	const first, db = "db-cove-11111", "db-pond-22222"
	url := "db://u:p@leader." + first + ".discoverd:1/x"
	row := map[string]string{"FLYNN_DB": db, "DB_URL": url}
	for name, c := range map[string]struct {
		more  map[string]string
		owner string
		says  []string
	}{
		"only its own add-on": {},
		"a variable of its own": {more: map[string]string{"DB_HOST": "leader." + first + ".discoverd"},
			says: []string{"shop-app", "(DB_HOST)", "flynn -a shop-app env:unset DB_HOST"}},
		"a tenant's variable": {more: map[string]string{"DB_HOST": "leader." + first + ".discoverd"}, owner: "user:o",
			says: []string{"flynn -a shop-app env:unset DB_HOST"}},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("db", "", map[string]string{"flynn-system-app": "true"}, map[string]string{"FLYNN_DB": db, "FLYNN_DB_ROLE": "primary", "FLYNN_DB_SERVICE_ALIAS": first})
		ctl.apps[0].Name = db
		env := maps.Clone(row)
		maps.Copy(env, c.more)
		ctl.add("shop", c.owner, nil, env)
		err := AddOns{AppKey: "FLYNN_DB"}.Destroy([]*ct.Resource{{ID: "r1", Apps: []string{"shop"}, Env: row}}, "r1").UsedElsewhere(ctl, db)
		if (err == nil) != (c.says == nil) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
			continue
		}
		for _, part := range c.says {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: no %q in %v", name, part, err)
			}
		}
	}
}

// DATA-132: the second app of the person who destroys the add-on names the database in a
// variable of its own. One of somebody else does not count, and nobody hears of it.
func TestUsedElsewhereByAnotherAppOfTheSamePerson(t *testing.T) {
	const db = "db-cove-11111"
	names := map[string]string{"FLYNN_DB": db}
	mine := map[string]string{"MY_URL": "db://u:p@leader." + db + ".discoverd:1/x"}
	for _, row := range []*ct.Resource{
		{ID: "r1", Env: names, Apps: []string{"shop"}},
		{ID: "r1", Env: names, OwnerAccount: "user:o"},
	} {
		ctl := &users{env: map[string]map[string]string{}}
		ctl.add("db", "", map[string]string{"flynn-system-app": "true"}, names)
		ctl.apps[0].Name = db
		ctl.add("shop", "user:o", nil, nil)
		ctl.add("evil", "user:x", nil, mine)
		destroy := func() error {
			return AddOns{AppKey: "FLYNN_DB"}.Destroy([]*ct.Resource{row}, "r1").UsedElsewhere(ctl, db)
		}
		if err := destroy(); err != nil {
			t.Errorf("held back by an app of somebody else: %v", err)
		}
		ctl.add("blog", "user:o", nil, mine)
		err := destroy()
		if err == nil || !strings.Contains(err.Error(), "The app blog-app, which does not have this add-on") ||
			!strings.Contains(err.Error(), "flynn -a blog-app env:unset MY_URL") || strings.Contains(err.Error(), "evil") {
			t.Errorf("%v, want how to change blog-app", err)
		}
	}
}
