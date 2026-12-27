package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/api"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/data"
	tu "github.com/randy-girard/flynn/controller/testutils"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/certgen"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	"github.com/randy-girard/flynn/pkg/typeconv"
	cjson "github.com/tent/canonical-json-go"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func init() {
	schemaRoot, _ = filepath.Abs(filepath.Join("..", "schema"))
}

// Hook gocheck up to the "go test" runner
func Test(t *testing.T) { TestingT(t) }

type S struct {
	cc          *tu.FakeCluster
	srv         *httptest.Server
	hc          handlerConfig
	api         *controllerAPI
	c           controller.Client
	flac        *fakeLogAggregatorClient
	caCert      []byte
	tokenSigner *tokensigner.Signer
}

var _ = Suite(&S{})

var authKey = "test"

func setupTestDB(c *C, dbname string) *postgres.DB {
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		c.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	c.Assert(err, IsNil)
	pgxpool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg})
	if err != nil {
		c.Fatal(err)
	}
	return postgres.New(pgxpool, nil)
}

func (s *S) SetUpSuite(c *C) {
	dbname := "controllertest"
	db := setupTestDB(c, dbname)
	if err := data.MigrateDB(db); err != nil {
		c.Fatal(err)
	}

	// reconnect with que statements prepared now that schema is migrated

	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	c.Assert(err, IsNil)
	pgxpool, err := pgx.NewConnPool(pgx.ConnPoolConfig{
		ConnConfig:   cfg,
		AfterConnect: data.PrepareStatements,
	})
	if err != nil {
		c.Fatal(err)
	}
	db = postgres.New(pgxpool, nil)

	ca, err := certgen.Generate(certgen.Params{IsCA: true})
	if err != nil {
		c.Fatal(err)
	}
	s.caCert = []byte(ca.PEM)

	s.flac = newFakeLogAggregatorClient()
	s.cc = tu.NewFakeCluster()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c.Assert(err, IsNil)
	s.tokenSigner = tokensigner.New(priv)
	s.hc = handlerConfig{
		db:               db,
		cc:               s.cc,
		lc:               s.flac,
		keys:             []string{authKey},
		tokenKey:         &priv.PublicKey,
		tokenSigner:      s.tokenSigner,
		tokenMaxValidity: time.Hour,
		caCert:           s.caCert,
	}
	handler, _, api := appHandler(s.hc)
	s.api = api
	// The real hosted guard calls the controller and discoverd, which the
	// suite does not run. Tests of the guard set their own.
	s.api.hostedCheck = func() error { return nil }
	s.srv = httptest.NewServer(handler)
	client, err := controller.NewClient(s.srv.URL, authKey)
	c.Assert(err, IsNil)
	s.c = client
}

func (s *S) SetUpTest(c *C) {
	s.cc.SetHosts(make(map[string]utils.HostClient))
	// Every test signs in from 127.0.0.1; a shared limiter would carry one
	// test's failed logins into the next.
	c.Assert(s.hc.db.Exec(`DELETE FROM login_limits`), IsNil)
	s.api.loginLimiter = newLoginLimiter(defaultLoginLimits())
	s.api.loginLimiter.store = data.NewLoginLimitRepo(s.hc.db)
}

func (s *S) TestBadAuth(c *C) {
	res, err := http.Get(s.srv.URL + "/apps")
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 401)

	req, err := http.NewRequest("GET", s.srv.URL+"/apps", nil)
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey+"wrong")
	res, err = http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 401)
}

// deleteExpectEmpty200 is the HTTP contract the dashboard (and flynn CLI Delete)
// relies on: Flynn DELETE handlers succeed with 200 and no JSON body.
func (s *S) deleteExpectEmpty200(c *C, path string) {
	req, err := http.NewRequest("DELETE", s.srv.URL+path, nil)
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 200)
	body, err := io.ReadAll(res.Body)
	c.Assert(err, IsNil)
	c.Assert(string(body), Equals, "")
}

func (s *S) getJSON(c *C, path string, out interface{}) {
	req, err := http.NewRequest("GET", s.srv.URL+path, nil)
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 200)
	c.Assert(json.NewDecoder(res.Body).Decode(out), IsNil)
}

func (s *S) TestDeleteAppEmptyBody(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "delete-app-empty-body"})
	s.deleteExpectEmpty200(c, "/apps/"+app.ID)
}

func (s *S) createTestApp(c *C, in *ct.App) *ct.App {
	c.Assert(s.c.CreateApp(in), IsNil)
	return in
}

func (s *S) scopedClient(c *C, app *ct.App, perms ...string) controller.Client {
	if len(perms) == 0 {
		perms = []string{"app:routes:write"}
	}
	now := time.Now()
	tok, err := s.tokenSigner.Sign(&api.AccessToken{
		UserEmail:  "scoped@flynn.test",
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
		AppGrants: []*api.AppGrant{
			{AppId: app.ID, Permissions: perms},
			{AppId: app.Name, Permissions: perms},
		},
	})
	c.Assert(err, IsNil)
	client, err := controller.NewClientWithToken(s.srv.URL, tok)
	c.Assert(err, IsNil)
	return client
}

func (s *S) TestCreateApp(c *C) {
	for _, id := range []string{"", random.UUID()} {
		app := s.createTestApp(c, &ct.App{ID: id, Meta: map[string]string{"foo": "bar"}})
		c.Assert(app.Name, Not(Equals), "")
		c.Assert(app.ID, Not(Equals), "")
		if id != "" {
			c.Assert(app.ID, Equals, id)
		}
		c.Assert(app.Meta["foo"], Equals, "bar")

		gotApp, err := s.c.GetApp(app.ID)
		c.Assert(err, IsNil)
		c.Assert(gotApp, DeepEquals, app)

		gotApp, err = s.c.GetApp(app.Name)
		c.Assert(err, IsNil)
		c.Assert(gotApp, DeepEquals, app)

		_, err = s.c.GetApp("fail" + app.ID)
		c.Assert(err, Equals, controller.ErrNotFound)
	}
}

func (s *S) TestCreateAppDefaultGC(c *C) {
	type meta struct {
		in  map[string]string
		out map[string]string
	}
	for _, m := range []meta{
		{
			in:  nil,
			out: map[string]string{"gc.max_inactive_slug_releases": "10"},
		},
		{
			in:  map[string]string{},
			out: map[string]string{"gc.max_inactive_slug_releases": "10"},
		},
		{
			in:  map[string]string{"gc.max_inactive_slug_releases": "20"},
			out: map[string]string{"gc.max_inactive_slug_releases": "20"},
		},
		{
			in:  map[string]string{"foo": "bar"},
			out: map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "10"},
		},
		{
			in:  map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "20"},
			out: map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "20"},
		},
	} {
		app := s.createTestApp(c, &ct.App{Meta: m.in})
		c.Assert(app.Meta, DeepEquals, m.out)
		app, err := s.c.GetApp(app.ID)
		c.Assert(err, IsNil)
		c.Assert(app.Meta, DeepEquals, m.out)
	}
}

func (s *S) TestSystemApp(c *C) {
	app := s.createTestApp(c, &ct.App{Meta: map[string]string{"flynn-system-app": "true"}})
	c.Assert(app.System(), Equals, true)

	app.Meta["flynn-system-app"] = "false"
	c.Assert(s.c.UpdateApp(app), IsNil)
	c.Assert(app.System(), Equals, false)

	delete(app.Meta, "flynn-system-app")
	c.Assert(s.c.UpdateApp(app), IsNil)
	c.Assert(app.System(), Equals, false)
}

func (s *S) TestUpdateApp(c *C) {
	meta := map[string]string{"foo": "bar"}
	app := s.createTestApp(c, &ct.App{Name: "update-app", Meta: meta})
	c.Assert(app.Meta, DeepEquals, meta)

	app = &ct.App{ID: app.ID}
	meta = map[string]string{"foo": "baz", "bar": "foo"}
	app.Meta = meta
	c.Assert(s.c.UpdateApp(app), IsNil)
	c.Assert(app.Meta, DeepEquals, meta)

	app, err := s.c.GetApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(app.Meta, DeepEquals, meta)

	app.Meta = nil
	strategy := "one-by-one"
	app.Strategy = strategy
	c.Assert(s.c.UpdateApp(app), IsNil)
	c.Assert(app.Meta, DeepEquals, meta)
	c.Assert(app.Strategy, Equals, strategy)

	app, err = s.c.GetApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(app.Meta, DeepEquals, meta)
	c.Assert(app.Strategy, Equals, strategy)

	timeout := int32(150)
	app = &ct.App{
		ID:            app.ID,
		DeployTimeout: timeout,
	}
	c.Assert(s.c.UpdateApp(app), IsNil)
	c.Assert(app.Meta, DeepEquals, meta)
	c.Assert(app.Strategy, Equals, strategy)
	c.Assert(app.DeployTimeout, Equals, timeout)

	app, err = s.c.GetApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(app.Meta, DeepEquals, meta)
	c.Assert(app.Strategy, Equals, strategy)
	c.Assert(app.DeployTimeout, Equals, timeout)
}

func (s *S) TestUpdateAppMeta(c *C) {
	meta := map[string]string{"foo": "bar"}
	app := s.createTestApp(c, &ct.App{Name: "update-app-meta", Meta: meta})
	c.Assert(app.Meta, DeepEquals, meta)

	app = &ct.App{ID: app.ID}
	meta = map[string]string{"foo": "baz", "bar": "foo"}
	app.Meta = meta
	c.Assert(s.c.UpdateAppMeta(app), IsNil)
	c.Assert(app.Meta, DeepEquals, meta)

	app = &ct.App{ID: app.ID}
	meta = map[string]string{}
	app.Meta = meta
	c.Assert(s.c.UpdateAppMeta(app), IsNil)
	c.Assert(app.Meta, DeepEquals, meta)

	app, err := s.c.GetApp(app.ID)
	c.Assert(err, IsNil)
	c.Assert(app.Meta, DeepEquals, meta)
}

func (s *S) createTestArtifact(c *C, in *ct.Artifact) *ct.Artifact {
	if in.Type == "" {
		in.Type = ct.ArtifactTypeFlynn
		in.RawManifest = (&ct.ImageManifest{
			Type: ct.ImageManifestTypeV1,
		}).RawManifest()
	}
	if in.URI == "" {
		in.URI = fmt.Sprintf("https://example.com/%s", random.String(8))
	}
	c.Assert(s.c.CreateArtifact(in), IsNil)
	return in
}

func (s *S) TestCreateArtifact(c *C) {
	for i, id := range []string{"", random.UUID()} {
		in := &ct.Artifact{
			ID:   id,
			Type: ct.ArtifactTypeFlynn,
			RawManifest: (&ct.ImageManifest{
				Type: ct.ImageManifestTypeV1,
			}).RawManifest(),
			URI: fmt.Sprintf("https://example.com/manifest%d.json", i),
		}
		out := s.createTestArtifact(c, in)

		c.Assert(out.Type, Equals, in.Type)
		c.Assert(out.RawManifest, DeepEquals, in.RawManifest)
		c.Assert(out.URI, Equals, in.URI)
		c.Assert(out.ID, Not(Equals), "")
		if id != "" {
			c.Assert(out.ID, Equals, id)
		}

		gotArtifact, err := s.c.GetArtifact(out.ID)
		c.Assert(err, IsNil)
		c.Assert(gotArtifact, DeepEquals, out)

		_, err = s.c.GetArtifact("fail" + out.ID)
		c.Assert(err, Equals, controller.ErrNotFound)
	}
}

func (s *S) createTestRelease(c *C, appID string, in *ct.Release) *ct.Release {
	if appID == "" {
		appID = s.createTestApp(c, &ct.App{}).ID
	}
	if len(in.ArtifactIDs) == 0 {
		in.ArtifactIDs = []string{s.createTestArtifact(c, &ct.Artifact{}).ID}
		in.LegacyArtifactID = in.ArtifactIDs[0]
	}
	c.Assert(s.c.CreateRelease(appID, in), IsNil)
	return in
}

func (s *S) TestCreateRelease(c *C) {
	for _, id := range []string{"", random.UUID()} {
		out := s.createTestRelease(c, "", &ct.Release{ID: id})
		if id != "" {
			c.Assert(out.ID, Equals, id)
		}

		gotRelease, err := s.c.GetRelease(out.ID)
		c.Assert(err, IsNil)
		c.Assert(gotRelease, DeepEquals, out)

		_, err = s.c.GetRelease("fail" + out.ID)
		c.Assert(err, Equals, controller.ErrNotFound)
	}
}

func (s *S) TestCreateFormation(c *C) {
	for i, useName := range []bool{false, true} {
		release := s.createTestRelease(c, "", &ct.Release{
			Processes: map[string]ct.ProcessType{"web": {}},
		})
		app := s.createTestApp(c, &ct.App{Name: fmt.Sprintf("create-formation-%d", i)})

		// First create a formation with an invalid process type. Will fail.
		in := &ct.Formation{ReleaseID: release.ID, AppID: app.ID, Processes: map[string]int{"foo": 1}}
		if useName {
			in.AppID = app.Name
		}
		err := s.c.PutFormation(in)
		c.Assert(hh.IsValidationError(err), Equals, true)

		// Now edit the formation to have valid process types. Should succeed.
		in.Processes = map[string]int{"web": 1}
		out := s.createTestFormation(c, in)
		defer s.deleteTestFormation(out)
		c.Assert(out.AppID, Equals, app.ID)
		c.Assert(out.ReleaseID, Equals, release.ID)
		c.Assert(out.Processes["web"], Equals, 1)

		var appID string
		if useName {
			appID = app.Name
		} else {
			appID = app.ID
		}
		gotFormation, err := s.c.GetFormation(appID, release.ID)
		c.Assert(err, IsNil)
		c.Assert(gotFormation, DeepEquals, out)

		expanded, err := s.c.GetExpandedFormation(appID, release.ID)
		c.Assert(err, IsNil)
		c.Assert(expanded.App.ID, Equals, app.ID)
		c.Assert(expanded.Release.ID, Equals, release.ID)
		c.Assert(expanded.Artifacts, HasLen, len(release.ArtifactIDs))
		for i, id := range release.ArtifactIDs {
			c.Assert(expanded.Artifacts[i].ID, Equals, id)
		}
		c.Assert(expanded.Processes, DeepEquals, out.Processes)

		_, err = s.c.GetFormation(appID, release.ID+"fail")
		c.Assert(err, Equals, controller.ErrNotFound)
	}
}

func (s *S) createTestFormation(c *C, formation *ct.Formation) *ct.Formation {
	c.Assert(s.c.PutFormation(formation), IsNil)
	return formation
}

func (s *S) deleteTestFormation(formation *ct.Formation) {
	s.c.DeleteFormation(formation.AppID, formation.ReleaseID)
}

func (s *S) TestDeleteFormation(c *C) {
	for i, useName := range []bool{false, true} {
		app := s.createTestApp(c, &ct.App{Name: fmt.Sprintf("delete-formation-%d", i)})
		release := s.createTestRelease(c, app.ID, &ct.Release{})
		s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})

		var appID string
		if useName {
			appID = app.Name
		} else {
			appID = app.ID
		}
		c.Assert(s.c.DeleteFormation(appID, release.ID), IsNil)

		_, err := s.c.GetFormation(appID, release.ID)
		c.Assert(err, Equals, controller.ErrNotFound)
	}
}

func (s *S) TestAppList(c *C) {
	s.createTestApp(c, &ct.App{Name: "list-test"})

	list, err := s.c.AppList()
	c.Assert(err, IsNil)

	c.Assert(len(list) > 0, Equals, true)
	c.Assert(list[0].ID, Not(Equals), "")
}

func (s *S) TestReleaseList(c *C) {
	s.createTestRelease(c, "", &ct.Release{})

	list, err := s.c.ReleaseList()
	c.Assert(err, IsNil)

	c.Assert(len(list) > 0, Equals, true)
	c.Assert(list[0].ID, Not(Equals), "")
}

func (s *S) TestFlynnArtifact(c *C) {
	manifest := &ct.ImageManifest{Type: ct.ImageManifestTypeV1}

	type test struct {
		desc     string
		artifact *ct.Artifact
		manifest *ct.ImageManifest
		hashes   map[string]string
		size     *int64
		handler  http.HandlerFunc
		assert   func(*test, error)
	}

	isValid := func(t *test, err error) {
		c.Assert(err, IsNil)
		gotArtifact, err := s.c.GetArtifact(t.artifact.ID)
		c.Assert(err, IsNil)
		c.Assert(gotArtifact, DeepEquals, t.artifact)
	}

	isValidationErr := func(field, message string) func(*test, error) {
		return func(t *test, err error) {
			c.Assert(err, NotNil)
			e, ok := err.(hh.JSONError)
			if !ok {
				c.Fatalf("expected JSONError, got %T", err)
			}
			c.Assert(e.Code, Equals, hh.ValidationErrorCode)
			c.Assert(e.Message, Matches, fmt.Sprintf("%s.*%s", field, message))
		}
	}

	isHashMismatchErr := func(t *test, err error) {
		message := fmt.Sprintf(`expected sha512_256 hash %q but got ".*"`, manifest.Hashes()["sha512_256"])
		isValidationErr("manifest", message)(t, err)
	}

	mux := http.NewServeMux()
	var handler http.HandlerFunc
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		handler(w, req)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, t := range []*test{
		{
			desc:   "zero size",
			size:   typeconv.Int64Ptr(0),
			assert: isValidationErr("size", "must be greater than zero"),
		},
		{
			desc:   "negative size",
			size:   typeconv.Int64Ptr(-1),
			assert: isValidationErr("size", "must be greater than zero"),
		},
		{
			desc:   "no hashes",
			hashes: map[string]string{},
			assert: isValidationErr("manifest", "no hashes provided"),
		},
		{
			desc:   "unknown algorithm",
			hashes: map[string]string{"foo": "bar"},
			assert: isValidationErr("manifest", "no hashes provided"),
		},
		{
			desc:     "known and unknown algorithm",
			manifest: manifest,
			hashes: map[string]string{
				"sha512_256": manifest.Hashes()["sha512_256"],
				"foo":        "bar",
			},
			assert: isValid,
		},
		{
			desc:    "non-200 HTTP response",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) },
			assert:  isValidationErr("manifest", "unexpected HTTP status: 500 Internal Server Error"),
		},
		{
			desc:     "manifest too short",
			manifest: &ct.ImageManifest{},
			assert:   isValidationErr("manifest", "data too short"),
		},
		{
			desc: "manifest too big",
			manifest: &ct.ImageManifest{
				Type: ct.ImageManifestTypeV1,
				Meta: map[string]string{"foo": "bar"},
			},
			assert: isHashMismatchErr,
		},
		{
			desc: "manifest different bytes",
			manifest: &ct.ImageManifest{
				Type: ct.ImageManifestType(strings.Replace(string(ct.ImageManifestTypeV1), "v", "w", 1)),
			},
			assert: isHashMismatchErr,
		},
		{
			desc:     "valid manifest",
			manifest: manifest,
			assert:   isValid,
		},
	} {
		c.Logf("testing %s", t.desc)
		t.artifact = &ct.Artifact{
			Type:   ct.ArtifactTypeFlynn,
			URI:    srv.URL,
			Hashes: t.hashes,
		}
		if t.size == nil {
			data, _ := cjson.Marshal(manifest)
			t.artifact.Size = int64(len(data))
		}
		if t.hashes == nil {
			t.artifact.Hashes = manifest.Hashes()
		}
		if t.manifest != nil {
			handler = func(w http.ResponseWriter, req *http.Request) {
				w.Write(t.manifest.RawManifest())
			}
		} else {
			handler = t.handler
		}
		err := s.c.CreateArtifact(t.artifact)
		t.assert(t, err)
	}
}

func (s *S) TestAppReleaseList(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "app-release-list"})

	// create 2 releases with AppID set
	releases := make([]*ct.Release, 2)
	for i := 0; i < 2; i++ {
		r := s.createTestRelease(c, app.ID, &ct.Release{})
		releases[i] = r
	}

	// create a release for a different app
	s.createTestRelease(c, "", &ct.Release{})

	// check only the first two releases are returned, and in descending order
	list, err := s.c.AppReleaseList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(list, HasLen, len(releases))
	c.Assert(list[0], DeepEquals, releases[1])
	c.Assert(list[1], DeepEquals, releases[0])
}

func (s *S) TestAppReleaseListPage(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "app-release-list-page"})
	created := make([]*ct.Release, 3)
	for i := range created {
		created[i] = s.createTestRelease(c, app.ID, &ct.Release{})
		time.Sleep(2 * time.Millisecond)
	}
	var page []*ct.Release
	s.getJSON(c, "/apps/"+app.ID+"/releases?count=2", &page)
	c.Assert(page, HasLen, 2)
	c.Assert(page[0].ID, Equals, created[2].ID)
	c.Assert(page[1].ID, Equals, created[1].ID)
	c.Assert(page[1].CreatedAt, NotNil)
	q := "?count=2&before=" + page[1].CreatedAt.UTC().Format(time.RFC3339Nano) + "&before_id=" + page[1].ID
	s.getJSON(c, "/apps/"+app.ID+"/releases"+q, &page)
	c.Assert(page, HasLen, 1)
	c.Assert(page[0].ID, Equals, created[0].ID)
}

func (s *S) TestArtifactList(c *C) {
	s.createTestArtifact(c, &ct.Artifact{})

	list, err := s.c.ArtifactList()
	c.Assert(err, IsNil)

	c.Assert(len(list) > 0, Equals, true)
	c.Assert(list[0].ID, Not(Equals), "")
}

func (s *S) TestFormationList(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "formation-list"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})
	s.createTestFormation(c, &ct.Formation{ReleaseID: release.ID, AppID: app.ID})

	list, err := s.c.FormationList(app.ID)
	c.Assert(err, IsNil)

	c.Assert(len(list) > 0, Equals, true)
	c.Assert(list[0].ReleaseID, Not(Equals), "")

	for _, f := range list {
		c.Assert(s.c.DeleteFormation(f.AppID, f.ReleaseID), IsNil)
	}

	list, err = s.c.FormationList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(list, HasLen, 0)
}

func (s *S) setAppRelease(c *C, appID, id string) {
	c.Assert(s.c.SetAppRelease(appID, id), IsNil)
}

func (s *S) TestSetAppRelease(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "set-release"})
	release := s.createTestRelease(c, app.ID, &ct.Release{})

	s.setAppRelease(c, app.ID, release.ID)

	gotRelease, err := s.c.GetAppRelease(app.ID)
	c.Assert(err, IsNil)
	c.Assert(gotRelease, DeepEquals, release)

	gotRelease, err = s.c.GetAppRelease(app.Name)
	c.Assert(err, IsNil)
	c.Assert(gotRelease, DeepEquals, release)

	formations, err := s.c.FormationList(app.ID)
	c.Assert(err, IsNil)
	c.Assert(formations, HasLen, 0)
}

func (s *S) createTestProvider(c *C, provider *ct.Provider) *ct.Provider {
	c.Assert(s.c.CreateProvider(provider), IsNil)
	return provider
}

func (s *S) TestCreateProvider(c *C) {
	provider := s.createTestProvider(c, &ct.Provider{URL: "https://example.com", Name: "foo"})
	c.Assert(provider.Name, Equals, "foo")
	c.Assert(provider.URL, Equals, "https://example.com")
	c.Assert(provider.ID, Not(Equals), "")

	gotProvider, err := s.c.GetProvider(provider.ID)
	c.Assert(err, IsNil)
	c.Assert(gotProvider, DeepEquals, provider)

	gotProvider, err = s.c.GetProvider(provider.Name)
	c.Assert(err, IsNil)
	c.Assert(gotProvider, DeepEquals, provider)

	_, err = s.c.GetProvider("fail" + provider.ID)
	c.Assert(err, Equals, controller.ErrNotFound)
}

func (s *S) TestUpdateProviderTenantSafe(c *C) {
	provider := s.createTestProvider(c, &ct.Provider{URL: "https://update-tenant-safe.example.com", Name: "update-tenant-safe"})
	c.Assert(provider.TenantSafe, Equals, false)

	// Only tenant_safe changes. The name in the body is ignored.
	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: provider.ID, Name: "renamed", TenantSafe: true}), IsNil)
	got, err := s.c.GetProvider(provider.ID)
	c.Assert(err, IsNil)
	c.Assert(got.TenantSafe, Equals, true)
	c.Assert(got.Name, Equals, "update-tenant-safe")
	c.Assert(got.URL, Equals, "https://update-tenant-safe.example.com")

	// Lookup by name works too, and the flag can be turned back off.
	c.Assert(s.c.UpdateProvider(&ct.Provider{Name: provider.Name, TenantSafe: false}), IsNil)
	got, err = s.c.GetProvider(provider.Name)
	c.Assert(err, IsNil)
	c.Assert(got.TenantSafe, Equals, false)

	err = s.c.UpdateProvider(&ct.Provider{ID: "missing-provider-update", TenantSafe: true})
	c.Assert(err, Equals, controller.ErrNotFound)
}

func (s *S) TestProviderList(c *C) {
	s.createTestProvider(c, &ct.Provider{URL: "https://example.org", Name: "list-test"})

	list, err := s.c.ProviderList()
	c.Assert(err, IsNil)

	c.Assert(len(list) > 0, Equals, true)
	c.Assert(list[0].ID, Not(Equals), "")
}

func (s *S) TestCreateSink(c *C) {
	config := &ct.SyslogSinkConfig{
		URL:    "syslog://example.com:514",
		Prefix: "test",
		UseIDs: true,
	}
	data, _ := json.Marshal(config)
	cfg := json.RawMessage(data)
	in := &ct.Sink{
		Kind:   ct.SinkKindSyslog,
		Config: &cfg,
	}
	c.Assert(s.c.CreateSink(in), IsNil)
	c.Assert(in.ID, Not(Equals), "")
	out, err := s.c.GetSink(in.ID)
	c.Assert(err, IsNil)
	c.Assert(out.ID, Equals, in.ID)
	c.Assert(out.Config, NotNil)
	outConfig := &ct.SyslogSinkConfig{}
	err = json.Unmarshal(*out.Config, outConfig)
	c.Assert(err, IsNil)
	c.Assert(outConfig, DeepEquals, config)
}

func (s *S) TestGetCACertWithAuth(c *C) {
	cert, err := s.c.GetCACert()
	c.Assert(err, IsNil)
	c.Assert(cert, DeepEquals, s.caCert)
}

func (s *S) TestGetCACertWithInvalidAuth(c *C) {
	// GET /ca-cert is TOFU: a wrong key must not 401, because cluster:add
	// used to send the key and fail even when no credentials would succeed.
	client, err := controller.NewClient(s.srv.URL, "invalid-key")
	c.Assert(err, IsNil)
	cert, err := client.GetCACert()
	c.Assert(err, IsNil)
	c.Assert(cert, DeepEquals, s.caCert)
}

func (s *S) TestGetCACertWithoutAuth(c *C) {
	client, err := controller.NewClient(s.srv.URL, "")
	c.Assert(err, IsNil)
	cert, err := client.GetCACert()
	c.Assert(err, IsNil)
	c.Assert(cert, DeepEquals, s.caCert)
}
