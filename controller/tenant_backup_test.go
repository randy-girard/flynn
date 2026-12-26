package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
)

func (s *S) TestTenantBackupLock(c *C) {
	providerID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	resourceID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	otherID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	_ = s.hc.db.Exec(`DELETE FROM resources WHERE resource_id IN ($1, $2)`, resourceID, otherID)
	_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-test", "http://tenant-backup-test.example"), IsNil)
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'ext-1', '{}')`,
		resourceID, providerID), IsNil)
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'ext-2', '{}')`,
		otherID, providerID), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()

	res := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"20261111T160405Z"}`)
	c.Assert(res.Code, Equals, 200)
	var began ct.TenantBackupBegin
	c.Assert(json.Unmarshal(res.Body, &began), IsNil)
	c.Assert(began.Started, Equals, true)
	c.Assert(began.Status.AttemptState, Equals, "running")

	again := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"20261111T160406Z"}`)
	c.Assert(again.Code, Equals, http.StatusConflict)
	var busy ct.TenantBackupBegin
	c.Assert(json.Unmarshal(again.Body, &busy), IsNil)
	c.Assert(busy.Started, Equals, false)
	c.Assert(busy.Status.AttemptTimestamp, Equals, "20261111T160405Z")

	beat := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/heartbeat", `{"timestamp":"20261111T160405Z"}`)
	c.Assert(beat.Code, Equals, 200)

	c.Assert(s.api.tenantBackupRepo.TouchHeartbeat(resourceID, time.Now().Add(-3*time.Minute)), IsNil)
	taken := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"20261111T170000Z"}`)
	c.Assert(taken.Code, Equals, 200)
	var took ct.TenantBackupBegin
	c.Assert(json.Unmarshal(taken.Body, &took), IsNil)
	c.Assert(took.Started, Equals, true)
	c.Assert(took.Status.AttemptTimestamp, Equals, "20261111T170000Z")

	failed := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/finish", `{"state":"failed","error":"pg_dump failed","timestamp":"20261111T170000Z"}`)
	c.Assert(failed.Code, Equals, 200)
	dumps := s.backupJSON(c, http.MethodGet, "/tenant-backups/"+resourceID+"/dumps", "")
	c.Assert(dumps.Code, Equals, 200)
	c.Assert(string(dumps.Body), Equals, "[]")

	okBegin := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"20261111T180000Z"}`)
	c.Assert(okBegin.Code, Equals, 200)
	done := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/finish", `{"state":"succeeded","timestamp":"20261111T180000Z","databases":["appdb","shop"]}`)
	c.Assert(done.Code, Equals, 200)
	var success ct.TenantBackup
	c.Assert(json.Unmarshal(done.Body, &success), IsNil)
	c.Assert(success.LastSuccessTimestamp, Equals, "20261111T180000Z")

	listed := s.backupJSON(c, http.MethodGet, "/tenant-backups/"+resourceID+"/dumps", "")
	c.Assert(listed.Code, Equals, 200)
	var dumpRows []ct.TenantBackupDump
	c.Assert(json.Unmarshal(listed.Body, &dumpRows), IsNil)
	c.Assert(dumpRows, HasLen, 1)
	c.Assert(dumpRows[0].Timestamp, Equals, "20261111T180000Z")
	c.Assert(strings.Join(dumpRows[0].Databases, ","), Equals, "appdb,shop")

	fresh := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"20261111T190000Z"}`)
	c.Assert(fresh.Code, Equals, 200)
	refused := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/fail", `{"error":"tenant dumps are not stored in the platform postgres blobstore"}`)
	c.Assert(refused.Code, Equals, 200)
	var still ct.TenantBackup
	c.Assert(json.Unmarshal(refused.Body, &still), IsNil)
	c.Assert(still.AttemptState, Equals, "running")
	c.Assert(still.LastSuccessTimestamp, Equals, "20261111T180000Z")

	bad := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"../etc"}`)
	c.Assert(bad.Code, Equals, 400)
	badName := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/finish", `{"state":"succeeded","timestamp":"20261111T190000Z","databases":["../etc"]}`)
	c.Assert(badName.Code, Equals, 400)

	other := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+otherID+"/begin", `{"timestamp":"20261112T000000Z"}`)
	c.Assert(other.Code, Equals, 200)
	otherDone := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+otherID+"/finish", `{"state":"succeeded","timestamp":"20261112T000000Z","databases":["otherdb"]}`)
	c.Assert(otherDone.Code, Equals, 200)
	otherDumps := s.backupJSON(c, http.MethodGet, "/tenant-backups/"+otherID+"/dumps", "")
	body, err := io.ReadAll(strings.NewReader(string(otherDumps.Body)))
	c.Assert(err, IsNil)
	if strings.Contains(string(body), "appdb") || strings.Contains(string(body), resourceID) {
		c.Fatalf("resources shared a catalog: %s", body)
	}

	c.Assert(s.hc.db.Exec(`DELETE FROM tenant_backup_dumps WHERE resource_id = $1 AND dump_timestamp = $2`, resourceID, "20261111T180000Z"), IsNil)
	left, err := s.api.tenantBackupRepo.ListDumps(resourceID)
	c.Assert(err, IsNil)
	c.Assert(left, HasLen, 0)
	kept, err := data.NewTenantBackupRepo(s.hc.db).Get(resourceID)
	c.Assert(err, IsNil)
	c.Assert(kept.LastSuccessTimestamp, Equals, "20261111T180000Z")
}

type backupResponse struct {
	Code int
	Body []byte
}

func (s *S) backupJSON(c *C, method, path, body string) backupResponse {
	req, err := http.NewRequest(method, s.srv.URL+path, strings.NewReader(body))
	c.Assert(err, IsNil)
	req.SetBasicAuth("", authKey)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	c.Assert(err, IsNil)
	return backupResponse{Code: res.StatusCode, Body: raw}
}

// Every clickhouse resource's own database is d_<app>, and app names contain
// hyphens. The catalog refused it, so no clickhouse backup ever finished.
func (s *S) TestTenantBackupCatalogDatabaseNames(c *C) {
	providerID := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	resourceID := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-names", "http://tenant-backup-names.example"), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'ext-names', '{}')`,
		resourceID, providerID), IsNil)
	begin := func(ts string) {
		res := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin", `{"timestamp":"`+ts+`"}`)
		c.Assert(res.Code, Equals, 200)
	}
	finish := func(ts, name string) int {
		return s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["`+name+`"]}`).Code
	}
	begin("20261225T160000Z")
	for _, name := range []string{"", "-shop", "1shop", "a.b", "a/b", "..", strings.Repeat("a", 129)} {
		c.Check(finish("20261225T160000Z", name), Equals, 400, Commentf("%q", name))
	}
	c.Assert(finish("20261225T160000Z", "d_clickhouse-cliff-75455"), Equals, 200)
	listed := s.backupJSON(c, http.MethodGet, "/tenant-backups/"+resourceID+"/dumps", "")
	var dumps []ct.TenantBackupDump
	c.Assert(json.Unmarshal(listed.Body, &dumps), IsNil)
	c.Assert(dumps, HasLen, 1)
	c.Assert(dumps[0].Databases, DeepEquals, []string{"d_clickhouse-cliff-75455"})
}

// NEW-108: a restore holds a lock that excludes backups and other restores.
// It never touches the record of the last attempt.
func (s *S) TestTenantBackupRestoreLock(c *C) {
	providerID := "ffffffff-ffff-4fff-8fff-ffffffffffff"
	resourceID := "abababab-abab-4bab-8bab-abababababab"
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-restore", "http://tenant-backup-restore.example"), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'ext-restore', '{}')`,
		resourceID, providerID), IsNil)
	base := "/tenant-backups/" + resourceID
	post := func(path, body string) int { return s.backupJSON(c, http.MethodPost, base+path, body).Code }
	status := func() ct.TenantBackup {
		var st ct.TenantBackup
		c.Assert(json.Unmarshal(s.backupJSON(c, http.MethodGet, base, "").Body, &st), IsNil)
		return st
	}

	// NEW-129: the restore of another resource of the same instance locks this
	// one too, also before its first backup.
	c.Assert(post("/restore/begin", `{"token":"t0"}`), Equals, 200)
	c.Assert(post("/begin", `{"timestamp":"20261225T150000Z"}`), Equals, http.StatusConflict)
	c.Assert(post("/restore/begin", `{"token":"t1"}`), Equals, http.StatusConflict)
	c.Assert(status().AttemptState, Equals, "")
	c.Assert(post("/restore/end", `{"token":"t0"}`), Equals, 200)
	c.Assert(s.backupJSON(c, http.MethodPost, "/tenant-backups/abababab-abab-4bab-8bab-acacacacacac/restore/begin", `{"token":"t1"}`).Code, Equals, 404)
	c.Assert(post("/begin", `{"timestamp":"20261225T160000Z"}`), Equals, 200)
	c.Assert(post("/restore/begin", `{"token":"t1"}`), Equals, http.StatusConflict)
	c.Assert(post("/finish", `{"state":"failed","error":"dump failed","timestamp":"20261225T160000Z"}`), Equals, 200)
	before := status()

	c.Assert(post("/restore/begin", `{"token":""}`), Equals, 400)
	c.Assert(post("/restore/begin", `{"token":"t1"}`), Equals, 200)
	c.Assert(post("/restore/begin", `{"token":"t2"}`), Equals, http.StatusConflict)
	c.Assert(post("/begin", `{"timestamp":"20261225T170000Z"}`), Equals, http.StatusConflict)
	c.Assert(post("/restore/heartbeat", `{"token":"t2"}`), Equals, http.StatusConflict)
	c.Assert(post("/restore/heartbeat", `{"token":"t1"}`), Equals, 200)
	c.Assert(status().RestoreHeartbeatAt, NotNil)
	c.Assert(post("/restore/end", `{"token":"t2"}`), Equals, 200) // not the holder: no effect
	c.Assert(status().RestoreHeartbeatAt, NotNil)
	c.Assert(post("/restore/end", `{"token":"t1"}`), Equals, 200)
	c.Assert(status(), DeepEquals, before)

	c.Assert(post("/restore/begin", `{"token":"`+strings.Repeat("t", 65)+`"}`), Equals, 400)
	c.Assert(post("/restore/pause", `{"token":"t1"}`), Equals, 404)

	// A restore whose plugin died loses the lock after two minutes, to a
	// backup or to another restore.
	silent := func(age string) {
		c.Assert(s.hc.db.Exec(`UPDATE tenant_backup_status SET restore_heartbeat_at = now() - $2::interval WHERE resource_id = $1`, resourceID, age), IsNil)
	}
	c.Assert(post("/restore/begin", `{"token":"t3"}`), Equals, 200)
	silent("110 seconds")
	c.Assert(post("/begin", `{"timestamp":"20261225T180000Z"}`), Equals, http.StatusConflict)
	c.Assert(post("/restore/begin", `{"token":"t4"}`), Equals, http.StatusConflict)
	silent("130 seconds")
	c.Assert(post("/restore/begin", `{"token":"t4"}`), Equals, 200)
	c.Assert(post("/restore/heartbeat", `{"token":"t3"}`), Equals, http.StatusConflict)
	silent("130 seconds")
	c.Assert(post("/begin", `{"timestamp":"20261225T180000Z"}`), Equals, 200)
	c.Assert(post("/restore/heartbeat", `{"token":"t4"}`), Equals, http.StatusConflict)
}

// The owner is part of a dump's object keys, and a transfer moves only the
// resource. The catalog says which owner each dump was stored under.
func (s *S) TestTenantBackupDumpKeepsItsOwner(c *C) {
	providerID := "cdcdcdcd-cdcd-4dcd-8dcd-cdcdcdcdcdcd"
	resourceID := "cececece-cece-4ece-8ece-cececececece"
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-owner", "http://tenant-backup-owner.example"), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1, $2, 'ext-owner', '{}', 'user:old')`,
		resourceID, providerID), IsNil)
	base := "/tenant-backups/" + resourceID
	backup := func(ts string) {
		c.Assert(s.backupJSON(c, http.MethodPost, base+"/begin", `{"timestamp":"`+ts+`"}`).Code, Equals, 200)
		c.Assert(s.backupJSON(c, http.MethodPost, base+"/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["db_a","db_b"]}`).Code, Equals, 200)
	}
	backup("20261225T160000Z")
	c.Assert(s.hc.db.Exec(`UPDATE resources SET owner_account = 'org:new' WHERE resource_id = $1`, resourceID), IsNil)
	backup("20261226T160000Z")
	var dumps []ct.TenantBackupDump
	c.Assert(json.Unmarshal(s.backupJSON(c, http.MethodGet, base+"/dumps", "").Body, &dumps), IsNil)
	before, after := "user:old", "org:new"
	c.Assert(dumps, DeepEquals, []ct.TenantBackupDump{
		{Timestamp: "20261226T160000Z", Databases: []string{"db_a", "db_b"}, OwnerAccount: &after},
		{Timestamp: "20261225T160000Z", Databases: []string{"db_a", "db_b"}, OwnerAccount: &before},
	})
}

// NEW-109: a resource delete keeps the resource's row, so the catalog's
// foreign keys never fire. The status list says which resources are gone and
// whose they were, and the plugin drops a row once nothing needs it.
func (s *S) TestTenantBackupRowOfADeletedResource(c *C) {
	providerID := "edededed-eded-4ded-8ded-edededededed"
	resourceID := "acacacac-acac-4cac-8cac-acacacacacac"
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-gone", "http://tenant-backup-gone.example"), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1, $2, 'ext-gone', '{}', 'user:shop')`,
		resourceID, providerID), IsNil)
	base := "/tenant-backups/" + resourceID
	step := func(method, path, body string, code int) {
		c.Assert(s.backupJSON(c, method, base+path, body).Code, Equals, code, Commentf("%s %s", method, path))
	}
	row := func() *ct.TenantBackup {
		var all []*ct.TenantBackup
		c.Assert(json.Unmarshal(s.backupJSON(c, http.MethodGet, "/tenant-backups", "").Body, &all), IsNil)
		for _, b := range all {
			if b.ResourceID == resourceID {
				return b
			}
		}
		return nil
	}
	const ts = "20261225T160000Z"
	step(http.MethodPost, "/begin", `{"timestamp":"`+ts+`"}`, 200)
	step(http.MethodPost, "/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["appdb"]}`, 200)
	c.Assert(row().Provider, Equals, "tenant-backup-gone")
	c.Assert(row().OwnerAccount, Equals, "user:shop")
	c.Assert(row().ResourceDeletedAt, IsNil)

	step(http.MethodDelete, "/dumps/"+ts, "", 200)
	step(http.MethodDelete, "", "", 409) // the resource is there
	step(http.MethodPost, "/begin", `{"timestamp":"`+ts+`"}`, 200)
	c.Assert(s.hc.db.Exec(`UPDATE resources SET deleted_at = now() WHERE resource_id = $1`, resourceID), IsNil)
	c.Assert(row().ResourceDeletedAt, NotNil)
	step(http.MethodDelete, "", "", 409) // a backup is running
	step(http.MethodPost, "/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["appdb"]}`, 200)
	step(http.MethodDelete, "", "", 409) // its objects are named here only
	step(http.MethodDelete, "/dumps/"+ts, "", 200)
	step(http.MethodPost, "/restore/begin", `{"token":"t"}`, 200)
	step(http.MethodDelete, "", "", 409) // a restore is running
	step(http.MethodPost, "/restore/end", `{"token":"t"}`, 200)
	step(http.MethodDelete, "", "", 200)
	c.Assert(row(), IsNil)
	step(http.MethodDelete, "", "", 404)
}

// NEW-128: only a status row tells of a backup that never finished. It keeps the
// accounts whose keys the objects can have.
func (s *S) TestTenantBackupStatusKeepsTheOwners(c *C) {
	providerID := "dbdbdbdb-dbdb-4bdb-8bdb-dbdbdbdbdbdb"
	resourceID := "dededede-dede-4ede-8ede-dededededede"
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`,
		providerID, "tenant-backup-moved", "http://tenant-backup-moved.example"), IsNil)
	defer func() {
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}()
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env) VALUES ($1, $2, 'ext-moved', '{}')`,
		resourceID, providerID), IsNil)
	tenancy := data.NewTenancyRepo(s.hc.db)
	move := func(owner string) { c.Assert(tenancy.SetResourceOwner(resourceID, owner), IsNil) }
	owners := func() []string {
		res := s.backupJSON(c, http.MethodGet, "/tenant-backups/"+resourceID, "")
		c.Assert(res.Code, Equals, 200)
		var st ct.TenantBackup
		c.Assert(json.Unmarshal(res.Body, &st), IsNil)
		return st.Owners
	}
	second := 0
	begin := func(owner string) {
		c.Assert(s.hc.db.Exec(`UPDATE tenant_backup_status SET heartbeat_at = NULL WHERE resource_id = $1`, resourceID), IsNil)
		second++
		res := s.backupJSON(c, http.MethodPost, "/tenant-backups/"+resourceID+"/begin",
			fmt.Sprintf(`{"timestamp":"20261225T1600%02dZ"%s}`, second, owner))
		c.Assert(res.Code, Equals, 200, Commentf("%s", res.Body))
	}
	// The plugin read the owner before the app moved, and stores under it.
	move("user:now")
	begin(`,"owner_account":"user:before"`)
	c.Assert(owners(), DeepEquals, []string{"user:before"})
	begin(`,"owner_account":"user:before"`)
	begin("") // a plugin from before this
	begin(`,"owner_account":""`)
	c.Assert(owners(), DeepEquals, []string{"user:before", "user:now", ""})
	move("org:next") // a transfer changes nothing here
	c.Assert(owners(), HasLen, 3)
}
