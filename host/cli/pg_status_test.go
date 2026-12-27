package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	sireniaclient "github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

func pgTestPeers(statuses map[string]*sireniaclient.Status) ([]*discoverd.Instance, func(string) (*sireniaclient.Status, error)) {
	var instances []*discoverd.Instance
	for _, addr := range []string{"10.0.0.3:5432", "10.0.0.2:5432", "10.0.0.1:5432", "10.0.0.4:5432"} {
		if _, ok := statuses[addr]; ok {
			instances = append(instances, &discoverd.Instance{Addr: addr})
		}
	}
	return instances, func(addr string) (*sireniaclient.Status, error) {
		if st := statuses[addr]; st != nil {
			return st, nil
		}
		return nil, errors.New("connection refused")
	}
}

func pgTestStatus(id string, role state.Role, db *sireniaclient.DatabaseInfo) *sireniaclient.Status {
	return &sireniaclient.Status{Peer: &state.PeerInfo{ID: id, Role: role}, Database: db}
}

func TestPgStatusRows(t *testing.T) {
	instances, status := pgTestPeers(map[string]*sireniaclient.Status{
		"10.0.0.1:5432": pgTestStatus("p", state.RolePrimary, &sireniaclient.DatabaseInfo{Running: true, ReadWrite: true, XLog: "1/00000000"}),
		"10.0.0.2:5432": pgTestStatus("s", state.RoleSync, &sireniaclient.DatabaseInfo{Running: true, XLog: "1/00000000"}),
		"10.0.0.3:5432": pgTestStatus("a", state.RoleAsync, &sireniaclient.DatabaseInfo{
			Basebackup: &sireniaclient.BasebackupProgress{DoneBytes: 1 << 30, TotalBytes: 4 << 30, Percent: 25},
		}),
		"10.0.0.4:5432": nil,
	})
	rows, ready := pgStatusRows(instances, status, nil)
	if ready {
		t.Fatal("basebackup and unreachable peers must not be ready")
	}
	var buf bytes.Buffer
	writePgStatus(&buf, rows)
	out := buf.String()
	for _, want := range []string{
		"10.0.0.1:5432  primary  read-write=true xlog=1/00000000",
		"10.0.0.2:5432  sync     caught up, 0 B behind",
		"10.0.0.3:5432  async    pg_basebackup 25% (1.0 GB of 4.0 GB)",
		"10.0.0.4:5432  unknown  unreachable: connection refused",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Index(out, "primary") > strings.Index(out, "sync") || strings.Index(out, "sync") > strings.Index(out, "async") {
		t.Fatalf("rows not ordered by role:\n%s", out)
	}
}

// CORE-38-F1: which peer copies from which, and an appliance that is listed twice, could
// only be read with credentials from inside the cluster.
func TestPgClusterState(t *testing.T) {
	inst := func(id, addr string) *discoverd.Instance {
		return &discoverd.Instance{ID: "i-" + addr, Addr: addr, Meta: map[string]string{"POSTGRES_ID": id}}
	}
	st := &state.State{
		Generation: 12,
		Primary:    inst("aa", "10.0.0.1:5432"),
		Sync:       inst("bb", "10.0.0.2:5432"),
		Async:      []*discoverd.Instance{inst("cc", "10.0.0.3:5432"), inst("dd", "10.0.0.4:5432"), inst("cc", "10.0.0.9:5432")},
		Deposed:    []*discoverd.Instance{inst("ee", "10.0.0.8:5432")},
	}
	with := func(s *state.State) *sireniaclient.Status {
		return &sireniaclient.Status{Peer: &state.PeerInfo{State: s}}
	}
	for _, tc := range []struct {
		name     string
		statuses map[string]*sireniaclient.Status
		want     []string
		not      []string
	}{
		{"all", map[string]*sireniaclient.Status{"10.0.0.1:5432": with(st), "10.0.0.2:5432": with(&state.State{Generation: 11}), "10.0.0.3:5432": {}, "10.0.0.4:5432": nil}, []string{
			"generation 12, read from 10.0.0.1:5432",
			"primary  10.0.0.1:5432  aa  -              ",
			"sync     10.0.0.2:5432  bb  10.0.0.1:5432  ",
			"async 1  10.0.0.3:5432  cc  10.0.0.2:5432  listed twice",
			"async 2  10.0.0.4:5432  dd  10.0.0.3:5432  ",
			"async 3  10.0.0.9:5432  cc  10.0.0.4:5432  listed twice",
			"deposed  10.0.0.8:5432  ee  -              ",
			"10.0.0.2:5432 has generation 11",
		}, []string{"dd  10.0.0.3:5432  listed", "frozen", "singleton", "10.0.0.3:5432 has"}},
		{"frozen singleton", map[string]*sireniaclient.Status{"10.0.0.1:5432": with(&state.State{Generation: 1, Singleton: true, Primary: inst("aa", "10.0.0.1:5432"), Freeze: state.NewFreezeDetails("by hand")})}, []string{
			"generation 1, singleton, frozen (by hand)", "primary  10.0.0.1:5432  aa",
		}, []string{"sync", "async"}},
		{"none", map[string]*sireniaclient.Status{"10.0.0.1:5432": nil, "10.0.0.2:5432": {}}, []string{"no peer reports the cluster state"}, nil},
	} {
		instances, status := pgTestPeers(tc.statuses)
		var buf bytes.Buffer
		writePgClusterState(&buf, instances, status)
		for _, want := range tc.want {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("%s: missing %q in\n%s", tc.name, want, buf.String())
			}
		}
		for _, not := range tc.not {
			if strings.Contains(buf.String(), not) {
				t.Errorf("%s: %q in\n%s", tc.name, not, buf.String())
			}
		}
	}
}

func TestPgStatusRowsNoPrimaryNotReady(t *testing.T) {
	instances, status := pgTestPeers(map[string]*sireniaclient.Status{
		"10.0.0.2:5432": pgTestStatus("s", state.RoleSync, &sireniaclient.DatabaseInfo{Running: true, XLog: "1/0"}),
	})
	if _, ready := pgStatusRows(instances, status, nil); ready {
		t.Fatal("no read-write primary must not be ready")
	}
}

func TestHostPgWaitReportsPercentUntilCaughtUp(t *testing.T) {
	asyncXLog := []string{"0/00000000", "0/02000000", "0/03000000", "0/04000000"}
	call := 0
	discover := func() ([]*discoverd.Instance, func(string) (*sireniaclient.Status, error), error) {
		x := asyncXLog[call]
		call++
		instances, status := pgTestPeers(map[string]*sireniaclient.Status{
			"10.0.0.1:5432": pgTestStatus("p", state.RolePrimary, &sireniaclient.DatabaseInfo{Running: true, ReadWrite: true, XLog: "0/04000000"}),
			"10.0.0.3:5432": pgTestStatus("a", state.RoleAsync, &sireniaclient.DatabaseInfo{Running: true, XLog: x}),
		})
		return instances, status, nil
	}
	var buf bytes.Buffer
	if err := hostPgWait(&buf, time.Minute, time.Millisecond, discover); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"catching up 0%, 64.0 MB behind", "catching up 50%, 32.0 MB behind", "caught up, 16.0 MB behind", "platform postgres replication is caught up"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if call != 3 {
		t.Fatalf("expected to stop on the third poll, got %d", call)
	}
}

func TestHostPgWaitTimeout(t *testing.T) {
	discover := func() ([]*discoverd.Instance, func(string) (*sireniaclient.Status, error), error) {
		return nil, nil, errors.New("discoverd down")
	}
	var buf bytes.Buffer
	err := hostPgWait(&buf, 5*time.Millisecond, time.Millisecond, discover)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(buf.String(), "discoverd down") {
		t.Fatalf("output %q", buf.String())
	}
}

// TestPgStatusRowsFlagsStalledStandby: CORE-25-F1-F3 showed the stuck sync as
// "catching up, 180.6 MB behind" for hours. A standby that reports
// standby_stalled is named as stalled and is never ready.
func TestPgStatusRowsFlagsStalledStandby(t *testing.T) {
	instances, status := pgTestPeers(map[string]*sireniaclient.Status{
		"10.0.0.1:5432": pgTestStatus("p", state.RolePrimary, &sireniaclient.DatabaseInfo{Running: true, ReadWrite: true, XLog: "0/ECB407A0"}),
		"10.0.0.2:5432": pgTestStatus("s", state.RoleSync, &sireniaclient.DatabaseInfo{Running: true, XLog: "0/ECB407A0", StandbyStalled: true}),
	})
	rows, ready := pgStatusRows(instances, status, nil)
	if ready {
		t.Fatal("a stalled sync must not be ready, even at the primary's xlog")
	}
	var buf bytes.Buffer
	writePgStatus(&buf, rows)
	if want := "10.0.0.2:5432  sync     stalled: no WAL streamed or replayed, re-seeding from upstream xlog=0/ECB407A0"; !strings.Contains(buf.String(), want) {
		t.Fatalf("missing %q in\n%s", want, buf.String())
	}
}
