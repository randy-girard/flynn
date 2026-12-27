package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// These tests run the plugins' backup core with its real HTTP client against
// the controller: a wrong route or field name otherwise looks like an older
// controller, and the backup or restore then runs without its lock.

type hookDump struct{ dump, restore func() }

func (d *hookDump) ListDatabases(context.Context, string) ([]string, error) {
	return []string{"appdb"}, nil
}

func (d *hookDump) DumpDatabase(_ context.Context, _, _ string, w io.Writer) error {
	if d.dump != nil {
		d.dump()
	}
	_, err := io.WriteString(w, "data")
	return err
}

func (d *hookDump) RestoreDatabase(_ context.Context, _, _ string, r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if d.restore != nil {
		d.restore()
	}
	return nil
}

// backupClient is a resource of user:old and the input to back it up.
func (s *S) backupClient(c *C, resourceID string) (tenantbackup.Input, *tenantbackuptest.Blobs, *hookDump, func()) {
	providerID := "f" + resourceID[1:]
	c.Assert(s.hc.db.Exec(`INSERT INTO providers (provider_id, name, url) VALUES ($1, $2, $3)`, providerID, "p-"+resourceID, "http://"+resourceID+".example"), IsNil)
	c.Assert(s.hc.db.Exec(`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1, $2, $3, '{}', 'user:old')`, resourceID, providerID, "ext-"+resourceID), IsNil)
	oldURL, oldKey := os.Getenv("CONTROLLER_URL"), os.Getenv("CONTROLLER_KEY")
	os.Setenv("CONTROLLER_URL", s.srv.URL)
	os.Setenv("CONTROLLER_KEY", authKey)
	blobs, dump := tenantbackuptest.NewBlobs(), &hookDump{}
	in := tenantbackup.Input{
		Policy:      tenantbackup.IdentPolicy{},
		Target:      tenantbackup.Target{ResourceID: resourceID, OwnerAccount: "user:old", Role: "primary"},
		Destination: tenantbackup.Destination{Backend: "s3", Allowed: true},
		Blobs:       blobs, Status: tenantbackup.NewHTTPStatus(), Dump: dump,
	}
	cleanup := func() {
		os.Setenv("CONTROLLER_URL", oldURL)
		os.Setenv("CONTROLLER_KEY", oldKey)
		_ = s.hc.db.Exec(`DELETE FROM resources WHERE provider_id = $1`, providerID)
		_ = s.hc.db.Exec(`DELETE FROM providers WHERE provider_id = $1`, providerID)
	}
	return in, blobs, dump, cleanup
}

func (s *S) TestTenantRestoreLockOverHTTP(c *C) {
	in, _, dump, cleanup := s.backupClient(c, "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1")
	defer cleanup()
	id, ctx := in.Target.ResourceID, context.Background()
	in.Now = time.Now().Add(-time.Hour)
	res, err := tenantbackup.RunBackup(ctx, in)
	c.Assert(err, IsNil)
	before, err := in.Status.Get(id)
	c.Assert(err, IsNil)
	during := false
	dump.restore = func() {
		during = true
		next := in
		next.Now = time.Now()
		_, err := tenantbackup.RunBackup(ctx, next)
		c.Check(errors.Is(err, tenantbackup.ErrBusy), Equals, true, Commentf("%v", err))
		c.Check(errors.Is(tenantbackup.RunRestore(ctx, in, res.Timestamp), tenantbackup.ErrBusy), Equals, true)
		c.Check(errors.Is(in.Status.HeartbeatRestore(id, "another", time.Now()), tenantbackup.ErrLock), Equals, true)
		st, _ := in.Status.Get(id)
		c.Check(tenantbackup.RestoringFresh(st, time.Now()), Equals, true)
	}
	c.Assert(tenantbackup.RunRestore(ctx, in, res.Timestamp), IsNil)
	c.Assert(during, Equals, true)
	after, err := in.Status.Get(id)
	c.Assert(err, IsNil)
	c.Assert(after, DeepEquals, before)
}

// A backup whose heartbeat stopped loses its lock to a restore for good,
// also once that restore is over.
func (s *S) TestTenantBackupThatLostItsLockToARestore(c *C) {
	in, _, _, cleanup := s.backupClient(c, "b1b1b1b1-b1b1-4b1b-8b1b-b1b1b1b1b1b1")
	defer cleanup()
	const ts = "20261225T160000Z"
	id, now := in.Target.ResourceID, time.Now()
	_, ok, err := in.Status.Begin(id, ts, in.Target.OwnerAccount, now)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	ok, err = in.Status.BeginRestore(id, "token", now)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, false) // its heartbeat is fresh
	c.Assert(s.api.tenantBackupRepo.TouchHeartbeat(id, now.Add(-3*time.Minute)), IsNil)
	ok, err = in.Status.BeginRestore(id, "token", now)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	c.Check(in.Status.Heartbeat(id, ts, now), Equals, tenantbackup.ErrLock)
	c.Assert(in.Status.EndRestore(id, "token"), IsNil)
	c.Check(in.Status.Heartbeat(id, ts, now), Equals, tenantbackup.ErrLock)
	c.Check(in.Status.Finish(id, ts, "succeeded", "", []string{"appdb"}, "user:old", now), Equals, tenantbackup.ErrLock)
	st, err := in.Status.Get(id)
	c.Assert(err, IsNil)
	c.Check(st.AttemptState, Equals, "failed")
	c.Check(st.AttemptError, Not(Equals), "")
	c.Check(st.LastSuccessTimestamp, Equals, "")
}

// The keys have the owner that the plugin read before the backup. The
// catalog must not name the one that the resource has by the end.
func (s *S) TestTenantBackupTransferredWhileItRuns(c *C) {
	in, blobs, dump, cleanup := s.backupClient(c, "c1c1c1c1-c1c1-4c1c-8c1c-c1c1c1c1c1c1")
	defer cleanup()
	ctx := context.Background()
	dump.dump = func() {
		c.Assert(s.hc.db.Exec(`UPDATE resources SET owner_account = 'org:new' WHERE resource_id = $1`, in.Target.ResourceID), IsNil)
	}
	res, err := tenantbackup.RunBackup(ctx, in)
	c.Assert(err, IsNil)
	in.Target.OwnerAccount = "org:new"
	c.Check(tenantbackup.RunRestore(ctx, in, res.Timestamp), IsNil)
	c.Check(tenantbackup.DeleteAll(ctx, in), IsNil)
	c.Check(blobs.Keys(), HasLen, 0)
}

// While a controller from before migration 108 still runs, it catalogues
// backups without an owner. That is not the same as "no account".
func (s *S) TestTenantBackupCataloguedByAnOlderController(c *C) {
	in, blobs, _, cleanup := s.backupClient(c, "d1d1d1d1-d1d1-4d1d-8d1d-d1d1d1d1d1d1")
	defer cleanup()
	id, ctx := in.Target.ResourceID, context.Background()
	res, err := tenantbackup.RunBackup(ctx, in)
	c.Assert(err, IsNil)
	c.Assert(s.hc.db.Exec(`DELETE FROM tenant_backup_dumps WHERE resource_id = $1`, id), IsNil)
	c.Assert(s.hc.db.Exec(`INSERT INTO tenant_backup_dumps (resource_id, dump_timestamp, database_name) VALUES ($1, $2, 'appdb')`, id, res.Timestamp), IsNil)
	c.Check(tenantbackup.RunRestore(ctx, in, res.Timestamp), IsNil)
	c.Check(tenantbackup.DeleteAll(ctx, in), IsNil)
	c.Check(blobs.Keys(), HasLen, 0)
}

// DATA-119: nobody reads the answer of a scheduled backup, so the catalog keeps what the
// backup does not have.
func (s *S) TestTenantBackupKeepsItsNotes(c *C) {
	in, _, _, cleanup := s.backupClient(c, "f1f1f1f1-f1f1-4f1f-8f1f-f1f1f1f1f1f1")
	defer cleanup()
	want := []string{`no rows of "a, b" {x} (Set).`, "\"it's \\\\ d\" is detached"}
	in.Notes = func() []string { return want }
	_, err := tenantbackup.RunBackup(context.Background(), in)
	c.Assert(err, IsNil)
	view, err := tenantbackup.ReadView(in.Status, in.Target.ResourceID, in.Destination, time.Now())
	c.Assert(err, IsNil)
	c.Assert(view.Backups, HasLen, 1)
	c.Check(view.Backups[0].Notes, DeepEquals, want)
	c.Check(view.Backups[0].Databases, DeepEquals, []string{"appdb"})

	// An older plugin sends none, and a bad one too much.
	id := in.Target.ResourceID
	const ts = "20261225T160000Z"
	_, ok, err := in.Status.Begin(id, ts, in.Target.OwnerAccount, time.Now())
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	finish := func(notes string) int {
		return s.backupJSON(c, "POST", "/tenant-backups/"+id+"/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["appdb"]`+notes+`}`).Code
	}
	c.Check(finish(`,"notes":["`+strings.Repeat("x", tenantbackup.MaxNoteBytes+1)+`"]`), Equals, 400)
	c.Check(finish(`,"notes":["x"`+strings.Repeat(`,"x"`, tenantbackup.MaxNotes)+`]`), Equals, 400)
	c.Check(finish(""), Equals, 200)
	dumps, err := in.Status.ListDumps(id)
	c.Assert(err, IsNil)
	c.Assert(dumps, HasLen, 2)
	for _, d := range dumps {
		if d.Timestamp == ts {
			c.Check(d.Notes, HasLen, 0)
		}
	}
}

// An older plugin does not send the owner. A bad one is refused.
func (s *S) TestTenantBackupFinishOwner(c *C) {
	in, _, _, cleanup := s.backupClient(c, "e1e1e1e1-e1e1-4e1e-8e1e-e1e1e1e1e1e1")
	defer cleanup()
	const ts = "20261225T160000Z"
	id := in.Target.ResourceID
	finish := func(owner string) int {
		return s.backupJSON(c, "POST", "/tenant-backups/"+id+"/finish", `{"state":"succeeded","timestamp":"`+ts+`","databases":["appdb"]`+owner+`}`).Code
	}
	owner := func() *string {
		dumps, err := in.Status.ListDumps(id)
		c.Assert(err, IsNil)
		c.Assert(dumps, HasLen, 1)
		c.Assert(dumps[0].Owner, NotNil)
		return dumps[0].Owner
	}
	begin := func() {
		c.Assert(in.Status.DeleteDump(id, ts), IsNil) // a timestamp is used once
		_, ok, err := in.Status.Begin(id, ts, in.Target.OwnerAccount, time.Now())
		c.Assert(err, IsNil)
		c.Assert(ok, Equals, true)
	}
	begin()
	for _, bad := range []string{"../x", "a/b"} {
		c.Check(finish(`,"owner_account":"`+bad+`"`), Equals, 400)
	}
	c.Assert(finish(""), Equals, 200)
	c.Check(*owner(), Equals, "user:old")
	begin()
	c.Assert(finish(`,"owner_account":""`), Equals, 200)
	c.Check(*owner(), Equals, "")
	begin()
	c.Assert(finish(`,"owner_account":"org:x"`), Equals, 200)
	c.Check(*owner(), Equals, "org:x")
}

// While a controller from before migration 108 still runs, a backup has no
// recorded owner: it is the one the resource has. A transfer after that
// writes it down.
func (s *S) TestTransferRecordsTheOwnerOfOlderBackups(c *C) {
	const appID = "f2f2f2f2-f2f2-4f2f-8f2f-f2f2f2f2f2f2"
	in, blobs, _, cleanup := s.backupClient(c, "a2a2a2a2-a2a2-4a2a-8a2a-a2a2a2a2a2a2")
	defer cleanup()
	id, ctx := in.Target.ResourceID, context.Background()
	c.Assert(s.hc.db.Exec(`INSERT INTO apps (app_id, name, owner_account) VALUES ($1, 'backup-transfer', 'user:old')`, appID), IsNil)
	c.Assert(s.hc.db.Exec(`INSERT INTO app_resources (app_id, resource_id) VALUES ($1, $2)`, appID, id), IsNil)
	defer s.hc.db.Exec(`DELETE FROM app_resources WHERE app_id = $1`, appID)
	in.Now = time.Now().Add(-48 * time.Hour)
	for _, to := range []struct {
		owner string
		move  func(owner string) error
	}{
		{"org:new", func(owner string) error { return s.api.tenancy.TransferApp(appID, owner) }},
		{"user:last", func(owner string) error { return s.api.tenancy.SetResourceOwner(id, owner) }},
	} {
		res, err := tenantbackup.RunBackup(ctx, in)
		c.Assert(err, IsNil)
		c.Assert(s.hc.db.Exec(`UPDATE tenant_backup_dumps SET owner_account = NULL WHERE resource_id = $1 AND dump_timestamp = $2`, id, res.Timestamp), IsNil)
		c.Assert(to.move(to.owner), IsNil)
		in.Target.OwnerAccount, in.Now = to.owner, in.Now.Add(24*time.Hour)
		c.Check(tenantbackup.RunRestore(ctx, in, res.Timestamp), IsNil)
	}
	c.Check(tenantbackup.DeleteAll(ctx, in), IsNil)
	c.Check(blobs.Keys(), HasLen, 0)
}

// Forget waits for the row that a Finish holds, and then must see the backup
// that Finish catalogued.
func (s *S) TestForgetDuringFinishKeepsTheRow(c *C) {
	in, _, _, cleanup := s.backupClient(c, "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2")
	defer cleanup()
	const ts = "20261225T160000Z"
	id := in.Target.ResourceID
	_, ok, err := in.Status.Begin(id, ts, in.Target.OwnerAccount, time.Now())
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	c.Check(in.Status.Forget(id), Equals, tenantbackup.ErrBusy) // live, and backed up
	c.Assert(s.api.tenantBackupRepo.TouchHeartbeat(id, time.Now().Add(-3*time.Minute)), IsNil)
	c.Assert(s.hc.db.Exec(`UPDATE resources SET deleted_at = now() WHERE resource_id = $1`, id), IsNil)

	tx, err := s.hc.db.Begin()
	c.Assert(err, IsNil)
	defer tx.Rollback()
	// What Finish does, up to its commit.
	c.Assert(tx.Exec(`UPDATE tenant_backup_status SET attempt_state = 'succeeded', heartbeat_at = now() - interval '3 minutes' WHERE resource_id = $1`, id), IsNil)
	c.Assert(tx.Exec(`INSERT INTO tenant_backup_dumps (resource_id, dump_timestamp, database_name, owner_account) VALUES ($1, $2, 'appdb', 'user:old')`, id, ts), IsNil)
	done := make(chan error, 1)
	go func() { done <- s.api.tenantBackupRepo.Forget(id) }()
	time.Sleep(500 * time.Millisecond)
	c.Assert(tx.Commit(), IsNil)
	c.Check(<-done, Equals, data.ErrTenantBackupLock)
	_, err = s.api.tenantBackupRepo.Get(id)
	c.Check(err, IsNil)
}

// A second backup with the timestamp of the first would overwrite its
// objects, and delete them if it fails.
func (s *S) TestTenantBackupTimestampIsUsedOnce(c *C) {
	in, _, _, cleanup := s.backupClient(c, "c2c2c2c2-c2c2-4c2c-8c2c-c2c2c2c2c2c2")
	defer cleanup()
	in.Now = time.Now()
	_, err := tenantbackup.RunBackup(context.Background(), in)
	c.Assert(err, IsNil)
	_, err = tenantbackup.RunBackup(context.Background(), in)
	c.Check(err, Equals, tenantbackup.ErrBusy)
	in.Now = in.Now.Add(time.Second)
	_, err = tenantbackup.RunBackup(context.Background(), in)
	c.Check(err, IsNil)
}

// While an older controller still runs, a backup that it starts does not see
// the restore lock. This one does not let it go on.
func (s *S) TestBackupStartedByAnOlderControllerDuringARestore(c *C) {
	in, _, _, cleanup := s.backupClient(c, "e2e2e2e2-e2e2-4e2e-8e2e-e2e2e2e2e2e2")
	defer cleanup()
	const ts = "20261226T000000Z"
	id, now := in.Target.ResourceID, time.Now()
	_, err := tenantbackup.RunBackup(context.Background(), in)
	c.Assert(err, IsNil)
	ok, err := in.Status.BeginRestore(id, "token", now)
	c.Assert(err, IsNil)
	c.Assert(ok, Equals, true)
	c.Assert(s.hc.db.Exec(`UPDATE tenant_backup_status SET attempt_state = 'running', attempt_timestamp = $2, heartbeat_at = now() WHERE resource_id = $1`, id, ts), IsNil)
	c.Check(in.Status.Heartbeat(id, ts, now), Equals, tenantbackup.ErrLock)
	c.Check(in.Status.Finish(id, ts, "succeeded", "", []string{"appdb"}, "user:old", now), Equals, tenantbackup.ErrLock)
	c.Check(in.Status.Finish(id, ts, "failed", "no lock", nil, "user:old", now), IsNil)
}
