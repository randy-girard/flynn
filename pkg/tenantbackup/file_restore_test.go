package tenantbackup_test

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// A restore of an uploaded file is no RunRestore, so a scheduled backup stored the
// half-restored database as a good one (DATA-96).
func TestLockRestoreKeepsBackupsAway(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	backup := func(id string) error {
		in := lockInput(st, &lockDump{})
		in.Target.ResourceID = id
		_, err := RunBackup(context.Background(), in)
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	unlock, err := LockRestore(ctx, st, "res-2", "res-1")
	if err != nil {
		t.Fatal(err)
	}
	cancel() // The browser tab is closed, and the restore goes on.
	for _, id := range []string{"res-1", "res-2"} {
		if err := backup(id); !errors.Is(err, ErrBusy) {
			t.Errorf("a backup of %s during the restore: %v", id, err)
		}
	}
	if _, err := LockRestore(context.Background(), st, "res-1"); !errors.Is(err, ErrBusy) || LockErrorCode(err) != 409 {
		t.Errorf("a second restore: %v", err)
	}
	unlock()
	for _, id := range []string{"res-1", "res-2"} {
		if err := backup(id); err != nil {
			t.Errorf("a backup of %s after the restore: %v", id, err)
		}
	}

	// A backup runs: nothing stays locked.
	if _, ok, err := st.Begin("res-2", "20261227T080000Z", "", time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := LockRestore(context.Background(), st, "res-1", "res-2"); !errors.Is(err, ErrBusy) {
		t.Errorf("a restore during a backup: %v", err)
	}
	if ok, err := st.BeginRestore("res-1", "next", time.Now()); err != nil || !ok {
		t.Errorf("res-1 is still locked: %v %v", ok, err)
	}
	// The instance has no resource, so nothing backs it up.
	unlock, err = LockRestore(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := LockRestore(context.Background(), nil, "res-1"); err == nil || LockErrorCode(err) != 503 {
		t.Error("a restore without a lock")
	}
}
