package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go"
	"github.com/randy-girard/flynn/blobstore/backend"
	"github.com/randy-girard/flynn/blobstore/data"
	"github.com/randy-girard/flynn/pkg/random"
)

// testMinIO is a MinIO server with a bucket of its own.
type testMinIO struct {
	t       *testing.T
	repo    *data.FileRepo
	client  *minio.Client
	bucket  string
	refuses atomic.Bool // deletes of objects are forbidden
}

// startMinIO runs the binary of BLOBSTORE_TEST_MINIO (see blobstore/test-minio.sh). The
// server asks this test whether a request is allowed, so a test can take a right away
// while the server runs.
func startMinIO(t *testing.T) *testMinIO {
	t.Helper()
	bin := os.Getenv("BLOBSTORE_TEST_MINIO")
	if bin == "" {
		t.Skip("no MinIO, run blobstore/test-minio.sh")
	}
	m := &testMinIO{t: t, bucket: "edge52-" + random.String(8)}
	policy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var ask struct {
			Input struct {
				Action string `json:"action"`
			} `json:"input"`
		}
		err := json.NewDecoder(req.Body).Decode(&ask)
		allowed := err == nil && !(m.refuses.Load() && ask.Input.Action == "s3:DeleteObject")
		json.NewEncoder(w).Encode(map[string]bool{"result": allowed})
	}))
	t.Cleanup(policy.Close)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	key, secret := "flynn-test", random.String(20)
	var out bytes.Buffer
	cmd := exec.Command(bin, "server", "--quiet", "--address", addr, t.TempDir())
	cmd.Env = append(os.Environ(), "MINIO_ROOT_USER="+key, "MINIO_ROOT_PASSWORD="+secret, "MINIO_POLICY_PLUGIN_URL="+policy.URL, "MINIO_BROWSER=off")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("MinIO: %s", out.String())
		}
	})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if res, err := http.Get("http://" + addr + "/minio/health/live"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("MinIO did not start")
		}
	}

	b, err := backend.NewMinio("minio", map[string]string{
		"endpoint": addr, "insecure": "true", "bucket": m.bucket, "access_key_id": key, "secret_access_key": secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.client, err = minio.New(addr, key, secret, false); err != nil {
		t.Fatal(err)
	}
	db := initDB(t)
	t.Cleanup(db.Close)
	m.repo = data.NewFileRepo(db, []backend.Backend{b}, "minio")
	stubCleanupOpen(t, m.repo, nil)
	return m
}

func (m *testMinIO) put(name, body string) {
	m.t.Helper()
	if err := m.repo.Put(name, strings.NewReader(body), 0, "text/plain"); err != nil {
		m.t.Fatal(err)
	}
}

// has checks how many objects are in the bucket and how many rows wait for cleanup.
func (m *testMinIO) has(when string, objects, rows int) []string {
	m.t.Helper()
	done := make(chan struct{})
	defer close(done)
	var keys []string
	for o := range m.client.ListObjectsV2(m.bucket, "", true, done) {
		if o.Err != nil {
			m.t.Fatal(o.Err)
		}
		keys = append(keys, o.Key)
	}
	files, err := m.repo.ListDeletedFilesForCleanup()
	if err != nil {
		m.t.Fatal(err)
	}
	if len(keys) != objects || len(files) != rows {
		m.t.Fatalf("%s: %d objects in the bucket and %d rows for cleanup, want %d and %d", when, len(keys), len(files), objects, rows)
	}
	return keys
}

func TestMinIOFilesystem(t *testing.T) {
	r := startMinIO(t).repo
	testList(r, t)
	testDelete(r, t)
	testOffset(r, t, false)
	testFilesystem(r, false, t)
	testExternalBackendReplace(r, t)
}

// EDGE-52: what an overwrite, a DELETE and `flynn-blobstore cleanup` leave in a real bucket.
// The row of an object that is gone stays until the next cleanup, which deletes it again.
func TestMinIODeletesReplacedAndDeletedObjects(t *testing.T) {
	m := startMinIO(t)
	m.put("/a", "one")
	first := m.has("after the first PUT", 1, 0)[0]
	m.put("/a", "two")
	if second := m.has("after the overwrite", 1, 1)[0]; second == first {
		t.Fatal("the overwrite kept the old object")
	}
	if err := m.repo.Delete("/a"); err != nil {
		t.Fatal(err)
	}
	m.has("after the DELETE", 0, 2)

	// an object that somebody else removed counts as deleted
	m.put("/b", "x")
	if err := m.client.RemoveObject(m.bucket, m.has("after a PUT", 1, 2)[0]); err != nil {
		t.Fatal(err)
	}
	if err := m.repo.Delete("/b"); err != nil {
		t.Fatalf("DELETE of an object that is not in the bucket: %s", err)
	}
	for i := 0; i < 2; i++ {
		if err := runCleanup(cleanupArgs()); err != nil {
			t.Fatalf("cleanup %d of objects that are gone: %s", i+1, err)
		}
		m.has("after the cleanup", 0, 0)
	}

	// the bucket refuses deletes: an overwrite works, a DELETE says so, and the rows stay
	m.put("/c", "one")
	m.refuses.Store(true)
	m.put("/c", "two")
	m.has("after an overwrite whose delete was refused", 2, 1)
	if err := m.repo.Delete("/c"); err == nil {
		t.Fatal("DELETE reported success although the bucket refused it")
	}
	if err := runCleanup(cleanupArgs()); err == nil || !strings.Contains(err.Error(), "2 of 2") {
		t.Fatalf("cleanup of a bucket that refuses deletes: %v", err)
	}
	m.has("after a refused cleanup", 2, 2)

	m.refuses.Store(false)
	if err := runCleanup(cleanupArgs()); err != nil {
		t.Fatal(err)
	}
	m.has("after the cleanup", 0, 0)
}
