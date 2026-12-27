package postgresql

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
	"golang.org/x/sys/unix"
)

const gib = 1 << 30

// roomPeer is a standby with data whose volume has 20 GiB, 6 of them free. Its
// pg_basebackup runs script with the names of the old files in $old.
func roomPeer(t *testing.T, role state.Role, script string) (*Process, *discoverd.Instance) {
	t.Helper()
	dir := initializedStandbyDataDir(t)
	p := NewProcess(Config{ID: "peer-1", DataDir: dir, Port: "6513", BinDir: writeFakeBasebackup(t, "old=$(ls "+dir+")\n"+script+"\n")})
	if err := p.writeSireniaIDMarker(); err != nil {
		t.Fatal(err)
	}
	p.wantedRole.Store(int64(role))
	p.databaseSize = func(*discoverd.Instance) (int64, error) { return 14 * gib, nil }
	p.upstreamStatus = func(string) (*client.Status, error) {
		return &client.Status{Database: &client.DatabaseInfo{Running: true, XLog: "0/1"}}, nil
	}
	p.volume(20*gib, 6*gib)
	up := peerInst("127.0.0.1:1", "upstream")
	p.setConfig(&state.Config{Role: role, Upstream: up})
	return p, up
}

func (p *Process) volume(size, free int64) {
	p.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Bsize, fs.Blocks, fs.Bavail = 4096, uint64(size/4096), uint64(free/4096)
		return nil
	}
}

// NEW-251: a database of 14 GiB on a volume of 20 GiB. The copy went next to the old
// data, failed at 70% with "Disk quota exceeded" and began again, for ever.
func TestCopyMakesRoomOnTheVolume(t *testing.T) {
	status := func(db client.DatabaseInfo) func(string) (*client.Status, error) {
		return func(string) (*client.Status, error) { return &client.Status{Database: &db}, nil }
	}
	for name, tc := range map[string]struct {
		role    state.Role
		prepare func(p *Process)
		next    bool   // the old data is there during the copy
		err     string // no copy, and the data is still there
	}{
		"no room":          {role: state.RoleAsync},
		"no room for WAL":  {role: state.RoleAsync, prepare: func(p *Process) { p.volume(20*gib, 14*gib+gib/2) }},
		"room for both":    {role: state.RoleAsync, prepare: func(p *Process) { p.volume(40*gib, 26*gib) }, next: true},
		"a sync":           {role: state.RoleSync, err: "no room for a copy"},
		"a sync with room": {role: state.RoleSync, prepare: func(p *Process) { p.volume(40*gib, 26*gib) }, next: true},
		"foreign data":     {role: state.RoleSync, prepare: func(p *Process) { os.WriteFile(p.sireniaIDMarkerPath(), []byte("other"), 0600) }},
		"a small volume":   {role: state.RoleAsync, prepare: func(p *Process) { p.volume(14*gib, gib) }, next: true},
		"no size": {role: state.RoleAsync, prepare: func(p *Process) {
			p.databaseSize = func(*discoverd.Instance) (int64, error) { return 0, errors.New("refused") }
		}, next: true},
		"no answer": {role: state.RoleAsync, prepare: func(p *Process) {
			p.upstreamStatus = func(string) (*client.Status, error) { return nil, errors.New("refused") }
		}, err: "unreachable"},
		"a stalled standby": {role: state.RoleAsync, prepare: func(p *Process) {
			p.upstreamStatus = status(client.DatabaseInfo{Running: true, XLog: "0/1", StandbyStalled: true})
		}, err: "stalled"},
		"a stop": {role: state.RoleAsync, prepare: func(p *Process) {
			p.databaseSize = func(*discoverd.Instance) (int64, error) { p.setStopped(true); return 14 * gib, nil }
		}, err: "stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			seen := filepath.Join(t.TempDir(), "seen")
			p, up := roomPeer(t, tc.role, `echo "$old" > `+seen+`; echo 17 > "$2/PG_VERSION"`)
			if tc.prepare != nil {
				tc.prepare(p)
			}
			err := p.pullBasebackup(p.log, up)
			got, _ := os.ReadFile(seen)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || len(got) > 0 || !p.dataDirInitialized() {
					t.Errorf("error %v, copied over %q, data kept: %v", err, got, p.dataDirInitialized())
				}
				return
			}
			if v, _ := os.ReadFile(p.dataPath("PG_VERSION")); err != nil || string(v) != "17\n" {
				t.Errorf("error %v, data %q", err, v)
			}
			if strings.Contains(string(got), "PG_VERSION") != tc.next {
				t.Errorf("during the copy there was %q", got)
			}
		})
	}
}

// Without the old data nothing runs, so sirenia waits: a failed copy runs again.
func TestFailedCopyWithoutOldDataRunsAgain(t *testing.T) {
	defer func(d time.Duration) { copyRetryDelay = d }(copyRetryDelay)
	copyRetryDelay = 10 * time.Millisecond
	for name, tc := range map[string]struct {
		free int64
		want int
	}{"deleted": {6 * gib, 3}, "kept": {16 * gib, 1}} {
		t.Run(name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			p, _ := roomPeer(t, state.RoleAsync, `echo x >> `+calls+`; [ $(wc -l < `+calls+`) -ge 3 ] || exit 1; echo 17 > "$2/PG_VERSION"`)
			p.volume(20*gib, tc.free)
			p.setNeedsReseed(true)
			p.reseedAfterWALRecycle()
			time.Sleep(500 * time.Millisecond)
			p.mtx.Lock()
			defer p.mtx.Unlock()
			b, _ := os.ReadFile(calls)
			if n := strings.Count(string(b), "x"); n != tc.want || !p.dataDirInitialized() {
				t.Errorf("%d copies, want %d; data directory ready: %v", n, tc.want, p.dataDirInitialized())
			}
		})
	}
}

// sirenia makes the async the sync before the old data is gone: it keeps the data, and
// the new configuration does not wait for a copy from the old upstream.
func TestPromotedAsyncKeepsItsDataWithoutRoom(t *testing.T) {
	sync := func(up *discoverd.Instance) *state.Config { return &state.Config{Role: state.RoleSync, Upstream: up} }
	primary := peerInst("127.0.0.1:2", "primary")
	for name, promote := range map[string]func(t *testing.T, p *Process, up *discoverd.Instance){
		"without a restart": func(t *testing.T, p *Process, up *discoverd.Instance) {
			p.configApplied = true
			p.setRunning(true)
			if err := p.Reconfigure(sync(up)); err != nil {
				t.Fatal(err)
			}
			p.setRunning(false)
		},
		"while Postgres is down": func(t *testing.T, p *Process, _ *discoverd.Instance) {
			if err := p.Reconfigure(sync(primary)); err != nil {
				t.Fatal(err)
			}
		},
		"during the question": func(_ *testing.T, p *Process, _ *discoverd.Instance) {
			p.databaseSize = func(*discoverd.Instance) (int64, error) {
				go p.Reconfigure(sync(primary))
				time.Sleep(200 * time.Millisecond)
				return 14 * gib, nil
			}
		},
		"during the question, with the same upstream": func(_ *testing.T, p *Process, up *discoverd.Instance) {
			p.databaseSize = func(*discoverd.Instance) (int64, error) {
				go p.Reconfigure(sync(up))
				time.Sleep(200 * time.Millisecond)
				return 14 * gib, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, up := roomPeer(t, state.RoleAsync, "exit 1")
			promote(t, p, up)
			p.mtx.Lock()
			defer p.mtx.Unlock()
			if err := p.pullBasebackup(p.log, up); err == nil || !p.dataDirInitialized() {
				t.Errorf("error %v, data kept: %v", err, p.dataDirInitialized())
			}
		})
	}
}
