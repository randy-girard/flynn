package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// keyClient is a cluster with encrypted secrets. keys are the answers for the backup key, the
// last one again and again.
type keyClient struct {
	fakeClient
	keys *[]*ct.SecretsBackupKey
	err  error
	run  func()
}

func (c keyClient) SecretsBackupKey() (*ct.SecretsBackupKey, error) {
	if c.err != nil {
		return nil, c.err
	}
	k := (*c.keys)[0]
	if len(*c.keys) > 1 {
		*c.keys = (*c.keys)[1:]
	}
	return k, nil
}

func (c keyClient) RunJobAttached(app string, job *ct.NewJob) (httpclient.ReadWriteCloser, error) {
	if c.run != nil {
		c.run()
	}
	return c.fakeClient.RunJobAttached(app, job)
}

func testBackupKey(t *testing.T, saved bool) (*secretbox.MasterKey, *ct.SecretsBackupKey) {
	t.Helper()
	m, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	f, err := secretbox.NewFileKey(secretbox.Keys{m}, m.ID())
	if err != nil {
		t.Fatal(err)
	}
	return m, &ct.SecretsBackupKey{MasterKeyID: m.ID(), KeySaved: saved, File: f}
}

func tarNames(t *testing.T, r io.Reader) (names []string) {
	t.Helper()
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, path.Base(h.Name))
	}
}

const wantNames = "flynn.json plugins.json postgres.sql.gz"

func TestBackupIsEncrypted(t *testing.T) {
	master, key := testBackupKey(t, false)
	c := keyClient{fakeClient: newFakeClient(), keys: &[]*ct.SecretsBackupKey{key}}
	c.releases["postgres-id"].Env["PGPASSWORD"] = "the-password"
	file := filepath.Join(t.TempDir(), "backup.tar")
	var stderr bytes.Buffer
	if err := WriteFile(c, file, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("flynn.json")) || bytes.Contains(data, []byte("the-password")) {
		t.Error("the backup has clear text")
	}
	r, err := secretbox.OpenFile(bytes.NewReader(data), int64(len(data)), secretbox.Keys{master})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tarNames(t, r), " "); got != wantNames {
		t.Errorf("the backup has %s", got)
	}
	for _, want := range []string{"encrypted with the secrets key " + master.ID(), "secrets:key-saved"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the output does not have %q: %s", want, &stderr)
		}
	}
	key.KeySaved = true
	stderr.Reset()
	if err := WriteFile(c, file, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "secrets:key-saved") {
		t.Errorf("it warns about a key that is saved: %s", &stderr)
	}
}

// A cluster without encrypted secrets, and a controller from before them.
func TestBackupInClearText(t *testing.T) {
	for name, c := range map[string]keyClient{
		"off": {fakeClient: newFakeClient(), keys: &[]*ct.SecretsBackupKey{{}}},
		"old": {fakeClient: newFakeClient(), err: ct.ErrNotFound},
	} {
		var stderr, out bytes.Buffer
		if err := Run(c, &out, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.Join(tarNames(t, &out), " "); got != wantNames {
			t.Errorf("%s: the backup has %s", name, got)
		}
		if err := WriteFile(c, filepath.Join(t.TempDir(), "b"), &stderr, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(stderr.String(), "NOT encrypted") {
			t.Errorf("%s: no warning: %s", name, &stderr)
		}
	}
	// Any other error is no reason for a backup in clear text.
	c := keyClient{fakeClient: newFakeClient(), err: errors.New("no answer")}
	var out bytes.Buffer
	if err := Run(c, &out, nil); err == nil || !strings.Contains(err.Error(), "no answer") || out.Len() > 0 {
		t.Errorf("got %v and %d bytes", err, out.Len())
	}
}

// A backup that failed must not look complete.
func TestAnEncryptedBackupThatFailed(t *testing.T) {
	master, key := testBackupKey(t, true)
	c := keyClient{fakeClient: newFakeClient(), keys: &[]*ct.SecretsBackupKey{key}}
	delete(c.apps, "postgres")
	var out bytes.Buffer
	if err := Run(c, &out, nil); err == nil {
		t.Fatal("no error")
	}
	if _, err := secretbox.OpenFile(bytes.NewReader(out.Bytes()), int64(out.Len()), secretbox.Keys{master}); err == nil {
		t.Error("the file opens")
	}
	full := errors.New("disk full")
	c = keyClient{fakeClient: newFakeClient(), keys: &[]*ct.SecretsBackupKey{key}}
	if err := Run(c, &failAfter{n: len(key.File.Header), err: full}, nil); !errors.Is(err, full) {
		t.Errorf("got %v", err)
	}
	if err := Run(c, &failAfter{err: full}, nil); !errors.Is(err, full) {
		t.Errorf("got %v", err)
	}
}

// The dump would need another key than the file.
func TestTheKeyChangesDuringTheBackup(t *testing.T) {
	_, a := testBackupKey(t, true)
	_, b := testBackupKey(t, true)
	for name, keys := range map[string][]*ct.SecretsBackupKey{
		"rotated": {a, b}, "enabled": {{}, a}, "disabled": {a, {}},
	} {
		c := keyClient{fakeClient: newFakeClient(), keys: &keys}
		if err := Run(c, io.Discard, nil); err == nil || !strings.Contains(err.Error(), "take the backup again") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The dump waits in a temporary file for its size. Nothing else can open the file, and a
// stop leaves none.
func TestTheDumpHasNoNameOnTheDisk(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	_, key := testBackupKey(t, true)
	runs := 0
	c := keyClient{fakeClient: newFakeClient(), keys: &[]*ct.SecretsBackupKey{key}, run: func() {
		runs++
		if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
			t.Errorf("while the dump runs: %v, %v", files, err)
		}
	}}
	if err := Run(c, io.Discard, nil); err != nil || runs != 1 {
		t.Fatalf("%d dumps, %v", runs, err)
	}
}
