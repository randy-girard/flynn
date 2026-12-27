package plugin

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// rollFakeClient records the order of an update, and keeps the state it leaves.
type rollFakeClient struct {
	*metaFakeClient
	mu         sync.Mutex
	steps      []string
	current    string
	formations map[string]map[string]int
	types      map[string]string // process types of a release
	created    int
	fail       map[string]error // by call
	provider   ct.Provider
}

func (f *rollFakeClient) UpdateProvider(p *ct.Provider) error {
	if err := f.fail["provider"]; err != nil {
		return err
	}
	f.provider = *p
	f.step("provider " + p.URL)
	return f.fail["answer of the provider"]
}

func (f *rollFakeClient) step(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, s)
}

func (f *rollFakeClient) CreateRelease(_ string, r *ct.Release) error {
	f.created++
	r.ID = "rel-new"
	if f.created > 1 {
		r.ID = fmt.Sprintf("rel-new%d", f.created)
	}
	f.types[r.ID] = strings.Join(slices.Sorted(maps.Keys(r.Processes)), ",")
	return nil
}

func (f *rollFakeClient) GetAppRelease(string) (*ct.Release, error) {
	r := &ct.Release{ID: f.current, Processes: map[string]ct.ProcessType{}}
	for _, typ := range strings.Split(f.types[f.current], ",") {
		r.Processes[typ] = ct.ProcessType{}
	}
	return r, nil
}

func (f *rollFakeClient) GetFormation(_, release string) (*ct.Formation, error) {
	if err := f.fail["formation"]; err != nil {
		return nil, err
	}
	return &ct.Formation{ReleaseID: release, Processes: maps.Clone(f.formations[release])}, nil
}

func (f *rollFakeClient) FormationList(string) ([]*ct.Formation, error) {
	var out []*ct.Formation
	for _, id := range slices.Sorted(maps.Keys(f.formations)) {
		out = append(out, &ct.Formation{ReleaseID: id, Processes: maps.Clone(f.formations[id])})
	}
	return out, f.fail["formations"]
}

// ScaleAppRelease refuses unknown process types, as the controller does.
func (f *rollFakeClient) ScaleAppRelease(_, release string, opts ct.ScaleOptions) error {
	for typ := range opts.Processes {
		if !slices.Contains(strings.Split(f.types[release], ","), typ) {
			return fmt.Errorf("release %s has no process type %s", release, typ)
		}
	}
	if f.formations[release] == nil {
		f.formations[release] = map[string]int{}
	}
	maps.Copy(f.formations[release], opts.Processes)
	if opts.Processes["web"] == 0 {
		f.step("stop " + release)
	} else {
		f.step("start " + release)
	}
	return nil
}

func (f *rollFakeClient) ProviderList() ([]*ct.Provider, error) {
	p := f.provider
	return []*ct.Provider{&p}, f.fail["providers"]
}

func (f *rollFakeClient) SetAppRelease(_, release string) error {
	if err := f.fail["set "+release]; err != nil {
		return err
	}
	f.current = release
	f.step("set " + release)
	return nil
}

// running are the releases with jobs, the current one first.
func (f *rollFakeClient) running() string {
	out := []string{f.current + "*"}
	for _, id := range slices.Sorted(maps.Keys(f.formations)) {
		if runsJobs(&ct.Formation{Processes: f.formations[id]}) {
			out = append(out, id)
		}
	}
	return strings.Join(out, " ")
}

// newRoll is an update of a plugin API with two jobs. The service name leads to
// a job of the old release, as it does until the new ones are up.
func newRoll(t *testing.T) (in *Installer, fc *rollFakeClient, m *Manifest, root string, addNew func(http.HandlerFunc)) {
	t.Helper()
	shortWait(t)
	in, meta, m, root, _ := newMetaFixture(t, "", nil)
	m.Kind = KindResourceProvider
	m.Provider = &Provider{Name: "demo", URL: "http://demo-plugin.discoverd/databases"}
	fc = &rollFakeClient{
		metaFakeClient: meta,
		current:        "rel-old",
		formations:     map[string]map[string]int{"rel-old": {"web": 2}},
		types:          map[string]string{"rel-old": "web"},
		fail:           map[string]error{},
		provider:       ct.Provider{ID: "p1", Name: "demo", URL: "http://demo-plugin.discoverd/v0"},
	}
	in.Client = fc
	old := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { fc.step("old " + r.Method + " " + r.URL.Path) }))
	t.Cleanup(old.Close)
	addr := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	var mu sync.Mutex
	insts := []*discoverd.Instance{{Addr: addr(old), Meta: map[string]string{"FLYNN_RELEASE_ID": "rel-old"}}}
	in.Instances = func(service string) ([]*discoverd.Instance, error) {
		if service != "demo-plugin" {
			t.Errorf("service %q", service)
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(insts), nil
	}
	in.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Host, "demo-plugin.discoverd") {
			r = r.Clone(r.Context())
			r.URL.Host = addr(old)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	return in, fc, m, root, func(h http.HandlerFunc) {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		mu.Lock()
		defer mu.Unlock()
		insts = append(insts, &discoverd.Instance{Addr: addr(s), Meta: map[string]string{"FLYNN_RELEASE_ID": "rel-new"}})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (fc *rollFakeClient) update(in *Installer, root string, m *Manifest) error {
	return in.deploy(root, m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: true}, &ct.Artifact{ID: "art-1"}, map[string]string{"SINGLETON": "false"})
}

func answer(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func TestUpdateWithoutANewJobKeepsTheOldRelease(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"never starts": nil,
		"never ready":  answer(http.StatusInternalServerError),
		"no such page": answer(http.StatusNotFound),
		"leads to an old job": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://demo-plugin.discoverd/ping", http.StatusFound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			in, fc, m, root, addNew := newRoll(t)
			if handler != nil {
				addNew(handler)
			}
			err := fc.update(in, root, m)
			if err == nil || !strings.Contains(err.Error(), "did not become ready") {
				t.Fatalf("err %v, steps %v", err, fc.steps)
			}
			if got, want := strings.Join(fc.steps, ", "), "start rel-new, start rel-old, set rel-old, stop rel-new"; got != want {
				t.Fatalf("steps %s, want %s", got, want)
			}
			if fc.meta[MetaPluginRef] != "v1" || fc.provider.URL != "http://demo-plugin.discoverd/v0" {
				t.Fatalf("ref %s, provider %s", fc.meta[MetaPluginRef], fc.provider.URL)
			}
		})
	}
}

func TestUpdateIsNotReadyWithoutDiscoverd(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	addNew(answer(http.StatusOK))
	in.Instances = func(string) ([]*discoverd.Instance, error) { return nil, errors.New("discoverd is down") }
	if err := fc.update(in, root, m); err == nil || fc.running() != "rel-old* rel-old" {
		t.Fatalf("err %v, running %s", err, fc.running())
	}
}

func TestFailedUpdateGoesBack(t *testing.T) {
	for _, call := range []string{"providers", "provider", "set rel-new"} {
		t.Run(call, func(t *testing.T) {
			in, fc, m, root, addNew := newRoll(t)
			addNew(answer(http.StatusOK))
			fc.fail[call] = errors.New("controller is down")
			if err := fc.update(in, root, m); err == nil || fc.running() != "rel-old* rel-old" || fc.provider.URL != "http://demo-plugin.discoverd/v0" {
				t.Fatalf("err %v, running %s, provider %s", err, fc.running(), fc.provider.URL)
			}
		})
	}
	// The new release has another set of process types.
	in, fc, m, root, _ := newRoll(t)
	m.App.Processes["worker"] = m.App.Processes["web"]
	fc.types["rel-old"], fc.formations["rel-old"]["cron"] = "web,cron", 1
	if err := fc.update(in, root, m); err == nil || fc.running() != "rel-old* rel-old" || fc.formations["rel-new"]["worker"] != 0 {
		t.Fatalf("err %v, running %s, formations %v", err, fc.running(), fc.formations)
	}
}

// The controller changed the provider, and the answer is lost. To go back would leave
// the old release with the new URL.
func TestUpdateWithALostAnswerOfTheProvider(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	addNew(answer(http.StatusOK))
	fc.fail["answer of the provider"] = errors.New("connection reset")
	if err := fc.update(in, root, m); err != nil || fc.running() != "rel-new* rel-new" || fc.provider.URL != m.Provider.URL {
		t.Fatalf("err %v, running %s, provider %s", err, fc.running(), fc.provider.URL)
	}
}

// flynn-host can be killed while it waits. The next update must not take the
// release of that update for the one that worked, or the URL of that update for the
// one that the old release serves.
func TestUpdateAfterAnInterruptedOne(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	var once sync.Once
	list := in.Instances
	in.Instances = func(service string) ([]*discoverd.Instance, error) {
		once.Do(func() {
			if got := fc.running(); got != "rel-old* rel-new rel-old" {
				t.Errorf("while it waits: %s", got)
			}
			panic("killed")
		})
		return list(service)
	}
	func() {
		defer func() { _ = recover() }()
		_ = fc.update(in, root, m)
	}()
	const oldURL = "http://demo-plugin.discoverd/v0"
	if fc.provider.URL != oldURL {
		t.Fatalf("after the kill the provider leads to %s", fc.provider.URL)
	}
	if err := fc.update(in, root, m); err == nil || !strings.HasPrefix(fc.running(), "rel-old* ") || !strings.HasSuffix(fc.running(), " rel-old") {
		t.Fatalf("err %v, running %s", err, fc.running())
	}
	if fc.provider.URL != oldURL {
		t.Fatalf("after the failed update the provider leads to %s", fc.provider.URL)
	}
	fc.created = 0
	fc.formations["rel-2"], fc.types["rel-2"] = map[string]int{"web": 2}, "web"
	addNew(answer(http.StatusOK))
	if err := fc.update(in, root, m); err != nil || fc.running() != "rel-new* rel-new" || fc.provider.URL != m.Provider.URL {
		t.Fatalf("err %v, running %s, provider %s", err, fc.running(), fc.provider.URL)
	}
}

// A single job has to stop before the new one can be placed. So has the job of
// an interrupted update.
func TestSingletonUpdateAfterAnInterruptedOne(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	addNew(answer(http.StatusOK))
	fc.formations["rel-2"], fc.types["rel-2"] = map[string]int{"web": 1}, "web"
	err := in.deploy(root, m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: true}, &ct.Artifact{ID: "art-1"}, map[string]string{"SINGLETON": "true"})
	if err != nil || fc.running() != "rel-new* rel-new" {
		t.Fatalf("err %v, running %s", err, fc.running())
	}
	if got := strings.Join(fc.steps, ", "); !strings.HasPrefix(got, "stop rel-old, stop rel-2, start rel-new") {
		t.Fatalf("steps %s", got)
	}
}

func TestUpdateStopsNothingWhenTheOldFormationIsUnknown(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	fc.fail["formation"] = errors.New("controller is down")
	if err := fc.update(in, root, m); err == nil || len(fc.steps) != 0 || fc.meta[MetaPluginRef] != "v1" {
		t.Fatalf("err %v, steps %v, ref %s", err, fc.steps, fc.meta[MetaPluginRef])
	}
	// A release that never ran has none.
	addNew(answer(http.StatusOK))
	fc.fail["formation"] = controller.ErrNotFound
	if err := fc.update(in, root, m); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRetiresTheOldReleaseWhenANewJobServes(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	m.Provider.URL = "http://leader.demo-plugin.discoverd/databases"
	addNew(answer(http.StatusInternalServerError)) // one job that does not work
	var probes atomic.Int32
	time.AfterFunc(20*time.Millisecond, func() {
		addNew(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "leader.demo-plugin.discoverd" {
				t.Errorf("host %q", r.Host)
			}
			if r.Method == http.MethodGet && probes.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fc.step("new " + r.Method + " " + r.URL.Path)
		})
	})
	if err := fc.update(in, root, m); err != nil {
		t.Fatalf("%v, steps %v", err, fc.steps)
	}
	if got, want := strings.Join(fc.steps, ", "), "start rel-new, new GET /ping, set rel-new, provider "+m.Provider.URL+", stop rel-old, new POST /cluster/upgrades"; got != want {
		t.Fatalf("steps %s, want %s", got, want)
	}
}

// The job that answered first can be gone when the upgrades are started.
func TestUpgradesAreStartedByAnotherNewJob(t *testing.T) {
	delay := clusterUpgradesRetryDelay
	clusterUpgradesRetryDelay = time.Millisecond
	t.Cleanup(func() { clusterUpgradesRetryDelay = delay })
	in, fc, m, root, addNew := newRoll(t)
	addNew(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			panic(http.ErrAbortHandler)
		}
	})
	addNew(func(_ http.ResponseWriter, r *http.Request) { fc.step("new " + r.Method + " " + r.URL.Path) })
	if err := fc.update(in, root, m); err != nil {
		t.Fatal(err)
	}
	if last := fc.steps[len(fc.steps)-1]; last != "new POST /cluster/upgrades" {
		t.Fatalf("steps %v", fc.steps)
	}
}

func TestDiscoverdService(t *testing.T) {
	for url, want := range map[string]string{
		"http://demo-plugin.discoverd/ping":           "demo-plugin",
		"http://leader.demo-plugin.discoverd:80/ping": "demo-plugin",
		"https://demo-plugin.discoverd/ping":          "",
		"http://demo.example.com/ping":                "",
		"http://%zz":                                  "",
	} {
		if got := discoverdService(url); got != want {
			t.Errorf("%s: %q, want %q", url, got, want)
		}
	}
}
