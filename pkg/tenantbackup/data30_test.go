package tenantbackup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// failDeleteBlobs refuses to delete one key.
type failDeleteBlobs struct {
	*memBlobs
	refuse string
}

func (b failDeleteBlobs) Delete(ctx context.Context, key string) error {
	if strings.Contains(key, b.refuse) {
		return errors.New("blobstore delete: 503 Service Unavailable")
	}
	return b.memBlobs.Delete(ctx, key)
}

func runEight(t *testing.T, in Input) {
	t.Helper()
	now := time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC)
	for i := 0; i < Keep+1; i++ {
		in.Now = now.Add(time.Duration(i) * time.Second)
		res, err := RunBackup(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if i == Keep && res.RetentionError == nil {
			t.Fatal("retention hid a failed object delete")
		}
	}
}

// DATA-30: prune deleted the catalog row even when the object delete
// failed, so the object was orphaned with nothing left pointing at it.
func TestPruneKeepsCatalogRowWhenBlobDeleteFails(t *testing.T) {
	mem := newMemBlobs()
	// The oldest timestamp is 20261111T160000Z.
	blobs := failDeleteBlobs{memBlobs: mem, refuse: "20261111T160000Z"}
	status := newMemStatus()
	in := Input{
		Target:      Target{ResourceID: "res-1", Role: "primary"},
		Destination: Destination{Backend: "s3", Allowed: true},
		Policy:      pgPolicy,
		Blobs:       blobs,
		Status:      status,
		Dump:        &fakeDump{databases: []string{"appdb"}},
	}
	runEight(t, in)
	dumps, _ := status.ListDumps("res-1")
	if !ListedTimestamp(dumps, "20261111T160000Z") {
		t.Fatalf("catalog row of an undeleted object was dropped: %+v", dumps)
	}
	if _, ok := mem.objects["backups/cluster/res-1/20261111T160000Z/appdb"]; !ok {
		t.Fatal("test setup: the refused object is gone")
	}
	// Once the blobstore recovers the next prune removes both.
	blobs.refuse = "never"
	in.Blobs = blobs
	in.Now = time.Date(2026, 11, 11, 16, 0, 30, 0, time.UTC)
	res, err := RunBackup(context.Background(), in)
	if err != nil || res.RetentionError != nil {
		t.Fatalf("err %v retention %v", err, res.RetentionError)
	}
	dumps, _ = status.ListDumps("res-1")
	if ListedTimestamp(dumps, "20261111T160000Z") {
		t.Fatal("recovered prune left the row")
	}
	if _, ok := mem.objects["backups/cluster/res-1/20261111T160000Z/appdb"]; ok {
		t.Fatal("recovered prune left the object")
	}
	if len(dumps) != Keep {
		t.Fatalf("kept %d", len(dumps))
	}
}

// DATA-30: deprovision never deleted backups/<owner>/<resource>/, so the
// archives (mongodb's include admin.system.users) outlived the resource.
func TestDeprovisionDeletesBackupObjects(t *testing.T) {
	mem := newMemBlobs()
	status := newMemStatus()
	in := Input{
		Target:      Target{ResourceID: "res-1", OwnerAccount: "user:ada", Role: "primary"},
		Destination: Destination{Backend: "s3", Allowed: true},
		Policy:      pgPolicy,
		Blobs:       mem,
		Status:      status,
		Dump:        &fakeDump{databases: []string{"appdb", "shop"}},
	}
	for i := 0; i < 3; i++ {
		in.Now = time.Date(2026, 11, 11, 16, 0, i, 0, time.UTC)
		if _, err := RunBackup(context.Background(), in); err != nil {
			t.Fatal(err)
		}
	}
	other := in
	other.Target.ResourceID = "res-2"
	if _, err := RunBackup(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if len(mem.objects) != 8 {
		t.Fatalf("setup objects %d", len(mem.objects))
	}

	refusing := in
	refusing.Blobs = failDeleteBlobs{memBlobs: mem, refuse: "/res-1/20261111T160001Z/shop"}
	if err := DeleteAll(context.Background(), refusing); err == nil {
		t.Fatal("a failed object delete was not reported")
	}
	dumps, _ := status.ListDumps("res-1")
	if len(dumps) != 1 || dumps[0].Timestamp != "20261111T160001Z" {
		t.Fatalf("rows left after a partial delete: %+v", dumps)
	}

	if err := DeleteAll(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	for key := range mem.objects {
		if strings.Contains(key, "/res-1/") {
			t.Fatalf("object outlived its resource: %s", key)
		}
	}
	if len(mem.objects) != 2 {
		t.Fatalf("another resource's objects were deleted: %v", mem.objects)
	}
	if dumps, _ := status.ListDumps("res-1"); len(dumps) != 0 {
		t.Fatalf("catalog rows left: %+v", dumps)
	}
}

// DATA-30: kafka snapshotted the topics (and clickhouse resolved its admin
// credentials) before RunBackup, so a failure there was never recorded and
// the scheduler retried it every minute with no backoff. Prepare runs under
// the lock and its failure is a failed attempt.
func TestScheduledBackupRecordsFailureWhenSnapshotFails(t *testing.T) {
	status := newMemStatus()
	mem := newMemBlobs()
	dump := &fakeDump{databases: []string{"appdb"}}
	now := time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC)
	in := Input{
		Target:      Target{ResourceID: "res-1", Role: "primary"},
		Now:         now,
		Destination: Destination{Backend: "s3", Allowed: true},
		Policy:      pgPolicy,
		Blobs:       mem,
		Status:      status,
		Dump:        dump,
		Prepare:     func(context.Context) error { return errors.New("snapshot topics: broker unreachable") },
	}
	if _, err := RunBackup(context.Background(), in); err == nil || !strings.Contains(err.Error(), "broker unreachable") {
		t.Fatalf("err = %v", err)
	}
	st, err := status.Get("res-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.AttemptState != "failed" || !strings.Contains(st.AttemptError, "broker unreachable") {
		t.Fatalf("failure not recorded: %+v", st)
	}
	if DueFor(st, now.Add(time.Minute), "res-1", now.Add(-time.Hour)) {
		t.Fatal("a recorded failure is retried on the next tick")
	}
	if len(mem.objects) != 0 {
		t.Fatalf("objects written: %v", mem.objects)
	}
}

// The four engines' policies, as they were in each plugin's backup.go.
func TestIdentPolicyMatchesEachPlugin(t *testing.T) {
	kafka := IdentPolicy{Reserved: []string{"local"}, ReservedPrefixes: []string{"__"}}
	mongo := IdentPolicy{Reserved: []string{"local"}}
	clickhouse := IdentPolicy{Hyphen: true, Reserved: []string{"local"}, ReservedPrefixes: []string{"__"}}
	cases := []struct {
		p      Policy
		in     []string
		kept   string
		skiped string
	}{
		{pgPolicy, []string{"postgres", "Template1", "shop", "bad-name", "1db"}, "shop", "1db,bad-name"},
		{kafka, []string{"__consumer_offsets", "LOCAL", "records", "a-b"}, "records", "a-b"},
		{mongo, []string{"local", "__x", "app", "a-b"}, "__x,app", "a-b"},
		{clickhouse, []string{"system_x", "d_my-app", "-x", "__inner", "local"}, "d_my-app,system_x", "-x"},
	}
	for i, tc := range cases {
		kept, skipped := FilterNames(tc.p, tc.in)
		if strings.Join(kept, ",") != tc.kept || strings.Join(skipped, ",") != tc.skiped {
			t.Errorf("case %d: kept %v skipped %v", i, kept, skipped)
		}
	}
	if _, err := ObjectKey(clickhouse, "", "r", "20261111T160000Z", "../x"); err == nil {
		t.Fatal("a path was accepted as a segment")
	}
	if _, err := ObjectKey(nil, "", "r", "20261111T160000Z", "x"); err == nil {
		t.Fatal("no policy accepted")
	}
}

func TestDeleteResourceBackupsMatchesTheProviderID(t *testing.T) {
	mem := newMemBlobs()
	status := newMemStatus()
	in := Input{
		Target:      Target{ResourceID: "res-1", OwnerAccount: "org:acme", Role: "primary"},
		Now:         time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC),
		Destination: Destination{Backend: "s3", Allowed: true},
		Policy:      pgPolicy,
		Blobs:       mem,
		Status:      status,
		Dump:        &fakeDump{databases: []string{"appdb"}},
	}
	if _, err := RunBackup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	resources := []*ct.Resource{
		{ID: "res-0", ExternalID: "ext-0"},
		{ID: "res-1", ExternalID: "ext-1", OwnerAccount: "org:acme"},
	}
	// The input's own target is replaced by the matched resource.
	in.Target = Target{}
	if err := DeleteResourceBackups(context.Background(), resources, "unknown", in); err != nil || len(mem.objects) != 1 {
		t.Fatalf("unknown ref: %v %v", err, mem.objects)
	}
	if err := DeleteResourceBackups(context.Background(), resources, "ext-1", in); err != nil {
		t.Fatal(err)
	}
	if len(mem.objects) != 0 {
		t.Fatalf("objects left: %v", mem.objects)
	}
}
