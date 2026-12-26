package tenantbackup_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// checkCatalog fails for each catalogued backup that lost an object.
func checkCatalog(t *testing.T, st StatusStore, blobs *tenantbackuptest.Blobs) {
	t.Helper()
	dumps, err := st.ListDumps("res-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dumps {
		for _, db := range d.Databases {
			if key := "backups/user:shop/res-1/" + d.Timestamp + "/" + db; !slices.Contains(blobs.Keys(), key) {
				t.Errorf("the catalog lists %s, whose object is gone; left %v", key, blobs.Keys())
			}
		}
	}
}

// lostAnswer commits a successful Finish and loses the answer.
type lostAnswer struct{ *tenantbackuptest.Status }

func (s lostAnswer) Finish(id, ts, state, msg string, dbs []string, owner string, now time.Time) error {
	err := s.Status.Finish(id, ts, state, msg, dbs, owner, now)
	if err == nil && state == "succeeded" {
		return errors.New("read tcp: connection reset by peer")
	}
	return err
}

// A controller that restarts after it recorded the backup leaves a backup in
// the catalog. Its objects must stay.
func TestBackupWithoutAnAnswerKeepsItsObjects(t *testing.T) {
	st := lostAnswer{tenantbackuptest.NewStatus()}
	in := lockInput(st, &lockDump{})
	if _, err := RunBackup(context.Background(), in); err == nil {
		t.Error("the lost answer is not reported")
	}
	if cur, _ := st.Get("res-1"); cur.AttemptState != "succeeded" {
		t.Errorf("status %+v", cur)
	}
	checkCatalog(t, st, in.Blobs.(*tenantbackuptest.Blobs))
}

type failingDump struct{ lockDump }

func (failingDump) DumpDatabase(context.Context, string, string, io.Writer) error {
	return errors.New("dump failed")
}

// A second backup in the same second, or after the clock went back, has the
// keys of the first. If it failed it deleted them.
func TestBackupOfACataloguedTimestampIsRefused(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	in := lockInput(st, &lockDump{})
	in.Now = time.Now()
	if _, err := RunBackup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	in.Dump = &failingDump{}
	if _, err := RunBackup(context.Background(), in); !errors.Is(err, ErrBusy) {
		t.Errorf("second backup: %v", err)
	}
	checkCatalog(t, st, in.Blobs.(*tenantbackuptest.Blobs))
}

// The delete that goes on after a deprovision answered leaves a backup from
// after its start alone: the deprovision may have failed.
func TestDeprovisionLeavesALaterBackup(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, &lockDump{})
	in.Blobs, in.Now = mem, time.Now().Add(-24*time.Hour)
	first, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	slow := in
	blobs := stuckBlobs{mem, make(chan struct{})}
	slow.Blobs, slow.Now = blobs, time.Time{}
	res := []*ct.Resource{{ID: "res-1", ExternalID: "/instances/1", OwnerAccount: "user:shop"}}
	if err := DeleteResourceBackups(context.Background(), res, "/instances/1", slow); !errors.Is(err, ErrStillDeleting) {
		t.Fatal(err)
	}
	in.Now = time.Now().Add(time.Second)
	if _, err := RunBackup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	close(blobs.release)
	eventually(t, "the first backup is gone", func() bool {
		d, _ := st.ListDumps("res-1")
		return !ListedTimestamp(d, first.Timestamp)
	})
	time.Sleep(100 * time.Millisecond) // the listing comes after the catalog
	checkCatalog(t, st, mem)
}

// hookDump calls hook before each dump.
type hookDump struct {
	*tenantbackuptest.Dump
	hook func(name string)
}

func (d *hookDump) DumpDatabase(ctx context.Context, u, name string, w io.Writer) error {
	d.hook(name)
	return d.Dump.DumpDatabase(ctx, u, name, w)
}

// A deprovision that then fails leaves the resource. A backup that was
// running is in the catalog and can be restored.
func TestDeprovisionLeavesARunningBackup(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, nil)
	in.Blobs, in.Now = mem, time.Now()
	in.Dump = &hookDump{Dump: &tenantbackuptest.Dump{Names: []string{"appdb", "other"}}, hook: func(name string) {
		if name != "other" {
			return
		}
		del := in
		del.Now = in.Now.Add(10 * time.Second)
		if err := DeleteForDeprovision(context.Background(), del); err != nil {
			t.Error(err)
		}
	}}
	res, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkCatalog(t, st, mem)
	if err := RunRestore(context.Background(), in, res.Timestamp); err != nil {
		t.Errorf("the backup is in the catalog and its restore fails: %v", err)
	}
	if err := DeleteAll(context.Background(), in); err != nil || len(mem.Keys()) != 0 {
		t.Errorf("after the resource is deleted: %v %v", err, mem.Keys())
	}
}

// listThen runs then after ListDumps has answered.
type listThen struct {
	StatusStore
	then func()
}

func (s listThen) ListDumps(id string) ([]Dump, error) {
	d, err := s.StatusStore.ListDumps(id)
	s.then()
	return d, err
}

// The backup that runs ends while the deprovision reads what there is.
func TestDeprovisionLeavesABackupThatJustEnded(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, nil)
	in.Blobs, in.Now = mem, time.Now()
	dumping, goOn, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	in.Dump = &hookDump{Dump: &tenantbackuptest.Dump{Names: []string{"appdb"}}, hook: func(string) {
		close(dumping)
		<-goOn
	}}
	go func() {
		_, err := RunBackup(context.Background(), in)
		ended <- err
	}()
	<-dumping
	del := in
	del.Now = in.Now.Add(10 * time.Second)
	del.Status = listThen{st, func() {
		close(goOn)
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}}
	if err := DeleteForDeprovision(context.Background(), del); err != nil {
		t.Fatal(err)
	}
	checkCatalog(t, st, mem)
}

// Without a status row no backup runs, and what a broken one left goes too.
func TestDeprovisionOfAResourceWithoutAStatus(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	mem.Objects["backups/user:shop/res-1/20261111T120000Z/appdb"] = []byte("left")
	in := lockInput(st, nil)
	in.Blobs = mem
	if err := DeleteForDeprovision(context.Background(), in); err != nil || len(mem.Keys()) != 0 {
		t.Errorf("deprovision: %v; left %v", err, mem.Keys())
	}
}

// The error of a request has its URL, and the key in it the account that had
// the resource before a transfer. The new one reads the error.
func TestBackupErrorsDoNotNameTheOwner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		_ = c.Close()
	}))
	defer srv.Close()
	t.Setenv("BLOBSTORE_URL", srv.URL)
	b, ctx, key := NewHTTPBlobs(), context.Background(), "backups/user:previous/res-1/"+oldStamp+"/appdb"
	_, headErr := b.Head(ctx, key)
	_, getErr := b.Get(ctx, key)
	_, listErr := b.List(ctx, "backups/user:previous/res-1")
	for name, err := range map[string]error{
		"put": b.Put(ctx, key, strings.NewReader("x")), "head": headErr, "get": getErr, "delete": b.Delete(ctx, key), "list": listErr,
	} {
		if err == nil || strings.Contains(err.Error(), "previous") || !strings.Contains(err.Error(), "blobstore") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another may take a lock that was not refreshed for RunningStale. A backup
// that cannot reach the controller stops before that.
func TestBackupStopsBeforeItsLockExpires(t *testing.T) {
	SetLockTimes(t, time.Millisecond, 50*time.Millisecond)
	st := &flakyBeats{Status: tenantbackuptest.NewStatus()}
	st.down.Store(true)
	dump := &heldDump{started: make(chan struct{}), release: make(chan struct{}), obeys: true}
	in := lockInput(st, nil)
	in.Dump = dump
	done := make(chan error, 1)
	go func() { _, err := RunBackup(context.Background(), in); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrLock) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		close(dump.release)
		t.Fatal("the backup goes on with a lock that expired")
	}
}

// Retention is for the holder of the lock only.
func TestBackupThatLostItsLockDeletesNoOldBackup(t *testing.T) {
	SetLockTimes(t, time.Hour, time.Hour)
	st := tenantbackuptest.NewStatus()
	in := lockInput(st, &lockDump{})
	for i := range Keep {
		in.Now = time.Now().Add(time.Duration(i-30) * 24 * time.Hour)
		if _, err := RunBackup(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	dump := &heldDump{started: make(chan struct{}), release: make(chan struct{})}
	in.Dump, in.Now = dump, time.Now()
	done := make(chan error, 1)
	go func() { _, err := RunBackup(context.Background(), in); done <- err }()
	<-dump.started
	if ok, err := st.BeginRestore("res-1", "token", time.Now().Add(RunningStale+time.Second)); !ok || err != nil {
		t.Fatal(ok, err)
	}
	close(dump.release)
	if err := <-done; !errors.Is(err, ErrLock) {
		t.Errorf("the backup ended with %v", err)
	}
	if d, _ := st.ListDumps("res-1"); len(d) != Keep {
		t.Errorf("%d of %d backups left", len(d), Keep)
	}
}

// listHook calls hook before the first listing.
type listHook struct {
	*tenantbackuptest.Blobs
	hook func()
}

func (b *listHook) List(ctx context.Context, dir string) ([]string, error) {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	return b.Blobs.List(ctx, dir)
}

// NEW-136: a backup begins right after the deprovision looked for a running one
// and in the same second, so it has the last timestamp to delete. If the
// deprovision fails later, the resource and that backup stay.
func TestDeprovisionLeavesABackupOfTheSameSecond(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, &lockDump{})
	in.Blobs, in.Now = mem, time.Now()
	put(t, mem, "backups/user:shop/res-1/"+oldStamp+"/appdb") // of an attempt that died
	var made Result
	del := in
	del.Blobs = &listHook{Blobs: mem, hook: func() {
		var err error
		if made, err = RunBackup(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		put(t, mem, "backups/user:shop/res-1/"+oldStamp+"/appdb")
	}}
	if err := DeleteForDeprovision(context.Background(), del); err != nil {
		t.Fatal(err)
	}
	checkCatalog(t, st, mem)
	if err := RunRestore(context.Background(), in, made.Timestamp); err != nil {
		t.Errorf("restore: %v", err)
	}
	if len(mem.Keys()) != 1 {
		t.Errorf("older objects stay: %v", mem.Keys())
	}
}
