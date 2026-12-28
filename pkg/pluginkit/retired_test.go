package pluginkit

import (
	"errors"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

type fakeRetired struct {
	apps      []*ct.App
	resources []*ct.Resource
	releases  map[string]*ct.Release
	jobs      map[string][]*ct.Job
	jobErr    map[string]error
	metaErr   error
	resErr    error
	stamped   map[string]string
	deleted   []string
}

func (f *fakeRetired) AppList() ([]*ct.App, error)              { return f.apps, nil }
func (f *fakeRetired) ResourceListAll() ([]*ct.Resource, error) { return f.resources, f.resErr }
func (f *fakeRetired) GetAppRelease(id string) (*ct.Release, error) {
	if r := f.releases[id]; r != nil {
		return r, nil
	}
	return nil, errors.New("not found")
}
func (f *fakeRetired) JobList(id string) ([]*ct.Job, error) { return f.jobs[id], f.jobErr[id] }
func (f *fakeRetired) UpdateAppMeta(app *ct.App) error {
	if f.metaErr != nil {
		return f.metaErr
	}
	if f.stamped == nil {
		f.stamped = map[string]string{}
	}
	f.stamped[app.Name] = app.Meta[MetaRetiredAt]
	return nil
}
func (f *fakeRetired) DeleteApp(id string) (*ct.AppDeletion, error) {
	f.deleted = append(f.deleted, id)
	return nil, nil
}

var retiredNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func retiredApp(name string, age time.Duration) *ct.App {
	app := &ct.App{ID: "id-" + name, Name: name, Meta: map[string]string{"flynn-system-app": "true", "keep": "me"}}
	if age > 0 {
		app.Meta[MetaRetiredAt] = retiredNow.Add(-age).Format(time.RFC3339)
	}
	return app
}

func testReaper() RetiredReaper {
	return RetiredReaper{
		Serving:  func(current, _ *ct.App) (bool, error) { return current.Meta["role"] == "primary", nil },
		Isolated: func(n string) bool { return strings.HasPrefix(n, "db-") && strings.Count(n, "-") == 2 },
		Now:      func() time.Time { return retiredNow },
	}
}

// live is the instance that has the name now, with a job.
func (f *fakeRetired) live(name string) {
	app := retiredApp(name, 0)
	app.Meta["role"] = "primary"
	f.apps = append(f.apps, app)
	if f.jobs == nil {
		f.jobs = map[string][]*ct.Job{}
	}
	f.jobs[app.ID] = []*ct.Job{{State: ct.JobStateDown}, {State: ct.JobStateUp}}
}

func TestReaperDeletesRetiredAppAfterGrace(t *testing.T) {
	old := RetiredGrace + time.Hour
	tenant := retiredApp("db-tenant-11111-retired1", old)
	delete(tenant.Meta, "flynn-system-app")
	badStamp := retiredApp("db-bad-11111-retired1", old)
	badStamp.Meta[MetaRetiredAt] = "last week"
	f := &fakeRetired{
		apps: []*ct.App{
			retiredApp("db-gone-11111-retired1", old),
			retiredApp("db-gone-11111-retired1-52345", old),
			retiredApp("db-young-11111-retired1", RetiredGrace-time.Hour),
			retiredApp("db-runs-11111-retired1", old),
			retiredApp("db-unknown-11111-retired1", old),
			retiredApp("db-used-11111-retired1", old),
			retiredApp("db-older-11111-retired1", 0),
			badStamp,
			retiredApp("web-retired1", old),
			retiredApp("db-other-11111-retired1-copy", old),
			tenant,
			{ID: "shop", Name: "shop"},
		},
		jobs:      map[string][]*ct.Job{"id-db-runs-11111-retired1": {{State: ct.JobStateDown}, {State: ct.JobStateUp}}, "id-db-gone-11111-retired1": {{State: ct.JobStateDown}}},
		jobErr:    map[string]error{"id-db-unknown-11111-retired1": errors.New("controller down")},
		resources: []*ct.Resource{{ID: "r", Apps: []string{"shop"}, Env: map[string]string{"DATABASE_URL": "postgres://leader.db-used-11111-retired1.discoverd/x"}}},
		releases:  map[string]*ct.Release{"shop": {Env: map[string]string{"DATABASE_URL": "postgres://leader.db-used-11111-retired1.discoverd/x"}}},
	}
	stamped := f.apps[6]
	for _, name := range []string{"db-gone-11111", "db-young-11111", "db-runs-11111", "db-unknown-11111", "db-used-11111", "db-older-11111", "db-bad-11111", "db-other-11111", "db-tenant-11111"} {
		f.live(name)
	}
	deleted, err := testReaper().Reap(f)
	if err == nil || !strings.Contains(err.Error(), "controller down") {
		t.Fatalf("err %v", err)
	}
	if got := strings.Join(deleted, " "); got != "db-gone-11111-retired1 db-gone-11111-retired1-52345" {
		t.Fatalf("deleted %s", got)
	}
	if got := strings.Join(f.deleted, " "); got != "id-db-gone-11111-retired1 id-db-gone-11111-retired1-52345" {
		t.Fatalf("deleted %s", got)
	}
	want := retiredNow.Format(time.RFC3339)
	if len(f.stamped) != 2 || f.stamped["db-older-11111-retired1"] != want || f.stamped["db-bad-11111-retired1"] != want {
		t.Fatalf("stamped %v", f.stamped)
	}
	if stamped.Name != "db-older-11111-retired1" || stamped.Meta["keep"] != "me" {
		t.Fatalf("%s meta %v", stamped.Name, stamped.Meta)
	}
}

// DATA-21 (B3): a retired app can be the last copy of the data. The reaper
// deleted it by its age alone.
func TestReaperKeepsTheLastCopy(t *testing.T) {
	const name, retired = "db-one-11111", "id-db-one-11111-retired1"
	down := func(states ...ct.JobState) func(*fakeRetired, *RetiredReaper) {
		return func(f *fakeRetired, _ *RetiredReaper) {
			f.jobs["id-"+name] = nil
			for _, s := range states {
				f.jobs["id-"+name] = append(f.jobs["id-"+name], &ct.Job{State: s})
			}
		}
	}
	retiredRuns := func(s ct.JobState) func(*fakeRetired, *RetiredReaper) {
		return func(f *fakeRetired, _ *RetiredReaper) { f.jobs[retired] = []*ct.Job{{State: s}} }
	}
	for why, setup := range map[string]func(*fakeRetired, *RetiredReaper){
		"":                          func(*fakeRetired, *RetiredReaper) {},
		"yes, the resource is gone": func(f *fakeRetired, _ *RetiredReaper) { f.apps = f.apps[:1] },
		"nobody has the name": func(f *fakeRetired, _ *RetiredReaper) {
			f.apps = f.apps[:1]
			f.resources = []*ct.Resource{nil, {ID: "r", Env: map[string]string{"FLYNN_DB": name}}}
		},
		"nobody has the name and it runs": func(f *fakeRetired, _ *RetiredReaper) {
			f.apps = f.apps[:1]
			f.jobs[retired] = []*ct.Job{{State: ct.JobStateUp}}
		},
		"nobody has the name or asks for the role": func(f *fakeRetired, r *RetiredReaper) { f.apps, r.Serving = f.apps[:1], nil },
		"a tenant has the name":                    func(f *fakeRetired, _ *RetiredReaper) { delete(f.apps[1].Meta, "flynn-system-app") },
		"unknown resources":                        func(f *fakeRetired, _ *RetiredReaper) { f.apps, f.resErr = f.apps[:1], errors.New("no") },
		"no job":                                   down(),
		"the job is down":                          down(ct.JobStateDown, ct.JobStateFailed),
		"the job only starts":                      down(ct.JobStatePending, ct.JobStateStarting),
		"the job stops":                            down(ct.JobStateStopping),
		"not the primary":                          func(f *fakeRetired, _ *RetiredReaper) { f.apps[1].Meta["role"] = "follower" },
		"unsettled":                                func(f *fakeRetired, _ *RetiredReaper) { f.apps[0].Meta[MetaSwitch] = "{}" },
		"unsettled promote":                        func(f *fakeRetired, _ *RetiredReaper) { f.apps[1].Meta[MetaSwitch] = "{}" },
		"nobody asks for the role":                 func(_ *fakeRetired, r *RetiredReaper) { r.Serving = nil },
		"the retired app is pending":               retiredRuns(ct.JobStatePending),
		"the retired app waits for its host":       retiredRuns(ct.JobStateBlocked),
		"the retired app starts":                   retiredRuns(ct.JobStateStarting),
		"the retired app stops":                    retiredRuns(ct.JobStateStopping),
		"unknown jobs":                             func(f *fakeRetired, _ *RetiredReaper) { f.jobErr = map[string]error{"id-" + name: errors.New("no")} },
		"unknown role": func(_ *fakeRetired, r *RetiredReaper) {
			r.Serving = func(*ct.App, *ct.App) (bool, error) { return true, errors.New("no") }
		},
	} {
		f := &fakeRetired{apps: []*ct.App{retiredApp(name+"-retired1", RetiredGrace+time.Hour)}}
		f.live(name)
		r := testReaper()
		setup(f, &r)
		deleted, err := r.Reap(f)
		if strings.HasPrefix(why, "unknown") != (err != nil) {
			t.Errorf("%s: err %v", why, err)
		}
		if want := why == "" || strings.HasPrefix(why, "yes"); want != (len(deleted) == 1) || want != (len(f.deleted) == 1) {
			t.Errorf("%q: deleted %v", why, f.deleted)
		}
	}
}

func TestRetiredAppsOfOneInstance(t *testing.T) {
	f := &fakeRetired{apps: []*ct.App{
		retiredApp("db-one-11111", 0), retiredApp("db-one-11111-retired1", 0), retiredApp("db-one-11111-retired1-7", 0), retiredApp("db-two-11111-retired1", 0),
	}}
	apps, err := testReaper().Of(f, "db-one-11111")
	if err != nil || len(apps) != 2 || apps[0].Name != "db-one-11111-retired1" || apps[1].Name != "db-one-11111-retired1-7" {
		t.Fatalf("%v %v", apps, err)
	}
}

func TestAdoptStampsTheRetiredApp(t *testing.T) {
	f := newFakeApps(nil)
	f.app("old").Meta = map[string]string{"flynn-system-app": "true"}
	if _, _, err := testAdoption().Adopt(f, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	meta := f.app("old").Meta
	if at, err := time.Parse(time.RFC3339, meta[MetaRetiredAt]); err != nil || time.Since(at) > time.Minute || meta["flynn-system-app"] != "true" {
		t.Fatalf("meta %v", meta)
	}

	f = newFakeApps(nil)
	f.app("old").Meta = map[string]string{"flynn-system-app": "true"}
	f.failSet = true
	if _, _, err := testAdoption().Adopt(f, prevID, nextID); err == nil {
		t.Fatal("expected error")
	}
	if _, ok := f.app("old").Meta[MetaRetiredAt]; ok || f.app("old").Name != "orig-1" {
		t.Fatalf("a failed switch leaves the stamp: %+v", f.app("old"))
	}
}

// DATA-21: the original is stopped, the replacement has its last writes, and
// one restart makes it the new primary.
func TestAdoptSwitchoverHooks(t *testing.T) {
	f := newFakeApps(map[string]string{"ROLE": "follower", "HOST": "leader.temp-2.discoverd"})
	ad := testAdoption()
	ad.Stopped = func() error {
		if f.lastScale("old", "rel-old")["db"] != 0 || len(f.scaled) != 1 || f.app("old").Name != "orig-1" {
			t.Fatalf("scaled %+v", f.scaled)
		}
		return nil
	}
	ad.Prepare = func(rel *ct.Release, to Identity) error {
		if to.App != "orig-1" || to.ServiceHost != "leader.orig-1.discoverd" || rel.Env["HOST"] != to.ServiceHost {
			t.Fatalf("to %+v env %v", to, rel.Env)
		}
		rel.Env["ROLE"] = "primary"
		return nil
	}
	if _, _, err := ad.Adopt(f, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if f.created.Env["ROLE"] != "primary" || f.releases["rel-new"].Env["ROLE"] != "follower" {
		t.Fatalf("created %v running %v", f.created.Env, f.releases["rel-new"].Env)
	}

	for name, fail := range map[string]func(*Adoption){
		"stopped": func(a *Adoption) { a.Stopped = func() error { return errors.New("not caught up") } },
		"prepare": func(a *Adoption) {
			a.Prepare = func(*ct.Release, Identity) error { return errors.New("no") }
		},
	} {
		f := newFakeApps(nil)
		ad := testAdoption()
		fail(&ad)
		retired, adopted, err := ad.Adopt(f, prevID, nextID)
		if err == nil || retired != "" || adopted != nextID {
			t.Fatalf("%s: %q %+v %v", name, retired, adopted, err)
		}
		if f.lastScale("old", "rel-old")["db"] != 1 || f.app("old").Name != "orig-1" || f.app("new").Name != "temp-2" || f.current["new"] != "rel-new" {
			t.Fatalf("%s: the original must serve again: %+v", name, f.scaled)
		}
	}
}

// The database failed over from db-old to db-new, which serves the old name. Then an
// upgrade put db-new aside, with the env that it had. The copy has its name and its data,
// so an app that knows only the old name does not need the one that was put aside.
func TestReaperOfAFailedOverDatabaseThatWasUpgraded(t *testing.T) {
	const name = "db-new-11111"
	f := &fakeRetired{apps: []*ct.App{retiredApp(name+"-retired1", RetiredGrace+time.Hour)}}
	f.live(name)
	env := map[string]string{"FLYNN_DB": name, "FLYNN_DB_ROLE": "primary", "FLYNN_DB_SERVICE_ALIAS": "db-old-11111"}
	url := map[string]string{"DB_URL": "db://u:p@leader.db-old-11111.discoverd:1/x", "FLYNN_DB": name}
	f.apps = append(f.apps, &ct.App{ID: "shop", Name: "shop", OwnerAccount: "user:a"})
	f.resources = []*ct.Resource{{ID: "r", Apps: []string{"shop"}, Env: url}}
	f.releases = map[string]*ct.Release{"id-" + name + "-retired1": {Env: env}, "id-" + name: {Env: env}, "shop": {Env: url}}
	if deleted, err := testReaper().Reap(f); err != nil || len(deleted) != 1 {
		t.Fatalf("deleted %v, err %v; want the one that was put aside", deleted, err)
	}
}
