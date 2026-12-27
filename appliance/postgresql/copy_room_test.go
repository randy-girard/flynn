package postgresql

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
	"golang.org/x/sys/unix"
)

// NEW-251: a database of 14 GiB on a volume of 20 GiB. The copy went next to the old
// data, failed at 70% with "Disk quota exceeded" and began again, for ever.
func TestCopyMakesRoomOnTheVolume(t *testing.T) {
	const gib = 1 << 30
	up := &discoverd.Instance{Addr: "127.0.0.1:1", Meta: map[string]string{IDKey: "primary"}}
	for name, tc := range map[string]struct {
		role        state.Role
		size, total int64
		foreign     bool // the data of another peer
		sizeErr     error
		during      string // what the data directory holds while the copy runs
		err         string
	}{
		"room for both":               {role: state.RoleAsync, size: 8 * gib, total: 20 * gib, during: "old"},
		"an async on a full volume":   {role: state.RoleAsync, size: 14 * gib, total: 20 * gib},
		"no room for the WAL":         {role: state.RoleAsync, size: 10 * gib, total: 20 * gib},
		"a sync keeps its data":       {role: state.RoleSync, size: 14 * gib, total: 20 * gib, err: "no room for a copy"},
		"a sync with foreign data":    {role: state.RoleSync, size: 14 * gib, total: 20 * gib, foreign: true},
		"larger than the volume":      {role: state.RoleAsync, size: 20 * gib, total: 20 * gib, err: "too small"},
		"the upstream does not tell":  {role: state.RoleAsync, sizeErr: errors.New("refused"), total: 20 * gib, during: "old"},
		"foreign data, room for both": {role: state.RoleAsync, size: 2 * gib, total: 20 * gib, foreign: true, during: "old"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := initializedStandbyDataDir(t)
			seen := filepath.Join(t.TempDir(), "seen")
			p := NewProcess(Config{ID: "peer-1", DataDir: dir, Port: "6513", BinDir: writeFakeBasebackup(t,
				`ls `+dir+` | grep -v PG_VERSION > `+seen+`; echo 17 > "$2/PG_VERSION"`+"\n")})
			if err := os.WriteFile(filepath.Join(dir, "old"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if !tc.foreign {
				if err := p.writeSireniaIDMarker(); err != nil {
					t.Fatal(err)
				}
			}
			p.applying = tc.role
			p.databaseSize = func(*discoverd.Instance) (int64, error) { return tc.size, tc.sizeErr }
			p.statfs = func(_ string, fs *unix.Statfs_t) error {
				fs.Bsize, fs.Blocks, fs.Bavail = 4096, uint64(tc.total/4096), uint64((tc.total-tc.size)/4096)
				return nil
			}
			err := p.pullBasebackup(p.log, up)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v", err)
				}
				if _, err := os.Stat(seen); err == nil {
					t.Error("the copy ran")
				}
				if _, err := os.Stat(filepath.Join(dir, "old")); err != nil || !p.dataDirInitialized() {
					t.Error("the data is gone")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(seen)
			if strings.Contains(string(got), "old") != (tc.during == "old") {
				t.Errorf("during the copy: %q", got)
			}
			if v, _ := os.ReadFile(filepath.Join(dir, "PG_VERSION")); string(v) != "17\n" {
				t.Errorf("after the copy: %q", v)
			}
		})
	}
}

// Without the old data nothing runs, so sirenia waits: a failed copy runs again.
func TestFailedCopyWithoutOldDataRunsAgain(t *testing.T) {
	defer func(d time.Duration) { copyRetryDelay = d }(copyRetryDelay)
	copyRetryDelay = 10 * time.Millisecond
	up := &discoverd.Instance{Addr: "127.0.0.1:1", Meta: map[string]string{IDKey: "primary"}}
	for name, room := range map[string]bool{"deleted": false, "kept": true} {
		t.Run(name, func(t *testing.T) {
			dir := initializedStandbyDataDir(t)
			calls := filepath.Join(t.TempDir(), "calls")
			p := NewProcess(Config{ID: "peer-1", DataDir: dir, Port: "6514", BinDir: writeFakeBasebackup(t,
				`echo x >> `+calls+`; [ $(wc -l < `+calls+`) -ge 3 ] || exit 1; echo 17 > "$2/PG_VERSION"`+"\n")})
			if err := p.writeSireniaIDMarker(); err != nil {
				t.Fatal(err)
			}
			p.databaseSize = func(*discoverd.Instance) (int64, error) { return 14 << 30, nil }
			p.statfs = func(_ string, fs *unix.Statfs_t) error {
				fs.Bsize, fs.Blocks, fs.Bavail = 4096, 20<<18, 6<<18
				if room {
					fs.Bavail = 16 << 18
				}
				return nil
			}
			p.applying = state.RoleAsync
			p.setConfig(&state.Config{Role: state.RoleAsync, Upstream: up})
			p.setNeedsReseed(true)
			p.reseedAfterWALRecycle()
			time.Sleep(300 * time.Millisecond)
			p.mtx.Lock()
			defer p.mtx.Unlock()
			b, _ := os.ReadFile(calls)
			want := 3 // two that fail, one that ends
			if room {
				want = 1
			}
			if n := strings.Count(string(b), "x"); n != want || !p.dataDirInitialized() {
				t.Errorf("%d copies, want %d; data directory ready: %v", n, want, p.dataDirInitialized())
			}
		})
	}
}

// An async that becomes the sync without a restart keeps its data from then on.
func TestPromotedAsyncKeepsItsDataWithoutRoom(t *testing.T) {
	up := &discoverd.Instance{Addr: "127.0.0.1:1", Meta: map[string]string{IDKey: "primary"}}
	p := NewProcess(Config{ID: "peer-1", DataDir: initializedStandbyDataDir(t), Port: "6515", BinDir: writeFakeBasebackup(t, "exit 1\n")})
	if err := p.writeSireniaIDMarker(); err != nil {
		t.Fatal(err)
	}
	p.databaseSize = func(*discoverd.Instance) (int64, error) { return 14 << 30, nil }
	p.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Bsize, fs.Blocks, fs.Bavail = 4096, 20<<18, 6<<18
		return nil
	}
	p.setConfig(&state.Config{Role: state.RoleAsync, Upstream: up})
	p.configApplied, p.applying = true, state.RoleAsync
	p.setRunning(true)
	if err := p.Reconfigure(&state.Config{Role: state.RoleSync, Upstream: up}); err != nil {
		t.Fatal(err)
	}
	p.setRunning(false)
	if err := p.pullBasebackup(p.log, up); err == nil || !p.dataDirInitialized() {
		t.Errorf("err %v, data kept: %v", err, p.dataDirInitialized())
	}
}
