package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	. "github.com/flynn/go-check"
	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
	"github.com/randy-girard/flynn/pkg/tlscert"
	router "github.com/randy-girard/flynn/router/types"
)

// CORE-112: the app "broken" has a release, a route, a sink and a managed certificate that do not
// decrypt. The app "good" deploys, scales and gets its routes.
func (s *S) TestAnUnreadableSecretStopsNoOtherApp(c *C) {
	const dbname = "controllertest_unreadable_api"
	setup := setupTestDB(c, dbname)
	c.Assert(data.MigrateDB(setup), IsNil)
	setup.Close()
	file := filepath.Join(c.MkDir(), "keys")
	os.Setenv("SECRETS_KEY_FILE", file)
	defer os.Unsetenv("SECRETS_KEY_FILE")
	key, err := secretbox.NewMasterKey()
	c.Assert(err, IsNil)
	c.Assert(os.WriteFile(file, secretbox.Keys{key}.Encode(), 0600), IsNil)
	db := secretsPool(c, dbname)
	defer db.Close()
	stop, err := data.StartSecrets(db, "web", logger)
	c.Assert(err, IsNil)
	defer stop()
	hc := s.hc
	hc.db = db
	handler, _, api := appHandler(hc)
	api.hostedCheck = func() error { return nil }
	defer api.Shutdown()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	newClient := func() *v1controller.Client {
		return &v1controller.Client{Client: &httpclient.Client{URL: srv.URL, Key: authKey, HTTP: srv.Client()}}
	}
	client, marking := newClient(), newClient()
	marking.MarkUnreadable()
	st, err := client.EnableSecrets(key.ID())
	c.Assert(err, IsNil)
	for i := 0; st.State != ct.SecretsOn && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
		st, err = client.GetSecrets()
		c.Assert(err, IsNil)
	}
	c.Assert(st.State, Equals, ct.SecretsOn)

	image := &ct.Artifact{Type: ct.ArtifactTypeFlynn, URI: "https://example.com/image.json",
		RawManifest: (&ct.ImageManifest{Type: ct.ImageManifestTypeV1}).RawManifest()}
	c.Assert(client.CreateArtifact(image), IsNil)
	type fixture struct {
		app     *ct.App
		release *ct.Release
		route   *router.Route
		sink    *ct.Sink
	}
	add := func(name string) *fixture {
		f := &fixture{app: &ct.App{Name: name}}
		c.Assert(client.CreateApp(f.app), IsNil)
		f.release = &ct.Release{ArtifactIDs: []string{image.ID}, Env: map[string]string{"NAME": name}, Processes: map[string]ct.ProcessType{"web": {}}}
		c.Assert(client.CreateRelease(f.app.ID, f.release), IsNil)
		c.Assert(client.SetAppRelease(f.app.ID, f.release.ID), IsNil)
		c.Assert(client.PutFormation(&ct.Formation{AppID: f.app.ID, ReleaseID: f.release.ID, Processes: map[string]int{"web": 1}}), IsNil)
		cert, err := tlscert.Generate([]string{name + ".example.com"})
		c.Assert(err, IsNil)
		f.route = router.HTTPRoute{Service: name + "-web", Domain: name + ".example.com",
			Certificate: &router.Certificate{Cert: cert.Cert, Key: cert.PrivateKey}}.ToRoute()
		c.Assert(client.CreateRoute(f.app.ID, f.route), IsNil)
		config := json.RawMessage(`{"url":"syslog://` + name + `.example.com:514"}`)
		f.sink = &ct.Sink{Kind: ct.SinkKindSyslog, Config: &config}
		c.Assert(client.CreateSink(f.sink), IsNil)
		return f
	}
	broken, good, addon := add("broken"), add("good"), add("with-store")
	provider := &ct.Provider{Name: "store", URL: "http://store.discoverd"}
	c.Assert(client.CreateProvider(provider), IsNil)
	resource := &ct.Resource{ID: random.UUID(), ProviderID: provider.ID, ExternalID: "/1", Env: map[string]string{"A": "b"}, Apps: []string{addon.app.ID}}
	c.Assert(client.PutResource(resource), IsNil)
	for _, sql := range []string{
		`UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = '` + good.release.ID + `') WHERE release_id = '` + broken.release.ID + `'`,
		`UPDATE certificates SET key = (SELECT key FROM certificates WHERE id = '` + good.route.Certificate.ID + `') WHERE id = '` + broken.route.Certificate.ID + `'`,
		`UPDATE sinks SET config = (SELECT config FROM sinks WHERE sink_id = '` + good.sink.ID + `') WHERE sink_id = '` + broken.sink.ID + `'`,
		`UPDATE resources SET env = (SELECT env FROM releases WHERE release_id = '` + good.release.ID + `')`,
	} {
		c.Assert(db.Exec(sql), IsNil)
	}
	c.Assert(db.Exec(`INSERT INTO managed_certificates (domain, route_id, status, cert, key) VALUES
		('managed.example.com', $1, 'issued', 'cert', (SELECT key FROM certificates WHERE id = $2))`, broken.route.ID, good.route.Certificate.ID), IsNil)

	const failed = "unknown_error: Something went wrong" // the log has the reason
	// Who does not know the mark gets the error, and no row without its secret.
	_, err = client.FormationListActive()
	c.Assert(err, ErrorMatches, failed)
	_, err = client.RouteList()
	c.Assert(err, ErrorMatches, failed)
	_, err = client.ListSinks()
	c.Assert(err, ErrorMatches, failed)
	_, err = client.ListManagedCertificates()
	c.Assert(err, ErrorMatches, failed)
	// Asking for one row is an error with the mark too.
	_, err = marking.GetRelease(broken.release.ID)
	c.Assert(err, ErrorMatches, failed)
	_, err = marking.GetExpandedFormation(broken.app.ID, broken.release.ID)
	c.Assert(err, ErrorMatches, failed)

	formation := func(ef *ct.ExpandedFormation) {
		if ef.App.ID == broken.app.ID {
			c.Assert(ef.Unreadable, Matches, ".*cannot decrypt releases.env.*")
			c.Assert(ef.Release.Env, IsNil)
			return
		}
		if ef.App.ID == addon.app.ID {
			c.Assert(ef.Unreadable, Matches, ".*cannot decrypt resources.env.*")
			c.Assert(ef.DiscoverdAllow, IsNil)
			c.Assert(ef.Release.Env["NAME"], Equals, "with-store")
			return
		}
		c.Assert(ef.Unreadable, Equals, "")
		c.Assert(ef.Release.Env["NAME"], Equals, "good")
	}
	formations, err := marking.FormationListActive()
	c.Assert(err, IsNil)
	c.Assert(formations, HasLen, 3)
	for _, ef := range formations {
		formation(ef)
	}
	routes, err := marking.RouteList()
	c.Assert(err, IsNil)
	c.Assert(routes, HasLen, 3)
	for _, r := range routes {
		if r.ID == broken.route.ID {
			c.Assert(r.Unreadable, Matches, ".*cannot decrypt certificates.key.*")
			c.Assert(r.Certificate, IsNil)
			continue
		}
		c.Assert(r.Unreadable, Equals, "")
		c.Assert(r.Certificate.Key, Not(Equals), "")
	}
	sinks, err := marking.ListSinks()
	c.Assert(err, IsNil)
	c.Assert(sinks, HasLen, 3)
	for _, sink := range sinks {
		c.Assert(sink.Unreadable != "", Equals, sink.ID == broken.sink.ID)
		c.Assert(sink.Config == nil, Equals, sink.ID == broken.sink.ID)
	}
	for _, list := range []func() ([]*ct.ManagedCertificate, error){
		marking.ListManagedCertificates,
		func() ([]*ct.ManagedCertificate, error) {
			return marking.ListExpiringManagedCertificates(time.Now().Add(time.Hour))
		},
	} {
		certs, err := list()
		c.Assert(err, IsNil)
		for _, cert := range certs {
			c.Assert(cert.Unreadable, Matches, ".*cannot decrypt managed_certificates.key.*")
		}
	}

	// The streams: first the list, then what happens.
	updates := make(chan *ct.ExpandedFormation, 10)
	stream, err := marking.StreamFormations(nil, updates)
	c.Assert(err, IsNil)
	defer stream.Close()
	next := func() *ct.ExpandedFormation {
		select {
		case ef, ok := <-updates:
			c.Assert(ok, Equals, true, Commentf("the stream ended: %v", stream.Err()))
			return ef
		case <-time.After(10 * time.Second):
			c.Fatal("no formation")
			return nil
		}
	}
	for ef := next(); ef.App != nil; ef = next() {
		formation(ef)
	}
	second := &ct.Release{ArtifactIDs: []string{image.ID}, Env: map[string]string{"NAME": "good"}, Processes: map[string]ct.ProcessType{"web": {}}}
	c.Assert(client.CreateRelease(good.app.ID, second), IsNil)
	for _, f := range []*ct.Formation{
		{AppID: good.app.ID, ReleaseID: second.ID, Processes: map[string]int{"web": 2}},
		{AppID: addon.app.ID, ReleaseID: addon.release.ID, Processes: map[string]int{"web": 3}},
	} {
		c.Assert(client.PutFormation(f), IsNil)
		ef := next()
		c.Assert(ef.Release.ID, Equals, f.ReleaseID)
		formation(ef)
		c.Assert(ef.Processes["web"], Equals, f.Processes["web"])
	}
	err = client.PutFormation(&ct.Formation{AppID: broken.app.ID, ReleaseID: broken.release.ID, Processes: map[string]int{"web": 3}})
	c.Assert(err, ErrorMatches, failed)
	sinkUpdates := make(chan *ct.Sink, 10)
	sinkStream, err := marking.StreamSinks(nil, sinkUpdates)
	c.Assert(err, IsNil)
	defer sinkStream.Close()
	for i := 0; i < 3; i++ {
		sink := <-sinkUpdates
		c.Assert(sink != nil && sink.ID != "", Equals, true, Commentf("%v", sinkStream.Err()))
		c.Assert(sink.Unreadable != "", Equals, sink.ID == broken.sink.ID)
	}
	certUpdates := make(chan *ct.ManagedCertificate, 10)
	certStream, err := marking.StreamManagedCertificates(nil, certUpdates)
	c.Assert(err, IsNil)
	defer certStream.Close()
	cert := <-certUpdates
	c.Assert(cert != nil && cert.Unreadable != "", Equals, true, Commentf("%v", certStream.Err()))

	// Only the one who asks gets the report, because it opens every value.
	st, err = client.GetSecrets()
	c.Assert(err, IsNil)
	c.Assert(st.Unreadable, IsNil)
	c.Assert(client.Get("/secrets?check=true", &st), IsNil)
	c.Assert(st.State, Equals, ct.SecretsOn)
	c.Assert(st.Unreadable, HasLen, 5)
	c.Assert(st.Unreadable[0].Name, Equals, "broken")
}
