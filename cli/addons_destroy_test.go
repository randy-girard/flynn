package main

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"testing"
	"time"

	docopt "github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
	router "github.com/randy-girard/flynn/router/types"
)

// addonFakeClient is an in-memory controller for addons:destroy and
// addons:detach: apps (by name and id), their current release env, the
// resources and an ordered log of the writes.
type addonFakeClient struct {
	controller.Client
	provider  *ct.Provider
	apps      map[string]*ct.App // by name
	releases  map[string]*ct.Release
	resources []*ct.Resource
	deleteErr error
	// listErrAfterDelete makes AppResourceList fail once a resource is deleted.
	listErrAfterDelete error
	listErr            error // makes every AppResourceList fail
	routes             []*router.Route
	calls              []string
	nextID             int
}

func newAddonFakeClient() *addonFakeClient {
	return &addonFakeClient{
		provider: &ct.Provider{ID: "prov-mysql", Name: "mysql"},
		apps:     map[string]*ct.App{},
		releases: map[string]*ct.Release{},
	}
}

func (c *addonFakeClient) addApp(name string, env map[string]string) *ct.App {
	app := &ct.App{ID: name + "-id", Name: name, Meta: map[string]string{}}
	c.apps[name] = app
	if env != nil {
		c.releases[app.ID] = &ct.Release{ID: name + "-r0", Env: env}
		app.ReleaseID = name + "-r0"
	}
	return app
}

func (c *addonFakeClient) app(ref string) *ct.App {
	for _, a := range c.apps {
		if a.ID == ref || a.Name == ref {
			return a
		}
	}
	return nil
}

func (c *addonFakeClient) GetApp(ref string) (*ct.App, error) {
	if a := c.app(ref); a != nil {
		cp := *a
		cp.Meta = map[string]string{}
		for k, v := range a.Meta {
			cp.Meta[k] = v
		}
		return &cp, nil
	}
	return nil, controller.ErrNotFound
}

func (c *addonFakeClient) UpdateAppMeta(app *ct.App) error {
	a := c.app(app.ID)
	if a == nil {
		return controller.ErrNotFound
	}
	c.calls = append(c.calls, "meta:"+a.Name)
	a.Meta = app.Meta
	return nil
}

func (c *addonFakeClient) GetAppRelease(ref string) (*ct.Release, error) {
	a := c.app(ref)
	if a == nil {
		return nil, controller.ErrNotFound
	}
	rel, ok := c.releases[a.ID]
	if !ok {
		return nil, controller.ErrNotFound
	}
	cp := *rel
	cp.Env = map[string]string{}
	for k, v := range rel.Env {
		cp.Env[k] = v
	}
	return &cp, nil
}

func (c *addonFakeClient) DeploymentList(string) ([]*ct.Deployment, error) { return nil, nil }

func (c *addonFakeClient) CreateRelease(appID string, rel *ct.Release) error {
	a := c.app(appID)
	if a == nil {
		return controller.ErrNotFound
	}
	c.nextID++
	rel.ID = fmt.Sprintf("%s-r%d", a.Name, c.nextID)
	c.calls = append(c.calls, "release:"+a.Name)
	cp := *rel
	c.releases[a.ID+"/"+rel.ID] = &cp
	return nil
}

func (c *addonFakeClient) SetAppRelease(appID, releaseID string) error {
	a := c.app(appID)
	if a == nil {
		return controller.ErrNotFound
	}
	c.releases[a.ID] = c.releases[a.ID+"/"+releaseID]
	a.ReleaseID = releaseID
	return nil
}

func (c *addonFakeClient) GetProvider(id string) (*ct.Provider, error) {
	if id == c.provider.ID || id == c.provider.Name {
		return c.provider, nil
	}
	return nil, controller.ErrNotFound
}

func (c *addonFakeClient) AppResourceList(ref string) ([]*ct.Resource, error) {
	if c.listErrAfterDelete != nil && c.wrote("delete:") {
		return nil, c.listErrAfterDelete
	}
	if c.listErr != nil {
		return nil, c.listErr
	}
	a := c.app(ref)
	if a == nil {
		return nil, controller.ErrNotFound
	}
	var out []*ct.Resource
	for _, r := range c.resources {
		for _, id := range r.Apps {
			if id == a.ID {
				out = append(out, r)
				break
			}
		}
	}
	return out, nil
}

func (c *addonFakeClient) ResourceListAll() ([]*ct.Resource, error) { return c.resources, nil }

func (c *addonFakeClient) ResourceList(string) ([]*ct.Resource, error) { return c.resources, nil }

func (c *addonFakeClient) ListPluginAddons(string) ([]*ct.PluginAddon, error) { return nil, nil }

func (c *addonFakeClient) DeleteResource(provider, id string) (*ct.Resource, error) {
	c.calls = append(c.calls, "delete:"+id)
	if c.deleteErr != nil {
		return nil, c.deleteErr
	}
	for i, r := range c.resources {
		if r.ID == id {
			c.resources = append(c.resources[:i], c.resources[i+1:]...)
			return r, nil
		}
	}
	return nil, controller.ErrNotFound
}

func (c *addonFakeClient) DeleteResourceApp(provider, id, appID string) (*ct.Resource, error) {
	c.calls = append(c.calls, "unbind:"+id+":"+appID)
	for _, r := range c.resources {
		if r.ID != id {
			continue
		}
		var apps []string
		for _, a := range r.Apps {
			if a != appID {
				apps = append(apps, a)
			}
		}
		r.Apps = apps
		return r, nil
	}
	return nil, controller.ErrNotFound
}

func (c *addonFakeClient) AddResourceApp(provider, id, appID string) (*ct.Resource, error) {
	c.calls = append(c.calls, "bind:"+id+":"+appID)
	for _, r := range c.resources {
		if r.ID == id {
			r.Apps = append([]string{appID}, r.Apps...)
			return r, nil
		}
	}
	return nil, controller.ErrNotFound
}

func (c *addonFakeClient) AppRouteList(string) ([]*router.Route, error) { return c.routes, nil }

func (c *addonFakeClient) CreateRoute(_ string, r *router.Route) error {
	c.calls = append(c.calls, "route:"+r.Service)
	return nil
}

func (c *addonFakeClient) DeleteRoute(_, id string) error {
	c.calls = append(c.calls, "unroute:"+id)
	return nil
}

func (c *addonFakeClient) env(name string) map[string]string {
	return c.releases[c.apps[name].ID].Env
}

func (c *addonFakeClient) wrote(prefix string) bool {
	for _, call := range c.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}

func (c *addonFakeClient) index(call string) int {
	for i, got := range c.calls {
		if got == call {
			return i
		}
	}
	return -1
}

func addonTestCatalog() *plugin.Catalog {
	return &plugin.Catalog{Addons: []plugin.AddonSpec{{
		Type:     "mysql",
		Provider: "mysql",
		Backend:  plugin.BackendResource,
		Verbs:    []string{"create", "attach", "detach", "destroy", "expose", "unexpose"},
		Env:      &plugin.AddonEnv{Prefix: "FLYNN_MYSQL_", Conventional: "DATABASE_URL"},
		Destroy:  &plugin.AddonDestroy{FollowerEnv: []string{"FLYNN_MYSQL_LEADER"}},
	}}}
}

func useAddonTestCatalog(t *testing.T) {
	t.Helper()
	cat := addonTestCatalog()
	prev := fetchPluginCatalog
	fetchPluginCatalog = func() (*plugin.Catalog, error) { return cat, nil }
	t.Cleanup(func() { fetchPluginCatalog = prev })
}

func useApp(t *testing.T, name string) {
	t.Helper()
	prev := flagApp
	flagApp = name
	t.Cleanup(func() { flagApp = prev })
}

func destroyArgs(addon string) *docopt.Args {
	return &docopt.Args{
		String: map[string]string{"<provider>": addon, "<addon>": ""},
		Bool:   map[string]bool{"--yes": true},
	}
}

const (
	mysqlPrimaryURL  = "mysql://a:p@leader.mysql-prairie-90441.discoverd:3306/db"
	mysqlFollowerURL = "mysql://b:q@leader.mysql-pond-58191.discoverd:3306/db"
)

func mysqlPrimary(apps ...string) *ct.Resource {
	return &ct.Resource{
		ID:         "res-primary",
		ProviderID: "prov-mysql",
		OwnerApp:   apps[0],
		Apps:       apps,
		Env: map[string]string{
			"FLYNN_MYSQL":             "mysql-prairie-90441",
			"FLYNN_MYSQL_GREEN_URL":   mysqlPrimaryURL,
			"DATABASE_URL":            mysqlPrimaryURL,
			"FLYNN_MYSQL_ROLE":        "primary",
			"FLYNN_MYSQL_TLS_ENABLED": "true",
		},
	}
}

func mysqlFollower(apps ...string) *ct.Resource {
	return &ct.Resource{
		ID:         "res-follower",
		ProviderID: "prov-mysql",
		OwnerApp:   apps[0],
		Apps:       apps,
		Env: map[string]string{
			"FLYNN_MYSQL":             "mysql-pond-58191",
			"FLYNN_MYSQL_GRAY_URL":    mysqlFollowerURL,
			"FLYNN_MYSQL_ROLE":        "follower",
			"FLYNN_MYSQL_LEADER":      "mysql-prairie-90441",
			"FLYNN_MYSQL_TLS_ENABLED": "true",
		},
	}
}

func primaryAppEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":            mysqlPrimaryURL,
		"FLYNN_MYSQL_GREEN_URL":   mysqlPrimaryURL,
		"FLYNN_MYSQL_ROLE":        "primary",
		"FLYNN_MYSQL_TLS_ENABLED": "true",
		"KEEP":                    "yes",
	}
}

// NEW-36(a): a provider refusal (followers, datastore guard) must leave the
// tenant's env and attachment record as they were.
func TestAddonsDestroyRefusedByProviderKeepsEnv(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	a := c.addApp("shop", primaryAppEnv())
	a.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-primary","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
	c.resources = []*ct.Resource{mysqlPrimary(a.ID)}
	c.deleteErr = errors.New("validation_error: mysql cannot remove a resource while it still has followers: mysql-pond-58191")
	useApp(t, "shop")

	err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c)
	if err == nil || !strings.Contains(err.Error(), "followers") {
		t.Fatalf("want the provider's refusal, got %v", err)
	}
	if c.wrote("release:") || c.wrote("meta:") {
		t.Fatalf("a refused destroy must not touch the app: %v", c.calls)
	}
	if c.env("shop")["FLYNN_MYSQL_GREEN_URL"] != mysqlPrimaryURL {
		t.Fatalf("env changed: %v", c.env("shop"))
	}
}

// NEW-36(a): the env and the attachment record go only after the provider
// accepted the delete.
func TestAddonsDestroyUnsetsEnvAfterProviderAccepts(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	a := c.addApp("shop", primaryAppEnv())
	a.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-primary","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
	c.resources = []*ct.Resource{mysqlPrimary(a.ID)}
	useApp(t, "shop")

	if err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c); err != nil {
		t.Fatal(err)
	}
	del, rel := c.index("delete:res-primary"), c.index("release:shop")
	if del < 0 || rel < 0 || del > rel {
		t.Fatalf("delete must come before the env change: %v", c.calls)
	}
	env := c.env("shop")
	for _, k := range []string{"DATABASE_URL", "FLYNN_MYSQL_GREEN_URL", "FLYNN_MYSQL_ROLE", "FLYNN_MYSQL_TLS_ENABLED"} {
		if _, ok := env[k]; ok {
			t.Fatalf("%s must be unset: %v", k, env)
		}
	}
	if env["KEEP"] != "yes" {
		t.Fatalf("unrelated env lost: %v", env)
	}
	if strings.Contains(c.apps["shop"].Meta[metaAddonAttachments], "res-primary") {
		t.Fatalf("attachment record kept: %v", c.apps["shop"].Meta)
	}
}

// NEW-47: destroying on the owning app also removes the attachment env from
// every other attached app.
func TestAddonsDestroyUnsetsEnvOnAttachedApps(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	owner := c.addApp("shop", primaryAppEnv())
	other := c.addApp("reports", map[string]string{"FLYNN_MYSQL_GREEN_URL": mysqlPrimaryURL, "FLYNN_MYSQL_ROLE": "primary", "OWN": "1"})
	other.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-primary","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
	res := mysqlPrimary(owner.ID, other.ID)
	res.OwnerApp = owner.ID
	c.resources = []*ct.Resource{res}
	useApp(t, "shop")

	if err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c); err != nil {
		t.Fatal(err)
	}
	env := c.env("reports")
	if _, ok := env["FLYNN_MYSQL_GREEN_URL"]; ok {
		t.Fatalf("attached app keeps the URL: %v", env)
	}
	if _, ok := env["FLYNN_MYSQL_ROLE"]; ok {
		t.Fatalf("attached app keeps the role: %v", env)
	}
	if env["OWN"] != "1" {
		t.Fatalf("attached app lost its own env: %v", env)
	}
	if strings.Contains(c.apps["reports"].Meta[metaAddonAttachments], "res-primary") {
		t.Fatalf("attached app keeps the attachment record: %v", c.apps["reports"].Meta)
	}
}

// DATA-72: destroying a follower keeps the shared keys the still-attached
// primary provides and restores the primary's role.
func TestAddonsDestroyFollowerKeepsPrimarySharedEnv(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	env := primaryAppEnv()
	env["FLYNN_MYSQL_GRAY_URL"] = mysqlFollowerURL
	env["FLYNN_MYSQL_ROLE"] = "follower"
	env["FLYNN_MYSQL_LEADER"] = "mysql-prairie-90441"
	a := c.addApp("shop", env)
	c.resources = []*ct.Resource{mysqlPrimary(a.ID), mysqlFollower(a.ID)}
	useApp(t, "shop")

	if err := runAddonsDestroy(destroyArgs("mysql-pond-58191"), c); err != nil {
		t.Fatal(err)
	}
	got := c.env("shop")
	if _, ok := got["FLYNN_MYSQL_GRAY_URL"]; ok {
		t.Fatalf("follower URL kept: %v", got)
	}
	if got["FLYNN_MYSQL_TLS_ENABLED"] != "true" || got["FLYNN_MYSQL_GREEN_URL"] != mysqlPrimaryURL || got["DATABASE_URL"] != mysqlPrimaryURL {
		t.Fatalf("primary's env lost: %v", got)
	}
	if got["FLYNN_MYSQL_ROLE"] != "primary" {
		t.Fatalf("role must come back to the primary's: %v", got)
	}
	if _, ok := got["FLYNN_MYSQL_LEADER"]; ok {
		t.Fatalf("leader kept with no follower left: %v", got)
	}
}

// DATA-68: an app with no release (its resource came from a path that set no
// env) can still destroy its own add-on.
func TestAddonsDestroyAppWithNoRelease(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	a := c.addApp("bare", nil)
	c.resources = []*ct.Resource{mysqlPrimary(a.ID)}
	useApp(t, "bare")

	if err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c); err != nil {
		t.Fatalf("destroy on an app with no release: %v", err)
	}
	if c.index("delete:res-primary") < 0 {
		t.Fatalf("resource not deleted: %v", c.calls)
	}
}

// promotedPair is what mysql:promote mysql-pond-58191 leaves on the app shop:
// the resource of the old primary (GREEN) now names the promoted instance, with
// the login of the old primary, next to the promoted resource (GRAY).
func promotedPair(c *addonFakeClient) (old, promoted *ct.Resource) {
	const url = "mysql://a:p@leader.mysql-pond-58191.discoverd:3306/db"
	a := c.addApp("shop", map[string]string{
		"DATABASE_URL":            url,
		"FLYNN_MYSQL_GREEN_URL":   url,
		"FLYNN_MYSQL_GRAY_URL":    mysqlFollowerURL,
		"FLYNN_MYSQL_ROLE":        "primary",
		"FLYNN_MYSQL_TLS_ENABLED": "true",
		"KEEP":                    "yes",
	})
	a.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-old","env_key":"FLYNN_MYSQL_GREEN_URL"},
		"GRAY":{"addon":"mysql-pond-58191","resource_id":"res-new","env_key":"FLYNN_MYSQL_GRAY_URL"}}`
	old, promoted = mysqlPrimary(a.ID), mysqlFollower(a.ID)
	old.ID, promoted.ID = "res-old", "res-new"
	old.Env["FLYNN_MYSQL"] = "mysql-pond-58191"
	old.Env["DATABASE_URL"], old.Env["FLYNN_MYSQL_GREEN_URL"] = url, url
	promoted.Env["FLYNN_MYSQL_ROLE"] = "primary"
	delete(promoted.Env, "FLYNN_MYSQL_LEADER")
	made := time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)
	later := made.Add(26 * time.Hour)
	old.CreatedAt, promoted.CreatedAt = &made, &later
	c.resources = []*ct.Resource{old, promoted}
	return old, promoted
}

func addonArgs(name string) *docopt.Args {
	return &docopt.Args{String: map[string]string{"<addon>": name}, Bool: map[string]bool{}}
}

// NEW-65: a name that two of the add-ons have is refused by every command that
// takes an add-on, with each ID and what tells them apart. The ID is accepted.
func TestAddonCommandsRefuseAnAmbiguousName(t *testing.T) {
	const name = "mysql-pond-58191"
	for cmd, run := range map[string]func(c *addonFakeClient, ref string) error{
		"destroy": func(c *addonFakeClient, ref string) error { return runAddonsDestroy(destroyArgs(ref), c) },
		"destroy with the provider": func(c *addonFakeClient, ref string) error {
			args := destroyArgs("mysql")
			args.String["<addon>"] = ref
			return runAddonsDestroy(args, c)
		},
		"destroy with no app": func(c *addonFakeClient, ref string) error {
			for _, r := range c.resources {
				r.Apps, r.OwnerApp = nil, ""
			}
			return destroyUnattachedAddon(c, addonTestCatalog(), "", ref)
		},
		"detach": func(c *addonFakeClient, ref string) error {
			flagApp = "reports"
			for _, r := range c.resources {
				r.Apps = append(r.Apps, c.addApp("reports", map[string]string{"OWN": "1"}).ID)
			}
			return runAddonsDetach(detachArgs(ref), c)
		},
		"attach": func(c *addonFakeClient, ref string) error {
			flagApp = "reports"
			c.addApp("reports", map[string]string{"OWN": "1"})
			return runAddonsAttach(addonArgs(ref), c)
		},
		"expose": func(c *addonFakeClient, ref string) error { return runAddonsExpose(addonArgs(ref), c) },
		"unexpose": func(c *addonFakeClient, ref string) error {
			c.routes = []*router.Route{{Type: "tcp", ID: "r1", Service: "mysql-pond-58191", Port: 10001}}
			return runAddonsUnexpose(addonArgs(ref), c)
		},
		"follow": func(c *addonFakeClient, ref string) error {
			_, err := resolvePeerRef(c, "shop", "mysql", ref)
			return err
		},
	} {
		t.Run(cmd, func(t *testing.T) {
			useAddonTestCatalog(t)
			useApp(t, "shop")
			c := newAddonFakeClient()
			promotedPair(c)
			err := run(c, name)
			if err == nil {
				t.Fatalf("took one of two add-ons: %v", c.calls)
			}
			for _, want := range []string{
				name,
				"res-old  on app shop, DATABASE_URL FLYNN_MYSQL_GREEN_URL, created 2026-11-26 09:30 UTC",
				"res-new  on app shop, FLYNN_MYSQL_GRAY_URL, created 2026-11-27 11:30 UTC",
				"ID",
			} {
				if cmd == "destroy with no app" {
					want = strings.Replace(want, "on app shop", "on no app", 1)
				}
				if !strings.Contains(err.Error(), want) {
					t.Errorf("want %q in:\n%v", want, err)
				}
			}
			if len(c.calls) != 0 {
				t.Errorf("a refused command changed something: %v", c.calls)
			}

			c = newAddonFakeClient()
			promotedPair(c)
			flagApp = "shop"
			if err := run(c, "res-old"); err != nil {
				t.Errorf("by ID: %v", err)
			}
		})
	}
}

// NEW-65: after a promote the instance serves both add-ons. Destroying either
// one leaves the app every variable that the instance still answers, and drops
// only the destroyed add-on's own attachment record.
func TestAddonsDestroyOneOfTwoOnTheSameInstanceKeepsTheEnv(t *testing.T) {
	for _, id := range []string{"res-old", "res-new"} {
		t.Run(id, func(t *testing.T) {
			useAddonTestCatalog(t)
			useApp(t, "shop")
			c := newAddonFakeClient()
			promotedPair(c)
			const otherURL = "mysql://c:r@leader.mysql-reef-11111.discoverd:3306/db"
			c.env("shop")["OTHER_URL"] = otherURL
			before := c.env("shop")
			if err := runAddonsDestroy(destroyArgs(id), c); err != nil {
				t.Fatal(err)
			}
			if c.index("delete:"+id) < 0 || len(c.resources) != 1 {
				t.Fatalf("not deleted: %v", c.calls)
			}
			if got := c.env("shop"); !maps.Equal(got, before) {
				t.Fatalf("env changed:\n%v\nwant\n%v", got, before)
			}
			rec := c.apps["shop"].Meta[metaAddonAttachments]
			if strings.Contains(rec, id) || !strings.Contains(rec, c.resources[0].ID) {
				t.Fatalf("attachment record: %s", rec)
			}

			// The instance goes with the last one, and so does every variable
			// that names it, also with the login of the first.
			if err := runAddonsDestroy(destroyArgs("mysql-pond-58191"), c); err != nil {
				t.Fatal(err)
			}
			if got, want := c.env("shop"), map[string]string{"KEEP": "yes", "OTHER_URL": otherURL}; !maps.Equal(got, want) {
				t.Fatalf("env after the last destroy:\n%v\nwant\n%v", got, want)
			}
		})
	}
}

// A follower of the shared instance does not keep one of its two add-ons: the
// instance stays for it. It does keep the last one.
func TestAddonsDestroyOneOfTwoWithAFollower(t *testing.T) {
	useAddonTestCatalog(t)
	useApp(t, "shop")
	c := newAddonFakeClient()
	_, promoted := promotedPair(c)
	follower := mysqlFollower(promoted.OwnerApp)
	follower.Env["FLYNN_MYSQL"], follower.Env["FLYNN_MYSQL_LEADER"] = "mysql-reef-11111", "mysql-pond-58191"
	c.resources = append(c.resources, follower)
	if err := runAddonsDestroy(destroyArgs("res-old"), c); err != nil {
		t.Fatal(err)
	}
	if err := runAddonsDestroy(destroyArgs("res-new"), c); err == nil || !strings.Contains(err.Error(), "mysql-reef-11111") {
		t.Fatalf("the last add-on of an instance with a follower: %v", err)
	}
}

// If the app's other add-ons cannot be read, nothing says which variables they
// still provide: the env stays, and the command says so.
func TestAddonsDestroyKeepsTheEnvWhenTheListFails(t *testing.T) {
	useAddonTestCatalog(t)
	useApp(t, "shop")
	c := newAddonFakeClient()
	promotedPair(c)
	c.listErrAfterDelete = errors.New("controller is restarting")
	before := c.env("shop")
	err := runAddonsDestroy(destroyArgs("res-old"), c)
	if err == nil || !strings.Contains(err.Error(), "restarting") || !strings.Contains(err.Error(), "deleted add-on") {
		t.Fatalf("want the list error, got %v", err)
	}
	if got := c.env("shop"); !maps.Equal(got, before) {
		t.Fatalf("env changed: %v", got)
	}
}

// NEW-65: the record of an attachment has the add-on's ID. detach takes that
// one, also when the add-on has another name by now or shares it.
func TestAddonsDetachUsesTheRecordedID(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	old, _ := promotedPair(c)
	reports := c.addApp("reports", map[string]string{"FLYNN_MYSQL_GREEN_URL": old.Env["FLYNN_MYSQL_GREEN_URL"], "OWN": "1"})
	reports.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-old","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
	for _, r := range c.resources {
		r.Apps = append(r.Apps, reports.ID)
	}
	useApp(t, "reports")
	if err := runAddonsDetach(detachArgs("GREEN"), c); err != nil {
		t.Fatal(err)
	}
	if c.index("unbind:res-old:reports-id") < 0 || c.wrote("unbind:res-new") {
		t.Fatalf("calls %v", c.calls)
	}
	if env := c.env("reports"); env["FLYNN_MYSQL_GREEN_URL"] != "" || env["OWN"] != "1" {
		t.Fatalf("env %v", env)
	}
}

// NEW-65: an app that is attached to both add-ons of one instance gives up one
// login at a time. The other add-on keeps working, and the last one leaves
// nothing of the instance.
func TestAddonsDetachOneOfTwoOnTheSameInstance(t *testing.T) {
	const oldKey, newKey = "FLYNN_MYSQL_GREEN_URL", "FLYNN_MYSQL_GRAY_URL"
	for name, tc := range map[string]struct {
		first, last string
		gone        []string // after the first
	}{
		"old, new by ID":         {"res-old", "res-new", []string{oldKey, "DATABASE_URL"}},
		"new, old by ID":         {"res-new", "res-old", []string{newKey, "COPY_URL"}},
		"old, new by attachment": {"GREEN", "GRAY", []string{oldKey, "DATABASE_URL"}},
		"new, old by attachment": {"GRAY", "GREEN", []string{newKey, "COPY_URL"}},
	} {
		t.Run(name, func(t *testing.T) {
			useAddonTestCatalog(t)
			c := newAddonFakeClient()
			old, promoted := promotedPair(c)
			env := maps.Clone(c.env("shop"))
			env["COPY_URL"] = promoted.Env[newKey]
			reports := c.addApp("reports", env)
			reports.Meta[metaAddonAttachments] = c.apps["shop"].Meta[metaAddonAttachments]
			for _, r := range []*ct.Resource{old, promoted} {
				r.Apps = append(r.Apps, reports.ID)
			}
			useApp(t, "reports")

			want := maps.Clone(env)
			for _, k := range tc.gone {
				delete(want, k)
			}
			out := captureLog(t)
			if err := runAddonsDetach(detachArgs(tc.first), c); err != nil {
				t.Fatal(err)
			}
			sort.Strings(tc.gone)
			if want := "It unset " + strings.Join(tc.gone, ", ") + "."; !strings.Contains(out.String(), want) {
				t.Errorf("output %q does not say %q", out, want)
			}
			if got := c.env("reports"); !maps.Equal(got, want) {
				t.Fatalf("env after the first:\n%v\nwant\n%v", got, want)
			}
			if err := runAddonsDetach(detachArgs(tc.last), c); err != nil {
				t.Fatal(err)
			}
			if got := c.env("reports"); !maps.Equal(got, map[string]string{"KEEP": "yes"}) {
				t.Fatalf("env after the last: %v", got)
			}
			if rec := c.apps["reports"].Meta[metaAddonAttachments]; strings.Contains(rec, "res-") {
				t.Fatalf("attachment record: %s", rec)
			}
			if len(old.Apps) != 1 || len(promoted.Apps) != 1 || c.wrote("delete:") {
				t.Fatalf("bound to %v and %v: %v", old.Apps, promoted.Apps, c.calls)
			}
		})
	}
}

// If the app's other add-ons cannot be read, detach changes nothing.
func TestAddonsDetachStopsWhenTheListFails(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	old, _ := promotedPair(c)
	reports := c.addApp("reports", map[string]string{"FLYNN_MYSQL_GREEN_URL": old.Env["DATABASE_URL"]})
	reports.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-pond-58191","resource_id":"res-old","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
	old.Apps = append(old.Apps, reports.ID)
	useApp(t, "reports")
	c.listErr = errors.New("controller is restarting")
	if err := runAddonsDetach(detachArgs("GREEN"), c); err == nil || !strings.Contains(err.Error(), "restarting") {
		t.Fatalf("want the list error, got %v", err)
	}
	if len(c.calls) != 0 {
		t.Fatalf("something changed: %v", c.calls)
	}
}

// Without a record, the variable's own key says which add-on it is of. Both
// add-ons can have the same URL.
func TestAddonsDetachWithoutARecordTakesTheKeyOwner(t *testing.T) {
	for name, tc := range map[string]struct{ key, unbind string }{
		"GRAY":   {"FLYNN_MYSQL_GRAY_URL", "unbind:res-new:reports-id"},
		"GREEN":  {"FLYNN_MYSQL_GREEN_URL", "unbind:res-old:reports-id"},
		"SHARED": {"SHARED_URL", ""},
	} {
		t.Run(name, func(t *testing.T) {
			useAddonTestCatalog(t)
			c := newAddonFakeClient()
			old, promoted := promotedPair(c)
			promoted.Env["FLYNN_MYSQL_GRAY_URL"] = old.Env["DATABASE_URL"]
			reports := c.addApp("reports", map[string]string{tc.key: old.Env["DATABASE_URL"]})
			for _, r := range c.resources {
				r.Apps = append(r.Apps, reports.ID)
			}
			useApp(t, "reports")
			err := runAddonsDetach(detachArgs(name), c)
			if tc.unbind == "" {
				if err == nil || !strings.Contains(err.Error(), "res-old") || !strings.Contains(err.Error(), "res-new") || len(c.calls) != 0 {
					t.Fatalf("want both IDs, got %v (%v)", err, c.calls)
				}
				return
			}
			if err != nil || c.index(tc.unbind) < 0 || len(c.resources[0].Apps)+len(c.resources[1].Apps) != 3 {
				t.Fatalf("%v: calls %v", err, c.calls)
			}
		})
	}
}

// addons:list shows each attachment on the add-on it is recorded for.
func TestAttachmentNamesOfTwoAddonsWithOneName(t *testing.T) {
	c := newAddonFakeClient()
	old, promoted := promotedPair(c)
	useApp(t, "shop")
	stored, err := loadAddonAttachments(c)
	if err != nil {
		t.Fatal(err)
	}
	for res, want := range map[*ct.Resource]string{old: "GREEN", promoted: "GRAY"} {
		if got := strings.Join(attachmentNamesFor(stored, res, c.env("shop"), "FLYNN_MYSQL_", "DATABASE_URL"), ","); got != want {
			t.Errorf("%s: %s, want %s", res.ID, got, want)
		}
	}
	// A record from before IDs has only the name.
	if got := attachmentNamesFor(map[string]addonAttachment{"AMBER": {Addon: "mysql-pond-58191"}}, old, nil, "", ""); len(got) != 1 {
		t.Errorf("record without an ID: %v", got)
	}
}

// NEW-27: a resource created with --unattached can be destroyed without -a.
func TestAddonsDestroyUnattachedWithoutApp(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	res := mysqlPrimary("x")
	res.Apps = nil
	res.OwnerApp = ""
	res.OwnerAccount = "user:1"
	c.resources = []*ct.Resource{res}
	prevApp, prevRemote := flagApp, flagRemote
	flagApp, flagRemote = "", ""
	t.Cleanup(func() { flagApp, flagRemote = prevApp, prevRemote })
	t.Setenv("FLYNN_APP", "")
	prevNoApp := addonsNoApp
	addonsNoApp = func() bool { return true }
	t.Cleanup(func() { addonsNoApp = prevNoApp })

	if err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c); err != nil {
		t.Fatalf("destroy of an unattached resource with no app: %v", err)
	}
	if c.index("delete:res-primary") < 0 {
		t.Fatalf("resource not deleted: %v", c.calls)
	}
}

// NEW-27: with no app, an attached resource still needs its owning app.
func TestAddonsDestroyWithoutAppRefusesAttachedResource(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	a := c.addApp("shop", primaryAppEnv())
	c.resources = []*ct.Resource{mysqlPrimary(a.ID)}
	prevNoApp := addonsNoApp
	addonsNoApp = func() bool { return true }
	t.Cleanup(func() { addonsNoApp = prevNoApp })

	err := runAddonsDestroy(destroyArgs("mysql-prairie-90441"), c)
	// The name may be that of two add-ons; the ID is always one.
	if err == nil || !strings.Contains(err.Error(), "flynn -a shop addons:destroy res-primary") {
		t.Fatalf("want a hint to use the owning app, got %v", err)
	}
	if c.wrote("delete:") {
		t.Fatalf("nothing may be deleted: %v", c.calls)
	}
}

func detachArgs(name string) *docopt.Args {
	return &docopt.Args{String: map[string]string{"<attachment>": name}}
}

// NEW-47: addons:detach accepts the add-on name (and id) of a resource this
// app is attached to, like addons:attach does.
func TestAddonsDetachByAddonName(t *testing.T) {
	for _, ref := range []string{"mysql-prairie-90441", "res-primary"} {
		t.Run(ref, func(t *testing.T) {
			useAddonTestCatalog(t)
			c := newAddonFakeClient()
			owner := c.addApp("shop", primaryAppEnv())
			other := c.addApp("reports", map[string]string{"FLYNN_MYSQL_GREEN_URL": mysqlPrimaryURL, "FLYNN_MYSQL_ROLE": "primary", "OWN": "1"})
			other.Meta[metaAddonAttachments] = `{"GREEN":{"addon":"mysql-prairie-90441","resource_id":"res-primary","env_key":"FLYNN_MYSQL_GREEN_URL"}}`
			c.resources = []*ct.Resource{mysqlPrimary(owner.ID, other.ID)}
			c.resources[0].OwnerApp = owner.ID
			useApp(t, "reports")

			if err := runAddonsDetach(detachArgs(ref), c); err != nil {
				t.Fatal(err)
			}
			if c.index("unbind:res-primary:reports-id") < 0 {
				t.Fatalf("not unbound: %v", c.calls)
			}
			env := c.env("reports")
			if _, ok := env["FLYNN_MYSQL_GREEN_URL"]; ok {
				t.Fatalf("URL kept: %v", env)
			}
			if env["OWN"] != "1" {
				t.Fatalf("own env lost: %v", env)
			}
			if c.wrote("delete:") {
				t.Fatalf("detach must not delete: %v", c.calls)
			}
		})
	}
}

// The owning app cannot detach its own add-on by name; it destroys it.
func TestAddonsDetachByAddonNameOwnerRefused(t *testing.T) {
	useAddonTestCatalog(t)
	c := newAddonFakeClient()
	owner := c.addApp("shop", primaryAppEnv())
	c.resources = []*ct.Resource{mysqlPrimary(owner.ID)}
	useApp(t, "shop")

	err := runAddonsDetach(detachArgs("mysql-prairie-90441"), c)
	if err == nil || !strings.Contains(err.Error(), "addons:destroy res-primary") {
		t.Fatalf("want a hint to use addons:destroy, got %v", err)
	}
	if c.wrote("unbind:") || c.wrote("release:") {
		t.Fatalf("nothing may change: %v", c.calls)
	}
}

// An ID is never ambiguous, also when another add-on has it as its external ID.
func TestPickResourcePrefersTheID(t *testing.T) {
	list := []*ct.Resource{{ID: "b", ExternalID: "a"}, {ID: "a"}}
	if got, err := pickResource(newAddonFakeClient(), list, "A"); err != nil || got != list[1] {
		t.Fatalf("got %v, %v", got, err)
	}
}
