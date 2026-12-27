package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/resname"
)

// NEW-148: flynn has no rules of its own for this engine. The names come from
// the manifest in the meta of the plugin's app. Without them the record keeps
// no URL, as before, and only the external ID is deprovisioned.
func (s *S) TestProvisionOfAnEngineFromAManifest(c *C) {
	for _, described := range []bool{true, false} {
		typ := "new148-" + strings.ToLower(random.String(6))
		word := strings.ToUpper(strings.ReplaceAll(typ, "-", "_"))
		env := ""
		if described {
			env = fmt.Sprintf(`,"env":{"prefix":"FLYNN_%s_","conventional":"%s_URL","client":["FLYNN_%s_TRUSTED_CERT"]}`, word, word, word)
		}
		s.createTestApp(c, &ct.App{Name: typ + "-plugin", Meta: map[string]string{
			"flynn-plugin":         "true",
			plugin.MetaPluginAddon: fmt.Sprintf(`{"type":%q,"backend":"resource","verbs":["create","attach","detach","destroy"]%s}`, typ, env),
		}})
		instance := typ + "-harbor-48291"
		url := "amqps://u:p@leader." + instance + ".discoverd:5671"
		var deleted []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == "DELETE" {
				id := req.URL.Query().Get("id")
				deleted = append(deleted, id)
				if described && id != instance {
					w.WriteHeader(404) // the plugin's API restarted
				}
				return
			}
			fmt.Fprintf(w, `{"id":"/things/%s","env":{"FLYNN_%s":%q,"%s_URL":%q,"FLYNN_%s_TRUSTED_CERT":"PEM","%s_ADMIN_URL":"https://u:p@admin"}}`,
				typ, word, instance, word, url, word, word)
		}))
		defer srv.Close()
		p := s.createTestProvider(c, &ct.Provider{URL: fmt.Sprintf("http://%s/things/%s", srv.Listener.Addr(), typ), Name: typ})
		app := s.createTestApp(c, &ct.App{Name: typ + "-app"})

		res, err := s.c.ProvisionResource(&ct.ResourceReq{ProviderID: p.ID, Apps: []string{app.ID}})
		c.Assert(err, IsNil)
		urls := map[string]string{}
		for k, v := range res.Env {
			if strings.HasSuffix(k, "_URL") {
				urls[k] = v
			}
		}
		c.Assert(res.Env["FLYNN_"+word], Equals, instance)
		c.Assert(res.Env["FLYNN_"+word+"_TRUSTED_CERT"], Equals, "PEM")
		if !described {
			c.Assert(urls, HasLen, 0)
			_, err = s.c.DeleteResource(p.ID, res.ID)
			c.Assert(err, IsNil)
			c.Assert(deleted, DeepEquals, []string{"/things/" + typ})
			continue
		}
		c.Assert(urls, HasLen, 2, Commentf("%v", res.Env))
		c.Assert(urls[word+"_URL"], Equals, url)
		for k, v := range urls {
			c.Assert(v, Equals, url)
			c.Assert(k == word+"_URL" || strings.HasPrefix(k, "FLYNN_"+word+"_"), Equals, true, Commentf(k))
		}
		_, err = s.c.DeleteResource(p.ID, res.ID)
		c.Assert(err, IsNil)
		c.Assert(deleted, DeepEquals, []string{"/things/" + typ, instance})
	}
}

// engineWord is a new engine for one test: its type and the start of its
// variables without FLYNN_.
func engineWord() (typ, word string) {
	typ = "new148-" + strings.ToLower(random.String(6))
	return typ, strings.ToUpper(strings.ReplaceAll(typ, "-", "_"))
}

func (s *S) createEnginePlugin(c *C, typ, word string) *ct.App {
	return s.createTestApp(c, &ct.App{Name: typ + "-plugin", Meta: map[string]string{
		plugin.MetaPlugin: "true",
		plugin.MetaPluginAddon: fmt.Sprintf(`{"type":%q,"backend":"resource","verbs":["create","attach","detach","destroy"],`+
			`"env":{"prefix":"FLYNN_%s_","conventional":"%s_URL","client":["FLYNN_%s_TRUSTED_CERT"]}}`, typ, word, word, word),
	}})
}

// The controller cannot store the second resource: its external ID is taken.
// The instance is deprovisioned by its name when the plugin does not know the
// external ID.
func (s *S) TestRollbackOfAnEngineFromAManifest(c *C) {
	typ, word := engineWord()
	s.createEnginePlugin(c, typ, word)
	n := 0
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "DELETE" {
			id := req.URL.Query().Get("id")
			deleted = append(deleted, id)
			if strings.HasPrefix(id, "/") {
				w.WriteHeader(404)
			}
			return
		}
		n++
		fmt.Fprintf(w, `{"id":"/things/same","env":{"FLYNN_%s":"%s-harbor-4829%d","%s_URL":"amqps://u:p@h:1"}}`, word, typ, n, word)
	}))
	defer srv.Close()
	p := s.createTestProvider(c, &ct.Provider{URL: fmt.Sprintf("http://%s/things/%s", srv.Listener.Addr(), typ), Name: typ})
	_, err := s.c.ProvisionResource(&ct.ResourceReq{ProviderID: p.ID})
	c.Assert(err, IsNil)
	_, err = s.c.ProvisionResource(&ct.ResourceReq{ProviderID: p.ID})
	c.Assert(err, NotNil)
	c.Assert(deleted, DeepEquals, []string{"/things/same", typ + "-harbor-48292"})
}

// Without the list of the plugins the controller does not know the names of the
// variables. A record without a URL can never be attached, so it asks the
// plugin for nothing.
func (s *S) TestProvisionAndDeleteNeedTheListOfThePlugins(c *C) {
	typ, word := engineWord()
	s.createEnginePlugin(c, typ, word)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls = append(calls, req.Method)
		fmt.Fprintf(w, `{"id":"/things/%d","env":{"FLYNN_%s":"%s-harbor-48291","%s_URL":"amqps://u:p@h:1"}}`, len(calls), word, typ, word)
	}))
	defer srv.Close()
	p := s.createTestProvider(c, &ct.Provider{URL: fmt.Sprintf("http://%s/things/%s", srv.Listener.Addr(), typ), Name: typ})
	res, err := s.c.ProvisionResource(&ct.ResourceReq{ProviderID: p.ID})
	c.Assert(err, IsNil)
	c.Assert(calls, DeepEquals, []string{"POST"})

	const conns = 2
	cs := s.newCountingServer(c, conns)
	defer cs.close()
	var held []*pgx.Conn
	for range conns {
		conn, err := cs.pool.Acquire()
		c.Assert(err, IsNil)
		c.Assert(conn.Deallocate("app_list_plugins"), IsNil)
		_, err = conn.Prepare("app_list_plugins", "SELECT 1/(SELECT 0)")
		c.Assert(err, IsNil)
		held = append(held, conn)
	}
	for _, conn := range held {
		cs.pool.Release(conn)
	}
	for method, path := range map[string]string{"POST": "", "DELETE": "/" + res.ID} {
		code, body, _ := cs.do(c, method, "/providers/"+p.ID+"/resources"+path, authKey, "{}")
		c.Assert(code, Equals, http.StatusServiceUnavailable, Commentf("%s: %s", method, body))
		c.Assert(strings.Contains(body, "cannot read the installed plugins"), Equals, true, Commentf(body))
	}
	c.Assert(calls, DeepEquals, []string{"POST"})
	_, err = s.c.GetResource(p.ID, res.ID)
	c.Assert(err, IsNil)
}

// In hosted mode a tenant does not see a provider without tenant_safe. An
// operator can attach one of its add-ons to the tenant's app. The CLI then needs
// the names of its variables: a detach of one of two add-ons took the CA that
// the other one needs. Only the names are in the catalog, and only for a user
// with such an app.
func (s *S) TestHostedCatalogHasTheNamesOfAnAttachedAddon(c *C) {
	typ, word := engineWord()
	pluginApp := s.createEnginePlugin(c, typ, word)
	p := s.createTestProvider(c, &ct.Provider{URL: "https://" + typ + ".example.com", Name: typ})
	user := func(name string) (string, *ct.App) {
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw-"+name, false)
		return s.signUser(c, u.ID, nil), s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + u.ID})
	}
	tok, app := user(typ + "-a")
	otherTok, _ := user(typ + "-b")
	catalog := func(tok string) (string, *plugin.Catalog) {
		code, body := s.scopedStatus(c, http.MethodGet, tok, "/plugin-catalog", "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		var cat plugin.Catalog
		c.Assert(json.Unmarshal([]byte(body), &cat), IsNil)
		return body, &cat
	}
	names := resname.Engine{Prefix: "FLYNN_" + word + "_", Instance: []string{"FLYNN_" + word}, URL: word + "_URL", Client: []string{"FLYNN_" + word + "_TRUSTED_CERT"}}
	uses := func(cat *plugin.Catalog) bool {
		for _, e := range cat.Engines() {
			if e.Prefix == names.Prefix {
				c.Assert(e, DeepEquals, names)
				return true
			}
		}
		return false
	}
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	defer func() { c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil) }()

	body, _ := catalog(tok)
	c.Assert(strings.Contains(body, word), Equals, false, Commentf(body))

	external := "/things/" + random.UUID()
	secret := "amqps://" + random.String(12)
	c.Assert(s.api.resourceRepo.Add(&ct.Resource{ProviderID: p.ID, ExternalID: external, Apps: []string{app.ID}, Env: map[string]string{"FLYNN_" + word: "x", word + "_URL": secret}}), IsNil)
	body, cat := catalog(tok)
	c.Assert(uses(cat), Equals, true, Commentf(body))
	c.Assert(cat.AddonByType(typ), IsNil)
	for _, hidden := range []string{typ, pluginApp.ID, p.ID, p.URL, external, secret, app.ID} {
		c.Assert(strings.Contains(body, hidden), Equals, false, Commentf("%s is in %s", hidden, body))
	}
	body, _ = catalog(otherTok)
	c.Assert(strings.Contains(body, word), Equals, false, Commentf(body))

	// An operator sees the type as before.
	cat, err := plugin.LoadCatalog(s.c)
	c.Assert(err, IsNil)
	c.Assert(cat.AddonByType(typ), NotNil)
	c.Assert(cat.AttachedEnv, HasLen, 0)

	// So does a tenant of a cluster of its own.
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil)
	body, cat = catalog(tok)
	c.Assert(cat.AddonByType(typ), NotNil)
	c.Assert(uses(cat), Equals, true)
	c.Assert(strings.Contains(body, "attached_env"), Equals, false)
}

// An older flynn-host installed two plugins with the same names. The first one
// keeps them, so a record of the second has no URL that the first would own.
func (s *S) TestProvisionUsesTheNamesOfTheFirstPlugin(c *C) {
	typ, word := engineWord()
	s.createEnginePlugin(c, typ, word)
	second := typ + "-b"
	s.createTestApp(c, &ct.App{Name: second + "-plugin", Meta: map[string]string{
		plugin.MetaPlugin:      "true",
		plugin.MetaPluginAddon: fmt.Sprintf(`{"type":%q,"backend":"resource","verbs":["create"],"env":{"prefix":"FLYNN_%s_B_","conventional":"%s_B_URL"}}`, second, word, word),
	}})
	for name, want := range map[string]bool{typ: true, second: false} {
		w := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			fmt.Fprintf(rw, `{"id":"/things/%s","env":{"FLYNN_%s":"%s-harbor-48291","%s_URL":"amqps://u:p@h:1"}}`, name, w, name, w)
		}))
		p := s.createTestProvider(c, &ct.Provider{URL: fmt.Sprintf("http://%s/things/%s", srv.Listener.Addr(), name), Name: name})
		res, err := s.c.ProvisionResource(&ct.ResourceReq{ProviderID: p.ID})
		srv.Close()
		c.Assert(err, IsNil)
		c.Assert(res.Env[w+"_URL"] != "", Equals, want, Commentf("%s: %v", name, res.Env))
	}
}

// An older flynn-host installed two plugins with one type. The first one has it,
// for the CLI and for the controller (NEW-166).
func (s *S) TestTheFirstPluginHasTheType(c *C) {
	typ, _ := engineWord()
	add := func(name, backend, provider string) string {
		return s.createTestApp(c, &ct.App{Name: name + "-plugin", Meta: map[string]string{
			plugin.MetaPlugin:      "true",
			plugin.MetaPluginAddon: fmt.Sprintf(`{"type":%q,"backend":%q,"verbs":["create"],"provider":%q,"api":"http://%s.discoverd/addon"}`, typ, backend, provider, name),
		}}).Name
	}
	first := add(typ, "resource", typ)
	second := add(typ+"-ha", "resource", typ+"-ha")
	for provider, want := range map[string]string{typ: first, typ + "-ha": second} {
		spec, _, err := s.api.addonForProvider(&ct.Provider{Name: provider})
		c.Assert(err, IsNil)
		c.Assert(spec, NotNil)
		c.Assert(spec.App, Equals, want)
	}
	cat, err := plugin.LoadCatalog(s.c)
	c.Assert(err, IsNil)
	c.Assert(cat.AddonByType(typ).App, Equals, first)

	typ, _ = engineWord()
	first = add(typ, "plugin", "")
	add(typ+"-ha", "plugin", "")
	spec, err := s.api.pluginAddonByType(typ)
	c.Assert(err, IsNil)
	c.Assert(spec.App, Equals, first)
	specs, err := s.api.pluginBackendAddons()
	c.Assert(err, IsNil)
	n := 0
	for _, spec := range specs {
		if spec.Type == typ {
			n++
		}
	}
	c.Assert(n, Equals, 1)
}

// hiddenAddon is an add-on type of a new plugin that a hosted tenant does not
// see. It returns the word that its variables have.
func (s *S) hiddenAddon(c *C) (*ct.Provider, string) {
	typ, word := engineWord()
	s.createEnginePlugin(c, typ, word)
	return s.createTestProvider(c, &ct.Provider{URL: "https://" + typ + ".example.com", Name: typ}), word
}

func (s *S) attachHidden(c *C, p *ct.Provider, word string, app *ct.App) *ct.Resource {
	r := &ct.Resource{ProviderID: p.ID, ExternalID: "/things/" + random.UUID(), Apps: []string{app.ID}, Env: map[string]string{"FLYNN_" + word: "x"}}
	c.Assert(s.api.resourceRepo.Add(r), IsNil)
	return r
}

// NEW-172: the names of an add-on are for a caller who may list the resources of
// the app, as GET /apps/:id/resources does. Any other permission on the app is
// not enough.
func (s *S) TestHostedCatalogNamesNeedResourcesRead(c *C) {
	p, word := s.hiddenAddon(c)
	_, other := s.hiddenAddon(c)
	tag := random.String(6)
	user := func(name string) *ct.User {
		return s.createLoginUser(c, name+"-"+tag+"@flynn.test", name+"-"+tag, "pw-"+name, false)
	}
	owner, stranger, viewer := user("n172-owner"), user("n172-stranger"), user("n172-viewer")
	app := s.createTestApp(c, &ct.App{Name: "n172-" + tag, OwnerAccount: "user:" + owner.ID})
	res := s.attachHidden(c, p, word, app)
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	defer func() { c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil) }()

	check := func(what string, u *ct.User, want bool, perms ...string) {
		var grants []*api.AppGrant
		if len(perms) > 0 {
			grants = []*api.AppGrant{{AppId: app.ID, Permissions: perms}}
		}
		tok := s.signUser(c, u.ID, grants)
		code, body := s.scopedStatus(c, http.MethodGet, tok, "/plugin-catalog", "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		c.Assert(strings.Contains(body, word), Equals, want, Commentf("%s: %s", what, body))
		c.Assert(strings.Contains(body, other), Equals, false, Commentf("%s: %s", what, body))
		// The rule is the one of the list of the resources.
		code, _ = s.scopedStatus(c, http.MethodGet, tok, "/apps/"+app.ID+"/resources", "")
		c.Assert(code == http.StatusOK, Equals, want, Commentf("%s: resources %d", what, code))
	}
	check("the owner", owner, true)
	check("a stranger", stranger, false)
	// A type that the tenant sees has its names there.
	c.Assert(s.hc.db.Exec("UPDATE providers SET tenant_safe = true WHERE provider_id = $1", p.ID), IsNil)
	_, body := s.scopedStatus(c, http.MethodGet, s.signUser(c, owner.ID, nil), "/plugin-catalog", "")
	c.Assert(strings.Contains(body, word), Equals, true, Commentf(body))
	c.Assert(strings.Contains(body, "attached_env"), Equals, false, Commentf(body))
	c.Assert(s.hc.db.Exec("UPDATE providers SET tenant_safe = false WHERE provider_id = $1", p.ID), IsNil)
	for perm, want := range map[string]bool{
		"app:resources:read": true, "app:resources:write": true, "app:read": true, "app:write": true, "app:admin": true,
		"app:logs:read": false, "app:team:read": false, "app:env:read": false, "app:deploy": true, "app:routes:write": false,
	} {
		check(perm, viewer, want, perm)
	}
	c.Assert(s.api.tenancy.TransferApp(app.ID, "user:"+stranger.ID), IsNil)
	check("the old owner", owner, false)
	check("the new owner", stranger, true)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", app.ID), IsNil)
	check("a deleted app", viewer, false, "app:read")
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = NULL WHERE app_id = $1", app.ID), IsNil)
	check("the app again", viewer, true, "app:read")

	names := func(what string, want bool) {
		_, body := s.scopedStatus(c, http.MethodGet, s.signUser(c, stranger.ID, nil), "/plugin-catalog", "")
		c.Assert(strings.Contains(body, word), Equals, want, Commentf("%s: %s", what, body))
	}
	_, err := s.api.resourceRepo.RemoveApp(res.ID, app.ID)
	c.Assert(err, IsNil)
	names("after a detach", false)
	res = s.attachHidden(c, p, word, app)
	names("a new add-on", true)
	c.Assert(s.hc.db.Exec("UPDATE resources SET deleted_at = now() WHERE resource_id = $1", res.ID), IsNil)
	names("a deleted add-on", false)
}

// NEW-167: one query finds the add-ons of the caller, for any number of hidden
// types, and it does not read the add-ons of other tenants.
func (s *S) TestHostedCatalogNamesQueryCount(c *C) {
	tag := random.String(6)
	u := s.createLoginUser(c, "n167-"+tag+"@flynn.test", "n167-"+tag, "pw-n167", false)
	app := s.createTestApp(c, &ct.App{Name: "n167-" + tag, OwnerAccount: "user:" + u.ID})
	stranger := s.createTestApp(c, &ct.App{Name: "n167-other-" + tag, OwnerAccount: "user:" + random.UUID()})
	tok := s.signUser(c, u.ID, nil)
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	defer func() { c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil) }()
	cs := s.newCountingServer(c, 5)
	defer cs.close()

	var words []string
	count := func(want int) (queries, rows int) {
		cs.counter.reset()
		code, body, _ := cs.do(c, http.MethodGet, "/plugin-catalog", tok, "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		names := 0
		for _, word := range words {
			if strings.Contains(body, "FLYNN_"+word+"_") {
				names++
			}
		}
		c.Assert(names, Equals, want, Commentf(body))
		for _, q := range cs.counter.snapshot() {
			rows += q.rows
		}
		return cs.counter.count(), rows
	}
	add := func(n int) {
		for range n {
			p, word := s.hiddenAddon(c)
			words = append(words, word)
			s.attachHidden(c, p, word, app)
			s.attachHidden(c, p, word, app)
			for range 5 {
				s.attachHidden(c, p, word, stranger)
			}
		}
	}
	add(1)
	one, rows := count(1)
	add(2)
	three, moreRows := count(3)
	c.Assert(three, Equals, one)
	// Each type adds its plugin app, its provider and itself.
	c.Assert(moreRows-rows, Equals, 2*3)
}

// A grant can name an app by something that is not an id. It is no app here: it
// must not end the list of the others, and it must not fail the query.
func (s *S) TestAttachedProvidersSkipsWhatIsNoID(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "n167-ids-" + random.String(6)})
	other := s.createTestApp(c, &ct.App{Name: "n167-ids-" + random.String(6)})
	p, word := s.hiddenAddon(c)
	q, otherWord := s.hiddenAddon(c)
	s.attachHidden(c, p, word, app)
	s.attachHidden(c, q, otherWord, other)
	for _, bad := range []string{"", "app-1", "}", app.ID + "," + other.ID, "*"} {
		got, err := s.api.resourceRepo.AttachedProviders([]string{bad, app.ID}, []string{p.ID, q.ID})
		c.Assert(err, IsNil, Commentf("%q", bad))
		c.Assert(got, DeepEquals, map[string]bool{p.ID: true}, Commentf("%q", bad))
	}
	got, err := s.api.resourceRepo.AttachedProviders([]string{"app-1"}, []string{p.ID})
	c.Assert(err, IsNil)
	c.Assert(got, HasLen, 0)
}
