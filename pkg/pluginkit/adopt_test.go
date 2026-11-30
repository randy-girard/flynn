package pluginkit

import (
	"errors"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// fakeApps is a controller holding two instance apps: "old" named orig-1
// (the resource name) and "new" named temp-2 (its replacement).
type fakeApps struct {
	apps       []*ct.App
	releases   map[string]*ct.Release // by release id
	current    map[string]string      // app id -> release id
	formations map[string]*ct.Formation
	scaled     []scaleCall
	failSet    bool
	failScale  string // release id whose scale-up fails
	created    *ct.Release
}

type scaleCall struct {
	app, release string
	procs        map[string]int
	tags         map[string]map[string]string
}

func (f *fakeApps) GetApp(id string) (*ct.App, error) {
	for _, a := range f.apps {
		if a.ID == id || a.Name == id {
			return a, nil
		}
	}
	return nil, ct.ErrNotFound
}

func (f *fakeApps) UpdateApp(app *ct.App) error {
	for _, a := range f.apps {
		if a != app && a.Name == app.Name {
			return errors.New("name taken")
		}
	}
	return nil
}

func (f *fakeApps) GetAppRelease(id string) (*ct.Release, error) {
	a, err := f.GetApp(id)
	if err != nil {
		return nil, err
	}
	if r := f.releases[f.current[a.ID]]; r != nil {
		return r, nil
	}
	return nil, ct.ErrNotFound
}

func (f *fakeApps) GetFormation(appID, relID string) (*ct.Formation, error) {
	if fm := f.formations[appID+"/"+relID]; fm != nil {
		return fm, nil
	}
	return nil, ct.ErrNotFound
}

func (f *fakeApps) CreateRelease(appID string, rel *ct.Release) error {
	rel.ID = "rel-rewritten"
	f.releases[rel.ID] = rel
	f.created = rel
	return nil
}

func (f *fakeApps) SetAppRelease(appID, relID string) error {
	if f.failSet && relID == "rel-rewritten" {
		return errors.New("boom")
	}
	f.current[appID] = relID
	return nil
}

func (f *fakeApps) ScaleAppRelease(appID, relID string, o ct.ScaleOptions) error {
	f.scaled = append(f.scaled, scaleCall{appID, relID, o.Processes, o.Tags})
	if f.failScale == relID && total(o.Processes) > 0 {
		return errors.New("scale failed")
	}
	return nil
}

func total(p map[string]int) int {
	n := 0
	for _, v := range p {
		n += v
	}
	return n
}

func (f *fakeApps) app(id string) *ct.App {
	a, _ := f.GetApp(id)
	return a
}

// last scale of app per release.
func (f *fakeApps) lastScale(app, rel string) map[string]int {
	var out map[string]int
	for _, s := range f.scaled {
		if s.app == app && s.release == rel {
			out = s.procs
		}
	}
	return out
}

func newFakeApps(env map[string]string) *fakeApps {
	return &fakeApps{
		apps: []*ct.App{{ID: "old", Name: "orig-1"}, {ID: "new", Name: "temp-2"}},
		releases: map[string]*ct.Release{
			"rel-old": {ID: "rel-old", Processes: map[string]ct.ProcessType{"db": {Service: "orig-1"}}},
			"rel-new": {ID: "rel-new", Env: env, Processes: map[string]ct.ProcessType{"db": {Service: "temp-2", Args: []string{"--name", "temp-2"}}}},
		},
		current: map[string]string{"old": "rel-old", "new": "rel-new"},
	}
}

func testAdoption() Adoption {
	timeout := time.Minute
	return Adoption{
		ProcessName:  "db",
		DefaultScale: ct.ScaleOptions{Processes: map[string]int{"db": 1}, Timeout: &timeout, NoWait: true},
	}
}

var (
	prevID = Identity{App: "orig-1", ServiceHost: "leader.orig-1.discoverd"}
	nextID = Identity{App: "temp-2", ServiceHost: "leader.temp-2.discoverd"}
)

func TestAdoptMovesReplacementOntoOriginalName(t *testing.T) {
	f := newFakeApps(map[string]string{"DB_NAME": "temp-2", "DB_HOST": "leader.temp-2.discoverd"})
	retired, adopted, err := testAdoption().Adopt(f, prevID, nextID)
	if err != nil {
		t.Fatal(err)
	}
	if retired != "orig-1-retired1" || f.app("old").Name != retired {
		t.Fatalf("retired %q, old app %q", retired, f.app("old").Name)
	}
	if f.app("new").Name != "orig-1" || adopted.App != "orig-1" || adopted.ServiceHost != "leader.orig-1.discoverd" {
		t.Fatalf("new app %q adopted %+v", f.app("new").Name, adopted)
	}
	rel := f.created
	if rel.Env["DB_NAME"] != "orig-1" || rel.Env["DB_HOST"] != "leader.orig-1.discoverd" {
		t.Fatalf("env %v", rel.Env)
	}
	if p := rel.Processes["db"]; p.Service != "orig-1" || p.Args[1] != "orig-1" {
		t.Fatalf("process %+v", p)
	}
	if f.releases["rel-new"].Env["DB_NAME"] != "temp-2" || f.releases["rel-new"].Processes["db"].Args[1] != "temp-2" {
		t.Fatal("the running release must not be modified in place")
	}
	if f.current["new"] != "rel-rewritten" {
		t.Fatalf("current %v", f.current)
	}
}

// RES-08: after the rename the replacement runs on the rewritten release
// with its original process counts and tags, else one process.
func TestAdoptRestartsReplacement(t *testing.T) {
	f := newFakeApps(nil)
	if _, _, err := testAdoption().Adopt(f, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	last := f.scaled[len(f.scaled)-1]
	if last.app != "new" || last.release != "rel-rewritten" || last.procs["db"] != 1 {
		t.Fatalf("last scale %+v (all %+v)", last, f.scaled)
	}
	if f.lastScale("old", "rel-old")["db"] != 0 {
		t.Fatalf("old app must be stopped: %+v", f.scaled)
	}

	f = newFakeApps(nil)
	tags := map[string]map[string]string{"db": {"disk": "ssd"}}
	f.formations = map[string]*ct.Formation{"new/rel-new": {Processes: map[string]int{"db": 3}, Tags: tags}}
	if _, _, err := testAdoption().Adopt(f, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	last = f.scaled[len(f.scaled)-1]
	if last.procs["db"] != 3 || last.tags["db"]["disk"] != "ssd" {
		t.Fatalf("original count and tags: %+v", last)
	}
}

func TestAdoptRollsBackOnError(t *testing.T) {
	f := newFakeApps(nil)
	f.formations = map[string]*ct.Formation{"old/rel-old": {Processes: map[string]int{"db": 2}}}
	f.failSet = true
	retired, adopted, err := testAdoption().Adopt(f, prevID, nextID)
	if err == nil {
		t.Fatal("expected error")
	}
	if retired != "" || adopted != nextID {
		t.Fatalf("retired %q adopted %+v", retired, adopted)
	}
	if f.app("old").Name != "orig-1" || f.app("new").Name != "temp-2" {
		t.Fatalf("names must go back: %s %s", f.app("old").Name, f.app("new").Name)
	}
	if f.lastScale("old", "rel-old")["db"] != 2 || f.lastScale("new", "rel-new")["db"] != 1 {
		t.Fatalf("both apps must be scaled back up: %+v", f.scaled)
	}
}

// A failed last check (redis/mysql switchover) undoes everything, including
// the replacement now running on the rewritten release under the original
// service name.
func TestAdoptVerifyFailureUndoesEverything(t *testing.T) {
	f := newFakeApps(nil)
	ad := testAdoption()
	var seen Identity
	ad.Verify = func(id Identity) error {
		seen = id
		return errors.New("not writable")
	}
	if _, _, err := ad.Adopt(f, prevID, nextID); err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("err %v", err)
	}
	if seen.App != "orig-1" || seen.ServiceHost != "leader.orig-1.discoverd" {
		t.Fatalf("verify saw %+v", seen)
	}
	if f.lastScale("new", "rel-rewritten")["db"] != 0 {
		t.Fatalf("the rewritten release must be stopped again: %+v", f.scaled)
	}
	if f.current["new"] != "rel-new" || f.app("old").Name != "orig-1" || f.app("new").Name != "temp-2" {
		t.Fatalf("current %v names %s %s", f.current, f.app("old").Name, f.app("new").Name)
	}
	if f.lastScale("old", "rel-old")["db"] != 1 || f.lastScale("new", "rel-new")["db"] != 1 {
		t.Fatalf("both apps must be up again: %+v", f.scaled)
	}
}

func TestAdoptRollsBackWhenScaleUpFails(t *testing.T) {
	f := newFakeApps(nil)
	f.failScale = "rel-rewritten"
	if _, _, err := testAdoption().Adopt(f, prevID, nextID); err == nil {
		t.Fatal("expected error")
	}
	if f.lastScale("new", "rel-rewritten")["db"] != 0 || f.lastScale("old", "rel-old")["db"] != 1 {
		t.Fatalf("%+v", f.scaled)
	}
}

func testTLS() *AdoptTLS {
	n := 0
	return &AdoptTLS{
		CAEnv: "DB_CA", CertEnv: "DB_CERT", KeyEnv: "DB_KEY",
		Issue: func(app string) (string, string, string, error) {
			n++
			return "ca-for-" + app, "cert-for-" + app, "key-for-" + app, nil
		},
	}
}

// The server certificate names the temporary app, so the adopted release
// gets a new one for the original name and the instance its CA.
func TestAdoptReissuesTLSForTheOriginalName(t *testing.T) {
	f := newFakeApps(map[string]string{"DB_CA": "old-ca", "DB_CERT": "cert-for-temp-2", "DB_KEY": "k"})
	ad := testAdoption()
	ad.TLS = testTLS()
	_, adopted, err := ad.Adopt(f, prevID, nextID)
	if err != nil {
		t.Fatal(err)
	}
	if f.created.Env["DB_CERT"] != "cert-for-orig-1" || f.created.Env["DB_KEY"] != "key-for-orig-1" || adopted.TLSCA != "ca-for-orig-1" {
		t.Fatalf("env %v adopted %+v", f.created.Env, adopted)
	}

	plain, err := ad.RewriteRelease(&ct.Release{Env: map[string]string{"DB_NAME": "temp-2"}}, "temp-2", "orig-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.Env["DB_CERT"]; ok || plain.Env["DB_NAME"] != "orig-1" {
		t.Fatalf("a plaintext release gets no TLS material: %v", plain.Env)
	}
}

// postgres used to set next.TLSCA before the switch had succeeded, so a
// failed adopt left the instance pointing at a CA nothing serves.
func TestAdoptFailureReturnsNextUnchanged(t *testing.T) {
	f := newFakeApps(map[string]string{"DB_CERT": "c"})
	f.failSet = true
	ad := testAdoption()
	ad.TLS = testTLS()
	_, adopted, err := ad.Adopt(f, prevID, nextID)
	if err == nil {
		t.Fatal("expected error")
	}
	if adopted != nextID {
		t.Fatalf("adopted %+v, want next unchanged", adopted)
	}
}

func TestAdoptPicksFreeRetiredName(t *testing.T) {
	f := newFakeApps(nil)
	f.apps = append(f.apps, &ct.App{ID: "older", Name: "orig-1-retired1"})
	retired, _, err := testAdoption().Adopt(f, prevID, nextID)
	if err != nil {
		t.Fatal(err)
	}
	if retired == "orig-1-retired1" || !strings.HasPrefix(retired, "orig-1-retired1-") {
		t.Fatalf("retired %q", retired)
	}
}

func TestAdoptNoOp(t *testing.T) {
	f := newFakeApps(nil)
	for _, tc := range [][2]Identity{
		{{}, nextID},
		{prevID, {}},
		{prevID, prevID},
	} {
		retired, adopted, err := testAdoption().Adopt(f, tc[0], tc[1])
		if err != nil || retired != "" || adopted != tc[1] {
			t.Fatalf("%+v: %q %+v %v", tc, retired, adopted, err)
		}
	}
	if _, _, err := testAdoption().Adopt(nil, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if len(f.scaled) != 0 {
		t.Fatalf("no-op must not touch apps: %+v", f.scaled)
	}
	if _, _, err := testAdoption().Adopt(f, Identity{App: "missing"}, nextID); err == nil {
		t.Fatal("a missing original app is an error")
	}
}
