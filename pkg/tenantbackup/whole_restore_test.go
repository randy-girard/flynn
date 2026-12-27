package tenantbackup_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// twoDatabases is a source with two databases. It records what a restore replaces.
type twoDatabases struct{ replaced []string }

func (*twoDatabases) ListDatabases(context.Context, string) ([]string, error) {
	return []string{"first", "second"}, nil
}

func (*twoDatabases) DumpDatabase(_ context.Context, _, name string, w io.Writer) error {
	_, err := io.WriteString(w, "dump of "+name)
	return err
}

func (d *twoDatabases) RestoreDatabase(_ context.Context, _, name string, _ io.Reader) error {
	d.replaced = append(d.replaced, name)
	return nil
}

// checkedDatabases is twoDatabases that can say whether a dump is whole.
type checkedDatabases struct {
	twoDatabases
	checked []string
}

func (d *checkedDatabases) CheckDump(_ context.Context, name string, r io.Reader) error {
	b, err := io.ReadAll(r)
	d.checked = append(d.checked, name)
	if err == nil && string(b) != "dump of "+name {
		err = errors.New("the dump is cut")
	}
	return err
}

// DATA-130: the object of the second database was asked for after the first database was
// replaced.
func TestRestoreLooksAtEveryDumpBeforeItReplacesADatabase(t *testing.T) {
	backup := func(t *testing.T, dump DumpClient) (Input, *tenantbackuptest.Blobs, string) {
		t.Helper()
		blobs := tenantbackuptest.NewBlobs()
		in := Input{
			Policy:      IdentPolicy{},
			Target:      Target{ResourceID: "res-1", OwnerAccount: "user:shop", Role: "primary"},
			Destination: Destination{Backend: "s3", Allowed: true},
			Now:         time.Now(),
			Blobs:       blobs,
			Status:      tenantbackuptest.NewStatus(),
			Dump:        dump,
		}
		got, err := RunBackup(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ObjectKey(in.Policy, "user:shop", "res-1", got.Timestamp, "second")
		if err != nil {
			t.Fatal(err)
		}
		return in, blobs, got.Timestamp + " " + key
	}
	refused := func(t *testing.T, err error, replaced []string, why string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "second") || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "Nothing was changed") {
			t.Errorf("the restore: %v", err)
		}
		if len(replaced) != 0 {
			t.Errorf("replaced before that: %v", replaced)
		}
	}

	t.Run("an object is gone", func(t *testing.T) {
		db := &twoDatabases{}
		in, blobs, made := backup(t, db)
		stamp, key, _ := strings.Cut(made, " ")
		_ = blobs.Delete(context.Background(), key)
		refused(t, RunRestore(context.Background(), in, stamp), db.replaced, "404")
	})
	t.Run("an object is empty", func(t *testing.T) {
		db := &twoDatabases{}
		in, blobs, made := backup(t, db)
		stamp, key, _ := strings.Cut(made, " ")
		_ = blobs.Put(context.Background(), key, strings.NewReader(""))
		refused(t, RunRestore(context.Background(), in, stamp), db.replaced, "empty")
	})
	t.Run("a dump is cut", func(t *testing.T) {
		db := &checkedDatabases{}
		in, blobs, made := backup(t, db)
		stamp, key, _ := strings.Cut(made, " ")
		_ = blobs.Put(context.Background(), key, strings.NewReader("dump of"))
		refused(t, RunRestore(context.Background(), in, stamp), db.replaced, "the dump is cut")
	})
	t.Run("a checked object is gone", func(t *testing.T) {
		db := &checkedDatabases{}
		in, blobs, made := backup(t, db)
		stamp, key, _ := strings.Cut(made, " ")
		_ = blobs.Delete(context.Background(), key)
		refused(t, RunRestore(context.Background(), in, stamp), db.replaced, "404")
	})
	t.Run("all are whole", func(t *testing.T) {
		db := &checkedDatabases{}
		in, _, made := backup(t, db)
		stamp, _, _ := strings.Cut(made, " ")
		if err := RunRestore(context.Background(), in, stamp); err != nil {
			t.Fatal(err)
		}
		if want := []string{"first", "second"}; !slices.Equal(db.checked, want) || !slices.Equal(db.replaced, want) {
			t.Errorf("checked %v, replaced %v", db.checked, db.replaced)
		}
	})
}
