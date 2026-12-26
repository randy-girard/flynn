package tenantbackup_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// lockDump runs during once per restored database.
type lockDump struct {
	during func()
	err    error
}

func (d *lockDump) ListDatabases(context.Context, string) ([]string, error) {
	return []string{"appdb"}, nil
}
func (d *lockDump) DumpDatabase(_ context.Context, _, _ string, w io.Writer) error {
	_, err := io.WriteString(w, "data")
	return err
}
func (d *lockDump) RestoreDatabase(_ context.Context, _, _ string, r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if d.during != nil {
		d.during()
	}
	return d.err
}

func lockInput(st StatusStore, d *lockDump) Input {
	return Input{
		Policy:      IdentPolicy{},
		Target:      Target{ResourceID: "res-1", OwnerAccount: "user:shop", Role: "primary"},
		Destination: Destination{Backend: "s3", Allowed: true},
		Blobs:       tenantbackuptest.NewBlobs(),
		Status:      st,
		Dump:        d,
	}
}

// NEW-108: a backup that ran during a restore catalogued a half-restored
// database and could prune the good dump. The two exclude each other, and a
// restore leaves the record of the last attempt as it was.
func TestRunRestoreHoldsBackupLock(t *testing.T) {
	for _, fail := range []error{nil, errors.New("psql: boom")} {
		st := tenantbackuptest.NewStatus()
		dump := &lockDump{err: fail}
		in := lockInput(st, dump)
		got, err := RunBackup(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		before, _ := st.Get("res-1")
		ran := false
		dump.during = func() {
			ran = true
			next := in
			next.Now = time.Now().Add(time.Second)
			if _, err := RunBackup(context.Background(), next); !errors.Is(err, ErrBusy) {
				t.Errorf("backup during a restore: %v", err)
			}
			if err := RunRestore(context.Background(), in, got.Timestamp); !errors.Is(err, ErrBusy) {
				t.Errorf("restore during a restore: %v", err)
			}
			cur, _ := st.Get("res-1")
			if !RestoringFresh(cur, time.Now()) {
				t.Errorf("the restore holds no lock: %+v", cur)
			}
			res := []*ct.Resource{{ID: "res-1"}}
			if ids := Plan(time.Now().Add(100*time.Hour), res, map[string]Status{"res-1": {ResourceID: "res-1", RestoreHeartbeatAt: time.Now().Add(100 * time.Hour)}}, nil, nil); len(ids) != 0 {
				t.Errorf("the schedule starts a backup during a restore: %v", ids)
			}
		}
		if err := RunRestore(context.Background(), in, got.Timestamp); !errors.Is(err, fail) {
			t.Fatalf("restore: %v", err)
		}
		if !ran {
			t.Fatal("nothing was restored")
		}
		if after, _ := st.Get("res-1"); !reflect.DeepEqual(after, before) {
			t.Fatalf("the restore changed the status\nbefore %+v\nafter  %+v", before, after)
		}
		later := in
		later.Now = time.Now().Add(2 * time.Second)
		if _, err := RunBackup(context.Background(), later); err != nil {
			t.Fatalf("backup after the restore: %v", err)
		}
	}
}

func TestRunRestoreWaitsForNoRunningBackup(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	dump := &lockDump{}
	in := lockInput(st, dump)
	got, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Minute)
	if _, ok, err := st.Begin("res-1", Timestamp(now), "", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	dump.during = func() { t.Error("restored under a running backup") }
	if err := RunRestore(context.Background(), in, got.Timestamp); !errors.Is(err, ErrBusy) {
		t.Fatalf("restore during a backup: %v", err)
	}
}

// A plugin can be newer than the cluster. A controller without the restore
// lock still serves restores.
func TestRestoreLockOnAnOldController(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	t.Setenv("CONTROLLER_URL", srv.URL)
	st := NewHTTPStatus()
	now := time.Now()
	if ok, err := st.BeginRestore("res-1", "t1", now); err != nil || !ok {
		t.Fatalf("begin %v %v", ok, err)
	}
	if err := st.HeartbeatRestore("res-1", "t1", now); err != nil {
		t.Fatal(err)
	}
	if err := st.EndRestore("res-1", "t1"); err != nil {
		t.Fatal(err)
	}
}
