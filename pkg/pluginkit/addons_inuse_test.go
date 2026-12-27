package pluginkit

import (
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

var mysqlAddOns = AddOns{AppKey: "FLYNN_MYSQL", IDKey: "FLYNN_RESOURCE_ID"}

const (
	oldURL = "mysql://a:pa@leader.mysql-old-11111.discoverd:3306/shop?tls=skip-verify"
	newURL = "mysql://b:pb@leader.mysql-new-22222.discoverd:3306/shop?tls=skip-verify"
)

// failedOver is a database after a failover: the app shop is on the name of the old
// primary, which the new one serves. env is the env of shop.
type failedOver struct {
	apps map[string]*ct.App
	env  map[string]map[string]string
	errs map[string]error // the read that fails

	at         Places
	list       []*ct.Resource
	old, fresh *ct.Resource
}

func (f *failedOver) GetApp(id string) (*ct.App, error) {
	if err := f.errs["app "+id]; err != nil {
		return nil, err
	}
	for _, app := range f.apps {
		if app.ID == id || app.Name == id {
			return app, nil
		}
	}
	return nil, controller.ErrNotFound
}

func (f *failedOver) GetAppRelease(id string) (*ct.Release, error) {
	if err := f.errs["release "+id]; err != nil {
		return nil, err
	}
	if env := f.env[id]; env != nil {
		return &ct.Release{Env: env}, nil
	}
	return nil, controller.ErrNotFound
}

func afterFailover() *failedOver {
	f := &failedOver{
		apps: map[string]*ct.App{"shop": {ID: "a1", Name: "shop"}, "new": {ID: "i2", Name: "mysql-new-22222"}},
		env: map[string]map[string]string{"a1": {
			"DATABASE_URL": oldURL, "FLYNN_MYSQL_BLUE_URL": oldURL, "FLYNN_MYSQL_RED_URL": newURL, "FLYNN_MYSQL_TLS_ENABLED": "true",
			"API_URL": "https://example.com", "NOTE": oldURL,
		}},
		at: Places{
			{App: "mysql-old-11111", ID: "id-old", Leader: "mysql-new-22222", Replica: true, Retired: true},
			{App: "mysql-new-22222", ID: "id-new", Serves: "mysql-old-11111"},
			{App: "mysql-pond-33333", ID: "id-pond"},
		},
		old: &ct.Resource{ID: "row-old", ExternalID: "/databases/id-old", Apps: []string{"a1"}, Env: map[string]string{
			"FLYNN_MYSQL": "mysql-new-22222", "DATABASE_URL": oldURL, "FLYNN_MYSQL_TLS_ENABLED": "true",
		}},
		fresh: &ct.Resource{ID: "row-new", ExternalID: "/databases/id-new", Apps: []string{"a1"}, Env: map[string]string{
			"FLYNN_MYSQL": "mysql-new-22222", "DATABASE_URL": newURL, "FLYNN_MYSQL_TLS_ENABLED": "true",
		}},
	}
	f.list = []*ct.Resource{nil, f.old, f.fresh, {ID: "row-pond", ExternalID: "id-pond", Env: map[string]string{"FLYNN_MYSQL": "mysql-pond-33333", "DATABASE_URL": "mysql://c:c@leader.mysql-pond-33333.discoverd:3306/x"}}}
	return f
}

func (f *failedOver) inUse(id string) error { return mysqlAddOns.Destroy(f.list, id).InUse(f, f.at) }

var (
	attachLine = regexp.MustCompile("`flynn -a (\\S+) addons:attach (\\S+)(?: --as (\\S+))?`")
	envSetLine = regexp.MustCompile("`flynn -a (\\S+) env:set (\\S+)=<its URL with the host (\\S+)>`")
)

// follow does what the commands in the refusal do, as the CLI does it.
func (f *failedOver) follow(t *testing.T, refusal string) (n int) {
	t.Helper()
	for _, m := range attachLine.FindAllStringSubmatch(refusal, -1) {
		app, err := f.GetApp(m[1])
		i := slices.IndexFunc(f.list, func(r *ct.Resource) bool { return r != nil && r.ID == m[2] })
		if err != nil || i < 0 {
			t.Fatalf("%s: %v", m[0], err)
		}
		if !slices.Contains(f.list[i].Apps, app.ID) {
			f.list[i].Apps = append(f.list[i].Apps, app.ID)
		}
		maps.Copy(f.env[app.ID], resname.MergeAttachment(f.env[app.ID], f.list[i].Env, m[3], false))
		n++
	}
	for _, m := range envSetLine.FindAllStringSubmatch(refusal, -1) {
		app, err := f.GetApp(m[1])
		if err != nil {
			t.Fatalf("%s: %v", m[0], err)
		}
		var attached []map[string]string
		for _, r := range f.list {
			if r != nil && slices.Contains(r.Apps, app.ID) {
				attached = append(attached, r.Env)
			}
		}
		if _, locked := resname.LockedKeys(f.env[app.ID], attached...)[m[2]]; locked {
			t.Errorf("the CLI refuses %s", m[0])
		}
		u, err := url.Parse(f.env[app.ID][m[2]])
		if err != nil {
			t.Fatal(err)
		}
		u.Host = m[3] + ":" + u.Port()
		f.env[app.ID][m[2]] = u.String()
		n++
	}
	return n
}

// clients is the variables that the CLI and the dashboard take from the app when the
// resource row goes. Both use it as it was before.
func (f *failedOver) clients(app string, row *ct.Resource) (gone []string) {
	var remaining []map[string]string
	for _, r := range f.list {
		if r != nil && r != row && slices.Contains(r.Apps, app) {
			remaining = append(remaining, r.Env)
		}
	}
	for k, v := range resname.UnsetAttachmentKeeping(f.env[app], row.Env, remaining) {
		if v == nil {
			gone = append(gone, k)
		}
	}
	return gone
}

// olderDashboard is what a dashboard from before NEW-232 takes.
func (f *failedOver) olderDashboard(app string) (gone []string) {
	for k, v := range f.env[app] {
		if strings.HasSuffix(k, "_URL") && slices.Contains(slices.Collect(maps.Values(f.old.Env)), v) {
			gone = append(gone, k)
		}
	}
	return gone
}

// The app is on the name of the old primary. Its URLs go with the resource, so the
// destroy waits until the app has the URL of the new primary (NEW-222).
func TestAnOldPrimaryStaysWhileAnAppUsesItsName(t *testing.T) {
	for name, change := range map[string]func(f *failedOver){
		"a retired one": func(*failedOver) {},
		"a rejoined one": func(f *failedOver) {
			f.at[0].Retired = false
		},
		"a failover of an older version": func(f *failedOver) {
			f.old.Env["FLYNN_MYSQL"] = "mysql-old-11111"
		},
		"the new add-on is on another app": func(f *failedOver) {
			f.fresh.Apps = []string{"a2"}
			f.apps["blog"] = &ct.App{ID: "a2", Name: "blog"}
			delete(f.env["a1"], "FLYNN_MYSQL_RED_URL")
		},
		"a deposed one in between": func(f *failedOver) {
			f.at = append(Places{{App: "mysql-mid-44444", ID: "id-mid", Leader: "mysql-new-22222", Replica: true, Retired: true}}, f.at...)
			f.list = append([]*ct.Resource{{ID: "row-mid", ExternalID: "id-mid", Apps: []string{"a1"}, Env: map[string]string{
				"FLYNN_MYSQL": "mysql-mid-44444", "DATABASE_URL": "mysql://m:m@leader.mysql-mid-44444.discoverd:3306/shop",
			}}}, f.list...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := afterFailover()
			change(f)
			if gone := f.olderDashboard("a1"); !slices.Contains(gone, "DATABASE_URL") {
				t.Fatalf("setup: the dashboard takes %v", gone)
			}
			err := f.inUse("/databases/id-old")
			var used *InUseError
			if !errors.As(err, &used) {
				t.Fatalf("err %v", err)
			}
			for _, want := range []string{"mysql-new-22222", "the app shop", "DATABASE_URL and FLYNN_MYSQL_BLUE_URL", "row-new", "apps:delete", "follower"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is not in: %v", want, err)
				}
			}
			for _, secret := range []string{"pa@", "pb@", "API_URL", "NOTE", "RED"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%q is in: %v", secret, err)
				}
			}
			if n := f.follow(t, err.Error()); n != 2 {
				t.Errorf("%d commands in: %v", n, err)
			}
			if err := f.inUse("/databases/id-old"); err != nil {
				t.Errorf("after the commands: %v", err)
			}
			if gone := append(f.clients("a1", f.old), f.olderDashboard("a1")...); len(gone) != 0 {
				t.Errorf("after the destroy the app is without %v", gone)
			}
			if f.env["a1"]["DATABASE_URL"] != newURL || f.env["a1"]["FLYNN_MYSQL_BLUE_URL"] != newURL {
				t.Errorf("the app has %v", f.env["a1"])
			}
		})
	}
}

// Nothing is lost, or everything goes anyway.
func TestAnAddOnThatNobodyNeedsGoes(t *testing.T) {
	for name, change := range map[string]func(f *failedOver) (id string){
		"the new primary's": func(*failedOver) string { return "id-new" },
		"the new primary's, which names itself": func(f *failedOver) string {
			f.at[1].Serves = "MYSQL-new-22222"
			return "id-new"
		},
		"another tenant's": func(*failedOver) string { return "id-pond" },
		"an unknown one":   func(*failedOver) string { return "gone" },
		"nobody serves its name": func(f *failedOver) string {
			f.at[1].Serves = ""
			return "id-old"
		},
		"the server of its name is deleted": func(f *failedOver) string {
			f.at[1].Gone = true
			return "id-old"
		},
		"a replica has served its name": func(f *failedOver) string {
			f.at[1].Replica = true
			return "id-old"
		},
		"no app": func(f *failedOver) string {
			f.old.Apps = nil
			return "id-old"
		},
		"its app is gone": func(f *failedOver) string {
			delete(f.apps, "shop")
			return "id-old"
		},
		"its app has no release": func(f *failedOver) string {
			f.env = nil
			return "id-old"
		},
		"its app uses another URL": func(f *failedOver) string {
			f.env["a1"] = map[string]string{"DATABASE_URL": newURL, "NOTE": oldURL}
			return "id-old"
		},
		"the only one of the database": func(f *failedOver) string {
			f.list = []*ct.Resource{f.old}
			return "id-old"
		},
		"the last one of the database": func(f *failedOver) string {
			f.apps["new"].Meta = map[string]string{MetaDestroyed: "row-new"}
			return "id-old"
		},
		"its app is being deleted": func(f *failedOver) string {
			f.apps["shop"].Meta = map[string]string{ct.AppMetaDeleting: "2026-12-27T00:00:00Z"}
			return "id-old"
		},
		// A controller from before 2026-12-27 says nothing until the first attempt failed.
		"the deletion of its app failed once": func(f *failedOver) string {
			f.apps["shop"].Meta = map[string]string{ct.AppMetaDeletionError: "conflict"}
			return "id-old"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := afterFailover()
			id := change(f)
			if err := f.inUse(id); err != nil {
				t.Error(err)
			}
		})
	}
}

// The app that is being deleted says nothing about the other one.
func TestEachAppOfAnOldPrimaryCounts(t *testing.T) {
	f := afterFailover()
	f.apps["shop"].Meta = map[string]string{ct.AppMetaDeleting: "now"}
	f.apps["blog"] = &ct.App{ID: "a2", Name: "blog"}
	f.env["a2"] = map[string]string{"REPORTS_URL": oldURL}
	f.old.Apps = append(f.old.Apps, "a2")
	err := f.inUse("id-old")
	if err == nil || !strings.Contains(err.Error(), "the app blog") || strings.Contains(err.Error(), "shop") || !strings.Contains(err.Error(), "`flynn -a blog addons:attach row-new --as REPORTS`") {
		t.Fatalf("err %v", err)
	}
	if f.follow(t, err.Error()); f.inUse("id-old") != nil {
		t.Errorf("after the commands: %v", f.inUse("id-old"))
	}
}

// Without another add-on that leads to the database there is no command to give.
func TestTheAddOnWithTheOnlyURLStays(t *testing.T) {
	f := afterFailover()
	f.at = append(f.at, Place{App: "mysql-mid-44444", ID: "id-mid", Leader: "mysql-new-22222", Replica: true, Retired: true})
	f.fresh.ID, f.fresh.ExternalID = "row-mid", "id-mid"
	f.fresh.Env["FLYNN_MYSQL"], f.fresh.Env["DATABASE_URL"] = "mysql-mid-44444", "mysql://m:m@leader.mysql-mid-44444.discoverd:3306/shop"
	err := f.inUse("id-old")
	if err == nil || strings.Contains(err.Error(), "addons:attach") || !strings.Contains(err.Error(), "keep this one") || !strings.Contains(err.Error(), "row-mid") {
		t.Errorf("err %v", err)
	}
}

// promoted is a database after mysql:promote of a follower. The apps of the old primary
// have the host of the new one, and it serves no other name. The app blog has only one
// of the two add-ons.
func promoted(blogHas func(f *failedOver) *ct.Resource) *failedOver {
	const moved = "mysql://a:pa@leader.mysql-new-22222.discoverd:3306/shop?tls=skip-verify"
	f := afterFailover()
	f.at[1].Serves = ""
	f.old.Env["DATABASE_URL"] = moved
	f.env["a1"] = map[string]string{"DATABASE_URL": moved, "FLYNN_MYSQL_RED_URL": newURL}
	f.apps["blog"] = &ct.App{ID: "a2", Name: "blog"}
	row := blogHas(f)
	row.Apps = append(row.Apps, "a2")
	f.env["a2"] = map[string]string{"DATABASE_URL": row.Env["DATABASE_URL"], "ANALYTICS_URL": strings.Replace(row.Env["DATABASE_URL"], "/shop", "/analytics", 1)}
	return f
}

// Both add-ons lead to one database. An app that has only the one that is destroyed
// would be without it, whichever that is. An app with both loses nothing.
func TestAnAppKeepsTheDatabaseOfAnAddOnThatGoes(t *testing.T) {
	for id, has := range map[string]func(*failedOver) *ct.Resource{
		"id-old": func(f *failedOver) *ct.Resource { return f.old },
		"id-new": func(f *failedOver) *ct.Resource { return f.fresh },
	} {
		f := promoted(has)
		row := has(f)
		if shop, blog := f.clients("a1", row), f.clients("a2", row); len(shop) != 0 || len(blog) != 2 {
			t.Fatalf("setup: the clients take %v and %v", shop, blog)
		}
		analytics := f.env["a2"]["ANALYTICS_URL"]
		err := f.inUse(id)
		if err == nil || !strings.Contains(err.Error(), "the app blog uses it by ANALYTICS_URL and DATABASE_URL") || strings.Contains(err.Error(), "shop") {
			t.Errorf("%s: %v", id, err)
			continue
		}
		if n := f.follow(t, err.Error()); n != 1 {
			t.Errorf("%s: %d commands in %v, one is enough", id, n, err)
		}
		if err := f.inUse(id); err != nil {
			t.Errorf("%s, after the commands: %v", id, err)
		}
		if gone := f.clients("a2", row); len(gone) != 0 || f.env["a2"]["ANALYTICS_URL"] != analytics {
			t.Errorf("%s: after the destroy blog is without %v: %v", id, gone, f.env["a2"])
		}
		has(f).Apps = nil
		if err := f.inUse(id); err != nil {
			t.Errorf("%s of no app: %v", id, err)
		}
	}
}

// What is on the way out, or leads elsewhere, does not count, and the answer changes nothing.
func TestWhatElseAnAppHasDoesNotCount(t *testing.T) {
	has := func(f *failedOver) *ct.Resource { return f.old }
	want := func(f *failedOver, refused bool) {
		t.Helper()
		env := maps.Clone(f.env["a2"])
		err := f.inUse("id-old")
		if (err != nil) != refused || refused && strings.Contains(err.Error(), "RED") {
			t.Errorf("err %v, want one: %v", err, refused)
		}
		if !maps.Equal(env, f.env["a2"]) {
			t.Errorf("the app had %v, now %v", env, f.env["a2"])
		}
	}

	f := promoted(has)
	f.list = append(f.list, &ct.Resource{ID: "row-mid", ExternalID: "id-mid", Apps: []string{"a2"}, Env: f.fresh.Env})
	want(f, false)
	f.apps["new"].Meta = map[string]string{MetaDestroyed: "row-mid"}
	want(f, true)

	f = promoted(has)
	f.fresh.Apps = []string{"a1", "blog"}
	want(f, false)

	f = promoted(has)
	f.at[1].Serves, f.old.Apps = "MYSQL-new-22222", []string{"a1"} // its own name
	want(f, false)

	f = promoted(has)
	f.old.Env["FLYNN_MYSQL_RED_URL"] = "mysql://a:pa@leader.mysql-gone-55555.discoverd:3306/shop"
	f.env["a2"]["FLYNN_MYSQL_RED_URL"] = f.old.Env["FLYNN_MYSQL_RED_URL"]
	want(f, true)

	f = promoted(has)
	f.old.Apps, f.errs = []string{"a1"}, map[string]error{"app mysql-pond-33333": errors.New("controller: 503")}
	want(f, false)
}

// The other add-on has the same URL, or gives the variable another one.
func TestAURLThatAnotherAddOnGivesStays(t *testing.T) {
	f := afterFailover()
	f.fresh.Env["DATABASE_URL"] = oldURL
	if err := f.inUse("id-old"); err != nil || len(f.clients("a1", f.old)) != 0 {
		t.Errorf("%v, the clients take %v", err, f.clients("a1", f.old))
	}

	url := func(login string) string {
		return "postgres://" + login + "@leader.postgresql-new-22222.discoverd:5432/shop"
	}
	f = afterFailover()
	f.apps["new"].Name = "postgresql-new-22222"
	f.at = Places{{App: "postgresql-new-22222", ID: "id-new"}}
	f.old.Env = map[string]string{"FLYNN_POSTGRES": "postgresql-new-22222", "DATABASE_URL": url("a:pa"), "FLYNN_POSTGRES_PRIMARY_URL": url("a:pa")}
	f.fresh.Env = map[string]string{"FLYNN_POSTGRES": "postgresql-new-22222", "DATABASE_URL": url("b:pb"), "FLYNN_POSTGRES_PRIMARY_URL": url("b:pb")}
	f.list = []*ct.Resource{f.old, f.fresh}
	f.env["a1"] = map[string]string{"DATABASE_URL": url("b:pb"), "FLYNN_POSTGRES_PRIMARY_URL": url("a:pa")}
	if to := resname.UnsetAttachmentKeeping(f.env["a1"], f.old.Env, []map[string]string{f.fresh.Env})["FLYNN_POSTGRES_PRIMARY_URL"]; to == nil || *to != url("b:pb") {
		t.Fatalf("setup: the clients give the app %v", to)
	}
	if err := (AddOns{AppKey: "FLYNN_POSTGRES"}).Destroy(f.list, "id-old").InUse(f, f.at); err != nil {
		t.Error(err)
	}
}

// The first of two add-ons has no URL that works, the second has one.
func TestAnyOtherAddOnCanGiveTheURL(t *testing.T) {
	f := promoted(func(f *failedOver) *ct.Resource { return f.old })
	dead := maps.Clone(f.fresh.Env)
	dead["DATABASE_URL"] = "mysql://m:m@leader.mysql-gone-55555.discoverd:3306/shop"
	f.list = append([]*ct.Resource{{ID: "row-mid", ExternalID: "id-mid", Env: dead}}, f.list...)
	if err := f.inUse("id-old"); err == nil || !strings.Contains(err.Error(), "`flynn -a blog addons:attach row-new") {
		t.Errorf("err %v", err)
	}
}

// The user made a URL for another database of the instance, or another index. The
// clients leave it, so it is no reason, and no command changes where it leads.
func TestAURLForAnotherDatabaseStays(t *testing.T) {
	f := afterFailover()
	analytics := strings.Replace(oldURL, "/shop", "/analytics", 1)
	f.env["a1"] = map[string]string{"DATABASE_URL": newURL, "ANALYTICS_URL": analytics}
	if err := f.inUse("id-old"); err != nil || len(f.clients("a1", f.old)) != 0 {
		t.Errorf("%v, the clients take %v", err, f.clients("a1", f.old))
	}
	f.env["a1"]["DATABASE_URL"] = oldURL
	err := f.inUse("id-old")
	if err == nil || strings.Contains(err.Error(), "ANALYTICS") {
		t.Fatalf("err %v", err)
	}
	if f.follow(t, err.Error()); f.inUse("id-old") != nil || f.env["a1"]["ANALYTICS_URL"] != analytics {
		t.Errorf("%v, %v", f.inUse("id-old"), f.env["a1"])
	}
}

// failedOverRedis has the add-on of the old primary on its own name, as the Redis plugin
// leaves it. The clients take every URL with that name.
func failedOverRedis() (f *failedOver, old, fresh string) {
	f = afterFailover()
	old, fresh = "redis://:p1@leader.redis-old-11111.discoverd:6379", "redis://:p2@leader.redis-new-22222.discoverd:6379"
	f.apps["new"].Name = "redis-new-22222"
	f.at = Places{{App: "redis-old-11111", ID: "id-old", Leader: "redis-new-22222", Replica: true, Retired: true}, {App: "redis-new-22222", ID: "id-new", Serves: "redis-old-11111"}}
	f.old.Env = map[string]string{"FLYNN_REDIS": "redis-old-11111", "REDIS_URL": old}
	f.fresh.Env = map[string]string{"FLYNN_REDIS": "redis-new-22222", "REDIS_URL": fresh}
	f.list = []*ct.Resource{f.old, f.fresh}
	return f, old, fresh
}

func (f *failedOver) redisInUse() error {
	return AddOns{AppKey: "FLYNN_REDIS", IDKey: "FLYNN_RESOURCE_ID"}.Destroy(f.list, "id-old").InUse(f, f.at)
}

func TestAnotherIndexOfRedisKeepsItsPath(t *testing.T) {
	f, old, fresh := failedOverRedis()
	f.env["a1"] = map[string]string{"REDIS_URL": old, "REDIS_CACHE_URL": old + "/1"}
	if gone := f.clients("a1", f.old); len(gone) != 2 {
		t.Fatalf("setup: the clients take %v", gone)
	}
	err := f.redisInUse()
	if err == nil {
		t.Fatal("no error")
	}
	f.follow(t, err.Error())
	if again := f.redisInUse(); again != nil || len(f.clients("a1", f.old)) != 0 {
		t.Errorf("after %v: %v, the clients take %v", err, again, f.clients("a1", f.old))
	}
	if env := f.env["a1"]; env["REDIS_URL"] != fresh || env["REDIS_CACHE_URL"] != "redis://:p1@leader.redis-new-22222.discoverd:6379/1" {
		t.Errorf("the app has %v", env)
	}
}

// A name such as BLUE_URL cannot be given with --as, and env:set refuses it while the
// add-on is there.
func TestAVariableThatAttachCannotName(t *testing.T) {
	f := afterFailover()
	f.env["a1"] = map[string]string{"BLUE_URL": oldURL}
	if err := f.inUse("id-old"); err != nil || len(f.clients("a1", f.old)) != 0 {
		t.Errorf("the clients take %v: %v", f.clients("a1", f.old), err)
	}

	f.fresh.Apps = nil
	err := f.inUse("id-old")
	if err == nil || !strings.Contains(err.Error(), "`flynn -a shop addons:attach row-new`") || f.follow(t, err.Error()) != 1 {
		t.Fatalf("err %v", err)
	}
	if err := f.inUse("id-old"); err != nil || len(f.clients("a1", f.old)) != 0 || f.env["a1"]["BLUE_URL"] != oldURL {
		t.Errorf("after the command: %v, the clients take %v", err, f.clients("a1", f.old))
	}

	f, old, _ := failedOverRedis()
	f.env["a1"] = map[string]string{"BLUE_URL": old, "REDIS_URL": old}
	err = f.redisInUse()
	if err == nil || strings.Contains(err.Error(), "`") || !strings.Contains(err.Error(), "BLUE_URL") || !strings.Contains(err.Error(), "keep this one") {
		t.Errorf("err %v", err)
	}
}

// The only other add-on has a URL that does not work, so a URL that the user made for the
// new host would go as well.
func TestAURLThatNothingSavesKeepsTheAddOn(t *testing.T) {
	f := promoted(func(f *failedOver) *ct.Resource { return f.old })
	f.fresh.Env["DATABASE_URL"] = "mysql://m:m@leader.mysql-gone-55555.discoverd:3306/shop"
	delete(f.env["a2"], "DATABASE_URL")
	err := f.inUse("id-old")
	if err == nil || strings.Contains(err.Error(), "`") || !strings.Contains(err.Error(), "(row-new) cannot replace ANALYTICS_URL of the app blog, so keep this one") {
		t.Errorf("err %v", err)
	}
}

// After two failovers the third instance serves the first name, and has no add-on of its
// own. Each of the other two has a URL that works.
func TestAnAddOnWithTheServedNameHasAURLThatWorks(t *testing.T) {
	f := afterFailover()
	f.apps["third"] = &ct.App{ID: "i3", Name: "mysql-mid-44444"}
	f.at = Places{
		{App: "mysql-old-11111", ID: "id-old", Leader: "mysql-new-22222", Replica: true, Retired: true},
		{App: "mysql-new-22222", ID: "id-new", Leader: "mysql-mid-44444", Serves: "mysql-old-11111", Replica: true, Retired: true},
		{App: "mysql-mid-44444", ID: "id-mid", Serves: "mysql-old-11111"},
	}
	served := strings.Replace(newURL, "mysql-new-22222", "mysql-old-11111", 1)
	f.old.Env["FLYNN_MYSQL"], f.fresh.Env["FLYNN_MYSQL"], f.fresh.Env["DATABASE_URL"] = "mysql-mid-44444", "mysql-mid-44444", served
	f.env["a1"] = map[string]string{"DATABASE_URL": oldURL, "FLYNN_MYSQL_RED_URL": served}
	err := f.inUse("id-old")
	if err == nil || strings.Contains(err.Error(), "RED") {
		t.Fatalf("err %v", err)
	}
	if n := f.follow(t, err.Error()); n != 1 || f.env["a1"]["DATABASE_URL"] != served {
		t.Errorf("%d commands in %v: %v", n, err, f.env["a1"])
	}
	if err := f.inUse("id-old"); err != nil || len(f.clients("a1", f.old)) != 0 {
		t.Errorf("after the command: %v, the clients take %v", err, f.clients("a1", f.old))
	}

	// With one of its own the app gets that URL at once. The second one can go next.
	f.env["a1"]["DATABASE_URL"] = oldURL
	f.list = append(f.list, &ct.Resource{ID: "row-mid", ExternalID: "id-mid", Env: map[string]string{
		"FLYNN_MYSQL": "mysql-mid-44444", "DATABASE_URL": "mysql://m:m@leader.mysql-mid-44444.discoverd:3306/shop",
	}})
	if err := f.inUse("id-old"); err == nil || !strings.Contains(err.Error(), "`flynn -a shop addons:attach row-mid --as DATABASE`") {
		t.Errorf("err %v", err)
	}
}

// What cannot be read is no reason to go on.
func TestAnUnreadableAppStopsTheDestroy(t *testing.T) {
	for _, read := range []string{"app mysql-new-22222", "app a1", "release a1"} {
		f := afterFailover()
		down := errors.New("controller: 503")
		f.errs = map[string]error{read: down}
		var used *InUseError
		if err := f.inUse("id-old"); !errors.Is(err, down) || errors.As(err, &used) {
			t.Errorf("%s: %v", read, err)
		}
	}
}
