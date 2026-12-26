package tenantbackup_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

const (
	oldStamp = "20261224T010000Z"
	newStamp = "20261225T010000Z"
)

// leftovers is a catalog with one backup each of these resources, and an
// object of res-gone that no catalog row names.
func leftovers(t *testing.T, now time.Time) (*tenantbackuptest.Status, *tenantbackuptest.Blobs) {
	t.Helper()
	st, blobs := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	for _, id := range []string{"res-gone", "res-live", "res-other", "res-busy", "res-listed", "res-restoring"} {
		in := lockInput(st, &lockDump{})
		in.Target.ResourceID, in.Blobs, in.Now = id, blobs, now.Add(-24*time.Hour)
		if _, err := RunBackup(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	put(t, blobs, "backups/user:shop/res-gone/"+oldStamp+"/appdb")
	st.MarkDeleted("res-gone", "redis", "user:shop", now)
	st.MarkDeleted("res-live", "redis", "user:shop", time.Time{})
	st.MarkDeleted("res-other", "mysql", "user:shop", now)
	st.MarkDeleted("res-busy", "redis", "user:shop", now)
	st.MarkDeleted("res-listed", "redis", "user:shop", now)
	st.MarkDeleted("res-restoring", "redis", "user:shop", now)
	if _, ok, err := st.Begin("res-busy", newStamp, "", now); err != nil || !ok {
		t.Fatalf("begin %v %v", ok, err)
	}
	if ok, err := st.BeginRestore("res-restoring", "token", now); err != nil || !ok {
		t.Fatalf("begin restore %v %v", ok, err)
	}
	return st, blobs
}

func put(t *testing.T, b *tenantbackuptest.Blobs, key string) {
	t.Helper()
	if err := b.Put(context.Background(), key, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
}

func sweeper(st *tenantbackuptest.Status, blobs BlobStore) *Scheduler {
	s := &Scheduler{
		Service: "redis-backup", Provider: "redis", Catalog: st, Blobs: blobs, Statuses: st.StatusMap,
		Resources: func() ([]*ct.Resource, error) { return []*ct.Resource{{ID: "res-listed"}}, nil },
		Host:      func(*ct.Resource) (string, bool) { return "", false },
		Run:       func(string) (Result, error) { return Result{}, nil },
	}
	s.SetLeader(func() bool { return true })
	return s
}

// resourcesIn are the resource ids that still have objects.
func resourcesIn(blobs *tenantbackuptest.Blobs) string {
	var ids []string
	for _, k := range blobs.Keys() {
		if id := strings.Split(k, "/")[2]; !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, " ")
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 10s: %s", what)
		}
	}
}

// NEW-109, NEW-116: a resource delete is a soft delete, and the plugin can
// miss it or stop half way. The daily pass deletes what is left: the objects
// first, then the rows. It touches only deleted resources of its own
// provider that no backup is running for.
func TestPassDeletesBackupsOfDeletedResources(t *testing.T) {
	now := time.Now().UTC()
	st, blobs := leftovers(t, now)
	sweeper(st, blobs).Pass(now)
	eventually(t, "the status row of res-gone is dropped", func() bool {
		_, err := st.Get("res-gone")
		return errors.Is(err, ErrStatusMissing)
	})
	if got := resourcesIn(blobs); got != "res-busy res-listed res-live res-other res-restoring" {
		t.Fatalf("objects left for: %s", got)
	}
	if d, _ := st.ListDumps("res-gone"); len(d) != 0 {
		t.Fatalf("catalog rows left: %v", d)
	}
	for _, id := range []string{"res-live", "res-other", "res-busy", "res-listed", "res-restoring"} {
		if d, _ := st.ListDumps(id); len(d) != 1 {
			t.Errorf("%s has %d backups", id, len(d))
		}
	}
}

// failingBlobs refuses deletes until told otherwise.
type failingBlobs struct {
	*tenantbackuptest.Blobs
	tries chan string
	fail  string // part of the keys that cannot be deleted
}

func (b *failingBlobs) Delete(ctx context.Context, key string) error {
	b.tries <- key
	if b.fail != "" && strings.Contains(key, b.fail) {
		return errors.New("503")
	}
	return b.Blobs.Delete(ctx, key)
}

// An object that cannot be deleted keeps its catalog row. It is tried again
// an hour later, not at every tick.
func TestPassRetriesALeftoverItCouldNotDelete(t *testing.T) {
	now := time.Now().UTC()
	st, mem := leftovers(t, now)
	blobs := &failingBlobs{Blobs: mem, tries: make(chan string, 100), fail: "res-gone"}
	s := sweeper(st, blobs)
	pass := func(at time.Time) int {
		s.Pass(at)
		eventually(t, "the sweep ends", func() bool { return !s.Sweeping() })
		n := len(blobs.tries)
		for len(blobs.tries) > 0 {
			<-blobs.tries
		}
		return n
	}
	if n := pass(now); n == 0 {
		t.Fatal("no delete was tried")
	}
	if d, _ := st.ListDumps("res-gone"); len(d) != 1 {
		t.Fatalf("the row of an object that is still there is gone: %v", d)
	}
	if n := pass(now.Add(time.Minute)); n != 0 {
		t.Fatalf("%d deletes were tried again after a minute", n)
	}
	blobs.fail = ""
	if n := pass(now.Add(61 * time.Minute)); n == 0 {
		t.Fatal("not tried again after an hour")
	}
	if got := resourcesIn(mem); strings.Contains(got, "res-gone") {
		t.Fatalf("objects left for: %s", got)
	}
}

// The status row is what makes a later pass look again. It stays while any
// object does, also one that no catalog row names.
func TestPassKeepsTheRowUntilEveryObjectIsGone(t *testing.T) {
	now := time.Now().UTC()
	st, mem := leftovers(t, now)
	s := sweeper(st, &failingBlobs{Blobs: mem, tries: make(chan string, 100), fail: "res-gone/" + oldStamp})
	s.Pass(now)
	eventually(t, "the sweep ends", func() bool { return !s.Sweeping() })
	if d, _ := st.ListDumps("res-gone"); len(d) != 0 {
		t.Fatalf("catalogued backups left: %v", d)
	}
	if _, err := st.Get("res-gone"); err != nil {
		t.Fatalf("the status row is gone, and an object is not: %v", err)
	}
}

// A backup that this process still runs keeps its objects, also when its
// heartbeat no longer reaches the catalog.
func TestPassLeavesABackupInFlightAlone(t *testing.T) {
	now := time.Now().UTC()
	st, blobs := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	started, finish := make(chan struct{}), make(chan struct{})
	s := sweeper(st, blobs)
	live := []*ct.Resource{{ID: "res-1"}}
	s.Resources = func() ([]*ct.Resource, error) { return live, nil }
	s.Host = func(*ct.Resource) (string, bool) { return "h", true }
	s.Run = func(string) (Result, error) {
		put(t, blobs, "backups/user:shop/res-1/"+newStamp+"/appdb")
		close(started)
		<-finish
		return Result{}, nil
	}
	s.Pass(now)
	<-started
	live = nil
	st.MarkDeleted("res-1", "redis", "user:shop", now)
	s.Pass(now)
	eventually(t, "the sweep ends", func() bool { return !s.Sweeping() })
	if len(blobs.Keys()) != 1 {
		t.Error("the objects of a running backup were deleted")
	}
	close(finish)
	eventually(t, "the leftover is deleted after the backup", func() bool {
		s.Pass(now)
		return len(blobs.Keys()) == 0
	})
}

// A plugin that does not say which provider it is deletes nothing, not even
// for a resource whose provider is unknown.
func TestPassWithoutAProviderDeletesNothing(t *testing.T) {
	now := time.Now().UTC()
	st, blobs := leftovers(t, now)
	st.MarkDeleted("res-gone", "", "user:shop", now)
	s := sweeper(st, blobs)
	s.Provider = ""
	s.Pass(now)
	eventually(t, "the sweep ends", func() bool { return !s.Sweeping() })
	if d, _ := st.ListDumps("res-gone"); len(d) != 1 {
		t.Fatalf("%d backups left", len(d))
	}
}

// A controller from before this change says neither the provider nor whether
// the resource is deleted. Then nothing is deleted.
func TestPassDeletesNothingItKnowsNothingAbout(t *testing.T) {
	now := time.Now().UTC()
	st, blobs := leftovers(t, now)
	s := sweeper(st, blobs)
	s.Statuses = func() (map[string]Status, error) {
		all, err := st.StatusMap()
		for id, row := range all {
			row.Provider, row.ResourceDeletedAt = "", time.Time{}
			all[id] = row
		}
		return all, err
	}
	before := blobs.Keys()
	s.Pass(now)
	eventually(t, "the sweep ends", func() bool { return !s.Sweeping() })
	if got := blobs.Keys(); !slices.Equal(got, before) {
		t.Fatalf("deleted: had %v, left %v", before, got)
	}
}

// NEW-116: the plugin API stopped in the middle of a backup. No catalog row
// names its objects, so retention never found them. The next backup of the
// resource, which holds the lock, deletes them.
func TestBackupDeletesObjectsOfAnUnfinishedAttempt(t *testing.T) {
	st, blobs := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, &lockDump{})
	in.Blobs, in.Now = blobs, time.Now().Add(-24*time.Hour)
	first, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	put(t, blobs, "backups/user:shop/res-1/"+oldStamp+"/appdb")
	put(t, blobs, "backups/user:shop/res-1/"+oldStamp+"/shop")
	put(t, blobs, "backups/user:shop/res-10/"+oldStamp+"/appdb") // another resource
	in.Now = time.Now()
	second, err := RunBackup(context.Background(), in)
	if err != nil || second.RetentionError != nil {
		t.Fatalf("%v, retention %v", err, second.RetentionError)
	}
	want := []string{
		"backups/user:shop/res-1/" + first.Timestamp + "/appdb",
		"backups/user:shop/res-1/" + second.Timestamp + "/appdb",
		"backups/user:shop/res-10/" + oldStamp + "/appdb",
	}
	if got := blobs.Keys(); !slices.Equal(got, want) {
		t.Fatalf("objects\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

type unlistableBlobs struct{ *tenantbackuptest.Blobs }

func (unlistableBlobs) List(context.Context, string) ([]string, error) {
	return nil, errors.New("blobstore list: 500")
}

// A backup is good even when the cleanup after it is not.
func TestBackupSucceedsWhenTheListingFails(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	in := lockInput(st, &lockDump{})
	in.Blobs = unlistableBlobs{tenantbackuptest.NewBlobs()}
	res, err := RunBackup(context.Background(), in)
	if err != nil || res.RetentionError == nil {
		t.Fatalf("backup %v, retention %v", err, res.RetentionError)
	}
	if d, _ := st.ListDumps("res-1"); len(d) != 1 {
		t.Fatalf("%d backups in the catalog", len(d))
	}
}

// stuckBlobs is an object store that does not answer a delete.
type stuckBlobs struct {
	*tenantbackuptest.Blobs
	release chan struct{}
}

func (b stuckBlobs) Delete(ctx context.Context, key string) error {
	<-b.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.Blobs.Delete(ctx, key)
}

// NEW-115: the controller waits 10 seconds for the answer to a provider's
// DELETE. A slow object store must not make the destroy fail.
func TestDeprovisionDoesNotWaitForASlowBlobstore(t *testing.T) {
	st, mem := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, &lockDump{})
	in.Blobs = mem
	if _, err := RunBackup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	blobs := stuckBlobs{mem, make(chan struct{})}
	in.Blobs = blobs
	ctx, cancel := context.WithCancel(context.Background())
	answer := make(chan error, 1)
	go func() {
		answer <- DeleteResourceBackups(ctx, []*ct.Resource{{ID: "res-1", ExternalID: "/instances/1", OwnerAccount: "user:shop"}}, "/instances/1", in)
	}()
	select {
	case err := <-answer:
		if !errors.Is(err, ErrStillDeleting) {
			t.Errorf("got %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Error("no answer within 8s")
	}
	cancel() // the request is over
	close(blobs.release)
	eventually(t, "the backups are deleted in the background", func() bool {
		d, _ := st.ListDumps("res-1")
		return len(d) == 0 && len(mem.Keys()) == 0
	})
}

func TestHTTPBlobsList(t *testing.T) {
	const dir = "backups/user:a b/res-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, key, _ := r.BasicAuth(); key != "k" || r.URL.Path != "/" || r.URL.Query().Get("dir") != "/"+dir {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// The last two are not under dir.
		fmt.Fprintf(w, `["/%s/%s/","/%s/note","/backups/user:a b/res-10/x","/etc"]`, dir, oldStamp, dir)
	}))
	defer srv.Close()
	t.Setenv("BLOBSTORE_URL", srv.URL)
	t.Setenv("CONTROLLER_KEY", "k")
	got, err := NewHTTPBlobs().List(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{dir + "/" + oldStamp + "/", dir + "/note"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A reply that is cut off is an error, never a shorter list.
func TestReplyThatIsTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pad := strings.Repeat(" ", 1<<20)
		fmt.Fprint(w, "[]")
		for i := 0; i < 65; i++ {
			fmt.Fprint(w, pad)
		}
	}))
	defer srv.Close()
	t.Setenv("BLOBSTORE_URL", srv.URL)
	if got, err := NewHTTPBlobs().List(context.Background(), "backups/user:shop/res-1"); err == nil {
		t.Fatalf("got %v", got)
	}
}

// The status list has one row for each resource that ever had a backup. It
// was cut at 1 MiB, and the daily pass of every engine then stopped.
func TestStatusListOfAManyResourceCluster(t *testing.T) {
	const n = 5000
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{
			"resource_id": fmt.Sprintf("%08d-0000-4000-8000-000000000000", i), "attempt_state": "failed",
			"attempt_error": strings.Repeat("e", 200), "provider": "redis", "owner_account": "user:shop",
			"resource_deleted_at": "2026-12-25T01:00:00Z",
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer srv.Close()
	t.Setenv("CONTROLLER_URL", srv.URL)
	got, err := NewHTTPStatus().StatusMap()
	if err != nil || len(got) != n {
		t.Fatalf("%d rows, %v", len(got), err)
	}
	row := got["00000001-0000-4000-8000-000000000000"]
	if row.Provider != "redis" || row.OwnerAccount != "user:shop" || row.ResourceDeletedAt.IsZero() {
		t.Fatalf("row %+v", row)
	}
}

// amnesicStatus is a catalog that answers "no backups", as ListDumps does
// for a 404.
type amnesicStatus struct{ *tenantbackuptest.Status }

func (amnesicStatus) ListDumps(string) ([]Dump, error) { return nil, nil }

// The last success is always in the catalog. A list without it is wrong, and
// must not make every good backup look like the rest of a failed one.
func TestBackupDeletesNothingWhenTheCatalogLostTheLastSuccess(t *testing.T) {
	st, blobs := tenantbackuptest.NewStatus(), tenantbackuptest.NewBlobs()
	in := lockInput(st, &lockDump{})
	in.Blobs, in.Now = blobs, time.Now().Add(-24*time.Hour)
	if _, err := RunBackup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	in.Status, in.Now = amnesicStatus{st}, time.Now()
	res, err := RunBackup(context.Background(), in)
	if err != nil || res.RetentionError == nil {
		t.Fatalf("backup %v, retention %v", err, res.RetentionError)
	}
	if n := len(blobs.Keys()); n != 2 {
		t.Fatalf("%d of 2 backups left", n)
	}
}
