package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/flynn/go-check"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/random"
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
