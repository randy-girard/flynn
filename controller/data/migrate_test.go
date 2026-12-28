package data

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	"github.com/randy-girard/flynn/pkg/tlscert"
	"github.com/randy-girard/flynn/router/testutils"
	router "github.com/randy-girard/flynn/router/types"

	. "github.com/flynn/go-check"
)

// Hook gocheck up to the "go test" runner
func Test(t *testing.T) { TestingT(t) }

type MigrateSuite struct{}

var _ = Suite(&MigrateSuite{})

type testMigrator struct {
	c  *C
	db *postgres.DB
	id int
}

func (t *testMigrator) migrateTo(id int) {
	t.c.Assert((*migrations)[t.id:id].Migrate(t.db), IsNil)
	t.id = id
}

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

// TestMigrateJobStates checks that migrating to ID 9 does not break existing
// job records
func (MigrateSuite) TestMigrateJobStates(c *C) {
	db := setupTestDB(c, "controllertest_migrate_job_states")
	m := &testMigrator{c: c, db: db}

	// start from ID 7
	m.migrateTo(7)

	// insert a job
	hostID := "host1"
	uuid := random.UUID()
	jobID := cluster.GenerateJobID(hostID, uuid)
	appID := random.UUID()
	releaseID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, $2)`, appID, "migrate-app"), IsNil)
	c.Assert(db.Exec(`INSERT INTO releases (release_id) VALUES ($1)`, releaseID), IsNil)
	c.Assert(db.Exec(`INSERT INTO job_cache (job_id, app_id, release_id, state) VALUES ($1, $2, $3, $4)`, jobID, appID, releaseID, "up"), IsNil)

	// migrate to 8 and check job states are still constrained
	m.migrateTo(8)
	err := db.Exec(`UPDATE job_cache SET state = 'foo' WHERE job_id = $1`, jobID)
	c.Assert(err, NotNil)
	if !postgres.IsPostgresCode(err, postgres.ForeignKeyViolation) {
		c.Fatalf("expected postgres foreign key violation, got %s", err)
	}

	// migrate to 9 and check job IDs are correct, pending state is valid
	m.migrateTo(9)
	var clusterID, dbUUID, dbHostID string
	c.Assert(db.QueryRow("SELECT cluster_id, job_id, host_id FROM job_cache WHERE cluster_id = $1", jobID).Scan(&clusterID, &dbUUID, &dbHostID), IsNil)
	c.Assert(clusterID, Equals, jobID)
	c.Assert(dbUUID, Equals, uuid)
	c.Assert(dbHostID, Equals, hostID)
	c.Assert(db.Exec(`UPDATE job_cache SET state = 'pending' WHERE job_id = $1`, uuid), IsNil)
}

func (MigrateSuite) TestMigrateCriticalApps(c *C) {
	db := setupTestDB(c, "controllertest_migrate_critical_apps")
	m := &testMigrator{c: c, db: db}

	// start from ID 12
	m.migrateTo(12)

	// create the critical apps with system app meta
	criticalApps := []string{"discoverd", "flannel", "postgres", "controller"}
	meta := map[string]string{"flynn-system-app": "true"}
	for _, name := range criticalApps {
		c.Assert(db.Exec(`INSERT INTO apps (app_id, name, meta) VALUES ($1, $2, $3)`, random.UUID(), name, meta), IsNil)
	}

	// migrate to 13 and check critical app meta was updated
	m.migrateTo(13)
	for _, name := range criticalApps {
		var meta map[string]string
		c.Assert(db.QueryRow("SELECT meta FROM apps WHERE name = $1", name).Scan(&meta), IsNil)
		c.Assert(meta["flynn-system-app"], Equals, "true")
		c.Assert(meta["flynn-system-critical"], Equals, "true")
	}
}

// TestMigrateReleaseArtifacts checks that migrating to ID 15 correctly
// migrates releases by creating appropriate records in the release_artifacts
// table
func (MigrateSuite) TestMigrateReleaseArtifacts(c *C) {
	db := setupTestDB(c, "controllertest_migrate_release_artifacts")
	m := &testMigrator{c: c, db: db}

	// start from ID 14
	m.migrateTo(14)

	// add some artifacts and releases
	releaseArtifacts := map[string]string{
		random.UUID(): random.UUID(),
		random.UUID(): random.UUID(),
		random.UUID(): random.UUID(),
	}
	for releaseID, artifactID := range releaseArtifacts {
		c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri) VALUES ($1, $2, $3)`, artifactID, "docker", "http://example.com/"+artifactID), IsNil)
		c.Assert(db.Exec(`INSERT INTO releases (release_id, artifact_id) VALUES ($1, $2)`, releaseID, artifactID), IsNil)
	}
	c.Assert(db.Exec(`INSERT INTO releases (release_id) VALUES ($1)`, random.UUID()), IsNil)

	// insert multiple slug based releases with the same slug URI
	slugReleaseIDs := []string{random.UUID(), random.UUID()}
	imageArtifactID := random.UUID()
	slugEnv := map[string]string{"SLUG_URL": "http://example.com/slug.tgz"}
	c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri) VALUES ($1, $2, $3)`, imageArtifactID, "docker", "http://example.com/"+imageArtifactID), IsNil)
	for _, id := range slugReleaseIDs {
		c.Assert(db.Exec(`INSERT INTO releases (release_id, artifact_id, env) VALUES ($1, $2, $3)`, id, imageArtifactID, slugEnv), IsNil)
		releaseArtifacts[id] = imageArtifactID
	}

	// migrate to 15 and check release_artifacts was populated correctly
	m.migrateTo(15)
	rows, err := db.Query("SELECT release_id, artifact_id FROM release_artifacts INNER JOIN artifacts USING (artifact_id) WHERE type = 'docker'")
	c.Assert(err, IsNil)
	defer rows.Close()
	actual := make(map[string]string)
	for rows.Next() {
		var releaseID, artifactID string
		c.Assert(rows.Scan(&releaseID, &artifactID), IsNil)
		actual[releaseID] = artifactID
	}
	c.Assert(rows.Err(), IsNil)
	c.Assert(actual, DeepEquals, releaseArtifacts)

	for _, id := range slugReleaseIDs {
		// check the slug releases got "git=true" in metadata
		var releaseMeta map[string]string
		err = db.QueryRow("SELECT meta FROM releases WHERE release_id = $1", id).Scan(&releaseMeta)
		c.Assert(err, IsNil)
		c.Assert(releaseMeta, DeepEquals, map[string]string{"git": "true"})

		// check the slug releases got a file artifact with the correct URI and meta
		var slugURI string
		var artifactMeta map[string]string
		err = db.QueryRow("SELECT uri, meta FROM artifacts INNER JOIN release_artifacts USING (artifact_id) WHERE type = 'file' AND release_id = $1", id).Scan(&slugURI, &artifactMeta)
		c.Assert(err, IsNil)
		c.Assert(slugURI, Equals, slugEnv["SLUG_URL"])
		c.Assert(artifactMeta, DeepEquals, map[string]string{"blobstore": "true"})
	}
}

// TestMigrateArtifactMeta checks that migrating to ID 16 correctly
// sets artifact metadata for those stored in the blobstore
func (MigrateSuite) TestMigrateArtifactMeta(c *C) {
	db := setupTestDB(c, "controllertest_migrate_artifact_meta")
	m := &testMigrator{c: c, db: db}

	// start from ID 15
	m.migrateTo(15)

	type artifact struct {
		ID         string
		URI        string
		MetaBefore map[string]string
		MetaAfter  map[string]string
	}

	artifacts := []*artifact{
		{
			ID:         random.UUID(),
			URI:        "http://example.com/file1.tar",
			MetaBefore: nil,
			MetaAfter:  nil,
		},
		{
			ID:         random.UUID(),
			URI:        "http://example.com/file2.tar",
			MetaBefore: map[string]string{"foo": "bar"},
			MetaAfter:  map[string]string{"foo": "bar"},
		},
		{
			ID:         random.UUID(),
			URI:        "http://blobstore.discoverd/file1.tar",
			MetaBefore: nil,
			MetaAfter:  map[string]string{"blobstore": "true"},
		},
		{
			ID:         random.UUID(),
			URI:        "http://blobstore.discoverd/file2.tar",
			MetaBefore: map[string]string{"foo": "bar"},
			MetaAfter:  map[string]string{"foo": "bar", "blobstore": "true"},
		},
	}

	// create the artifacts
	for _, a := range artifacts {
		c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri, meta) VALUES ($1, $2, $3, $4)`, a.ID, "file", a.URI, a.MetaBefore), IsNil)
	}

	// migrate to 16 and check the artifacts have the appropriate metadata
	m.migrateTo(16)
	for _, a := range artifacts {
		var meta map[string]string
		c.Assert(db.QueryRow("SELECT meta FROM artifacts WHERE artifact_id = $1", a.ID).Scan(&meta), IsNil)
		c.Assert(meta, DeepEquals, a.MetaAfter)
	}
}

func (MigrateSuite) TestMigrateReleaseArtifactIndex(c *C) {
	db := setupTestDB(c, "controllertest_migrate_release_artifact_index")
	m := &testMigrator{c: c, db: db}

	// start from ID 16
	m.migrateTo(16)

	// create some releases and artifacts
	releaseIDs := []string{random.UUID(), random.UUID()}
	for _, releaseID := range releaseIDs {
		c.Assert(db.Exec(`INSERT INTO releases (release_id) VALUES ($1)`, releaseID), IsNil)
	}
	artifactIDs := []string{random.UUID(), random.UUID()}
	c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri) VALUES ($1, $2, $3)`, artifactIDs[0], "docker", "http://example.com"), IsNil)
	c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri) VALUES ($1, $2, $3)`, artifactIDs[1], "file", "http://example.com"), IsNil)

	// insert some rows into release_artifacts
	for _, releaseID := range releaseIDs {
		for _, artifactID := range artifactIDs {
			c.Assert(db.Exec(`INSERT INTO release_artifacts (release_id, artifact_id) VALUES ($1, $2)`, releaseID, artifactID), IsNil)
		}
	}

	// migrate to 17 and check the index column was set correctly
	m.migrateTo(17)
	for _, releaseID := range releaseIDs {
		for i, artifactID := range artifactIDs {
			var index int32
			c.Assert(db.QueryRow(`SELECT index FROM release_artifacts WHERE release_id = $1 AND artifact_id = $2`, releaseID, artifactID).Scan(&index), IsNil)
			c.Assert(index, Equals, int32(i))
		}
	}
}

func (MigrateSuite) TestMigrateProcessArgs(c *C) {
	db := setupTestDB(c, "controllertest_migrate_process_args")
	m := &testMigrator{c: c, db: db}

	// start from ID 18
	m.migrateTo(18)

	// create some process types with entrypoint / cmd
	type oldProcType struct {
		Entrypoint []string `json:"entrypoint,omitempty"`
		Cmd        []string `json:"cmd,omitempty"`
	}
	releases := map[string]*oldProcType{
		random.UUID(): {},
		random.UUID(): {
			Entrypoint: []string{"sh"},
		},
		random.UUID(): {
			Entrypoint: []string{"sh", "-c", "date"},
		},
		random.UUID(): {
			Cmd: []string{"sh"},
		},
		random.UUID(): {
			Cmd: []string{"sh", "-c", "date"},
		},
		random.UUID(): {
			Entrypoint: []string{"sh"},
			Cmd:        []string{"-c", "date"},
		},
		random.UUID(): {
			Entrypoint: []string{"sh", "-c"},
			Cmd:        []string{"date"},
		},
	}
	for id, proc := range releases {
		procs := map[string]*oldProcType{"web": proc, "app": proc}
		c.Assert(db.Exec(`INSERT INTO releases (release_id, processes) VALUES ($1, $2)`, id, procs), IsNil)
	}

	// create some system apps
	systemMeta := map[string]string{"flynn-system-app": "true"}
	controllerID := random.UUID()
	controllerProcs := map[string]*oldProcType{
		"scheduler": {Cmd: []string{"scheduler"}},
		"web":       {Cmd: []string{"controller"}},
		"worker":    {Cmd: []string{"worker"}},
	}
	c.Assert(db.Exec(`INSERT INTO releases (release_id, processes) VALUES ($1, $2)`, controllerID, controllerProcs), IsNil)
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name, release_id, meta) VALUES ($1, $2, $3, $4)`, random.UUID(), "controller", controllerID, systemMeta), IsNil)
	routerID := random.UUID()
	routerProcs := map[string]*oldProcType{
		"app": {Cmd: []string{"-http-port", "80", "-https-port", "443", "-tcp-range-start", "3000", "-tcp-range-end", "3500"}},
	}
	c.Assert(db.Exec(`INSERT INTO releases (release_id, processes) VALUES ($1, $2)`, routerID, routerProcs), IsNil)
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name, release_id, meta) VALUES ($1, $2, $3, $4)`, random.UUID(), "router", routerID, systemMeta), IsNil)

	// create a slug release
	slugID := random.UUID()
	slugProcs := map[string]*oldProcType{
		"web":    {Cmd: []string{"start web"}},
		"worker": {Cmd: []string{"start worker"}},
	}
	c.Assert(db.Exec(`INSERT INTO releases (release_id, processes, meta) VALUES ($1, $2, $3)`, slugID, slugProcs, map[string]string{"git": "true"}), IsNil)

	// migrate to 19 and check Args was populated correctly
	m.migrateTo(19)
	type newProcType struct {
		Args []string `json:"args,omitempty"`
	}
	for id, proc := range releases {
		var procs map[string]*newProcType
		c.Assert(db.QueryRow(`SELECT processes FROM releases WHERE release_id = $1`, id).Scan(&procs), IsNil)
		for _, typ := range []string{"web", "app"} {
			c.Assert(procs[typ].Args, DeepEquals, append(proc.Entrypoint, proc.Cmd...))
		}
	}

	// check the system + slug apps got the correct entrypoint prepended to Args
	for _, x := range []struct {
		releaseID  string
		oldProcs   map[string]*oldProcType
		entrypoint string
	}{
		{controllerID, controllerProcs, "/bin/start-flynn-controller"},
		{routerID, routerProcs, "/bin/flynn-router"},
		{slugID, slugProcs, "/runner/init"},
	} {
		var procs map[string]*newProcType
		c.Assert(db.QueryRow(`SELECT processes FROM releases WHERE release_id = $1`, x.releaseID).Scan(&procs), IsNil)
		for typ, proc := range x.oldProcs {
			c.Assert(procs[typ].Args, DeepEquals, append([]string{x.entrypoint}, proc.Cmd...))
		}
	}
}

func (MigrateSuite) TestMigrateRedisService(c *C) {
	db := setupTestDB(c, "controllertest_migrate_redis_service")
	m := &testMigrator{c: c, db: db}

	// start from ID 19
	m.migrateTo(19)

	type procType struct {
		Service string `json:"service"`
	}

	// add a Redis app
	appName := "redis-" + random.UUID()
	appMeta := map[string]string{"flynn-system-app": "true"}
	releaseID := random.UUID()
	procs := map[string]*procType{
		"redis": {Service: "redis"},
	}
	c.Assert(db.Exec(`INSERT INTO releases (release_id, processes) VALUES ($1, $2)`, releaseID, procs), IsNil)
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name, release_id, meta) VALUES ($1, $2, $3, $4)`, random.UUID(), appName, releaseID, appMeta), IsNil)

	// migrate to 20 and check the service got updated
	m.migrateTo(20)
	var updatedProcs map[string]*procType
	c.Assert(db.QueryRow(`SELECT processes FROM releases WHERE release_id = $1`, releaseID).Scan(&updatedProcs), IsNil)
	proc, ok := updatedProcs["redis"]
	if !ok {
		c.Fatal("missing redis process type")
	}
	c.Assert(proc.Service, Equals, appName)
}

func (MigrateSuite) TestMigrateDefaultAppGC(c *C) {
	db := setupTestDB(c, "controllertest_migrate_default_app_gc")
	m := &testMigrator{c: c, db: db}

	// start from ID 23
	m.migrateTo(23)

	// add some apps
	type app struct {
		ID      string
		OldMeta map[string]string
		NewMeta map[string]string
	}
	apps := []*app{
		{
			OldMeta: nil,
			NewMeta: map[string]string{"gc.max_inactive_slug_releases": "10"},
		},
		{
			OldMeta: map[string]string{},
			NewMeta: map[string]string{"gc.max_inactive_slug_releases": "10"},
		},
		{
			OldMeta: map[string]string{"gc.max_inactive_slug_releases": "20"},
			NewMeta: map[string]string{"gc.max_inactive_slug_releases": "20"},
		},
		{
			OldMeta: map[string]string{"foo": "bar"},
			NewMeta: map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "10"},
		},
		{
			OldMeta: map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "20"},
			NewMeta: map[string]string{"foo": "bar", "gc.max_inactive_slug_releases": "20"},
		},
	}
	for _, app := range apps {
		app.ID = random.UUID()
		c.Assert(db.Exec(`INSERT INTO apps (app_id, name, meta) VALUES ($1, $2, $3)`, app.ID, random.String(16), app.OldMeta), IsNil)
	}

	// migrate to 24, check meta was updated correctly
	m.migrateTo(24)
	for _, app := range apps {
		var meta map[string]string
		c.Assert(db.QueryRow("SELECT meta FROM apps WHERE app_id = $1", app.ID).Scan(&meta), IsNil)
		c.Assert(meta, DeepEquals, app.NewMeta)
	}
}

func (MigrateSuite) TestMigrateProcessData(c *C) {
	db := setupTestDB(c, "controllertest_migrate_process_data")
	m := &testMigrator{c: c, db: db}

	// start from ID 24
	m.migrateTo(24)

	// create some process types with data
	type oldProcType struct {
		Data bool `json:"data,omitempty"`
	}
	releases := map[string]*oldProcType{
		random.UUID(): {Data: false},
		random.UUID(): {Data: true},
	}
	for id, proc := range releases {
		procs := map[string]*oldProcType{"web": proc, "app": proc}
		c.Assert(db.Exec(`INSERT INTO releases (release_id, processes) VALUES ($1, $2)`, id, procs), IsNil)
	}

	// migrate to 25 and check Data is false and Volumes was populated correctly
	m.migrateTo(25)
	type volume struct {
		Path string `json:"path"`
	}
	type newProcType struct {
		Data    bool     `json:"data,omitempty"`
		Volumes []volume `json:"volumes,omitempty"`
	}
	for id, oldProc := range releases {
		var procs map[string]*newProcType
		c.Assert(db.QueryRow(`SELECT processes FROM releases WHERE release_id = $1`, id).Scan(&procs), IsNil)
		for _, typ := range []string{"web", "app"} {
			c.Assert(procs[typ].Data, Equals, false)
			if oldProc.Data {
				c.Assert(procs[typ].Volumes, DeepEquals, []volume{{Path: "/data"}})
			} else {
				c.Assert(procs[typ].Volumes, IsNil)
			}
		}
	}
}

func (MigrateSuite) TestMigrateReleaseAppID(c *C) {
	db := setupTestDB(c, "controllertest_migrate_release_app_id")
	m := &testMigrator{c: c, db: db}

	// start from ID 26
	m.migrateTo(26)

	// create some apps, releases and formations
	apps := []string{random.UUID(), random.UUID(), random.UUID(), random.UUID()}
	for _, app := range apps {
		c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, $2)`, app, app), IsNil)
	}
	releases := []string{random.UUID(), random.UUID(), random.UUID(), random.UUID()}
	for _, release := range releases {
		c.Assert(db.Exec(`INSERT INTO releases (release_id) VALUES ($1)`, release), IsNil)
	}
	// associate via formation:
	// release0 with app0
	// release1 with app1 and app2
	// release2 with no apps
	for release, app := range map[string]string{
		releases[0]: apps[0],
		releases[1]: apps[1],
		releases[1]: apps[2],
	} {
		c.Assert(db.Exec(`INSERT INTO formations (app_id, release_id) VALUES ($1, $2)`, app, release), IsNil)
	}

	// set app3 release to release3
	c.Assert(db.Exec(`UPDATE apps SET release_id = $1 WHERE app_id = $2`, releases[3], apps[3]), IsNil)

	// migrate to 27 and check the app_id column was set correctly
	m.migrateTo(27)
	for release, app := range map[string]*string{
		releases[0]: &apps[0],
		releases[1]: &apps[2],
		releases[2]: nil,
		releases[3]: &apps[3],
	} {
		var appID *string
		var deletedAt *time.Time
		c.Assert(db.QueryRow(`SELECT app_id, deleted_at FROM releases WHERE release_id = $1`, release).Scan(&appID, &deletedAt), IsNil)
		c.Assert(appID, DeepEquals, app)
		if app == nil {
			c.Assert(deletedAt, NotNil)
		} else {
			c.Assert(deletedAt, IsNil)
		}
	}
}

func (MigrateSuite) TestMigrateTLSObject(c *C) {
	db := setupTestDB(c, "controllertest_tls_object_migration")
	m := &testMigrator{c: c, db: db}

	// start from ID 39
	m.migrateTo(39)

	nRoutes := 5
	routes := make([]*router.Route, nRoutes)
	certs := make([]*tlscert.Cert, nRoutes)
	for i := 0; i < len(routes)-2; i++ {
		cert := testutils.TLSConfigForDomain(fmt.Sprintf("migrationtest%d.example.org", i))
		r := &router.Route{
			ParentRef:     fmt.Sprintf("some/parent/ref/%d", i),
			Service:       fmt.Sprintf("migrationtest%d.example.org", i),
			Domain:        fmt.Sprintf("migrationtest%d.example.org", i),
			LegacyTLSCert: cert.Cert,
			LegacyTLSKey:  cert.PrivateKey,
		}
		err := db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, tls_cert, tls_key)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			r.ParentRef,
			r.Service,
			r.Domain,
			r.LegacyTLSCert,
			r.LegacyTLSKey).Scan(&r.ID)
		c.Assert(err, IsNil)
		routes[i] = r
		certs[i] = cert
	}

	{
		// Add route with leading and trailing whitespace on cert and key
		i := len(routes) - 2
		cert := certs[i-1] // use the same cert as the previous route
		r := &router.Route{
			ParentRef:     fmt.Sprintf("some/parent/ref/%d", i),
			Service:       fmt.Sprintf("migrationtest%d.example.org", i),
			Domain:        fmt.Sprintf("migrationtest%d.example.org", i),
			LegacyTLSCert: "  \n\n  \n " + cert.Cert + "   \n   \n   ",
			LegacyTLSKey:  "    \n   " + cert.PrivateKey + "   \n   \n  ",
		}
		err := db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, tls_cert, tls_key)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			r.ParentRef,
			r.Service,
			r.Domain,
			r.LegacyTLSCert,
			r.LegacyTLSKey).Scan(&r.ID)
		c.Assert(err, IsNil)
		routes[i] = r
		certs[i] = cert
	}

	{
		// Add route without cert
		i := len(routes) - 1
		r := &router.Route{
			ParentRef: fmt.Sprintf("some/parent/ref/%d", i),
			Service:   fmt.Sprintf("migrationtest%d.example.org", i),
			Domain:    fmt.Sprintf("migrationtest%d.example.org", i),
		}
		err := db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain)
			VALUES ($1, $2, $3) RETURNING id`,
			r.ParentRef,
			r.Service,
			r.Domain).Scan(&r.ID)
		c.Assert(err, IsNil)
		routes[i] = r
	}

	for i, cert := range certs {
		if i == 0 || i >= len(certs)-2 {
			continue
		}
		c.Assert(cert.Cert, Not(Equals), certs[i-1].Cert)
	}

	// run TLS object migration
	m.migrateTo(40)

	for i, r := range routes {
		cert := certs[i]
		fetchedRoute := &router.Route{}
		var fetchedCert *string
		var fetchedCertKey *string
		var fetchedCertSHA256 *string
		err := db.QueryRow(`
			SELECT r.parent_ref, r.service, r.domain, c.cert, c.key, encode(c.cert_sha256, 'hex') FROM http_routes AS r
			LEFT OUTER JOIN route_certificates AS rc ON rc.http_route_id = r.id
			LEFT OUTER JOIN certificates AS c ON rc.certificate_id = c.id
			WHERE r.id = $1
		`, r.ID).Scan(&fetchedRoute.ParentRef, &fetchedRoute.Service, &fetchedRoute.Domain, &fetchedCert, &fetchedCertKey, &fetchedCertSHA256)
		c.Assert(err, IsNil)

		c.Assert(fetchedRoute.ParentRef, Equals, r.ParentRef)
		c.Assert(fetchedRoute.Service, Equals, r.Service)
		c.Assert(fetchedRoute.Domain, Equals, r.Domain)

		if cert == nil {
			// the last route doesn't have a cert
			c.Assert(fetchedCert, IsNil)
			c.Assert(fetchedCertKey, IsNil)
			c.Assert(fetchedCertSHA256, IsNil)
		} else {
			sum := sha256.Sum256([]byte(strings.TrimSpace(cert.Cert)))
			certSHA256 := hex.EncodeToString(sum[:])
			c.Assert(fetchedCert, Not(IsNil))
			c.Assert(fetchedCertKey, Not(IsNil))
			c.Assert(fetchedCertSHA256, Not(IsNil))
			c.Assert(strings.TrimSpace(*fetchedCert), Equals, strings.TrimSpace(cert.Cert))
			c.Assert(strings.TrimSpace(*fetchedCertKey), Equals, strings.TrimSpace(cert.PrivateKey))
			c.Assert(*fetchedCertSHA256, Equals, certSHA256)
		}
	}

	var count int64
	err := db.QueryRow(`SELECT COUNT(*) FROM certificates`).Scan(&count)
	c.Assert(err, IsNil)
	// the last two certs are the same and there's one nil after them
	c.Assert(count, Equals, int64(len(certs)-2))

	err = db.QueryRow(`SELECT COUNT(*) FROM http_routes`).Scan(&count)
	c.Assert(err, IsNil)
	c.Assert(count, Equals, int64(nRoutes))

	err = db.QueryRow(`SELECT COUNT(*) FROM route_certificates`).Scan(&count)
	c.Assert(err, IsNil)
	c.Assert(count, Equals, int64(nRoutes-1)) // the last route doesn't have a cert
}

func (MigrateSuite) TestDrainBackendsCheck(c *C) {
	db := setupTestDB(c, "controllertest_drain_backends_check_migration")
	m := &testMigrator{c: c, db: db}

	m.migrateTo(43)
	for _, v := range []bool{true, false} {
		r := &router.Route{
			ParentRef:     fmt.Sprintf("some/parent/ref/%v", v),
			Service:       "testservice",
			Domain:        fmt.Sprintf("migrationtest-%v.example.org", v),
			DrainBackends: v,
		}
		err := db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, drain_backends)
			VALUES ($1, $2, $3, $4) RETURNING id`,
			r.ParentRef,
			r.Service,
			r.Domain,
			r.DrainBackends).Scan(&r.ID)
		c.Assert(err, IsNil)
	}

	m.migrateTo(44)

	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM http_routes WHERE drain_backends = false`).Scan(&count)
	c.Assert(err, IsNil)
	c.Assert(count, Equals, 0)
	err = db.QueryRow(`SELECT COUNT(*) FROM http_routes WHERE drain_backends = true`).Scan(&count)
	c.Assert(err, IsNil)
	c.Assert(count, Equals, 2)

	// try creating a new route with drain_backends false when an existing
	// route has it set to true for the same service
	r := &router.Route{
		ParentRef:     "some/parent/ref/asdf",
		Service:       "testservice",
		Domain:        "migrationtest.example.org",
		DrainBackends: false,
	}
	err = db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, drain_backends)
			VALUES ($1, $2, $3, $4) RETURNING id`,
		r.ParentRef,
		r.Service,
		r.Domain,
		r.DrainBackends).Scan(&r.ID)
	c.Assert(err, Not(IsNil))
	c.Assert(err.Error(), Matches, ".*cannot create route with drain_backends.*")

	// try creating a new route with drain_backends true when an existing
	// route has it set to false for the same service
	r = &router.Route{
		ParentRef:     "some/parent/ref/asdf",
		Service:       "testservice-nodrain",
		Domain:        "migrationtest-nodrain.example.org",
		DrainBackends: false,
	}
	err = db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, drain_backends)
			VALUES ($1, $2, $3, $4) RETURNING id`,
		r.ParentRef,
		r.Service,
		r.Domain,
		r.DrainBackends).Scan(&r.ID)
	c.Assert(err, IsNil)
	r = &router.Route{
		ParentRef:     "some/parent/ref/asdf",
		Service:       "testservice-nodrain",
		Domain:        "migrationtest-nodrain2.example.org",
		DrainBackends: true,
	}
	err = db.QueryRow(`
			INSERT INTO http_routes (parent_ref, service, domain, drain_backends)
			VALUES ($1, $2, $3, $4) RETURNING id`,
		r.ParentRef,
		r.Service,
		r.Domain,
		r.DrainBackends).Scan(&r.ID)
	c.Assert(err, Not(IsNil))
	c.Assert(err.Error(), Matches, ".*cannot create route with drain_backends.*")
}

func (MigrateSuite) TestMigrateDeploymentType(c *C) {
	db := setupTestDB(c, "controllertest_migrate_deployment_type")
	m := &testMigrator{c: c, db: db}

	// start from ID 46
	m.migrateTo(46)

	// create an app, and some releases, artifacts, and deployments
	app := &ct.App{
		ID:            random.UUID(),
		Name:          "migrate-deloyment-type-test-app",
		Meta:          map[string]string{},
		Strategy:      "all-at-once",
		DeployTimeout: ct.DefaultDeployTimeout,
	}
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name, meta, strategy, deploy_timeout) VALUES ($1, $2, $3, $4, $5) RETURNING created_at, updated_at`, app.ID, app.Name, app.Meta, app.Strategy, app.DeployTimeout), IsNil)

	artifactIDs := []string{random.UUID(), random.UUID(), random.UUID()}
	for _, artifactID := range artifactIDs {
		c.Assert(db.Exec(`INSERT INTO artifacts (artifact_id, type, uri, meta, manifest, hashes, size, layer_url_template) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING created_at`, artifactID, "artifact-type", fmt.Sprintf("artifact://%s", artifactID), map[string]string{}, nil, nil, 1, nil), IsNil)
	}

	insertRelease := func(r *ct.Release) {
		r.AppID = app.ID
		c.Assert(db.Exec(`INSERT INTO releases (release_id, app_id, env, processes, meta) VALUES ($1, $2, $3, $4, $5) RETURNING created_at`, r.ID, r.AppID, r.Env, r.Processes, r.Meta), IsNil)
		for i, artifactID := range r.ArtifactIDs {
			c.Assert(db.Exec(`INSERT INTO release_artifacts (release_id, artifact_id, index) VALUES ($1, $2, $3)`, r.ID, artifactID, i), IsNil)
		}
	}

	deployments := make([]*ct.ExpandedDeployment, 0, 10)
	var oldReleaseID *string
	var oldRelease *ct.Release
	for i := 0; i < 10; i++ {
		d := &ct.ExpandedDeployment{
			ID:         random.UUID(),
			AppID:      app.ID,
			OldRelease: oldRelease,
			NewRelease: &ct.Release{
				ID: random.UUID(),
			},
			Strategy:      app.Strategy,
			Processes:     map[string]int{},
			Tags:          map[string]map[string]string{},
			DeployTimeout: app.DeployTimeout,
		}
		if i%2 == 0 { // every other release is a code release
			d.NewRelease.Env = map[string]string{"RELEASE_TYPE": "CODE"}
			if oldRelease == nil || len(oldRelease.ArtifactIDs) < 3 {
				d.NewRelease.ArtifactIDs = artifactIDs
			} else {
				d.NewRelease.ArtifactIDs = artifactIDs[1:]
			}
		} else {
			d.NewRelease.ArtifactIDs = oldRelease.ArtifactIDs
			d.NewRelease.Env = map[string]string{"RELEASE_TYPE": "CONFIG"}
		}
		insertRelease(d.NewRelease)
		c.Assert(db.Exec(`INSERT INTO deployments (deployment_id, app_id, old_release_id, new_release_id, strategy, processes, tags, deploy_timeout, finished_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now()) RETURNING created_at`, d.ID, d.AppID, oldReleaseID, d.NewRelease.ID, d.Strategy, d.Processes, d.Tags, d.DeployTimeout), IsNil)
		deployments = append(deployments, d)

		oldRelease = d.NewRelease
		oldReleaseID = &oldRelease.ID
	}

	// Run migration to add deployments.type
	m.migrateTo(47)

	for i := 0; i < 10; i++ {
		var releaseType *string
		c.Assert(db.QueryRow(`SELECT type FROM deployments WHERE deployment_id = $1`, deployments[i].ID).Scan(&releaseType), IsNil)
		c.Assert(releaseType, Not(IsNil))
		if i%2 == 0 {
			c.Assert(*releaseType, Equals, "code")
		} else {
			c.Assert(*releaseType, Equals, "config")
		}
	}
}

func (MigrateSuite) TestHTTPConcurrencyShared(c *C) {
	db := setupTestDB(c, "controllertest_http_concurrency_shared")
	c.Assert(MigrateDB(db), IsNil)

	parent := "controller/apps/same"
	c.Assert(db.Exec(`INSERT INTO http_routes (parent_ref, service, domain) VALUES ($1, 'svc', 'cap-a.example.com')`, parent), IsNil)
	var got int
	c.Assert(db.QueryRow(`SELECT max_concurrent_requests FROM http_routes WHERE domain = 'cap-a.example.com'`).Scan(&got), IsNil)
	c.Assert(got, Equals, 512)

	err := db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ($1, 'svc', 'cap-b.example.com', 10)`, parent)
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_concurrent_requests"), Equals, true)

	c.Assert(db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ($1, 'svc', 'cap-c.example.com', 512)`, parent), IsNil)
	c.Assert(db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ('controller/apps/other', 'svc', 'cap-d.example.com', 10)`), IsNil)

	err = db.Exec(`UPDATE http_routes SET max_concurrent_requests = 30 WHERE domain = 'cap-a.example.com'`)
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_concurrent_requests"), Equals, true)

	tx, err := db.Begin()
	c.Assert(err, IsNil)
	c.Assert(tx.Exec(`UPDATE http_routes SET max_concurrent_requests = 20 WHERE parent_ref = $1`, parent), IsNil)
	c.Assert(tx.Commit(), IsNil)
	var n int64
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM http_routes WHERE parent_ref = $1 AND max_concurrent_requests = 20`, parent).Scan(&n), IsNil)
	c.Assert(n, Equals, int64(2))

	tx, err = db.Begin()
	c.Assert(err, IsNil)
	c.Assert(tx.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ($1, 'svc', 'cap-tx-a.example.com', 512)`, parent), IsNil)
	c.Assert(tx.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ($1, 'svc', 'cap-tx-b.example.com', 8)`, parent), IsNil)
	err = tx.Commit()
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "max_concurrent_requests"), Equals, true)

	c.Assert(db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ('', 'svc', 'cap-empty-a.example.com', 1)`), IsNil)
	c.Assert(db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ('', 'svc', 'cap-empty-b.example.com', 2)`), IsNil)

	err = db.Exec(`INSERT INTO http_routes (parent_ref, service, domain, max_concurrent_requests) VALUES ('controller/apps/range', 'svc', 'cap-range.example.com', 0)`)
	c.Assert(err, NotNil)
}

func (MigrateSuite) TestRegionColumnDefaultsToUS(c *C) {
	db := setupTestDB(c, "controllertest_region_default")
	var before postgres.Migrations
	var regionMig postgres.Migrations
	for _, m := range *migrations {
		if m.ID == 90 {
			regionMig = append(regionMig, m)
			continue
		}
		if m.ID > 90 {
			// Later migrations (workload placement is 91) must not run
			// before the region column exists. They are applied by the
			// final MigrateDB call below.
			continue
		}
		before = append(before, m)
	}
	c.Assert(len(regionMig), Equals, 1)
	c.Assert(before.Migrate(db), IsNil)

	var exists bool
	c.Assert(db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_name = 'cluster_settings' AND column_name = 'region'
	)`).Scan(&exists), IsNil)
	c.Assert(exists, Equals, false)

	c.Assert(regionMig.Migrate(db), IsNil)
	var region string
	c.Assert(db.QueryRow(`SELECT region FROM cluster_settings WHERE id = 1`).Scan(&region), IsNil)
	c.Assert(region, Equals, "US")

	err := db.Exec(`UPDATE cluster_settings SET region = 'https://evil.example'`)
	c.Assert(err, NotNil)

	c.Assert(db.Exec(`INSERT INTO cluster_region_links (region, domain, controller_url, dashboard_url, tls_pin)
		VALUES ('EU', 'eu.example.com', 'https://controller.eu.example.com', 'https://dashboard.eu.example.com', 'pin')`), IsNil)
	var keyCols int
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns
		WHERE table_name = 'cluster_region_links'
		AND column_name IN ('controller_key', 'cluster_key', 'key', 'password')`).Scan(&keyCols), IsNil)
	c.Assert(keyCols, Equals, 0)

	// A later controller start runs MigrateDB again. The link and the
	// restored US default both stay.
	c.Assert(MigrateDB(db), IsNil)
	var got string
	c.Assert(db.QueryRow(`SELECT region FROM cluster_region_links`).Scan(&got), IsNil)
	c.Assert(got, Equals, "EU")
	c.Assert(db.QueryRow(`SELECT region FROM cluster_settings WHERE id = 1`).Scan(&region), IsNil)
	c.Assert(region, Equals, "US")
}

func (MigrateSuite) TestWorkloadPlacementDefaultsToMixed(c *C) {
	db := setupTestDB(c, "controllertest_workload_placement")
	c.Assert(MigrateDB(db), IsNil)
	var mode string
	c.Assert(db.QueryRow(`SELECT workload_placement FROM cluster_settings WHERE id = 1`).Scan(&mode), IsNil)
	c.Assert(mode, Equals, "mixed")
	err := db.Exec(`UPDATE cluster_settings SET workload_placement = 'region'`)
	c.Assert(err, NotNil)
	c.Assert(db.Exec(`UPDATE cluster_settings SET workload_placement = 'split'`), IsNil)
	c.Assert(db.QueryRow(`SELECT workload_placement FROM cluster_settings WHERE id = 1`).Scan(&mode), IsNil)
	c.Assert(mode, Equals, "split")
}

// TestMigrateClearsPATScopes checks that migration 92 leaves personal access
// tokens with only the user scope. A row minted with cluster:admin or a
// service scope before the allowlist must not keep it.
func (MigrateSuite) TestMigrateClearsPATScopes(c *C) {
	db := setupTestDB(c, "controllertest_pat_scopes")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 92 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	userID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO users (id, handle, email, password_hash) VALUES ($1, 'core16-mig', 'core16-mig@flynn.test', 'x')`, userID), IsNil)
	rows := map[string]string{
		"cluster:admin":                    "",
		"*":                                "",
		"account:quota acme:issue":         "",
		"user cluster:admin":               "user",
		"cluster:admin,user":               "user",
		"user":                             "user",
		"":                                 "",
		"app:read app:deploy":              "",
		"gitreceive:build build:artifacts": "",
	}
	ids := map[string]string{}
	for scopes := range rows {
		id := random.UUID()
		ids[id] = scopes
		c.Assert(db.Exec(`INSERT INTO personal_access_tokens (id, user_id, name, scopes, token_hash) VALUES ($1, $2, 'mig', $3, $4)`, id, userID, scopes, random.Hex(16)), IsNil)
	}
	c.Assert(rest.Migrate(db), IsNil)
	for id, scopes := range ids {
		var got string
		c.Assert(db.QueryRow(`SELECT scopes FROM personal_access_tokens WHERE id = $1`, id).Scan(&got), IsNil)
		c.Assert(got, Equals, rows[scopes], Commentf("scopes=%q", scopes))
	}
}

// TestMigrateResetsDomainVerification checks that migration 93 clears
// verified_at on every custom domain. Before CORE-20 a tenant could mark any
// name verified by sending its own TXT records, so no stored row is trusted.
// The claim and token stay so the owner can re-run the DNS check.
func (MigrateSuite) TestMigrateResetsDomainVerification(c *C) {
	db := setupTestDB(c, "controllertest_domain_reset")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 93 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	for _, h := range []string{"com", "shop.example.com", "pending.example.com"} {
		at := "now()"
		if h == "pending.example.com" {
			at = "NULL"
		}
		c.Assert(db.Exec(`INSERT INTO verified_domains (hostname, owner_account, token, verified_at) VALUES ($1, 'user:core20', 'tok-'||$1, `+at+`)`, h), IsNil)
	}
	c.Assert(rest.Migrate(db), IsNil)
	var n int
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM verified_domains WHERE verified_at IS NOT NULL`).Scan(&n), IsNil)
	c.Assert(n, Equals, 0)
	var token string
	c.Assert(db.QueryRow(`SELECT token FROM verified_domains WHERE hostname = 'shop.example.com'`).Scan(&token), IsNil)
	c.Assert(token, Equals, "tok-shop.example.com")
}

// TestMigrateSetsDomainCheckedAt checks that migration 100 adds checked_at
// to verified_domains (CORE-56) and starts it at verified_at for rows that
// are verified, so they are re-checked domainRecheckAge after their last
// check rather than all at once or never.
func (MigrateSuite) TestMigrateSetsDomainCheckedAt(c *C) {
	db := setupTestDB(c, "controllertest_domain_checked")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 100 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	c.Assert(db.Exec(`INSERT INTO verified_domains (hostname, owner_account, token, verified_at) VALUES ('shop.example.com', 'user:core56', 't1', now() - interval '3 days')`), IsNil)
	c.Assert(db.Exec(`INSERT INTO verified_domains (hostname, owner_account, token, verified_at) VALUES ('pending.example.com', 'user:core56', 't2', NULL)`), IsNil)
	c.Assert(rest.Migrate(db), IsNil)
	var same bool
	c.Assert(db.QueryRow(`SELECT checked_at = verified_at FROM verified_domains WHERE hostname = 'shop.example.com'`).Scan(&same), IsNil)
	c.Assert(same, Equals, true)
	var checked *time.Time
	c.Assert(db.QueryRow(`SELECT checked_at FROM verified_domains WHERE hostname = 'pending.example.com'`).Scan(&checked), IsNil)
	c.Assert(checked, IsNil)
}

// TestMigrateScrubsAuditPasswords checks that migration 94 removes the clear
// text password that PATCH /users/:id stored in user.update rows before
// CORE-21, and keeps only whether a password was set.
func (MigrateSuite) TestMigrateScrubsAuditPasswords(c *C) {
	db := setupTestDB(c, "controllertest_audit_scrub")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 94 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	insert := func(action, data string) {
		c.Assert(db.Exec(`INSERT INTO core_audit (actor, action, data) VALUES ('cluster-key', $1, $2::jsonb)`, action, data), IsNil)
	}
	insert("user.update", `{"disabled":null,"email":null,"password":"core21-old-clear-pw"}`)
	insert("user.update", `{"disabled":true,"email":null,"password":null}`)
	insert("user.create", `{"handle":"core21"}`)
	c.Assert(rest.Migrate(db), IsNil)

	var n int
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM core_audit WHERE data::text LIKE '%core21-old-clear-pw%' OR data ? 'password'`).Scan(&n), IsNil)
	c.Assert(n, Equals, 0)
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM core_audit WHERE action = 'user.update' AND data->>'password_changed' = 'true'`).Scan(&n), IsNil)
	c.Assert(n, Equals, 1)
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM core_audit WHERE action = 'user.update' AND data->>'disabled' = 'true' AND NOT data ? 'password_changed'`).Scan(&n), IsNil)
	c.Assert(n, Equals, 1)
	c.Assert(db.QueryRow(`SELECT COUNT(*) FROM core_audit WHERE action = 'user.create' AND data->>'handle' = 'core21'`).Scan(&n), IsNil)
	c.Assert(n, Equals, 1)
}

// Migration 97 adds resources.instance_port with a unique index over live
// rows (CORE-39). Ports two live resources already share must not crash it:
// the oldest keeps the port, the others keep their env untouched. Deleted
// rows, unparsable values and rows without a port get no allocation.
func (MigrateSuite) TestMigrateInstancePortsKeepsOldestOfDuplicates(c *C) {
	db := setupTestDB(c, "controllertest_instance_ports")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 97 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	providerID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, 'c39', 'http://c39.example.com')`, providerID), IsNil)
	add := func(ext, env, age string, deleted bool) string {
		id := random.UUID()
		var del *time.Time
		if deleted {
			t := time.Now()
			del = &t
		}
		c.Assert(db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, created_at, deleted_at)
			VALUES ($1, $2, $3, $4::jsonb, now() - $5::interval, $6)`, id, providerID, ext, env, age, del), IsNil)
		return id
	}
	oldest := add("a", `{"FLYNN_INSTANCE_PORT":"3000"}`, "3 days", false)
	dup := add("b", `{"FLYNN_INSTANCE_PORT":"3000","X":"y"}`, "2 days", false)
	spaced := add("c", `{"FLYNN_INSTANCE_PORT":" 3002 "}`, "1 day", false)
	gone := add("d", `{"FLYNN_INSTANCE_PORT":"3001"}`, "1 day", true)
	junk := add("e", `{"FLYNN_INSTANCE_PORT":"abc"}`, "1 day", false)
	huge := add("f", `{"FLYNN_INSTANCE_PORT":"99999999999"}`, "1 day", false)
	none := add("g", `{"FOO":"bar"}`, "1 day", false)
	null := add("h", `null`, "1 day", false)
	c.Assert(rest.Migrate(db), IsNil)

	port := func(id string) *int {
		var p *int
		c.Assert(db.QueryRow(`SELECT instance_port FROM resources WHERE resource_id = $1`, id).Scan(&p), IsNil)
		return p
	}
	c.Assert(*port(oldest), Equals, 3000)
	c.Assert(port(dup), IsNil)
	c.Assert(*port(spaced), Equals, 3002)
	for _, id := range []string{gone, junk, huge, none, null} {
		c.Assert(port(id), IsNil)
	}
	var env string
	c.Assert(db.QueryRow(`SELECT env->>'FLYNN_INSTANCE_PORT' FROM resources WHERE resource_id = $1`, dup).Scan(&env), IsNil)
	c.Assert(env, Equals, "3000")

	// Two live rows cannot hold one port; a deleted row does not block it.
	err := db.Exec(`UPDATE resources SET instance_port = 3002 WHERE resource_id = $1`, none)
	c.Assert(postgres.IsUniquenessError(err, "resources_instance_port_key"), Equals, true, Commentf("err=%v", err))
	c.Assert(db.Exec(`UPDATE resources SET instance_port = 3001 WHERE resource_id = $1`, none), IsNil)
}

// TestMigrateCapsPATLifetime checks that migration 98 gives every live
// personal access token an expiry at most 365 days out (CORE-50). Before it a
// token with no expires_at never expired. Revoked rows and tokens that
// already expire sooner are left alone.
func (MigrateSuite) TestMigrateCapsPATLifetime(c *C) {
	db := setupTestDB(c, "controllertest_pat_lifetime")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 98 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	userID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO users (id, handle, email, password_hash) VALUES ($1, 'core50-mig', 'core50-mig@flynn.test', 'x')`, userID), IsNil)
	add := func(expires, revoked *time.Time) string {
		id := random.UUID()
		c.Assert(db.Exec(`INSERT INTO personal_access_tokens (id, user_id, name, token_hash, expires_at, revoked_at) VALUES ($1, $2, 'mig', $3, $4, $5)`, id, userID, random.Hex(16), expires, revoked), IsNil)
		return id
	}
	now := time.Now()
	soon := now.Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	far := now.Add(10 * 365 * 24 * time.Hour)
	revokedAt := now.Add(-time.Hour).UTC().Truncate(time.Second)
	never := add(nil, nil)
	tooFar := add(&far, nil)
	keep := add(&soon, nil)
	revoked := add(nil, &revokedAt)
	c.Assert(rest.Migrate(db), IsNil)

	get := func(id string) *time.Time {
		var t *time.Time
		c.Assert(db.QueryRow(`SELECT expires_at FROM personal_access_tokens WHERE id = $1`, id).Scan(&t), IsNil)
		return t
	}
	limit := now.Add(365 * 24 * time.Hour)
	for _, id := range []string{never, tooFar} {
		got := get(id)
		c.Assert(got, NotNil)
		c.Assert(got.Sub(limit) < time.Minute && limit.Sub(*got) < time.Minute, Equals, true, Commentf("got %v", got))
	}
	c.Assert(get(keep).Equal(soon), Equals, true)
	c.Assert(get(revoked), IsNil)
}

// TestMigrateStripsCloneURLCredentials checks that migration 106 removes the
// GitHub token (PLAT-01) from the clone_url of stored releases, from the events
// that have a copy of a release and from the jobs that cloned the repo, and
// changes nothing else.
func (MigrateSuite) TestMigrateStripsCloneURLCredentials(c *C) {
	db := setupTestDB(c, "controllertest_clone_url")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 106 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	appID := random.UUID()
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'clone-url')`, appID), IsNil)
	rows := map[string]string{
		`{"clone_url":"https://x-access-token:ghs_1@github.com/a/b.git","rev":"abc"}`: `{"clone_url":"https://github.com/a/b.git","rev":"abc"}`,
		`{"clone_url":"HTTPS://ghp_1@github.com/a/b.git"}`:                            `{"clone_url":"HTTPS://github.com/a/b.git"}`,
		`{"clone_url":"https://github.com/a/b.git"}`:                                  `{"clone_url":"https://github.com/a/b.git"}`,
		`{"clone_url":"https://github.com/a/b.git?by=u@example.com"}`:                 `{"clone_url":"https://github.com/a/b.git?by=u@example.com"}`,
		`{"clone_url":"git@github.com:a/b.git"}`:                                      `{"clone_url":"git@github.com:a/b.git"}`,
		`{"note":"https://u:p@example.com/"}`:                                         `{"note":"https://u:p@example.com/"}`,
		`{"note":"\"clone_url\": \"https://u:p@example.com/"}`:                        `{"note":"\"clone_url\": \"https://u:p@example.com/"}`,
		`{"clone_url":"https://u:a\\\"@b@github.com/a/b.git"}`:                        `{"clone_url":"https://github.com/a/b.git"}`,
		`null`: `null`,
	}
	// Every place an event has the meta of a release in, and a job event.
	events := []string{
		`{"id":"x","meta":META}`,
		`{"release":{"id":"x","meta":META},"prev_release":{"id":"y","meta":META}}`,
		`{"app":"a","deleted_releases":[{"id":"x","meta":META},{"id":"y","meta":META}]}`,
		`{"uuid":"x","meta":META}`,
	}
	eventTypes := []string{"release", "app_release", "app_deletion", "job"}
	ids := map[string]string{}
	for in := range rows {
		id := random.UUID()
		ids[in] = id
		c.Assert(db.Exec(`INSERT INTO releases (release_id, app_id, meta) VALUES ($1, $2, $3::text::jsonb)`, id, appID, in), IsNil)
		c.Assert(db.Exec(`INSERT INTO job_cache (job_id, cluster_id, app_id, release_id, state, meta) VALUES ($1::uuid, $1::text, $2, $1::uuid, 'down', $3::text::jsonb)`, id, appID, in), IsNil)
		for i, typ := range eventTypes {
			c.Assert(db.Exec(`INSERT INTO events (app_id, object_type, object_id, data) VALUES ($1, $2, $3::text, $4::text::jsonb)`, appID, typ, id, strings.ReplaceAll(events[i], "META", in)), IsNil)
		}
	}
	// The URL is also an argument of the taffy job. Another app's arguments
	// are its own.
	taffyID, taffyRelease, taffyJob, otherJob := random.UUID(), random.UUID(), random.UUID(), random.UUID()
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'taffy')`, taffyID), IsNil)
	c.Assert(db.Exec(`INSERT INTO releases (release_id, app_id) VALUES ($1, $2)`, taffyRelease, taffyID), IsNil)
	const args = `["/bin/taffy","app","https://x-access-token:ghs_1@github.com/a/b.git","main","me@example.com","-m","clone_url=https://ghp_1@github.com/a/b.git","-mclone_url=https://u:p@github.com/a/b.git","--meta=clone_url=https://ghp_1@github.com/a/b.git","-e","DB=https://u:p@example.com/"]`
	const cleanArgs = `["/bin/taffy","app","https://github.com/a/b.git","main","me@example.com","-m","clone_url=https://github.com/a/b.git","-mclone_url=https://github.com/a/b.git","--meta=clone_url=https://github.com/a/b.git","-e","DB=https://u:p@example.com/"]`
	for id, app := range map[string]string{taffyJob: taffyID, otherJob: appID} {
		c.Assert(db.Exec(`INSERT INTO job_cache (job_id, cluster_id, app_id, release_id, state, args) VALUES ($1::uuid, $1::text, $2, $3, 'down', $4::text::jsonb)`, id, app, taffyRelease, args), IsNil)
		c.Assert(db.Exec(`INSERT INTO events (app_id, object_type, object_id, data) VALUES ($1, 'job', $2::text, jsonb_build_object('args', $3::text::jsonb))`, app, id, args), IsNil)
	}

	// No update of a deleted release that an app still points to is allowed.
	c.Assert(db.Exec(`UPDATE releases SET deleted_at = now()`), IsNil)
	c.Assert(db.Exec(`UPDATE apps SET release_id = $1 WHERE app_id = $2`, ids[`{"clone_url":"HTTPS://ghp_1@github.com/a/b.git"}`], appID), IsNil)
	// Older controllers left the commit there after its deploy.
	pending := map[string]string{"('b', 'a', true, true)": "b", "('a', 'a', true, true)": "", "('b', 'a', false, true)": "", "('b', 'a', true, false)": "", "('b', NULL, true, true)": "b"}
	conns := map[string]string{}
	for values := range pending {
		app := random.UUID()
		conns[values] = app
		c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1::uuid, $1::text)`, app), IsNil)
		c.Assert(db.Exec(`INSERT INTO github_repo_connections (connection_id, app_id, installation_id, account_login, owner, repo, branch, pending_sha, last_deploy_sha, auto_deploy, wait_for_checks)
			SELECT $1, $1, 7, 'acme', 'acme', 'app', 'main', v.* FROM (VALUES `+values+`) v`, app), IsNil)
	}

	c.Assert(rest.Migrate(db), IsNil)

	for values, want := range pending {
		var got string
		c.Assert(db.QueryRow(`SELECT coalesce(pending_sha, '') FROM github_repo_connections WHERE app_id = $1`, conns[values]).Scan(&got), IsNil)
		c.Assert(got, Equals, want, Commentf("pending, last, auto, wait %s", values))
	}
	c.Assert(db.Exec(`UPDATE releases SET deleted_at = now()`), ErrorMatches, ".*cannot delete current app release.*")
	for in, want := range rows {
		var got bool
		for _, table := range []string{"releases", "job_cache"} {
			key := map[string]string{"releases": "release_id", "job_cache": "job_id"}[table]
			c.Assert(db.QueryRow(`SELECT meta = $2::text::jsonb FROM `+table+` WHERE `+key+` = $1`, ids[in], want).Scan(&got), IsNil)
			c.Assert(got, Equals, true, Commentf("%s %s", table, in))
		}
		for i, typ := range eventTypes {
			c.Assert(db.QueryRow(`SELECT data = $3::text::jsonb FROM events WHERE object_id = $1::text AND object_type = $2`, ids[in], typ, strings.ReplaceAll(events[i], "META", want)).Scan(&got), IsNil)
			c.Assert(got, Equals, true, Commentf("event %s %s", typ, in))
		}
	}
	for id, want := range map[string]string{taffyJob: cleanArgs, otherJob: args} {
		var job, event bool
		c.Assert(db.QueryRow(`SELECT args = $2::text::jsonb FROM job_cache WHERE job_id = $1`, id, want).Scan(&job), IsNil)
		c.Assert(db.QueryRow(`SELECT data->'args' = $2::text::jsonb FROM events WHERE object_id = $1::text`, id, want).Scan(&event), IsNil)
		c.Assert(job && event, Equals, true, Commentf("job args %t, event %t, want %s", job, event, want))
	}
}

// TestMigrateSetsBackupOwner checks that migration 108 gives the dumps from
// before it the owner their resource has.
func (MigrateSuite) TestMigrateSetsBackupOwner(c *C) {
	db := setupTestDB(c, "controllertest_backup_owner")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 108 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	provider := random.UUID()
	c.Assert(db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, 'mig', 'http://mig.example')`, provider), IsNil)
	owned, system := random.UUID(), random.UUID()
	c.Assert(db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1, $3, 'a', '{}', 'org:acme'), ($2, $3, 'b', '{}', NULL)`, owned, system, provider), IsNil)
	c.Assert(db.Exec(`INSERT INTO tenant_backup_dumps (resource_id, dump_timestamp, database_name) VALUES ($1, 't', 'x'), ($2, 't', 'x')`, owned, system), IsNil)
	c.Assert(rest.Migrate(db), IsNil)
	for id, want := range map[string]string{owned: "org:acme", system: ""} {
		var got string
		c.Assert(db.QueryRow(`SELECT owner_account FROM tenant_backup_dumps WHERE resource_id = $1`, id).Scan(&got), IsNil)
		c.Assert(got, Equals, want)
	}
}

// TestMigrateOwnersInLowerCase: CORE-81, an owner in upper case matched no user, who could
// be deleted while the app was theirs. CORE-80: the routes of an app are found by index.
func (MigrateSuite) TestMigrateOwnersInLowerCase(c *C) {
	db := setupTestDB(c, "controllertest_owner_case")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 115 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	provider, resource, id := random.UUID(), random.UUID(), random.UUID()
	upper, lower := "user:"+strings.ToUpper(id), "user:"+id
	// The dashboard gives a person without a controller user an id of its own.
	const own = "user:Zk9aQ-Bx7L2mN_pR4sT6vW8yA1cE3gI5kM7oQ9uS0wY"
	apps := map[string][2]string{random.UUID(): {upper, lower}, random.UUID(): {"org:Acme", "org:Acme"}, random.UUID(): {lower, lower}, random.UUID(): {own, own}}
	for app, owner := range apps {
		c.Assert(db.Exec(`INSERT INTO apps (app_id, name, owner_account) VALUES ($1, $2, $3)`, app, "a"+app[:8], owner[0]), IsNil)
	}
	c.Assert(db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, 'mig', 'http://mig.example')`, provider), IsNil)
	c.Assert(db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1, $2, 'a', '{}', $3)`, resource, provider, upper), IsNil)
	c.Assert(rest.Migrate(db), IsNil)
	var got string
	for app, owner := range apps {
		c.Assert(db.QueryRow(`SELECT owner_account FROM apps WHERE app_id = $1`, app).Scan(&got), IsNil)
		c.Assert(got, Equals, owner[1])
	}
	c.Assert(db.QueryRow(`SELECT owner_account FROM resources WHERE resource_id = $1`, resource).Scan(&got), IsNil)
	c.Assert(got, Equals, lower)
	// See also TestTheChecksOfARouteUseAnIndex.
	for _, table := range []string{"http_routes", "tcp_routes"} {
		c.Assert(db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE indexname = $1`, table+"_parent_ref_idx").Scan(&got), IsNil)
		c.Assert(strings.Contains(got, "(parent_ref) WHERE (deleted_at IS NULL)"), Equals, true, Commentf("%s", got))
	}
}

// TestMigrateAppSinks: CORE-90, a user can make a log sink for an app, and the ones of an app that
// was deleted before go away. A deleted sink has no config, because that has a secret.
func (MigrateSuite) TestMigrateAppSinks(c *C) {
	db := setupTestDB(c, "controllertest_app_sinks")
	var before, rest postgres.Migrations
	for _, m := range *migrations {
		if m.ID < 128 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	c.Assert(before.Migrate(db), IsNil)
	live, gone := random.UUID(), random.UUID()
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'live')`, live), IsNil)
	c.Assert(db.Exec(`INSERT INTO apps (app_id, name, deleted_at) VALUES ($1, 'gone', now())`, gone), IsNil)
	want := map[string]bool{}
	for app, stays := range map[string]bool{live: true, gone: false, "": true} {
		id := random.UUID()
		want[id] = stays
		c.Assert(db.Exec(`INSERT INTO sinks (sink_id, kind, config, app_id) VALUES ($1, 'syslog', '{}', NULLIF($2, '')::uuid)`, id, app), IsNil)
	}
	before128 := random.UUID() // somebody deleted it
	want[before128] = false
	c.Assert(db.Exec(`INSERT INTO sinks (sink_id, kind, config, deleted_at) VALUES ($1, 'syslog', '{}', now())`, before128), IsNil)
	c.Assert(rest.Migrate(db), IsNil)
	for id, stays := range want {
		var got, config bool
		c.Assert(db.QueryRow(`SELECT deleted_at IS NULL, config IS NOT NULL FROM sinks WHERE sink_id = $1`, id).Scan(&got, &config), IsNil)
		c.Assert(got, Equals, stays)
		c.Assert(config, Equals, stays)
	}
	c.Assert(db.Exec(`INSERT INTO sinks (kind, config, app_id) VALUES ('app_syslog', '{}', $1)`, live), IsNil)
}
