package tenantbackup_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// NEW-129: a promote leaves two resources on one instance. A backup of the one
// during a restore of the other would catalogue half-restored data.
func TestRestoreLocksEveryResourceOfTheInstance(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	dump := &lockDump{}
	in := lockInput(st, dump)
	got, err := RunBackup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	other := lockInput(st, &lockDump{})
	other.Target.ResourceID = "res-0"
	in.Target.Siblings = []string{"res-2", "res-0"}
	during := 0
	dump.during = func() {
		during++
		if _, err := RunBackup(context.Background(), other); !errors.Is(err, ErrBusy) {
			t.Errorf("backup of the other resource during the restore: %v", err)
		}
	}
	if err := RunRestore(context.Background(), in, got.Timestamp); err != nil || during != 1 {
		t.Fatalf("restore %v, ran %d times", err, during)
	}
	if _, err := RunBackup(context.Background(), other); err != nil {
		t.Errorf("backup of the other resource after the restore: %v", err)
	}

	// The other way round, and what the restore locked first is free again.
	if ok, err := st.BeginRestore("res-2", "someone", time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	during = 0
	if err := RunRestore(context.Background(), in, got.Timestamp); !errors.Is(err, ErrBusy) || during != 0 {
		t.Errorf("restore while the other resource is busy: %v, ran %d times", err, during)
	}
	for _, id := range []string{"res-1", "res-0"} {
		if ok, err := st.BeginRestore(id, "next", time.Now()); err != nil || !ok {
			t.Errorf("%s is still locked: %v %v", id, ok, err)
		}
	}
}

func TestSiblingsServeTheSameInstance(t *testing.T) {
	list := []*ct.Resource{{ID: "c"}, nil, {ID: "me"}, {ID: "b"}, {ID: "gone"}, {ID: "else"}}
	got := Siblings(list, Target{ResourceID: "me", App: "pg-1"}, func(res *ct.Resource) (string, error) {
		switch res.ID {
		case "gone":
			return "pg-1", errors.New("not found")
		case "else":
			return "pg-2", nil
		}
		return "pg-1", nil
	})
	slices.Sort(got)
	if strings.Join(got, " ") != "b c" {
		t.Errorf("siblings %v", got)
	}
}
