package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/blobstore/backend"
	"github.com/randy-girard/flynn/blobstore/data"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// EDGE-71: a slow or stalled download of a Postgres-backed blob must not
// hold a database transaction or a pool connection while the client reads,
// an object replaced or deleted mid-download must still be served whole, and
// a client that stops reading is cut off.

// blobBody is n bytes that differ along their length, so a read at a wrong
// offset is noticed.
func blobBody(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i>>8) ^ byte(i) ^ seed
	}
	return b
}

func pgRepo(db *postgres.DB) *data.FileRepo {
	return data.NewFileRepo(db, []backend.Backend{backend.Postgres}, "postgres")
}

func countLargeObjects(t *testing.T, db *postgres.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM pg_largeobject_metadata").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGetHoldsNoConnectionWhileClientReadsSlowly(t *testing.T) {
	r := pgRepo(singleConnDB(t))
	name := "/slow-" + random.String(8)
	body := blobBody(3<<20, 1)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}

	// a download whose client read a little and then stopped
	f, err := r.Get(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 1000)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}

	// the pool has one connection: everything else must still work
	other := "/other-" + random.String(8)
	within(t, 5*time.Second, "a PUT while a download is stalled", func() error {
		return r.Put(other, strings.NewReader("x"), 0, "text/plain")
	})
	within(t, 5*time.Second, "a GET while a download is stalled", func() error {
		if got := readBlob(t, r, other); got != "x" {
			return fmt.Errorf("got %q", got)
		}
		return nil
	})
	within(t, 5*time.Second, "a second download of the stalled object", func() error {
		g, err := r.Get(name, true)
		if err != nil {
			return err
		}
		defer g.Close()
		_, err = io.ReadFull(g, make([]byte, 10))
		return err
	})

	// the slow download still gets the whole object
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("the slow download failed: %s", err)
	}
	if !bytes.Equal(append(head, rest...), body) {
		t.Fatal("the slow download returned other bytes than were stored")
	}
}

func TestGetSurvivesConcurrentOverwrite(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	for _, change := range []string{"overwrite", "delete"} {
		t.Run(change, func(t *testing.T) {
			name := "/replaced-" + random.String(8)
			v1 := blobBody(3<<20, 1)
			if err := r.Put(name, bytes.NewReader(v1), 0, "application/octet-stream"); err != nil {
				t.Fatal(err)
			}
			f, err := r.Get(name, true)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			head := make([]byte, 1000)
			if _, err := io.ReadFull(f, head); err != nil {
				t.Fatal(err)
			}

			if change == "overwrite" {
				if err := r.Put(name, bytes.NewReader(blobBody(1<<20, 2)), 0, "application/octet-stream"); err != nil {
					t.Fatal(err)
				}
			} else if err := r.Delete(name); err != nil {
				t.Fatal(err)
			}
			// a sweep that runs during the download leaves the object: it is
			// not past its grace
			if _, err := r.SweepDeletedObjects(time.Hour); err != nil {
				t.Fatal(err)
			}

			rest, err := io.ReadAll(f)
			if err != nil {
				t.Fatalf("the download failed after the %s: %s", change, err)
			}
			if !bytes.Equal(append(head, rest...), v1) {
				t.Fatalf("the download did not return the object it started on after the %s", change)
			}
		})
	}
}

// The large object of a replaced or deleted row is unlinked by the sweep
// once the row has been deleted for the grace, and never before.
func TestSweepUnlinksDeletedObjectsAfterGrace(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	base := countLargeObjects(t, db)

	live := "/live-" + random.String(8)
	gone := "/gone-" + random.String(8)
	over := "/over-" + random.String(8)
	for _, n := range []string{live, gone, over} {
		if err := r.Put(n, strings.NewReader("v1 of "+n), 0, "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Delete(gone); err != nil {
		t.Fatal(err)
	}
	if err := r.Put(over, strings.NewReader("v2"), 0, "text/plain"); err != nil {
		t.Fatal(err)
	}
	// live, gone, over v1, over v2
	if got := countLargeObjects(t, db); got != base+4 {
		t.Fatalf("large objects after a delete and an overwrite = %d, want %d (unlinked only by the sweep)", got-base, 4)
	}

	n, err := r.SweepDeletedObjects(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || countLargeObjects(t, db) != base+4 {
		t.Fatalf("a sweep within the grace unlinked %d objects", n)
	}

	n, err = r.SweepDeletedObjects(0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("sweep unlinked %d objects, want 2", n)
	}
	if got := countLargeObjects(t, db); got != base+2 {
		t.Fatalf("large objects after the sweep = %d, want 2", got-base)
	}
	var left int
	if err := db.QueryRow("SELECT count(*) FROM files WHERE deleted_at IS NOT NULL AND file_oid IS NOT NULL").Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d deleted rows still name a large object", left)
	}
	if got := readBlob(t, r, live); got != "v1 of "+live {
		t.Fatalf("live object after the sweep = %q", got)
	}
	if got := readBlob(t, r, over); got != "v2" {
		t.Fatalf("overwritten object after the sweep = %q", got)
	}
	// a second sweep finds nothing
	if n, err := r.SweepDeletedObjects(0); err != nil || n != 0 {
		t.Fatalf("second sweep: n=%d err=%v", n, err)
	}
}

// A download that outlives the grace fails; it does not return other bytes.
func TestGetOfSweptObjectFails(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/swept-" + random.String(8)
	if err := r.Put(name, bytes.NewReader(blobBody(3<<20, 3)), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	f, err := r.Get(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.ReadFull(f, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(f); err == nil {
		t.Fatal("reading an object whose large object was unlinked returned no error")
	}
}

// Range requests seek in the stream, across the chunk boundary too.
func TestGetRangeOfPostgresObject(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	srv := httptest.NewServer(handler(r, putLimits{}))
	defer srv.Close()
	name := "/range-" + random.String(8)
	body := blobBody(2<<20+12345, 4)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	for _, rg := range [][2]int{{0, 9}, {1<<20 - 5, 1<<20 + 5}, {len(body) - 100, len(body) - 1}, {5, 2 << 20}} {
		req, _ := http.NewRequest("GET", srv.URL+name, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rg[0], rg[1]))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusPartialContent {
			t.Fatalf("range %v: status %d", rg, res.StatusCode)
		}
		if !bytes.Equal(got, body[rg[0]:rg[1]+1]) {
			t.Fatalf("range %v returned other bytes (%d of them)", rg, len(got))
		}
	}
	res, err := http.Get(srv.URL + name)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	n, err := io.Copy(h, res.Body)
	res.Body.Close()
	if err != nil || int(n) != len(body) || !bytes.Equal(h.Sum(nil), sha256Of(body)) {
		t.Fatalf("whole GET: n=%d err=%v", n, err)
	}
}

// downloadServer serves h with the blobstore's own server (newServer, as
// runServer does).
func downloadServer(h http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = newServer("", h)
	srv.Start()
	return srv
}

func sha256Of(b []byte) []byte { s := sha256.Sum256(b); return s[:] }

// stalledGET opens a raw connection, asks for name and reads nothing.
func stalledGET(t *testing.T, srv *httptest.Server, name string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetReadBuffer(4096)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: blobstore\r\n\r\n", name); err != nil {
		t.Fatal(err)
	}
	return conn
}

// A client that stops reading is cut off after the idle timeout, so its
// request does not live for as long as its TCP connection.
func TestGetWithStalledClientIsCutOff(t *testing.T) {
	if os.Getenv("FLYNN_SKIP_LARGE_BLOB_TESTS") != "" {
		t.Skip("FLYNN_SKIP_LARGE_BLOB_TESTS is set")
	}
	db := pooledDB(t)
	r := pgRepo(db)
	done := make(chan struct{}, 1)
	const idle = time.Second
	h := handler(r, putLimits{downloadIdleTimeout: idle})
	var started time.Time
	srv := downloadServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		started = time.Now()
		h.ServeHTTP(w, req)
		if req.Method == "GET" {
			done <- struct{}{}
		}
	}))
	defer srv.Close()
	name := "/stalled-get-" + random.String(8)
	// more than the socket buffers on both sides hold
	if err := r.Put(name, bytes.NewReader(blobBody(64<<20, 5)), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	conn := stalledGET(t, srv, name)
	defer conn.Close()
	select {
	case <-done:
		if took := time.Since(started); took < idle {
			t.Fatalf("the handler returned after %s, before the idle timeout of %s: it was not the timeout that ended it", took, idle)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a download whose client reads nothing was still being served after 20 s")
	}
	// the connection was closed: the client sees a body shorter than
	// Content-Length, not a hang
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	n, err := io.Copy(io.Discard, conn)
	if err != nil {
		t.Fatalf("reading what was sent: %v", err)
	}
	if n >= 64<<20 {
		t.Fatalf("the stalled client got the whole body (%d bytes)", n)
	}
}

// A client that reads slowly but keeps reading is not cut off, however long
// the whole download takes: first fast, then at a steady rate that takes
// many idle timeouts to drain a default socket send buffer.
func TestGetWithSlowClientIsNotCutOff(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	idle := 3 * time.Second
	srv := downloadServer(handler(r, putLimits{downloadIdleTimeout: idle}))
	defer srv.Close()
	name := "/slow-get-" + random.String(8)
	body := blobBody(24<<20, 6)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A small receive buffer: the client's kernel announces more window
	// only when about 1/16 of it is free, and reads that do not reach that
	// are invisible to the server (see downloadUnsentLimit). This test is
	// about the server's side: a write is woken for the room the client
	// makes.
	conn.(*net.TCPConn).SetReadBuffer(64 << 10)
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: blobstore\r\nConnection: close\r\n\r\n", name); err != nil {
		t.Fatal(err)
	}
	// 20 MiB at once, then 256 KiB/s in 25 ms steps for 3 idle timeouts,
	// then the rest
	var got bytes.Buffer
	read := func(n int) {
		t.Helper()
		if _, err := io.CopyN(&got, conn, int64(n)); err != nil {
			t.Fatalf("a download that kept reading was cut off after %d bytes: %s", got.Len(), err)
		}
	}
	read(20 << 20)
	start := time.Now()
	for time.Since(start) < 3*idle {
		read(6400)
		time.Sleep(25 * time.Millisecond)
	}
	rest, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("a download that kept reading was cut off after %d bytes: %s", got.Len(), err)
	}
	got.Write(rest)
	all := got.Bytes()
	at := bytes.Index(all, []byte("\r\n\r\n"))
	if at < 0 || !bytes.Equal(all[at+4:], body) {
		t.Fatalf("the slow download returned %d bytes, other than the %d stored", len(all), len(body))
	}
}

// A connection is usable for its next request after a download, also when
// it sat idle for longer than the download idle timeout in between.
func TestConnectionIsReusedAfterADownload(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	idle := 300 * time.Millisecond
	srv := downloadServer(handler(r, putLimits{downloadIdleTimeout: idle}))
	defer srv.Close()
	name := "/reuse-" + random.String(8)
	if err := r.Put(name, strings.NewReader("small"), 0, "text/plain"); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	for i := 0; i < 3; i++ {
		if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: blobstore\r\n\r\n", name); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("request %d on the same connection: %v", i, err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || string(b) != "small" {
			t.Fatalf("request %d: %q %v", i, b, err)
		}
		time.Sleep(3 * idle)
	}
}

// A client that drops a multi-range download does not crash the server:
// ServeContent keeps reading the stream in a goroutine after the handler
// closed it.
func TestAbortedMultiRangeGet(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	srv := downloadServer(handler(r, putLimits{downloadIdleTimeout: time.Minute}))
	defer srv.Close()
	name := "/multirange-" + random.String(8)
	body := blobBody(4<<20, 7)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	// whole, to check the bytes
	req, _ := http.NewRequest("GET", srv.URL+name, nil)
	req.Header.Set("Range", "bytes=0-9,2000000-2000009")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusPartialContent || !bytes.Contains(b, body[:10]) || !bytes.Contains(b, body[2000000:2000010]) {
		t.Fatalf("multi-range GET: status %d, %d bytes", res.StatusCode, len(b))
	}
	// aborted mid-body, many times
	for i := 0; i < 60; i++ {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: blobstore\r\nRange: bytes=0-1999999,2000000-3999999\r\n\r\n", name)
		io.CopyN(io.Discard, conn, int64(1000+i*7919))
		conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	}
	// the server still answers
	if res, err := http.Head(srv.URL + name); err != nil || res.StatusCode != 200 {
		t.Fatalf("after aborted multi-range downloads: %v %v", res, err)
	}
}

// A stream that is closed while it is read reports an error and does not
// touch freed state (run with -race).
func TestStreamCloseDuringRead(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/close-read-" + random.String(8)
	if err := r.Put(name, bytes.NewReader(blobBody(1<<20, 8)), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		f, err := r.Get(name, true)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			buf := make([]byte, 1000)
			for {
				if _, err := f.Read(buf); err != nil {
					return
				}
			}
		}()
		time.Sleep(time.Duration(i) * 100 * time.Microsecond)
		f.Close()
		<-done
		if _, err := f.Read(make([]byte, 1)); err != backend.ErrStreamClosed {
			t.Fatalf("read after close: %v", err)
		}
	}
}

// Many small ranges are served from few statements: a seek inside what was
// fetched does not fetch again.
func TestSeekInsideFetchedBytes(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/seeks-" + random.String(8)
	body := blobBody(1<<20, 9)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	f, err := r.Get(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	one := make([]byte, 1)
	if _, err := f.Read(one); err != nil {
		t.Fatal(err)
	}
	// the object goes away; bytes already fetched are still served
	if err := r.Delete(name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	for _, off := range []int64{5000, 17, 9000, 0} {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Read(one); err != nil {
			t.Fatalf("a seek to %d, inside the fetched bytes, read the database again: %v", off, err)
		}
		if one[0] != body[off] {
			t.Fatalf("offset %d: wrong byte", off)
		}
	}
	// outside them it has to fetch, and the object is gone
	if _, err := f.Seek(900000, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(one); err == nil {
		t.Fatal("a read outside the fetched bytes of an unlinked object succeeded")
	}
}

// A GET works right after every connection of the pool died (a Postgres
// restart or failover), and a download in flight goes on.
func TestGetAfterPoolConnectionsDied(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/deadconn-" + random.String(8)
	body := blobBody(600<<10, 10)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase("blobstoretest")
	if err != nil {
		t.Fatal(err)
	}
	killer, err := pgx.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer killer.Close()
	// fill the pool: hold as many transactions as it has connections,
	// then give them back, so all of them sit idle
	fill := func() {
		t.Helper()
		var txs []*postgres.DBTx
		for i := 0; i < postgres.MaxPoolConnections; i++ {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			txs = append(txs, tx)
		}
		for _, tx := range txs {
			tx.Rollback()
		}
	}
	kill := func() {
		t.Helper()
		// every backend of this database but the killer's own
		var n int
		if err := killer.QueryRow("SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n < postgres.MaxPoolConnections {
			t.Fatalf("killed %d connections, want the pool's %d: the test proves nothing", n, postgres.MaxPoolConnections)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		fill()
		kill()
		f, err := r.Get(name, true)
		if err != nil {
			t.Fatalf("round %d: GET after the pool's connections died: %v", i, err)
		}
		fill()
		kill()
		got, err := io.ReadAll(f)
		f.Close()
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("round %d: read after the pool's connections died: %d bytes, %v", i, len(got), err)
		}
	}
}

// The sweep never unlinks a large object that a live row names, even when
// a deleted row names it too.
func TestSweepKeepsObjectOfLiveRow(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/shared-oid-" + random.String(8)
	if err := r.Put(name, strings.NewReader("still here"), 0, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO files (name, backend, type, file_oid, size, deleted_at) SELECT name, backend, type, file_oid, size, now() - interval '1 day' FROM files WHERE name = $1 AND deleted_at IS NULL", name); err != nil {
		t.Fatal(err)
	}
	n, err := r.SweepDeletedObjects(0)
	if err != nil || n < 1 {
		t.Fatalf("sweep: n=%d err=%v", n, err)
	}
	if got := readBlob(t, r, name); got != "still here" {
		t.Fatalf("the live object was unlinked by the sweep: %q", got)
	}
}

// `cleanup` purges deleted rows of other backends. One that still names a
// Postgres large object (migrate without --delete) keeps it findable for
// the sweep.
func TestPurgeDeletedLeavesLargeObjectForSweep(t *testing.T) {
	db := pooledDB(t)
	ext := newFakeExternalBackend()
	r := data.NewFileRepo(db, []backend.Backend{backend.Postgres, ext}, "postgres")
	name := "/purge-" + random.String(8)
	if err := r.Put(name, strings.NewReader("moved"), 0, "text/plain"); err != nil {
		t.Fatal(err)
	}
	// as migrate without --delete leaves it: in the other backend, with
	// the large object still on the row; then deleted
	if err := db.Exec("UPDATE files SET backend = $2, external_id = gen_random_uuid(), deleted_at = now() WHERE name = $1", name, ext.Name()); err != nil {
		t.Fatal(err)
	}
	before := countLargeObjects(t, db)
	files, err := r.ListDeletedFilesForCleanup()
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, f := range files {
		if f.FileInfo.Name == name {
			id = f.FileInfo.ID
		}
	}
	if id == "" {
		t.Fatal("the deleted row is not listed for cleanup")
	}
	if err := r.PurgeDeleted(id); err != nil {
		t.Fatal(err)
	}
	// not listed again
	files, err = r.ListDeletedFilesForCleanup()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.FileInfo.Name == name {
			t.Fatal("the purged row is still listed for cleanup")
		}
	}
	// and the sweep unlinks its object
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	if after := countLargeObjects(t, db); after != before-1 {
		t.Fatalf("large objects: %d before the purge, %d after purge and sweep; the object leaked", before, after)
	}
}

// Overwriting one object in a loop does not pile up replaced objects
// beyond the cap, whatever the grace: a PUT wakes the trim.
func TestOverwritesDoNotPileUpBeyondTheCap(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	const quota = 2 << 20
	lim := putLimits{appQuota: quota, usage: r.AppUsage, deleted: make(chan struct{}, 1)}
	go trimDeletedObjectsLoop(r, lim.appQuota, lim.deleted)
	defer close(lim.deleted)
	srv := downloadServer(handler(r, lim))
	defer srv.Close()
	name := "/" + random.String(8) + "-cache.tgz"
	body := blobBody(1<<20, 11)
	before := countLargeObjects(t, db)
	for i := 0; i < 12; i++ {
		req, _ := http.NewRequest("PUT", srv.URL+name, bytes.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("overwrite %d: status %d", i, res.StatusCode)
		}
	}
	// the live one and at most quota bytes of replaced ones
	var kept int
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if kept = countLargeObjects(t, db) - before; kept <= 3 {
			break
		}
	}
	if kept > 3 {
		t.Fatalf("%d large objects are kept after 12 overwrites of a 1 MiB object with a 2 MiB cap", kept)
	}
	if got := readBlob(t, r, name); got != string(body) {
		t.Fatal("the live object is not the last one written")
	}
}

// Trims that run at the same time (one per instance) together unlink the
// excess, not each of them the whole excess.
func TestConcurrentTrimsKeepTheCap(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	const objects, size, keep = 200, 1000, 150
	for i := 0; i < objects; i++ {
		if err := db.Exec("INSERT INTO files (name, backend, type, file_oid, size, deleted_at) VALUES ($1, 'postgres', 'text/plain', lo_create(0), $2, now() - make_interval(secs => $3))",
			fmt.Sprintf("/trim-%s-%d", random.String(6), i), size, float64(objects-i)); err != nil {
			t.Fatal(err)
		}
	}
	errc := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func() {
			_, err := r.TrimDeletedObjects(keep * size)
			errc <- err
		}()
	}
	for i := 0; i < 5; i++ {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	var left int
	if err := db.QueryRow("SELECT count(*) FROM files WHERE deleted_at IS NOT NULL AND file_oid IS NOT NULL").Scan(&left); err != nil {
		t.Fatal(err)
	}
	// each trim may finish the few objects it had in hand
	if left > keep || left < keep-5*10 {
		t.Fatalf("%d deleted objects are left of %d with a cap of %d", left, objects, keep)
	}
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
}

// A download whose object goes away mid-body is reported: its status was
// 200 long before.
func TestReadErrorsRemembersTheFirstFailure(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	name := "/readerr-" + random.String(8)
	if err := r.Put(name, bytes.NewReader(blobBody(1<<20, 12)), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	f, err := r.Get(name, true)
	if err != nil {
		t.Fatal(err)
	}
	src := &readErrors{ReadSeeker: f}
	if _, err := src.Read(make([]byte, 10)); err != nil || src.failed() != nil {
		t.Fatalf("first read: %v %v", err, src.failed())
	}
	if err := r.Delete(name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, src); err == nil {
		t.Fatal("reading a swept object returned no error")
	}
	if src.failed() == nil {
		t.Fatal("the failure was not remembered")
	}
	// a close by the handler is not a failure of the object
	f.Close()
	src2 := &readErrors{ReadSeeker: f}
	src2.Read(make([]byte, 1))
	if src2.failed() != nil {
		t.Fatalf("a read of a closed stream counts as a failure: %v", src2.failed())
	}
}

// Migration 4 does not wait for a reader of the files table: an instance
// of the previous release holds a lock on it for as long as a download
// lasts.
func TestMigration4DoesNotWaitForReaders(t *testing.T) {
	db := createDB(t, "blobstore_migration4")
	defer db.Close()
	m := &testMigrator{t: t, db: db}
	m.migrateTo(3)
	if err := db.Exec("INSERT INTO files (name, backend, type, size) VALUES ('/x', 'postgres', 'text/plain', 0)"); err != nil {
		t.Fatal(err)
	}
	reader, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var n int
	if err := reader.QueryRow("SELECT count(*) FROM files").Scan(&n); err != nil {
		t.Fatal(err)
	}
	within(t, 10*time.Second, "migration 4 with a download open on the previous release", func() error {
		return (*dbMigrations)[3:4].Migrate(db)
	})
	// and the old trigger no longer unlinks
	if err := db.Exec("UPDATE files SET file_oid = lo_create(0) WHERE name = '/x'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE files SET deleted_at = now() WHERE name = '/x'"); err != nil {
		t.Fatal(err)
	}
	var kept bool
	if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_largeobject_metadata m JOIN files f ON f.file_oid = m.oid WHERE f.name = '/x')").Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Fatal("after migration 4 a delete still unlinks the large object at once")
	}
}

func TestDownloadIdleTimeoutSetting(t *testing.T) {
	for in, want := range map[string]time.Duration{"": defaultDownloadIdleTimeout, "90s": 90 * time.Second, "0": 0, "off": 0, "120": 2 * time.Minute} {
		t.Setenv("DOWNLOAD_IDLE_TIMEOUT", in)
		got, err := downloadIdleTimeoutFromEnv()
		if err != nil || got != want {
			t.Fatalf("DOWNLOAD_IDLE_TIMEOUT=%q: %s, %v; want %s", in, got, err, want)
		}
	}
	t.Setenv("DOWNLOAD_IDLE_TIMEOUT", "soon")
	if _, err := downloadIdleTimeoutFromEnv(); err == nil {
		t.Fatal("DOWNLOAD_IDLE_TIMEOUT=soon was accepted")
	}
	for in, want := range map[string]time.Duration{"": defaultDeletedObjectGrace, "10m": 10 * time.Minute, "0": 0} {
		t.Setenv("DELETED_OBJECT_GRACE", in)
		got, err := deletedObjectGraceFromEnv()
		if err != nil || got != want {
			t.Fatalf("DELETED_OBJECT_GRACE=%q: %s, %v; want %s", in, got, err, want)
		}
	}
}

// migrate --delete takes the large object away from a row that now points at
// another backend. A download that is reading it must still finish, and the
// sweep unlinks it afterwards.
func TestMigrateDeleteKeepsObjectForRunningDownload(t *testing.T) {
	db := pooledDB(t)
	r := pgRepo(db)
	if _, err := r.SweepDeletedObjects(0); err != nil {
		t.Fatal(err)
	}
	name := "/moved-" + random.String(8)
	body := blobBody(3<<20, 7)
	if err := r.Put(name, bytes.NewReader(body), 0, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	base := countLargeObjects(t, db)
	f, err := r.Get(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 1000)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}

	if err := deleteSource(db, data.BackendFile{FileInfo: f.FileInfo, Backend: backend.Postgres}); err != nil {
		t.Fatal(err)
	}
	var oid *uint32
	if err := db.QueryRow("SELECT file_oid::int8 FROM files WHERE file_id = $1", f.ID).Scan(&oid); err == nil && oid != nil {
		t.Fatalf("the row still names large object %d", *oid)
	}
	if got := countLargeObjects(t, db); got != base {
		t.Fatalf("large objects after the delete = %d, want %d (unlinked only by the sweep)", got, base)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("the download failed after the source was deleted: %s", err)
	}
	if !bytes.Equal(append(head, rest...), body) {
		t.Fatal("the download returned other bytes than were stored")
	}
	if n, err := r.SweepDeletedObjects(0); err != nil || n != 1 {
		t.Fatalf("sweep: n=%d err=%v, want 1", n, err)
	}
	if got := countLargeObjects(t, db); got != base-1 {
		t.Fatalf("large objects after the sweep = %d, want %d", got, base-1)
	}
}
