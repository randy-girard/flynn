package volumemanager

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/host/volume"
)

// TestLockDBForClose: closing the volume DB waits for volume operations with
// no bound, so a host update first takes the lock with a deadline
// (CORE-24-F1). A held LockDB makes it time out and leaves the DB usable; a
// free DB is locked, new operations wait, and CloseLockedDB closes it.
func TestLockDBForClose(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "volumes.bolt"), log15.New(), func() (volume.Provider, error) { return nil, nil })
	if err := m.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer m.CloseDB()

	if err := m.LockDB(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := m.LockDBForClose(100 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "volume database") {
		t.Fatalf("LockDBForClose with an operation running = %v, want a timeout naming the volume database", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("LockDBForClose timed out after %s, want about 100ms", d)
	}
	m.UnlockDB()
	// nothing was left locked
	if err := m.LockDB(); err != nil {
		t.Fatalf("LockDB after a timed out LockDBForClose = %v", err)
	}

	// an operation that ends during the wait lets it through
	go func() {
		time.Sleep(50 * time.Millisecond)
		m.UnlockDB()
	}()
	if err := m.LockDBForClose(5 * time.Second); err != nil {
		t.Fatalf("LockDBForClose = %v, want nil once the operation ended", err)
	}
	waiting := make(chan error, 1)
	go func() {
		err := m.LockDB()
		if err == nil {
			m.UnlockDB()
		}
		waiting <- err
	}()
	select {
	case err := <-waiting:
		t.Fatalf("an operation got the DB while it was locked for close (err %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	m.UnlockDBForClose()
	select {
	case err := <-waiting:
		if err != nil {
			t.Fatalf("LockDB after UnlockDBForClose = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DB still locked after UnlockDBForClose")
	}

	if err := m.LockDBForClose(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseLockedDB(); err != nil {
		t.Fatal(err)
	}
	if err := m.LockDB(); err != ErrDBClosed {
		t.Fatalf("LockDB after CloseLockedDB = %v, want ErrDBClosed", err)
	}
}
