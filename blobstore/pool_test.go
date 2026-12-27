package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// smallPool is a pool with one connection.
func smallPool(t *testing.T, acquire time.Duration) *postgres.DB {
	t.Helper()
	const dbname = "blobstore_pool"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, MaxConnections: 1, AcquireTimeout: acquire})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return postgres.New(pool, nil)
}

// EDGE-51: with every connection in use the status check waited as long as a request does, so who
// asked gave up first and learned nothing.
func TestStatusFailsFastWhenPoolIsExhausted(t *testing.T) {
	db := smallPool(t, 20*time.Second)
	h := statusHandler(db, 300*time.Millisecond)
	check := func() (int, time.Duration) {
		start := time.Now()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/.well-known/status", nil))
		return rec.Code, time.Since(start)
	}
	if code, _ := check(); code != http.StatusOK {
		t.Fatalf("status = %d with a free connection, want 200", code)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	code, took := check()
	tx.Rollback()
	if code != http.StatusInternalServerError || took > 5*time.Second {
		t.Fatalf("status = %d after %s with no free connection, want 500 at once", code, took)
	}
	if code, _ := check(); code != http.StatusOK {
		t.Fatalf("status = %d with a free connection again, want 200", code)
	}
}

// The server has the status and the watch: without one of them nobody restarts it.
func TestServerWatchesItsPool(t *testing.T) {
	db := smallPool(t, 50*time.Millisecond)
	mux := http.NewServeMux()
	stuck := make(chan error, 1)
	serveHealth(mux, db, 10*time.Millisecond, 200*time.Millisecond, func(err error) { stuck <- err })
	tx, err := db.Begin()
	for err != nil { // the watch has the connection for a moment
		tx, err = db.Begin()
	}
	defer tx.Rollback()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", status.Path, nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d with no free connection, want 500", rec.Code)
	}
	select {
	case <-stuck:
	case <-time.After(10 * time.Second):
		t.Error("nothing watches the connections")
	}
}

// EDGE-51: nothing restarted an instance whose connections never came back.
func TestWatchPoolReportsConnectionsThatNeverComeBack(t *testing.T) {
	db := smallPool(t, 50*time.Millisecond)
	stuck := make(chan error, 1)
	go watchPool(db, 10*time.Millisecond, time.Second, func(err error) { stuck <- err })

	// use holds the connection for d, or until the watch reports.
	use := func(d time.Duration) (time.Duration, error) {
		tx, err := db.Begin()
		for err != nil { // the watch has the connection for a moment
			tx, err = db.Begin()
		}
		defer tx.Rollback()
		start := time.Now()
		select {
		case err := <-stuck:
			return time.Since(start), err
		case <-time.After(d):
			return time.Since(start), nil
		}
	}

	// in use for less than the limit, twice: that is load
	for i := 0; i < 2; i++ {
		if _, err := use(700 * time.Millisecond); err != nil {
			t.Fatalf("reported after a short use: %s", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	d, err := use(5 * time.Second)
	if err == nil {
		t.Fatal("the pool had no free connection for 5s and nothing reported it")
	}
	if d < 900*time.Millisecond {
		t.Fatalf("reported after %s, want the limit of 1s", d)
	}
}

// A new process does not help against a database that is down.
func TestWatchPoolLeavesADatabaseThatIsDown(t *testing.T) {
	db := smallPool(t, 50*time.Millisecond)
	admin := createDB(t, "blobstore_pool_admin")
	defer admin.Close()
	stuck := make(chan error, 1)
	go watchPool(db, 10*time.Millisecond, 300*time.Millisecond, func(err error) { stuck <- err })
	for _, q := range []string{
		"ALTER DATABASE blobstore_pool ALLOW_CONNECTIONS false",
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'blobstore_pool'",
	} {
		if err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if err := db.Exec("SELECT 1"); err == nil {
		t.Fatal("the database still answers")
	}
	select {
	case err := <-stuck:
		t.Fatalf("reported while the database is down: %s", err)
	case <-time.After(1500 * time.Millisecond):
	}
}
