package pluginkit

import (
	"errors"
	"maps"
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

var attachLine = regexp.MustCompile("`flynn -a (\\S+) addons:attach (\\S+) --as (\\S+)`")

// attach does what the commands in the refusal do, as cli/addons.go does it.
func (f *failedOver) attach(t *testing.T, refusal string) (n int) {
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
	return n
}

// clients is the variables that the CLI and the dashboard take from the app after the
// destroy. Both use the resource as it was before.
func (f *failedOver) clients(app string) (gone []string) {
	var remaining []map[string]string
	for _, r := range f.list {
		if r != nil && r != f.old && slices.Contains(r.Apps, app) {
			remaining = append(remaining, r.Env)
		}
	}
	for k, v := range resname.UnsetAttachmentKeeping(f.env[app], f.old.Env, remaining) {
		if v == nil {
			gone = append(gone, k)
		}
	}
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
			if gone := f.clients("a1"); !slices.Contains(gone, "DATABASE_URL") {
				t.Fatalf("setup: the clients take %v", gone)
			}
			err := f.inUse("/databases/id-old")
			var used *InUseError
			if !errors.As(err, &used) {
				t.Fatalf("err %v", err)
			}
			for _, want := range []string{"mysql-old-11111", "mysql-new-22222", "the app shop", "DATABASE_URL and FLYNN_MYSQL_BLUE_URL", "row-new", "apps:delete", "follower"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is not in: %v", want, err)
				}
			}
			for _, secret := range []string{"pa@", "pb@", "API_URL", "NOTE", "RED"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%q is in: %v", secret, err)
				}
			}
			if n := f.attach(t, err.Error()); n != 2 {
				t.Errorf("%d commands in: %v", n, err)
			}
			if err := f.inUse("/databases/id-old"); err != nil {
				t.Errorf("after the commands: %v", err)
			}
			if gone := f.clients("a1"); len(gone) != 0 {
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
	if f.attach(t, err.Error()); f.inUse("id-old") != nil {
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

// A name such as BLUE_URL cannot be given with --as.
func TestAVariableThatAttachCannotName(t *testing.T) {
	f := afterFailover()
	f.env["a1"] = map[string]string{"BLUE_URL": oldURL, "DATABASE_URL": oldURL}
	err := f.inUse("id-old")
	if err == nil || !strings.Contains(err.Error(), "--as DATABASE`") || strings.Contains(err.Error(), "--as BLUE`") || !strings.Contains(err.Error(), "`flynn -a shop env:set BLUE_URL=") {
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
