package tenantbackup_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// The in-memory catalog that plugin tests use refuses the names the
// controller refuses, so a plugin whose policy allows more finds out there.
func TestMemoryCatalogAppliesTheControllersNameRule(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	now := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	const ts = "20261225T160000Z"
	if _, ok, err := st.Begin("res-1", ts, "", now); err != nil || !ok {
		t.Fatalf("begin %v %v", ok, err)
	}
	for _, name := range []string{"bad.name", "a/b", "-shop", "1shop", strings.Repeat("a", 129)} {
		if err := st.Finish("res-1", ts, "succeeded", "", []string{name}, "", now); err == nil {
			t.Errorf("%q was catalogued", name)
		}
	}
	if err := st.Finish("res-1", ts, "succeeded", "", nil, "", now); err == nil {
		t.Error("a backup of no database was catalogued")
	}
	if err := st.Finish("res-1", ts, "succeeded", "", []string{"d_clickhouse-cliff-75455", "postgres"}, "", now); err != nil {
		t.Fatal(err)
	}
}

type namedDump struct {
	lockDump
	names []string
}

func (d *namedDump) ListDatabases(context.Context, string) ([]string, error) { return d.names, nil }

// A database the catalog would refuse is skipped and named. It must not fail
// the backup of the others after they were dumped.
func TestBackupSkipsNamesTheCatalogRefuses(t *testing.T) {
	long := strings.Repeat("a", 129)
	in := lockInput(tenantbackuptest.NewStatus(), nil)
	in.Policy = IdentPolicy{Hyphen: true}
	in.Dump = &namedDump{names: []string{"shop", "postgres", long}}
	res, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Databases, []string{"postgres", "shop"}) || !slices.Equal(res.Skipped, []string{long}) {
		t.Fatalf("stored %q, skipped %q", res.Databases, res.Skipped)
	}
}
