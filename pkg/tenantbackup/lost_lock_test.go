package tenantbackup_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/tenantbackup"
	"github.com/randy-girard/flynn/pkg/tenantbackup/tenantbackuptest"
)

// flakyBeats is a status store whose heartbeats fail while down is set, as
// those of a restarting controller do.
type flakyBeats struct {
	*tenantbackuptest.Status
	down         atomic.Bool
	failed, kept atomic.Int32
}

func (s *flakyBeats) Heartbeat(id, ts string, now time.Time) error {
	if s.down.Load() {
		s.failed.Add(1)
		return errors.New("503")
	}
	err := s.Status.Heartbeat(id, ts, now)
	if err == nil {
		s.kept.Add(1)
	}
	return err
}

// heldDump dumps until release is closed. Its context ends it only if
// obeys is set.
type heldDump struct {
	lockDump
	started, release chan struct{}
	obeys            bool
}

func (d *heldDump) DumpDatabase(ctx context.Context, url, db string, w io.Writer) error {
	close(d.started)
	var gone <-chan struct{}
	if d.obeys {
		gone = ctx.Done()
	}
	select {
	case <-d.release:
	case <-gone:
		return ctx.Err()
	}
	return d.lockDump.DumpDatabase(context.Background(), url, db, w)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// One failed heartbeat does not lose the lock: the next one keeps it.
func TestBackupKeepsItsLockAfterAFailedHeartbeat(t *testing.T) {
	SetLockTimes(t, time.Millisecond, time.Hour)
	st := &flakyBeats{Status: tenantbackuptest.NewStatus()}
	st.down.Store(true)
	dump := &heldDump{started: make(chan struct{}), release: make(chan struct{}), obeys: true}
	in := lockInput(st, nil)
	in.Dump = dump
	done := make(chan error, 1)
	go func() { _, err := RunBackup(context.Background(), in); done <- err }()
	waitFor(t, "two failed heartbeats", func() bool { return st.failed.Load() >= 2 })
	st.down.Store(false)
	waitFor(t, "the next heartbeats", func() bool { return st.kept.Load() >= 2 })
	close(dump.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A backup that lost its lock to a restore dumped a half-restored database.
// It is not catalogued, and it deletes nothing that the restore reads.
func TestBackupThatLostItsLockToARestoreFails(t *testing.T) {
	for name, every := range map[string]time.Duration{
		"a heartbeat stops the dump":       time.Millisecond,
		"the dump ends before a heartbeat": time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			SetLockTimes(t, every, time.Hour)
			st := &flakyBeats{Status: tenantbackuptest.NewStatus()}
			in := lockInput(st, &lockDump{})
			in.Now = time.Now().Add(-24 * time.Hour)
			good, err := RunBackup(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			st.down.Store(true)
			stops := every < time.Second
			dump := &heldDump{started: make(chan struct{}), release: make(chan struct{}), obeys: stops}
			next := in
			next.Dump, next.Now = dump, time.Now()
			done := make(chan error, 1)
			go func() { _, err := RunBackup(context.Background(), next); done <- err }()
			<-dump.started
			if ok, err := st.BeginRestore("res-1", "token", time.Now().Add(RunningStale+time.Second)); !ok || err != nil {
				t.Fatalf("a restore did not take the lock of a silent backup: %v %v", ok, err)
			}
			if err := st.EndRestore("res-1", "token"); err != nil {
				t.Fatal(err)
			}
			st.down.Store(false)
			if !stops {
				close(dump.release)
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrLock) {
					t.Fatalf("the backup ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the backup goes on without its lock")
			}
			if d, _ := st.ListDumps("res-1"); len(d) != 1 || d[0].Timestamp != good.Timestamp {
				t.Fatalf("catalog %+v", d)
			}
			if cur, _ := st.Get("res-1"); cur.AttemptState != "failed" || cur.LastSuccessTimestamp != good.Timestamp {
				t.Fatalf("status %+v", cur)
			}
			keys := in.Blobs.(*tenantbackuptest.Blobs).Keys()
			if len(keys) != 1 || !strings.Contains(keys[0], good.Timestamp) {
				t.Fatalf("objects %v", keys)
			}
		})
	}
}

// firstDelete runs f in the middle of the first delete.
type firstDelete struct {
	*tenantbackuptest.Blobs
	f func()
}

func (b *firstDelete) Delete(ctx context.Context, key string) error {
	if f := b.f; f != nil {
		b.f = nil
		f()
	}
	return b.Blobs.Delete(ctx, key)
}

// Retention runs under the backup's lock. A restore of the oldest backup
// must not start while its objects are being deleted.
func TestRestoreWaitsForRetention(t *testing.T) {
	st := tenantbackuptest.NewStatus()
	blobs := &firstDelete{Blobs: tenantbackuptest.NewBlobs()}
	in := lockInput(st, &lockDump{})
	in.Blobs = blobs
	start := time.Now().Add(-30 * 24 * time.Hour)
	var oldest string
	for i := 0; i < Keep; i++ {
		in.Now = start.Add(time.Duration(i) * 24 * time.Hour)
		res, err := RunBackup(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldest = res.Timestamp
		}
	}
	tried := false
	blobs.f = func() {
		tried = true
		if err := RunRestore(context.Background(), in, oldest); !errors.Is(err, ErrBusy) {
			t.Errorf("restore during retention: %v", err)
		}
	}
	in.Now = start.Add(Keep * 24 * time.Hour)
	if res, err := RunBackup(context.Background(), in); err != nil || res.RetentionError != nil {
		t.Fatalf("%v, retention %v", err, res.RetentionError)
	}
	d, _ := st.ListDumps("res-1")
	if !tried || len(d) != Keep || ListedTimestamp(d, oldest) {
		t.Fatalf("retention ran: %v, %d backups", tried, len(d))
	}
}

// Plugins send Dump to the browser. The account that had the app before a
// transfer is not for its new readers.
func TestDumpJSONDoesNotNameTheOwner(t *testing.T) {
	owner := "user:previous"
	raw, err := json.Marshal([]any{
		Dump{Timestamp: oldStamp, Databases: []string{"appdb"}, Owner: &owner},
		Status{ResourceID: "res-1", OwnerAccount: owner},
	})
	if err != nil || strings.Contains(string(raw), owner) {
		t.Fatalf("%s %v", raw, err)
	}
}
