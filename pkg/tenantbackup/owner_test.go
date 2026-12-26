package tenantbackup_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// A transfer moves an app's resources to another account. Backups made before
// it are still under the old account's key.
func TestBackupsAreFoundAfterATransfer(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	dump := &lockDump{}
	in := lockInput(st, dump)
	in.Target.OwnerAccount = "user:old"
	blobs := in.Blobs.(*tenantbackuptest.Blobs)
	in.Now = time.Now().Add(-time.Hour)
	first, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Target.OwnerAccount, in.Now = "org:new", time.Now()
	second, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}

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

// NEW-128: the plugin stops in the middle of a backup, and the app moves to
// another account. No catalog row names the first account, but its objects go
// with the next backup, or with the resource.
func TestObjectsOfAnUnfinishedBackupAreFoundAfterATransfer(t *testing.T) {
	for _, next := range []string{"backup", "deprovision", "sweep"} {
		st := tenantbackuptest.NewStatus()
		in := lockInput(st, &lockDump{})
		blobs := in.Blobs.(*tenantbackuptest.Blobs)
		if _, _, err := st.Begin("res-1", oldStamp, "user:old", time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		put(t, blobs, "backups/user:old/res-1/"+oldStamp+"/appdb")
		in.Target.OwnerAccount, in.Now = "org:new", time.Now()
		var err error
		switch next {
		case "backup":
			_, err = RunBackup(context.Background(), in)
		case "deprovision":
			err = DeleteForDeprovision(context.Background(), in)
		default:
			err = DeleteAll(context.Background(), in)
		}
		if err != nil {
			t.Errorf("%s: %v", next, err)
		}
		for _, key := range blobs.Keys() {
			if strings.HasPrefix(key, "backups/user:old/") {
				t.Errorf("%s left %s", next, key)
			}
		}
	}
}

func TestStatusCarriesItsOwnersOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"resource_id":"res-1","owners":["user:old",""]}`)
	}))
	defer srv.Close()
	t.Setenv("CONTROLLER_URL", srv.URL)
	st, err := NewHTTPStatus().Get("res-1")
	if err != nil || !slices.Equal(st.Owners, []string{"user:old", ""}) {
		t.Fatalf("%+v %v", st, err)
	}
	// App users get the status as JSON.
	if raw, _ := json.Marshal(st); strings.Contains(string(raw), "user:old") {
		t.Fatalf("%s", raw)
	}
}
