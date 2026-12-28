package postgresql

import (
	"errors"
	"fmt"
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

// rewindTools gives the peer a pg_controldata that reports the cluster state and a
// pg_rewind that writes its arguments to calls and then runs script, with $dry set in a
// dry run. A server that only replays its WAL writes "replay" to calls.
func rewindTools(t *testing.T, p *Process, cluster, script string) (calls string) {
	t.Helper()
	calls = filepath.Join(t.TempDir(), "calls")
	for name, body := range map[string]string{
		"pg_controldata": `echo "pg_control version number:            1300"; echo "Database cluster state:               ` + cluster + `"`,
		"postgres": `echo replay >> ` + calls + `
[ -e ` + p.standbySignalPath() + ` ] || { echo "it would write WAL" >&2; exit 1; }
trap "exit 0" INT; while :; do sleep 0.05; done`,
		"pg_rewind": `dry=; for a; do [ "$a" = --dry-run ] && dry=yes; done; echo "${dry:+dry }rewind" >> ` + calls + `
` + script,
	} {
		if err := os.WriteFile(filepath.Join(p.binDir, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	lsn := 0
	p.replayedTo = func() (string, error) { // it moves on for a time
		if !fileExists(calls) {
			return "", errors.New("refused")
		}
		lsn++
		return fmt.Sprint(min(lsn, 3)), nil
	}
	return calls
}

// CORE-105: a sync that has WAL which the primary never had. It restarted for ever, the
// async waited for it, and the primary took no writes.
func TestSyncWithoutRoomRepairsOrCopies(t *testing.T) {
	const (
		size    = `echo "pg_rewind: need to copy 4500 MB (total source directory size is 18500 MB)" >&2; `
		marker  = `[ -n "$dry" ] || [ ! -e "$2/` + sireniaIDMarker + `" ] || { echo "a crash now would start on half the data" >&2; exit 1; }; `
		done    = size + marker + `[ -n "$dry" ] || { : > "$2/rewound"; echo upstream > "$2/` + sireniaIDMarker + `"; }`
		broken  = size + `[ -n "$dry" ] || { : > "$2/half"; echo "pg_rewind: error: connection lost" >&2; exit 1; }`
		noHints = `echo "pg_rewind: error: target server needs to use either data checksums or \"wal_log_hints = on\"" >&2; exit 1`
	)
	online := client.DatabaseInfo{Running: true, XLog: "0/1"}
	for name, tc := range map[string]struct {
		script    string
		cluster   string // state of the old data
		free      int64
		upstream  state.Role
		async     *client.DatabaseInfo // nil: there is none
		supersede bool                 // the peer gets another upstream during the dry run
		stop      bool                 // the peer is told to stop during the repair
		lost      bool                 // the primary goes away during the repair
		calls     string
		result    string // rewound, copied, kept, or empty
		err       string
	}{
		"repaired":                  {script: done, calls: "dry rewind,rewind", result: "rewound"},
		"after a crash":             {script: done, cluster: "in archive recovery", calls: "replay,dry rewind,rewind", result: "rewound"},
		"after a clean stop":        {script: done, cluster: "shut down", calls: "dry rewind,rewind", result: "rewound"},
		"upstream is not primary":   {script: done, upstream: state.RoleSync, async: &online, result: "kept", err: "not the primary"},
		"no hints, an async":        {script: noHints, async: &online, calls: "dry rewind", result: "copied"},
		"no hints, no async":        {script: noHints, calls: "dry rewind", result: "kept", err: "wal_log_hints"},
		"no hints, an async copies": {script: noHints, async: &client.DatabaseInfo{Basebackup: &client.BasebackupProgress{}, Running: true, XLog: "0/1"}, calls: "dry rewind", result: "kept", err: "copying a basebackup"},
		"only behind":               {script: size + `echo "pg_rewind: no rewind required" >&2`, async: &online, calls: "dry rewind", result: "copied"},
		"no size":                   {script: `:`, calls: "dry rewind", result: "kept", err: "how much"},
		"little room, no async":     {script: done, free: 4 * gib, calls: "dry rewind", result: "kept", err: "can need 4500 MiB"},
		"little room, an async":     {script: done, free: 4 * gib, async: &online, calls: "dry rewind,rewind", result: "rewound"},
		"broken halfway":            {script: broken, calls: "dry rewind,rewind", result: "copied"},
		"broken, primary is away":   {script: broken, lost: true, calls: "dry rewind,rewind", result: "empty", err: "unreachable"},
		"a stop during the repair":  {script: size + `[ -n "$dry" ] || { sleep 1; : > "$2/rewound"; echo upstream > "$2/` + sireniaIDMarker + `"; }`, stop: true, calls: "dry rewind,rewind", result: "rewound"},
		"another one in the replay": {script: done, cluster: "in archive recovery", supersede: true, async: &online, calls: "replay", result: "kept", err: "superseded"},
		"another upstream":          {script: size + `sleep 5`, supersede: true, async: &online, calls: "dry rewind", result: "kept", err: "superseded"},
	} {
		t.Run(name, func(t *testing.T) {
			p, up := roomPeer(t, state.RoleSync, `: > "$2/copied"; echo 17 > "$2/PG_VERSION"`)
			if tc.cluster == "" {
				tc.cluster = "shut down in recovery"
			}
			if tc.upstream == state.RoleUnknown {
				tc.upstream = state.RolePrimary
			}
			if tc.free != 0 {
				p.volume(20*gib, tc.free)
			}
			calls := rewindTools(t, p, tc.cluster, tc.script)
			if err := p.createStandbySignal(); err != nil {
				t.Fatal(err)
			}
			async := peerInst("127.0.0.1:9", "async")
			if tc.async != nil {
				p.setConfig(&state.Config{Role: state.RoleSync, Upstream: up, Downstream: async})
			}
			p.upstreamStatus = func(addr string) (*client.Status, error) {
				if addr == async.Addr {
					return &client.Status{Peer: &state.PeerInfo{Role: state.RoleAsync}, Database: tc.async}, nil
				}
				if b, _ := os.ReadFile(calls); tc.lost && len(b) > 0 {
					return nil, errors.New("refused")
				}
				return &client.Status{Peer: &state.PeerInfo{Role: tc.upstream}, Database: &online}, nil
			}
			if tc.supersede {
				go func() {
					for !fileExists(calls) {
						time.Sleep(10 * time.Millisecond)
					}
					p.cancelSupersededBasebackup(&state.Config{Role: state.RoleSync, Upstream: peerInst("127.0.0.1:2", "next")})
				}()
			}
			if tc.stop {
				go func() {
					for b := []byte(nil); !strings.Contains(string(b), "\nrewind"); b, _ = os.ReadFile(calls) {
						time.Sleep(10 * time.Millisecond)
					}
					p.setStopped(true)
				}()
			}
			start := time.Now()
			err := p.pullBasebackup(p.log, up)
			if took := time.Since(start); tc.supersede && took >= recoverySettled {
				t.Errorf("noticed the other upstream after %s", took)
			}
			if (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("error %v, want %q", err, tc.err)
			}
			b, _ := os.ReadFile(calls)
			if got := strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", ","); got != tc.calls {
				t.Errorf("calls %q, want %q", got, tc.calls)
			}
			result := "kept"
			if !fileExists(p.dataPath("PG_VERSION")) {
				result = "empty"
			}
			for _, r := range []string{"rewound", "copied", "half"} {
				if fileExists(p.dataPath(r)) {
					result = r
				}
			}
			if result != tc.result {
				t.Errorf("the data is %s, want %s", result, tc.result)
			}
			// Kept data must be able to run again as it was.
			if tc.result == "kept" && (!p.dataDirInitialized() || !fileExists(p.standbySignalPath())) {
				t.Errorf("the kept data cannot start as a standby")
			}
			if tc.result == "rewound" && (!p.justBasebackup || p.dataDirInitialized()) {
				t.Errorf("the repaired data counts as old data of this peer")
			}
			if p.basebackup.Load() != nil {
				t.Errorf("still reports a copy")
			}
		})
	}
}

// Without the old data nothing runs, so sirenia waits: a failed copy runs again.
func TestFailedCopyWithoutOldDataRunsAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		free int64
		want int
	}{"deleted": {6 * gib, 3}, "kept": {16 * gib, 1}} {
		t.Run(name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			p, _ := roomPeer(t, state.RoleAsync, `echo x >> `+calls+`; [ $(wc -l < `+calls+`) -ge 3 ] || exit 1; echo 17 > "$2/PG_VERSION"`)
			p.copyRetryDelay = 10 * time.Millisecond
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
