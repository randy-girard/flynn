package tenantbackup_test

import (
	"context"
	"errors"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

func TestServingInstance(t *testing.T) {
	gone := errors.New("no release")
	for _, tc := range []struct {
		name  string
		insts []Served
		want  string
		err   error
	}{
		{"primary", []Served{{App: "a", Name: "a", Role: "primary"}}, "a", nil},
		{"no role", []Served{{App: "a", Name: "a"}}, "a", nil},
		{"primary that also serves another name", []Served{{App: "a", Name: "x", Role: "primary"}}, "a", nil},
		{"follower", []Served{{App: "a", Name: "a", Role: "follower", Leader: "b"}, {App: "b", Name: "b", Role: "primary"}}, "", ErrFollower},
		{"failed over", []Served{{App: "a", Name: "a", Role: "deposed", Leader: "b"}, {App: "b", Name: "a", Role: "primary"}}, "b", nil},
		{"failed over twice", []Served{{App: "a", Role: "deposed", Leader: "b"}, {App: "b", Role: "follower", Leader: "c"}, {App: "c", Name: "a"}}, "c", nil},
		{"switched over", []Served{{App: "a", Role: "deposed", Leader: "b"}, {App: "b", Name: "b"}}, "", ErrFollower},
		{"no leader", []Served{{App: "a", Role: "deposed"}}, "", ErrFollower},
		{"loop", []Served{{App: "a", Role: "deposed", Leader: "b"}, {App: "b", Role: "deposed", Leader: "a"}}, "", ErrFollower},
		{"unreadable leader", []Served{{App: "a", Role: "deposed", Leader: "b"}}, "", gone},
	} {
		read := func(ref string) (Served, error) {
			for _, s := range tc.insts {
				if s.App == ref {
					return s, nil
				}
			}
			return Served{}, gone
		}
		got, err := ServingInstance("a", read, func(s Served) Served { return s })
		if got.App != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v", tc.name, got.App, err)
		}
	}
}

// A provider's DELETE carries the resource's id, or the name of an instance.
// After a switchover two resources name the promoted instance.
func TestDeleteNamedResourceBackups(t *testing.T) {
	row := func(id, app string) *ct.Resource {
		return &ct.Resource{ID: id, ExternalID: "ext-" + id, OwnerAccount: "user:shop", Env: map[string]string{"FLYNN_X": app}}
	}
	resources := []*ct.Resource{nil, row("res-1", "x-new"), row("res-2", "x-new"), row("res-3", "x-own")}
	for _, tc := range []struct {
		ref, app string
		gone     string // the resource whose backups go
		err      error
	}{
		{"ext-res-2", "x-new", "res-2", nil},
		{"res-1", "x-new", "res-1", nil},
		{"x-own", "x-own", "res-3", nil},
		{"", "x-own", "res-3", nil},
		{"x-new", "x-new", "", ErrSharedName},
		{"ext-other", "x-other", "", nil},
		{"", "", "", nil},
	} {
		st := tenantbackuptest.NewStatus()
		in := lockInput(st, &lockDump{})
		for _, res := range resources[1:] {
			in.Target.ResourceID = res.ID
			if _, err := RunBackup(context.Background(), in); err != nil {
				t.Fatal(err)
			}
		}
		if err := DeleteNamedResourceBackups(context.Background(), resources, tc.ref, "FLYNN_X", tc.app, in); !errors.Is(err, tc.err) {
			t.Errorf("%s %s: %v", tc.ref, tc.app, err)
		}
		for _, res := range resources[1:] {
			d, _ := st.ListDumps(res.ID)
			if (len(d) == 0) != (res.ID == tc.gone) {
				t.Errorf("DELETE %q of %q: %s has %d backups", tc.ref, tc.app, res.ID, len(d))
			}
		}
	}
}
