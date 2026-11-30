package tenantbackuptest

import (
	"context"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/tenantbackup"
)

func TestMemStoresRoundTrip(t *testing.T) {
	blobs, status, dump := NewBlobs(), NewStatus(), &Dump{Names: []string{"a"}}
	in := tenantbackup.Input{
		Target:      tenantbackup.Target{ResourceID: "r", Role: "primary"},
		Now:         time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC),
		Destination: tenantbackup.Destination{Backend: "s3", Allowed: true},
		Policy:      tenantbackup.IdentPolicy{},
		Blobs:       blobs,
		Status:      status,
		Dump:        dump,
	}
	res, err := tenantbackup.RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if err := tenantbackup.RunRestore(context.Background(), in, res.Timestamp); err != nil {
		t.Fatal(err)
	}
	if len(dump.Restored) != 1 || len(blobs.Keys()) != 1 {
		t.Fatalf("restored %v keys %v", dump.Restored, blobs.Keys())
	}
	if err := tenantbackup.DeleteAll(context.Background(), in); err != nil || len(blobs.Keys()) != 0 {
		t.Fatalf("%v %v", err, blobs.Keys())
	}
}
