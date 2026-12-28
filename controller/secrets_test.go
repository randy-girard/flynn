package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	logaggc "github.com/randy-girard/flynn/logaggregator/client"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/secretbox"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// secretsPool has the application_name of a controller that knows about sealed secrets.
func secretsPool(c *C, dbname string) *postgres.DB {
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	c.Assert(err, IsNil)
	cfg.RuntimeParams = map[string]string{"application_name": "flynn-controller/test"}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, AfterConnect: data.PrepareStatements, MaxConnections: postgres.MaxPoolConnections})
	c.Assert(err, IsNil)
	return postgres.New(pool, nil)
}

// The whole way of CORE-69 through the API, in a database of its own, with the key file that a
// job of the controller has.
func (s *S) TestSecretsAPI(c *C) {
	const dbname = "controllertest_secrets_api"
	setup := setupTestDB(c, dbname)
	c.Assert(data.MigrateDB(setup), IsNil)
	setup.Close()
	file := filepath.Join(c.MkDir(), "keys")
	os.Setenv("SECRETS_KEY_FILE", file)
	defer os.Unsetenv("SECRETS_KEY_FILE")

	db := secretsPool(c, dbname)
	defer db.Close()
	stop, err := data.StartSecrets(db, "web", logger) // there is no file yet
	c.Assert(err, IsNil)
	defer func() { stop() }()
	hc := s.hc
	hc.db = db
	handler, _, api := appHandler(hc)
	api.hostedCheck = func() error { return nil }
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := &v1controller.Client{Client: &httpclient.Client{URL: srv.URL, Key: authKey, HTTP: srv.Client()}}

	st, err := client.GetSecrets()
	c.Assert(err, IsNil)
	c.Assert(st.State, Equals, ct.SecretsOff)
	backup, err := client.SecretsBackupKey()
	c.Assert(err, IsNil)
	c.Assert(*backup, Equals, ct.SecretsBackupKey{})
	key, err := secretbox.NewMasterKey()
	c.Assert(err, IsNil)
	_, err = client.EnableSecrets("")
	c.Assert(err, ErrorMatches, ".*master_key_id is required.*")
	_, err = client.EnableSecrets(key.ID())
	c.Assert(err, ErrorMatches, ".*does not have the secrets key "+key.ID()+".*")

	signing := "-----BEGIN PRIVATE KEY-----"
	app := &ct.App{Name: "gitreceive", Meta: map[string]string{"flynn-system-app": "true"}}
	c.Assert(client.CreateApp(app), IsNil)
	release := &ct.Release{Env: map[string]string{"ACCESS_TOKEN_PRIVATE_KEY": " " + signing + "\n"}}
	c.Assert(client.CreateRelease(app.ID, release), IsNil)
	c.Assert(client.SetAppRelease(app.ID, release.ID), IsNil)

	// The controller says every ten seconds which keys it has. Here a new start says it.
	c.Assert(os.WriteFile(file, secretbox.Keys{key}.Encode(), 0600), IsNil)
	stop()
	stop, err = data.StartSecrets(db, "web", logger)
	c.Assert(err, IsNil)
	st, err = client.EnableSecrets(key.ID())
	c.Assert(err, IsNil)
	c.Assert(st.MasterKeyID, Equals, key.ID())
	for i := 0; st.State != ct.SecretsOn && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
		st, err = client.GetSecrets()
		c.Assert(err, IsNil)
	}
	c.Assert(st.State, Equals, ct.SecretsOn)
	c.Assert(st.KeySaved, Equals, false)
	c.Assert(st.Tables[0].Count, IsNil)
	st, err = client.CountSecrets()
	c.Assert(err, IsNil)
	c.Assert(st.State, Equals, ct.SecretsOn)
	c.Assert(*st.Tables[0].Count, Equals, ct.SecretsCount{Values: 1})
	backup, err = client.SecretsBackupKey()
	c.Assert(err, IsNil)
	c.Assert(backup.MasterKeyID, Equals, key.ID())
	c.Assert(backup.KeySaved, Equals, false)
	var sealed bytes.Buffer
	w, err := backup.File.NewWriter(&sealed)
	c.Assert(err, IsNil)
	c.Assert(w.Close(), IsNil)
	_, err = secretbox.OpenFile(bytes.NewReader(sealed.Bytes()), int64(sealed.Len()), secretbox.Keys{key})
	c.Assert(err, IsNil)
	st, err = client.SecretsKeySaved(key.ID())
	c.Assert(err, IsNil)
	c.Assert(st.KeySaved, Equals, true)

	got, err := client.GetAppRelease(app.ID)
	c.Assert(err, IsNil)
	c.Assert(got.Env, DeepEquals, release.Env)
	found, err := appReleaseSigningKey(db, "gitreceive")
	c.Assert(err, IsNil)
	c.Assert(found, Equals, signing)

	// A release that cannot be decrypted is an error, and never one without secrets: who may
	// not read the env would then see them in the log and in the output of a job.
	shop := &ct.App{Name: "shop"}
	c.Assert(client.CreateApp(shop), IsNil)
	sr := &ct.Release{Env: map[string]string{"TOKEN": "supersecret-value"}}
	c.Assert(client.CreateRelease(shop.ID, sr), IsNil)
	c.Assert(client.SetAppRelease(shop.ID, sr.ID), IsNil)
	next := &ct.Release{}
	c.Assert(client.CreateRelease(shop.ID, next), IsNil)
	c.Assert(client.PutReleaseOutput(shop.ID, next.ID, []byte("token supersecret-value")), IsNil)
	s.flac.setLogs(shop.ID, []logaggc.Message{{JobID: "host1-1", Msg: "token supersecret-value", ProcessType: "web", Stream: "stdout"}})
	bearer := s.appBearer(c, shop, "app:logs:read")
	get := func(path string) (int, string) {
		req, err := http.NewRequest("GET", srv.URL+"/apps/"+shop.ID+path, nil)
		c.Assert(err, IsNil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := http.DefaultClient.Do(req)
		c.Assert(err, IsNil)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		c.Assert(err, IsNil)
		return res.StatusCode, string(body)
	}
	paths := []string{"/log", "/releases/" + next.ID + "/output"}
	for _, path := range paths {
		code, body := get(path)
		c.Assert(code, Equals, 200, Commentf("%s: %s", path, body))
		c.Assert(strings.Contains(body, "[redacted]") && !strings.Contains(body, "supersecret"), Equals, true, Commentf("%s: %s", path, body))
	}
	var env string
	c.Assert(db.QueryRow("SELECT env::text FROM releases WHERE release_id = $1", sr.ID).Scan(&env), IsNil)
	c.Assert(db.Exec("UPDATE releases SET env = $2 WHERE release_id = $1", sr.ID, env[:len(env)-6]+`AAAAA"`), IsNil)
	for _, path := range paths {
		code, body := get(path)
		c.Check(code, Equals, 500, Commentf("%s: %s", path, body))
		c.Check(strings.Contains(body, "supersecret"), Equals, false, Commentf("%s: %s", path, body))
	}
	_, err = api.appReleaseEnv(&ct.App{ReleaseID: sr.ID})
	c.Assert(err, ErrorMatches, ".*cannot decrypt releases.env.*")
	c.Assert(db.Exec("UPDATE releases SET env = $2 WHERE release_id = $1", sr.ID, env), IsNil)

	// The job of a domain migration is a row too, and has no certificate.
	old := os.Getenv("DEFAULT_ROUTE_DOMAIN")
	os.Setenv("DEFAULT_ROUTE_DOMAIN", "old.example.com")
	defer os.Setenv("DEFAULT_ROUTE_DOMAIN", old)
	router := &ct.App{Name: "router", Meta: map[string]string{"flynn-system-app": "true"}}
	c.Assert(client.CreateApp(router), IsNil)
	r := &ct.Release{Env: map[string]string{"TLSCERT": "cert", "TLSKEY": "the-tls-key"}}
	c.Assert(client.CreateRelease(router.ID, r), IsNil)
	c.Assert(client.SetAppRelease(router.ID, r.ID), IsNil)
	dm := &ct.DomainMigration{OldDomain: "old.example.com", Domain: "new.example.com"}
	c.Assert(client.Put("/domain", dm, dm), IsNil)
	var args string
	c.Assert(db.QueryRow("SELECT args::text FROM que_jobs WHERE job_class = 'domain_migration'").Scan(&args), IsNil)
	c.Assert(strings.Contains(args, dm.ID) && !strings.Contains(args, "the-tls-key"), Equals, true, Commentf("%s", args))
	stored, err := data.NewDomainMigrationRepo(db).Get(dm.ID)
	c.Assert(err, IsNil)
	c.Assert(stored.OldTLSCert.PrivateKey, Equals, "the-tls-key")

	// Without the key nothing starts, and the token signer says so instead of starting without.
	c.Assert(os.Remove(file), IsNil)
	_, err = data.StartSecrets(secretsPool(c, dbname), "web", logger)
	c.Assert(err, ErrorMatches, ".*the secrets key "+key.ID()+" is not in "+file+".*")
	_, err = tokenSignerFromEnvAndDB(secretsPool(c, dbname))
	c.Assert(err, ErrorMatches, ".*cannot decrypt releases.env.*")

	_, err = client.RotateSecrets(key.ID(), true)
	c.Assert(err, ErrorMatches, ".*"+key.ID()+".*")
	st, err = client.DisableSecrets()
	c.Assert(err, IsNil)
	for i := 0; st.State != ct.SecretsOff && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
		st, err = client.GetSecrets()
		c.Assert(err, IsNil)
	}
	c.Assert(st.State, Equals, ct.SecretsOff)
}
