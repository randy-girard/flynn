package dashres

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/controller/authz"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// fakeUser is the controller as the dashboard user. It has one release per app.
type fakeUser struct {
	prov      *ct.Resource
	releases  map[string]*ct.Release
	created   map[string]*ct.Release
	resources map[string][]*ct.Resource
	refuse    string // an app whose release the user may not read
	listErr   error
	calls     []string
}

func (f *fakeUser) call(parts ...string) { f.calls = append(f.calls, strings.Join(parts, " ")) }

func (f *fakeUser) ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error) {
	f.call("provision", req.ProviderID, strings.Join(req.Apps, ","))
	return f.prov, nil
}

func (f *fakeUser) DeleteResource(provider, id string) (*ct.Resource, error) {
	f.call("delete", provider, id)
	return &ct.Resource{ID: id}, nil
}

func (f *fakeUser) DeleteResourceApp(provider, id, app string) (*ct.Resource, error) {
	f.call("unbind", provider, id, app)
	return &ct.Resource{ID: id}, nil
}

func (f *fakeUser) GetAppRelease(app string) (*ct.Release, error) {
	if app == f.refuse {
		return nil, errors.New("403")
	}
	if rel := f.releases[app]; rel != nil {
		return rel, nil
	}
	return nil, controller.ErrNotFound
}

func (f *fakeUser) CreateRelease(app string, r *ct.Release) error {
	r.ID = "next-" + app
	if f.created == nil {
		f.created = map[string]*ct.Release{}
	}
	f.created[r.ID] = r
	return nil
}

func (f *fakeUser) SetAppRelease(app, id string) error {
	f.call("set", app)
	f.releases[app] = f.created[id]
	return nil
}

func (f *fakeUser) CreateDeployment(app, id string) (*ct.Deployment, error) {
	f.call("deploy", app)
	f.releases[app] = f.created[id]
	return &ct.Deployment{}, nil
}

func (f *fakeUser) AppResourceList(app string) ([]*ct.Resource, error) {
	return f.resources[app], f.listErr
}

const pem = "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----"

// A primary and its follower, attached to shop (their owner) and to report.
func pair() (*fakeUser, *ct.Resource, *ct.Resource) {
	primary := &ct.Resource{ID: "res-p", OwnerApp: "shop", Apps: []string{"shop", "report"}, Env: map[string]string{
		"DATABASE_URL": "postgres://p/db", "FLYNN_POSTGRES": "postgresql-amber-10001",
		"FLYNN_POSTGRES_ROLE": "primary", "FLYNN_POSTGRES_TLS_ENABLED": "true",
	}}
	follower := &ct.Resource{ID: "res-f", OwnerApp: "shop", Apps: []string{"shop", "report"}, Env: map[string]string{
		"FLYNN_POSTGRESQL_BLUE_URL": "postgres://f/db", "FLYNN_POSTGRES": "postgresql-blue-10002",
		"FLYNN_POSTGRES_ROLE": "follower", "FLYNN_POSTGRES_LEADER": "postgresql-amber-10001", "FLYNN_POSTGRES_TLS_ENABLED": "true",
	}}
	env := func() map[string]string {
		return map[string]string{
			"DATABASE_URL": "postgres://p/db", "FLYNN_POSTGRESQL_BLUE_URL": "postgres://f/db",
			"FLYNN_POSTGRES": "postgresql-amber-10001", "FLYNN_POSTGRES_ROLE": "follower",
			"FLYNN_POSTGRES_LEADER": "postgresql-amber-10001", "FLYNN_POSTGRES_TLS_ENABLED": "true",
			"OWN": "kept",
		}
	}
	both := []*ct.Resource{primary, follower}
	return &fakeUser{
		releases: map[string]*ct.Release{
			"shop":   {ID: "s1", ArtifactIDs: []string{"img"}, Env: env()},
			"report": {ID: "r1", ArtifactIDs: []string{"img"}, Env: env()},
		},
		resources: map[string][]*ct.Resource{"shop": both, "report": both},
	}, primary, follower
}

func TestProvisionSetsTheEnvOnTheApp(t *testing.T) {
	f := &fakeUser{releases: map[string]*ct.Release{"shop": {Env: map[string]string{"OWN": "kept"}}},
		prov: &ct.Resource{ID: "res-1", Env: map[string]string{"FLYNN_REDIS": "redis-amber-10001", "REDIS_URL": "redis://a"}}}
	res, err := Provision(f, "redis", "shop")
	if err != nil || res.ID != "res-1" {
		t.Fatal(res, err)
	}
	// An app without an image has no jobs to start.
	if want := []string{"provision redis shop", "set shop"}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls %q", f.calls)
	}
	env := f.releases["shop"].Env
	if len(env) != 3 || env["OWN"] != "kept" || env["REDIS_URL"] != "redis://a" { // and its FLYNN_REDIS_<COLOR>_URL
		t.Errorf("env %v", env)
	}
}

func TestDestroyFollowerKeepsPrimarySharedEnv(t *testing.T) {
	f, primary, follower := pair()
	if err := Destroy(f, "postgres", follower, App("shop", ""), "postgresql-blue-10002", "postgresql-blue-10002"); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"OWN": "kept"}
	for k, v := range primary.Env {
		want[k] = v
	}
	for _, app := range []string{"shop", "report"} {
		if got := f.releases[app].Env; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: env %v", app, got)
		}
	}
	if want := []string{"delete postgres res-f", "deploy shop", "deploy report"}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls %q", f.calls)
	}
}

// The user may not change every app that was attached. The others are done.
func TestDestroyNamesTheAppThatKeepsTheEnv(t *testing.T) {
	f, primary, _ := pair()
	f.resources = nil
	primary.Apps = []string{"shop", "other", "report", "without-a-release"}
	f.refuse = "other"
	err := Destroy(f, "postgres", primary, App("shop", ""), "res-p")
	if !errors.Is(err, ErrEnvLeft) || !strings.Contains(err.Error(), "deleted the resource, but its env is still on app other") || strings.Contains(err.Error(), "report") {
		t.Fatalf("got %v", err)
	}
	for _, app := range []string{"shop", "report"} {
		if _, ok := f.releases[app].Env["DATABASE_URL"]; ok {
			t.Errorf("%s: env %v", app, f.releases[app].Env)
		}
	}
}

// Without the list nobody knows which keys the primary needs.
func TestDestroyKeepsTheEnvWhenTheAddOnsAreUnknown(t *testing.T) {
	f, _, follower := pair()
	f.listErr = errors.New("503")
	err := Destroy(f, "postgres", follower, App("shop", ""), "res-f")
	if err == nil || !strings.Contains(err.Error(), "its env is still on app shop") || f.releases["shop"].Env["FLYNN_POSTGRES_TLS_ENABLED"] != "true" {
		t.Fatalf("%v, env %v", err, f.releases["shop"].Env)
	}
}

func TestDetachChangesOnlyTheAppThatAsks(t *testing.T) {
	f, _, follower := pair()
	if err := Detach(f, "postgres", follower, App("report", "report")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"unbind postgres res-f report", "deploy report"}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls %q", f.calls)
	}
	if env := f.releases["report"].Env; env["FLYNN_POSTGRES_ROLE"] != "primary" || env["FLYNN_POSTGRESQL_BLUE_URL"] != "" || env["DATABASE_URL"] == "" {
		t.Errorf("env %v", env)
	}
}

// MergeAttachment copies trimmed values onto the app.
// After a promote two resources name one instance, each with a login of its
// own. The one that an app gives up must not stay in its env (NEW-65).
func TestDetachRemovesTheLoginOfOneOfTwo(t *testing.T) {
	const host = "@leader.mysql-amber-10001.discoverd:3306/db"
	kept := &ct.Resource{ID: "res-a", OwnerApp: "shop", Apps: []string{"shop", "report"}, Env: map[string]string{
		"FLYNN_MYSQL": "mysql-amber-10001", "FLYNN_MYSQL_BLUE_URL": "mysql://a:1" + host, "DATABASE_URL": "mysql://a:1" + host}}
	gone := &ct.Resource{ID: "res-b", OwnerApp: "shop", Apps: []string{"shop", "report"}, Env: map[string]string{
		"FLYNN_MYSQL": "mysql-amber-10001", "FLYNN_MYSQL_GREEN_URL": "mysql://b:2" + host, "DATABASE_URL": "mysql://b:2" + host}}
	f := &fakeUser{
		releases: map[string]*ct.Release{"report": {ID: "r1", Env: map[string]string{"OWN": "kept",
			"FLYNN_MYSQL": "mysql-amber-10001", "FLYNN_MYSQL_BLUE_URL": "mysql://a:1" + host,
			"FLYNN_MYSQL_GREEN_URL": "mysql://b:2" + host, "DATABASE_URL": "mysql://b:2" + host}}},
		resources: map[string][]*ct.Resource{"report": {kept, gone}},
	}
	if err := Detach(f, "mysql", gone, App("report", "report")); err != nil {
		t.Fatal(err)
	}
	env := f.releases["report"].Env
	for k, v := range env {
		if strings.Contains(v, "b:2") {
			t.Errorf("%s still has the login", k)
		}
	}
	if env["FLYNN_MYSQL_BLUE_URL"] == "" || env["OWN"] != "kept" {
		t.Errorf("lost: %v", env)
	}
}

func TestDetachRemovesACertificate(t *testing.T) {
	res := &ct.Resource{ID: "r", OwnerApp: "shop", Env: map[string]string{"FLYNN_KAFKA_TRUSTED_CERT": pem + "\n"}}
	f := &fakeUser{releases: map[string]*ct.Release{"report": {Env: map[string]string{"FLYNN_KAFKA_TRUSTED_CERT": pem}}}}
	if err := Detach(f, "kafka", res, App("report", "")); err != nil {
		t.Fatal(err)
	}
	if env := f.releases["report"].Env; len(env) != 0 {
		t.Errorf("env %v", env)
	}
}

func TestRefusals(t *testing.T) {
	f, primary, _ := pair()
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"detach by the owner", Detach(f, "p", primary, App("shop", "")), ErrOwnerDetach},
		{"destroy by another app", Destroy(f, "p", primary, App("report", ""), "res-p"), ErrNotOwner},
		{"destroy without a confirmation", Destroy(f, "p", primary, App("shop", ""), "", ""), ErrConfirm},
		{"destroy with another name", Destroy(f, "p", primary, App("shop", ""), "res-f", "postgresql-amber-10001"), ErrConfirm},
		{"no client", Destroy(nil, "p", primary, App("shop", ""), "res-p"), ErrNoClient},
	} {
		if !errors.Is(tc.err, tc.want) {
			t.Errorf("%s: %v", tc.name, tc.err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q", f.calls)
	}
	if _, err := UserController(" "); !errors.Is(err, ErrNoToken) {
		t.Errorf("no token: %v", err)
	}
	for perm, want := range map[string][2]bool{"app:admin": {true, true}, "*": {true, true}, "app:write": {true, false}, "app:read": {false, false}} {
		if got := [2]bool{CanManage([]string{perm}), CanAdmin([]string{perm})}; got != want {
			t.Errorf("%s: %v", perm, got)
		}
	}
}

// The dashboard stores what a team role stands for, and not its name: an Admin comes
// without app:admin (NEW-155).
func TestTeamRolesAsTheDashboardSendsThem(t *testing.T) {
	expanded := func(role string) (perms []string) {
		for p := range authz.ExpandAppPermissions([]string{role}) {
			if p != role {
				perms = append(perms, p)
			}
		}
		return perms
	}
	for role, want := range map[string]struct{ manage, admin bool }{
		authz.PermAppRead:   {},
		authz.PermAppDeploy: {},
		authz.PermAppWrite:  {manage: true},
		authz.PermAppAdmin:  {manage: true, admin: true},
	} {
		for form, perms := range map[string][]string{"by name": {role}, "expanded": expanded(role)} {
			if m, a := CanManage(perms), CanAdmin(perms); m != want.manage || a != want.admin {
				t.Errorf("%s %s %v: manage %v, admin %v", role, form, perms, m, a)
			}
		}
	}
	if CanManage([]string{authz.PermAppResourcesWrite}) || CanAdmin([]string{authz.PermAppTeamWrite}) || CanManage(nil) {
		t.Error("one grant of a role is not the role")
	}
	for _, all := range []string{"*", "cluster:admin"} {
		if !CanManage([]string{all}) || !CanAdmin([]string{all}) {
			t.Errorf("%s", all)
		}
	}
}

// catalogUser is a cluster with a datastore plugin that flynn has no rules for.
type catalogUser struct {
	*fakeUser
	catalog string
	err     error
	reads   int
}

func (f *catalogUser) GetPluginCatalog(out interface{}) error {
	f.reads++
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.catalog), out)
}

const rabbitCatalog = `{"commands":[],"addons":[{"type":"rabbitmq","backend":"resource","env":
	{"prefix":"FLYNN_RABBITMQ_","conventional":"RABBITMQ_URL","client":["FLYNN_RABBITMQ_TRUSTED_CERT"]}}]}`

func rabbits(app string) (*catalogUser, *ct.Resource, *ct.Resource) {
	res := func(id, color string) *ct.Resource {
		return &ct.Resource{ID: id, OwnerApp: "shop", Apps: []string{"shop"}, Env: map[string]string{
			"FLYNN_RABBITMQ": "rabbitmq-" + id + "-11111", "FLYNN_RABBITMQ_" + color + "_URL": "amqps://" + id, "FLYNN_RABBITMQ_TRUSTED_CERT": pem,
		}}
	}
	a, b := res("a", "AMBER"), res("b", "BLUE")
	return &catalogUser{catalog: rabbitCatalog, fakeUser: &fakeUser{
		releases: map[string]*ct.Release{app: {Env: map[string]string{
			"OWN": "kept", "FLYNN_RABBITMQ_AMBER_URL": "amqps://a", "FLYNN_RABBITMQ_BLUE_URL": "amqps://b", "FLYNN_RABBITMQ_TRUSTED_CERT": pem,
		}}},
		resources: map[string][]*ct.Resource{app: {a, b}},
	}}, a, b
}

// NEW-148: the dashboard of a new datastore plugin set nothing on the app and
// gave no error, and a detach took the CA that the other add-on needs.
func TestEngineFromAManifest(t *testing.T) {
	f := &catalogUser{catalog: rabbitCatalog, fakeUser: &fakeUser{
		releases: map[string]*ct.Release{"shop": {Env: map[string]string{"OWN": "kept"}}},
		prov: &ct.Resource{ID: "a", Env: map[string]string{
			"FLYNN_RABBITMQ": "rabbitmq-a-11111", "RABBITMQ_URL": "amqps://a", "FLYNN_RABBITMQ_AMBER_URL": "amqps://a", "FLYNN_RABBITMQ_TRUSTED_CERT": pem,
		}},
	}}
	if _, err := Provision(f, "rabbitmq", "shop"); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"OWN": "kept", "RABBITMQ_URL": "amqps://a", "FLYNN_RABBITMQ_AMBER_URL": "amqps://a", "FLYNN_RABBITMQ_TRUSTED_CERT": pem}
	if got := f.releases["shop"].Env; !reflect.DeepEqual(got, want) {
		t.Errorf("provision: %v", got)
	}

	want = map[string]string{"OWN": "kept", "FLYNN_RABBITMQ_AMBER_URL": "amqps://a", "FLYNN_RABBITMQ_TRUSTED_CERT": pem}
	f, _, b := rabbits("report")
	if err := Detach(f, "rabbitmq", b, App("report", "")); err != nil {
		t.Fatal(err)
	}
	if got := f.releases["report"].Env; !reflect.DeepEqual(got, want) {
		t.Errorf("detach: %v", got)
	}
	f, _, b = rabbits("shop")
	if err := Destroy(f, "rabbitmq", b, App("shop", ""), "b"); err != nil {
		t.Fatal(err)
	}
	if got := f.releases["shop"].Env; !reflect.DeepEqual(got, want) {
		t.Errorf("destroy: %v", got)
	}
}

// Without the names nothing is changed. After a provision the error says that
// the resource is there.
func TestEngineFromAManifestNeedsTheCatalog(t *testing.T) {
	down := errors.New("controller is down")
	f, _, b := rabbits("report")
	f.err = down
	if err := Detach(f, "rabbitmq", b, App("report", "")); !errors.Is(err, down) || len(f.calls) != 0 {
		t.Errorf("detach: %v, calls %q", err, f.calls)
	}
	f, _, b = rabbits("shop")
	f.err = down
	if err := Destroy(f, "rabbitmq", b, App("shop", ""), "b"); !errors.Is(err, down) || len(f.calls) != 0 {
		t.Errorf("destroy: %v, calls %q", err, f.calls)
	}
	f.prov = b
	if _, err := Provision(f, "rabbitmq", "shop"); !errors.Is(err, down) || !strings.Contains(err.Error(), "created resource b") {
		t.Errorf("provision: %v", err)
	}
	// flynn knows the names of its own engines.
	p, _, follower := pair()
	known := &catalogUser{fakeUser: p, err: down}
	if err := Detach(known, "postgres", follower, App("report", "")); err != nil || known.reads != 0 {
		t.Errorf("postgres: %v, %d reads", err, known.reads)
	}
}

// NEW-172: without the names Provision set nothing and gave no error, and a
// detach took the CA that the other add-on needs.
func TestEngineThatTheCatalogDoesNotHave(t *testing.T) {
	for what, tc := range map[string]struct {
		catalog string
		err     error
	}{
		"no catalog":                {rabbitCatalog, controller.ErrNotFound},
		"no access":                 {rabbitCatalog, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode}},
		"no names in the manifest":  {`{"commands":[],"addons":[{"type":"rabbitmq","backend":"resource"}]}`, nil},
		"plugin not in the catalog": {`{"commands":[]}`, nil},
	} {
		check := func(call string, f *catalogUser, app string, err error, want ...string) {
			t.Helper()
			if !errors.Is(err, plugin.ErrNoEngine) {
				t.Errorf("%s: %s: %v", what, call, err)
			}
			if !reflect.DeepEqual(f.calls, want) {
				t.Errorf("%s: %s: calls %q", what, call, f.calls)
			}
			if f.releases[app].Env["OWN"] != "kept" || len(f.created) != 0 {
				t.Errorf("%s: %s: changed %v", what, call, f.releases[app])
			}
		}
		f, _, b := rabbits("report")
		f.catalog, f.err = tc.catalog, tc.err
		check("detach", f, "report", Detach(f, "rabbitmq", b, App("report", "")))

		f, _, b = rabbits("shop")
		f.catalog, f.err = tc.catalog, tc.err
		check("destroy", f, "shop", Destroy(f, "rabbitmq", b, App("shop", ""), "b"))

		f.prov = b
		_, err := Provision(f, "rabbitmq", "shop")
		check("provision", f, "shop", err, "provision rabbitmq shop")
		if err != nil && !strings.Contains(err.Error(), "created resource b") {
			t.Errorf("%s: %v", what, err)
		}
	}
	// A client that cannot ask for the catalog.
	f, _, b := rabbits("report")
	if err := Detach(f.fakeUser, "rabbitmq", b, App("report", "")); !errors.Is(err, plugin.ErrNoEngine) {
		t.Errorf("no client for the catalog: %v", err)
	}
}
