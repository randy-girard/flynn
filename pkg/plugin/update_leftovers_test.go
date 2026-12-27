package plugin

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// sharedFake is a controller with one plugin app and all that belongs to it. A call that
// is not here panics.
type sharedFake struct {
	controller.Client
	app        *ct.App
	releases   map[string]*ct.Release
	formations map[string]map[string]int
	jobs       []*ct.Job
	volumes    []*ct.Volume
	fail       map[string]error // by call
	failReads  int              // the first reads of the release that fail
	strategies []string         // the writes
	databases  int              // the ones provisioned
}

func (f *sharedFake) AppResourceList(string) ([]*ct.Resource, error) { return nil, nil }
func (f *sharedFake) ProviderList() ([]*ct.Provider, error)          { return nil, nil }

func (f *sharedFake) ProvisionResource(*ct.ResourceReq) (*ct.Resource, error) {
	f.databases++
	return &ct.Resource{ID: "new", Env: map[string]string{"DATABASE_URL": "postgres://new-and-empty"}}, nil
}

func (f *sharedFake) GetApp(string) (*ct.App, error) {
	if f.app == nil {
		return nil, controller.ErrNotFound
	}
	app := *f.app
	app.Meta = maps.Clone(app.Meta)
	return &app, nil
}

func (f *sharedFake) AppList() ([]*ct.App, error) { return nil, nil }

func (f *sharedFake) CreateApp(app *ct.App) error {
	app.ID = "app-1"
	if app.Strategy == "" {
		app.Strategy = "all-at-once" // as the controller does
	}
	c := *app
	f.app = &c
	return nil
}

func (f *sharedFake) UpdateAppMeta(app *ct.App) error {
	f.app.Meta = maps.Clone(app.Meta)
	return nil
}

func (f *sharedFake) UpdateApp(app *ct.App) error {
	if app.Name != "" || app.Meta != nil || app.DeployTimeout != 0 {
		return fmt.Errorf("it changes more than the strategy: %+v", app)
	}
	f.strategies = append(f.strategies, app.Strategy)
	if err := f.fail["strategy"]; err != nil {
		return err
	}
	f.app.Strategy = app.Strategy
	return nil
}

func (f *sharedFake) GetAppRelease(string) (*ct.Release, error) {
	if f.failReads > 0 {
		f.failReads--
		return &ct.Release{}, errors.New("connection reset")
	}
	if rel := f.current(); rel != nil {
		return rel, nil
	}
	return &ct.Release{}, controller.ErrNotFound // as the real client
}

func (f *sharedFake) current() *ct.Release { return f.releases[f.app.ReleaseID] }

func (f *sharedFake) CreateRelease(_ string, r *ct.Release) error {
	r.ID = fmt.Sprintf("rel-%d", len(f.releases)+1)
	f.releases[r.ID] = r
	return nil
}

func (f *sharedFake) SetAppRelease(_, id string) error { f.app.ReleaseID = id; return nil }

func (f *sharedFake) ScaleAppRelease(_, id string, opts ct.ScaleOptions) error {
	if f.formations[id] == nil {
		f.formations[id] = map[string]int{}
	}
	maps.Copy(f.formations[id], opts.Processes)
	return nil
}

func (f *sharedFake) GetFormation(_, id string) (*ct.Formation, error) {
	if id == "" {
		return nil, errors.New("the formation of no release")
	}
	return &ct.Formation{ReleaseID: id, Processes: maps.Clone(f.formations[id])}, nil
}

func (f *sharedFake) FormationList(string) ([]*ct.Formation, error) {
	var out []*ct.Formation
	for _, id := range slices.Sorted(maps.Keys(f.formations)) {
		out = append(out, &ct.Formation{ReleaseID: id, Processes: maps.Clone(f.formations[id])})
	}
	return out, f.fail["formations"]
}

func (f *sharedFake) JobList(string) ([]*ct.Job, error)          { return f.jobs, f.fail["jobs"] }
func (f *sharedFake) AppVolumeList(string) ([]*ct.Volume, error) { return f.volumes, f.fail["volumes"] }

// sharedManifests are a plugin before and after it lost the database server for all
// tenants in its own app.
func sharedManifests() (before, after *Manifest) {
	web := ct.ProcessType{Args: []string{"/bin/demo"}}
	before = &Manifest{
		Name: "demo", Kind: KindApp,
		App: AppSpec{
			Name: "demo-plugin", Strategy: "sirenia", Scale: map[string]int{"db": 0},
			Processes: map[string]ct.ProcessType{"web": web, "db": {Volumes: []ct.VolumeReq{{Path: "/data"}}}},
		},
		GenerateEnv: []string{"DB_PWD"},
		Env:         map[string]string{"DB_HOST": "leader.db.discoverd", "SIRENIA_PROCESS": "db", "TLS": "true"},
	}
	after = &Manifest{
		Name: "demo", Kind: KindApp,
		App:       AppSpec{Name: "demo-plugin", Processes: map[string]ct.ProcessType{"web": web}},
		Env:       map[string]string{"TLS": "true"},
		RemoveEnv: []string{"DB_PWD", "DB_HOST", "SIRENIA_PROCESS", "DB_NEVER_SET"},
	}
	return before, after
}

type sharedRig struct {
	*sharedFake
	t   *testing.T
	in  *Installer
	log bytes.Buffer
}

// newSharedRig is a cluster with the old plugin, and MAX set by the operator.
func newSharedRig(t *testing.T) (r *sharedRig, after *Manifest) {
	t.Helper()
	before, after := sharedManifests()
	r = emptySharedRig(t)
	r.deploy(before, false)
	r.current().Env["MAX"] = "40"
	if r.current().Env["DB_PWD"] == "" || r.app.Strategy != "sirenia" {
		t.Fatalf("the old plugin: %s, %v", r.app.Strategy, slices.Sorted(maps.Keys(r.current().Env)))
	}
	return r, after
}

func emptySharedRig(t *testing.T) *sharedRig {
	r := &sharedRig{t: t, sharedFake: &sharedFake{
		releases: map[string]*ct.Release{}, formations: map[string]map[string]int{}, fail: map[string]error{},
	}}
	r.in = &Installer{Client: r.sharedFake, Stdout: &r.log, Stderr: &r.log}
	return r
}

func (r *sharedRig) try(m *Manifest, update bool) error {
	r.log.Reset()
	return r.in.deploy(r.t.TempDir(), m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: update},
		&ct.Artifact{ID: "art-1"}, map[string]string{})
}

func (r *sharedRig) deploy(m *Manifest, update bool) {
	r.t.Helper()
	if err := r.try(m, update); err != nil {
		r.t.Fatal(err)
	}
}

func (r *sharedRig) wantClean() {
	r.t.Helper()
	env := maps.Clone(r.current().Env)
	maps.DeleteFunc(env, func(k, _ string) bool {
		return k != "TLS" && k != "MAX" && !strings.HasPrefix(k, "DB_") && k != "SIRENIA_PROCESS"
	})
	if !maps.Equal(env, map[string]string{"TLS": "true", "MAX": "40"}) || r.app.Strategy != "all-at-once" {
		r.t.Fatalf("strategy %s, env %v\n%s", r.app.Strategy, slices.Sorted(maps.Keys(env)), &r.log)
	}
}

func TestUpdateRemovesSharedServer(t *testing.T) {
	r, after := newSharedRig(t)
	before, _ := sharedManifests()
	r.deploy(after, true)
	r.wantClean()
	if !strings.Contains(r.log.String(), "DB_PWD") || strings.Contains(r.log.String(), "DB_NEVER_SET") {
		t.Errorf("the output has not the keys that it removed: %s", &r.log)
	}

	env := maps.Clone(r.current().Env)
	r.deploy(after, true)
	r.wantClean()
	if !maps.Equal(env, r.current().Env) || len(r.strategies) != 1 || strings.Contains(r.log.String(), "DB_PWD") {
		t.Fatalf("the second update: strategies %v, env %v\n%s", r.strategies, slices.Sorted(maps.Keys(r.current().Env)), &r.log)
	}

	// Back to the old version: it starts, with another password for a server without data.
	r.deploy(before, true)
	if rel := r.current(); rel.Env["DB_PWD"] == "" || rel.Env["SIRENIA_PROCESS"] != "db" || r.formations[rel.ID]["web"] == 0 || r.formations[rel.ID]["db"] != 0 {
		t.Fatalf("the old version: %v, env %v", r.formations[rel.ID], slices.Sorted(maps.Keys(rel.Env)))
	}
	r.deploy(after, true)
	r.wantClean()
}

func TestUpdateKeepsSharedServerInUse(t *testing.T) {
	gone := time.Now()
	refused := errors.New("refused")
	job := func(typ string, s ct.JobState) func(*sharedFake) {
		return func(f *sharedFake) { f.jobs = []*ct.Job{{ID: "job-1", Type: typ, State: s}} }
	}
	vol := func(v ct.Volume) func(*sharedFake) {
		v.ID = "vol-1"
		return func(f *sharedFake) { f.volumes = []*ct.Volume{&v} }
	}
	for name, tc := range map[string]struct {
		change func(*sharedFake)
		reason string // empty: nothing keeps it
	}{
		"it runs":                  {func(f *sharedFake) { f.formations[f.app.ReleaseID]["db"] = 1 }, "rel-1"},
		"an older release runs it": {func(f *sharedFake) { f.formations["rel-0"] = map[string]int{"db": 1} }, "rel-0"},
		"a job runs":               {job("db", ct.JobStateUp), "job-1"},
		"a job stops":              {job("db", ct.JobStateStopping), "job-1"},
		"a job waits":              {job("db", ct.JobStateBlocked), "job-1"},
		"it has data":              {vol(ct.Volume{JobType: "db", State: ct.VolumeStateCreated}), "vol-1"},
		"formations unread":        {func(f *sharedFake) { f.fail["formations"] = refused }, "refused"},
		"jobs unread":              {func(f *sharedFake) { f.fail["jobs"] = refused }, "refused"},
		"volumes unread":           {func(f *sharedFake) { f.fail["volumes"] = refused }, "refused"},

		"a job has ended":            {job("db", ct.JobStateDown), ""},
		"a job has crashed":          {job("db", ct.JobStateCrashed), ""},
		"a job has failed":           {job("db", ct.JobStateFailed), ""},
		"a job of the API":           {job("web", ct.JobStateUp), ""},
		"a one-off job":              {job("", ct.JobStateUp), ""},
		"its volume is given up":     {vol(ct.Volume{JobType: "db", State: ct.VolumeStateCreated, DecommissionedAt: &gone}), ""},
		"its volume is destroyed":    {vol(ct.Volume{JobType: "db", State: ct.VolumeStateDestroyed}), ""},
		"a volume of the API's jobs": {vol(ct.Volume{JobType: "web", State: ct.VolumeStateCreated}), ""},
	} {
		t.Run(name, func(t *testing.T) {
			r, after := newSharedRig(t)
			pwd := r.current().Env["DB_PWD"]
			tc.change(r.sharedFake)
			r.deploy(after, true)
			if strings.Contains(r.log.String(), pwd) {
				t.Fatal("the output has the password")
			}
			if tc.reason == "" {
				r.wantClean()
				return
			}
			env := r.current().Env
			if env["DB_PWD"] != pwd || env["DB_HOST"] == "" || env["SIRENIA_PROCESS"] != "db" || r.app.Strategy != "sirenia" || len(r.strategies) > 0 {
				t.Fatalf("strategy %s, env %v", r.app.Strategy, slices.Sorted(maps.Keys(env)))
			}
			for _, want := range []string{tc.reason, "DB_PWD", "sirenia"} {
				if !strings.Contains(r.log.String(), want) {
					t.Errorf("the output does not have %q: %s", want, &r.log)
				}
			}
			// The release of that update has no process db any more. The next one still
			// knows what to look for.
			r.deploy(after, true)
			if len(r.fail)+len(r.jobs)+len(r.volumes) > 0 && r.app.Strategy != "sirenia" {
				t.Fatal("the next update removed it")
			}
			r.jobs, r.volumes, r.fail = nil, nil, map[string]error{}
			maps.DeleteFunc(r.formations, func(id string, _ map[string]int) bool { return id == "rel-0" })
			r.deploy(after, true)
			r.wantClean()
		})
	}
}

// The formations of old releases can be gone. The release before the first update names
// the process, and SIRENIA_PROCESS does so after an update that kept it.
func TestUpdateFindsSharedServerWithoutFormations(t *testing.T) {
	r, after := newSharedRig(t)
	delete(r.current().Env, "SIRENIA_PROCESS")
	r.volumes = []*ct.Volume{{ID: "vol-1", JobType: "db", State: ct.VolumeStateCreated}}
	for i := range 2 {
		clear(r.formations)
		r.deploy(after, true)
		if r.current().Env["DB_PWD"] == "" || r.app.Strategy != "sirenia" {
			t.Fatalf("update %d removed the env of a server with data\n%s", i+1, &r.log)
		}
		r.current().Env["SIRENIA_PROCESS"] = "db"
	}
}

// Without a sirenia process there is only the env to remove.
func TestUpdateRemovesEnvOfAnyProcess(t *testing.T) {
	for _, used := range []bool{false, true} {
		before, after := sharedManifests()
		before.App.Strategy, after.RemoveEnv = "", []string{"DB_PWD"}
		delete(before.Env, "SIRENIA_PROCESS")
		r := emptySharedRig(t)
		r.deploy(before, false)
		r.jobs = []*ct.Job{{ID: "job-1", State: ct.JobStateUp}} // a one-off job has no type
		if used {
			r.volumes = []*ct.Volume{{ID: "vol-1", JobType: "db", State: ct.VolumeStateCreated}}
		}
		r.deploy(after, true)
		r.deploy(after, true)
		if kept := r.current().Env["DB_PWD"] != ""; kept != used || r.current().Env["DB_HOST"] == "" || len(r.strategies) > 0 {
			t.Errorf("used %v: env %v, strategies %v\n%s", used, slices.Sorted(maps.Keys(r.current().Env)), r.strategies, &r.log)
		}
	}
}

func TestInstallHasNothingToRemove(t *testing.T) {
	_, after := sharedManifests()
	r := emptySharedRig(t)
	r.fail["jobs"], r.fail["volumes"], r.fail["formations"] = errors.New("asked"), errors.New("asked"), errors.New("asked")
	r.deploy(after, false)
	if r.app.Strategy != "all-at-once" || len(r.strategies) > 0 || r.current().Env["DB_PWD"] != "" || strings.Contains(r.log.String(), "asked") {
		t.Fatalf("strategy %s, writes %v\n%s", r.app.Strategy, r.strategies, &r.log)
	}
}

func TestUpdateOfSireniaPluginKeepsStrategy(t *testing.T) {
	r, _ := newSharedRig(t)
	before, _ := sharedManifests()
	pwd := r.current().Env["DB_PWD"]
	r.deploy(before, true)
	if r.app.Strategy != "sirenia" || len(r.strategies) > 0 || r.current().Env["DB_PWD"] != pwd {
		t.Fatalf("strategy %s, writes %v", r.app.Strategy, r.strategies)
	}
}

// The old release needs its env and its strategy when the update goes back to it.
func TestFailedUpdateKeepsSharedServer(t *testing.T) {
	shortWait(t)
	r, after := newSharedRig(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer srv.Close()
	r.in.HTTP = srv.Client()
	after.Wait, after.App.DeployTimeout = srv.URL+"/ping", 1
	if err := r.try(after, true); err == nil {
		t.Fatal("the update did not fail")
	}
	if r.app.Strategy != "sirenia" || len(r.strategies) > 0 || r.app.ReleaseID != "rel-1" || r.current().Env["DB_PWD"] == "" {
		t.Fatalf("release %s, strategy %s, writes %v", r.app.ReleaseID, r.app.Strategy, r.strategies)
	}
}

func TestUpdateRepeatsStrategy(t *testing.T) {
	r, after := newSharedRig(t)
	r.fail["strategy"] = errors.New("refused")
	r.deploy(after, true)
	if r.app.Strategy != "sirenia" || !strings.Contains(r.log.String(), "refused") {
		t.Fatalf("strategy %s: %s", r.app.Strategy, &r.log)
	}
	delete(r.fail, "strategy")
	r.deploy(after, true)
	r.wantClean()
}

// An update that cannot read the release would generate another password, lose the env,
// and give the plugin an empty database in place of the one that DATABASE_URL names.
func TestUpdateNeedsPreviousRelease(t *testing.T) {
	const url = "postgres://with-data"
	for reads := range 3 {
		r, after := newSharedRig(t)
		r.current().Env["DATABASE_URL"] = url
		after.Resources = []string{"postgres"}
		r.app.Meta[MetaPluginRef] = "v1"
		r.failReads = reads
		err := r.try(after, true)
		if failed := err != nil && strings.Contains(err.Error(), "connection reset"); failed != (reads > 0) {
			t.Errorf("%d failed reads: got %v", reads, err)
		}
		if r.databases != 0 || r.current().Env["DATABASE_URL"] != url {
			t.Errorf("%d failed reads: %d new databases, DATABASE_URL %s", reads, r.databases, r.current().Env["DATABASE_URL"])
		}
		if reads > 0 && (len(r.releases) != 1 || r.app.Strategy != "sirenia" || r.app.Meta[MetaPluginRef] != "v1") {
			t.Errorf("%d failed reads: %d releases, strategy %s, ref %s", reads, len(r.releases), r.app.Strategy, r.app.Meta[MetaPluginRef])
		}
	}
	// The read in deployRelease can fail on its own.
	r, after := newSharedRig(t)
	r.failReads = 1
	if _, err := r.in.deployRelease(r.app, after, &ct.Artifact{ID: "art-1"}, map[string]string{}); err == nil || len(r.releases) != 1 {
		t.Errorf("got %v, %d releases", err, len(r.releases))
	}
}

// An app whose first install ended before its release has none.
func TestUpdateWithoutPreviousRelease(t *testing.T) {
	r, after := newSharedRig(t)
	r.app.ReleaseID, after.Resources = "", []string{"postgres"}
	r.deploy(after, true)
	if r.databases != 1 || r.current().Env["DATABASE_URL"] == "" {
		t.Fatalf("%d databases, env %v", r.databases, slices.Sorted(maps.Keys(r.current().Env)))
	}
}

// The new release does not have the process, so the update stops it.
func TestUpdateSaysThatItStopsSharedServer(t *testing.T) {
	const stops, gives = "the update stops it", "flynn -a demo-plugin volume:decommission"
	for name, tc := range map[string]struct {
		change       func(*sharedFake)
		stops, gives bool
	}{
		"it runs":    {func(f *sharedFake) { f.formations[f.app.ReleaseID]["db"] = 1 }, true, true},
		"a job runs": {func(f *sharedFake) { f.jobs = []*ct.Job{{ID: "job-1", Type: "db", State: ct.JobStateUp}} }, true, true},
		"it has data": {func(f *sharedFake) {
			f.volumes = []*ct.Volume{{ID: "vol-1", JobType: "db", State: ct.VolumeStateCreated}}
		}, false, true},
		"unread": {func(f *sharedFake) { f.fail["jobs"] = errors.New("refused") }, false, false},
		"unused": {func(*sharedFake) {}, false, false},
	} {
		r, after := newSharedRig(t)
		tc.change(r.sharedFake)
		r.deploy(after, true)
		if log := r.log.String(); strings.Contains(log, stops) != tc.stops || strings.Contains(log, gives) != tc.gives {
			t.Errorf("%s: %s", name, log)
		}
		if n := r.formations["rel-1"]["db"]; n != 0 {
			t.Errorf("%s: %d processes still run", name, n)
		}
	}
}

func TestManifestRemoveEnv(t *testing.T) {
	for key, ok := range map[string]bool{
		"OLD": true, "": false, " ": false, " OLD": false, "OLD ": false, "OLD\n": false, "OLD=1": false,
		// What the installer sets, or takes from the cluster.
		"CONTROLLER_KEY": false, "DISCOVERD_AUTH_KEY": false, "ACCESS_TOKEN_SIGNING_KEY": false, "DATABASE_URL": false, "PGPASSWORD": false,
		"DASHBOARD_SSO_JWKS_URL": false, EnvGitHubToken: false, EnvGitHubTokenAlt: false, "TOKEN": false, "HASH": false,
		"TLS": false, "KEY": false, "IMG": false, "GEN": false, "ASK": false,
	} {
		m := &Manifest{
			Name: "demo", Kind: KindApp, App: AppSpec{Processes: map[string]ct.ProcessType{"web": {}}},
			Env: map[string]string{"TLS": "true"}, InjectEnv: []string{"KEY"}, ImageEnv: map[string]string{"IMG": ImageSelf},
			GenerateEnv: []string{"GEN"}, Setup: []SetupPrompt{{Env: "ASK", Prompt: "?"}}, RemoveEnv: []string{key},
			ServiceToken: &ServiceToken{Env: "TOKEN", AuthHashEnv: "HASH"},
		}
		if err := m.Validate(); (err == nil) != ok {
			t.Errorf("remove_env %q: %v", key, err)
		}
	}
}
