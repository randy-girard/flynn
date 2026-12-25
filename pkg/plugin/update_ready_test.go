package plugin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// rollFakeClient records the order of an update.
type rollFakeClient struct {
	*metaFakeClient
	mu      sync.Mutex
	steps   []string
	formErr error
}

func (f *rollFakeClient) step(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, s)
}

func (f *rollFakeClient) ScaleAppRelease(_, release string, opts ct.ScaleOptions) error {
	if opts.Processes["web"] == 0 {
		f.step("stop " + release)
	} else {
		f.step("start " + release)
	}
	return nil
}

func (f *rollFakeClient) GetFormation(app, release string) (*ct.Formation, error) {
	if f.formErr != nil {
		return nil, f.formErr
	}
	return f.metaFakeClient.GetFormation(app, release)
}

func (f *rollFakeClient) ProviderList() ([]*ct.Provider, error) {
	return []*ct.Provider{{Name: "demo"}}, nil
}

func (f *rollFakeClient) SetAppRelease(_, release string) error {
	f.step("set " + release)
	return nil
}

// newRoll is an update of a plugin API with two jobs. The service name leads to
// a job of the old release, as it does until the new ones are up.
func newRoll(t *testing.T) (in *Installer, fc *rollFakeClient, m *Manifest, root string, addNew func(http.HandlerFunc)) {
	t.Helper()
	shortWait(t)
	in, meta, m, root, _ := newMetaFixture(t, "", nil)
	m.Kind = KindResourceProvider
	m.Provider = &Provider{Name: "demo", URL: "http://demo-plugin.discoverd/databases"}
	meta.prevForm = &ct.Formation{Processes: map[string]int{"web": 2}}
	fc = &rollFakeClient{metaFakeClient: meta}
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
		if r.URL.Host == "demo-plugin.discoverd" {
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

func TestUpdateWithoutANewJobKeepsTheOldRelease(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"never starts": nil,
		"never ready":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
	} {
		t.Run(name, func(t *testing.T) {
			in, fc, m, root, addNew := newRoll(t)
			if handler != nil {
				addNew(handler)
			}
			err := in.deploy(root, m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: true}, &ct.Artifact{ID: "art-1"}, map[string]string{"SINGLETON": "false"})
			if err == nil || !strings.Contains(err.Error(), "did not become ready") {
				t.Fatalf("err %v, steps %v", err, fc.steps)
			}
			if got, want := strings.Join(fc.steps, ", "), "start rel-new, set rel-new, start rel-old, set rel-old, stop rel-new"; got != want {
				t.Fatalf("steps %s, want %s", got, want)
			}
			if fc.meta[MetaPluginRef] != "v1" {
				t.Fatalf("ref %s", fc.meta[MetaPluginRef])
			}
		})
	}
}

func TestUpdateStopsNothingWhenTheOldFormationIsUnknown(t *testing.T) {
	in, fc, m, root, _ := newRoll(t)
	fc.formErr = errors.New("controller is down")
	err := in.deploy(root, m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: true}, &ct.Artifact{ID: "art-1"}, map[string]string{"SINGLETON": "false"})
	if err == nil || len(fc.steps) != 0 || fc.meta[MetaPluginRef] != "v1" {
		t.Fatalf("err %v, steps %v, ref %s", err, fc.steps, fc.meta[MetaPluginRef])
	}
}

func TestUpdateRetiresTheOldReleaseWhenANewJobServes(t *testing.T) {
	in, fc, m, root, addNew := newRoll(t)
	started := time.Now()
	time.AfterFunc(20*time.Millisecond, func() {
		addNew(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "demo-plugin.discoverd" {
				t.Errorf("host %q", r.Host)
			}
			if time.Since(started) < 60*time.Millisecond {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fc.step("new " + r.Method + " " + r.URL.Path)
		})
	})
	if err := in.deploy(root, m, &Resolved{Input: "demo", Ref: "v2"}, InstallOptions{Update: true}, &ct.Artifact{ID: "art-1"}, map[string]string{"SINGLETON": "false"}); err != nil {
		t.Fatalf("%v, steps %v", err, fc.steps)
	}
	if got, want := strings.Join(fc.steps, ", "), "start rel-new, set rel-new, new GET /ping, stop rel-old, new POST /cluster/upgrades"; got != want {
		t.Fatalf("steps %s, want %s", got, want)
	}
}
