package tenantbackup_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// ownedStatus is a catalog that says which account each backup was stored
// under, as the controller does.
type ownedStatus struct {
	*tenantbackuptest.Status
	owners map[string]string
}

func (s ownedStatus) ListDumps(id string) ([]Dump, error) {
	dumps, err := s.Status.ListDumps(id)
	for i := range dumps {
		if o, ok := s.owners[dumps[i].Timestamp]; ok {
			dumps[i].Owner = &o
		}
	}
	return dumps, err
}

// A transfer moves an app's resources to another account. Backups made before
// it are still under the old account's key.
func TestBackupsAreFoundAfterATransfer(t *testing.T) {
	st := ownedStatus{tenantbackuptest.NewStatus(), map[string]string{}}
	dump := &lockDump{}
	in := lockInput(st, dump)
	in.Target.OwnerAccount = "user:old"
	blobs := in.Blobs.(*tenantbackuptest.Blobs)
	in.Now = time.Now().Add(-time.Hour)
	first, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	st.owners[first.Timestamp] = "user:old"
	in.Target.OwnerAccount, in.Now = "org:new", time.Now()
	second, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	st.owners[second.Timestamp] = "org:new"

	restored := 0
	dump.during = func() { restored++ }
	for _, ts := range []string{first.Timestamp, second.Timestamp} {
		if err := RunRestore(context.Background(), in, ts); err != nil {
			t.Fatalf("restore %s: %v", ts, err)
		}
	}
	if restored != 2 {
		t.Fatalf("%d restores", restored)
	}
	// An attempt from before the transfer that never finished.
	put(t, blobs, "backups/user:old/res-1/"+oldStamp+"/appdb")
	if err := DeleteAll(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if keys := blobs.Keys(); len(keys) != 0 {
		t.Fatalf("left in object storage: %v", keys)
	}
}

func TestDumpsCarryTheirOwnerOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `[{"timestamp":"b","databases":["x"],"owner_account":""},{"timestamp":"a","databases":["x","y"]}]`)
	}))
	defer srv.Close()
	t.Setenv("CONTROLLER_URL", srv.URL)
	dumps, err := NewHTTPStatus().ListDumps("res-1")
	if err != nil || len(dumps) != 2 || len(dumps[1].Databases) != 2 {
		t.Fatal(dumps, err)
	}
	// "" is a resource no account owns. A controller from before the owner
	// was recorded sends none.
	if dumps[0].Owner == nil || *dumps[0].Owner != "" || dumps[1].Owner != nil {
		t.Fatalf("owners %v %v", dumps[0].Owner, dumps[1].Owner)
	}
}
