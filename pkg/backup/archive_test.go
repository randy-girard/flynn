package backup

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

const controllerDBName = "0712cbc2fcb516506609d14ceabe6ec9"

// dump is a pg_dumpall of Postgres 16. keys are the rows of secrets_data_keys in the database
// of the controller.
func dump(connect string, keys ...string) string {
	table := "COPY public.secrets_data_keys (key_id, master_key_id, wrapped, created_at, retired_at) FROM stdin;\n"
	return strings.Join([]string{
		`-- Database "postgres" dump`,
		`\connect postgres`,
		table + "x\tthe-key-of-somebody-else\tw\t2026-01-01\t\\N",
		`\.`,
		`-- Database "` + controllerDBName + `" dump`,
		connect,
		"COPY public.blobs (data) FROM stdin;",
		strings.Repeat("COPY public.secrets_data_keys (", 10000),
		`\.`,
		table + strings.Join(append(keys, `\.`), "\n"),
		"COPY public.zzz (key_id, master_key_id, wrapped, created_at, retired_at) FROM stdin;",
		"x\tnot-this-one\tw\t2026-01-01\t\\N",
		`\.`,
		`\connect other`,
		table + "x\tnor-this-one\tw\t2026-01-01\t\\N",
		`\.`,
		"",
	}, "\n")
}

type testArchive struct {
	key  *ct.SecretsBackupKey
	sql  string
	json string
	cut  int // bytes that are missing in the dump
	pad  int // more bytes in the file of a plugin
}

func (a testArchive) write(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	zip := func(s string) string {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		io.WriteString(zw, s)
		zw.Close()
		return gz.String()
	}
	gz := zip(a.sql)
	var w io.WriteCloser
	if a.key != nil {
		var err error
		if w, err = a.key.File.NewWriter(&out); err != nil {
			t.Fatal(err)
		}
	} else {
		w = nopCloser{&out}
	}
	tw := NewTarWriter("flynn-backup", w, nil)
	js := a.json
	if js == "" {
		js = `{"controller": {"release": {"env": {"PGDATABASE": "` + controllerDBName + `"}}}}`
	}
	for _, f := range []struct{ name, data string }{
		{"flynn.json", js}, {"plugins.json", "[]"}, {"postgres.sql.gz", gz[:len(gz)-a.cut]}, {"mongodb.dump.gz", zip("mongo")}, {"mariadb.dump", "maria" + strings.Repeat("y", a.pad)},
	} {
		if err := tw.WriteHeader(f.name, len(f.data)); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, f.data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(name, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func openArchive(t *testing.T, name string, keys secretbox.Wrapper) *Archive {
	t.Helper()
	a, err := OpenArchive(name, keys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func dataKeyRow(masterID, retired string) string {
	return "dk\t" + masterID + "\twrapped\t2026-01-01 00:00:00+00\t" + retired
}

func TestArchiveFiles(t *testing.T) {
	master, key := testBackupKey(t, true)
	sql := dump(`\connect `+controllerDBName, dataKeyRow(master.ID(), `\N`))
	for name, a := range map[string]*Archive{
		"clear":     openArchive(t, testArchive{sql: sql}.write(t), nil),
		"encrypted": openArchive(t, testArchive{key: key, sql: sql}.write(t), secretbox.Keys{master}),
	} {
		if _, err := a.File("plugins.json"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := a.Check(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if a.MasterKeyID != master.ID() {
			t.Errorf("%s: it needs the key %q, want %s", name, a.MasterKeyID, master.ID())
		}
		if got := strings.Join(a.Files, " "); got != "flynn.json plugins.json postgres.sql.gz mongodb.dump.gz mariadb.dump" {
			t.Errorf("%s: it has the files %s", name, got)
		}
		// In the order of a restore, and one that is before the last one.
		for _, f := range []struct{ name, want string }{
			{"flynn.json", `{"controller"`}, {"plugins.json", "[]"}, {"postgres.sql.gz", sql}, {"mongodb.dump.gz", "mongo"}, {"mariadb.dump", "maria"}, {"plugins.json", "[]"},
		} {
			r, err := a.File(f.name)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got, err := io.ReadAll(r); err != nil || !strings.HasPrefix(string(got), f.want) {
				t.Errorf("%s: %s has %d bytes, %v", name, f.name, len(got), err)
			}
		}
		if _, err := a.File("mysql.dump"); err == nil || !strings.Contains(err.Error(), "error finding mysql.dump") {
			t.Errorf("%s: a file that is not there: %v", name, err)
		}
		if _, err := a.File("plugins.json"); err != nil {
			t.Errorf("%s: after that: %v", name, err)
		}
	}
}

func TestOpenArchiveNeedsTheKey(t *testing.T) {
	master, key := testBackupKey(t, true)
	other, _ := testBackupKey(t, true)
	name := testArchive{key: key}.write(t)
	var missing *secretbox.MissingKeyError
	for _, keys := range []secretbox.Keys{nil, {other}} {
		if _, err := OpenArchive(name, keys); !errors.As(err, &missing) || missing.ID != master.ID() {
			t.Errorf("%d keys: %v", len(keys), err)
		}
	}
	if _, err := OpenArchive(name+"x", nil); !os.IsNotExist(errors.Unwrap(err)) {
		t.Errorf("no file: %v", err)
	}
}

func TestCheckFindsTheKeyOfTheDatabase(t *testing.T) {
	_, key := testBackupKey(t, true)
	row := dataKeyRow
	for _, c := range []struct {
		name, connect string
		rows          []string
		want          string
	}{
		{"off", `\connect ` + controllerDBName, nil, ""},
		{"only retired keys", `\connect ` + controllerDBName, []string{row("old", "2026-01-02")}, ""},
		{"on", `\connect ` + controllerDBName, []string{row("old", "2026-01-02"), row("k1", `\N`)}, "k1"},
		{"while it is rotated", `\connect ` + controllerDBName, []string{row("k1", `\N`), row("k1", `\N`)}, "k1"},
		{"a quoted name", `\connect "` + controllerDBName + `"`, []string{row("k1", `\N`)}, "k1"},
		{"a connection string", `\connect -reuse-previous=on "dbname='` + controllerDBName + `'"`, []string{row("k1", `\N`)}, "k1"},
		{"another database", `\connect x` + controllerDBName, []string{row("k1", `\N`)}, ""},
	} {
		a := openArchive(t, testArchive{sql: dump(c.connect, c.rows...)}.write(t), nil)
		if err := a.Check(); err != nil || a.MasterKeyID != c.want {
			t.Errorf("%s: the key %q, %v, want %q", c.name, a.MasterKeyID, err, c.want)
		}
	}
	// The restore says that the controller is missing.
	if err := openArchive(t, testArchive{sql: "x", json: `{"controller": null}`}.write(t), nil).Check(); err != nil {
		t.Errorf("without a controller: %v", err)
	}
	for name, c := range map[string]struct {
		archive testArchive
		want    string
	}{
		"two master keys":      {testArchive{sql: dump(`\connect `+controllerDBName, row("k1", `\N`), row("k2", `\N`))}, "k1 and k2"},
		"not that of the file": {testArchive{key: key, sql: dump(`\connect `+controllerDBName, row("k2", `\N`))}, key.MasterKeyID + " and k2"},
		"an unknown row":       {testArchive{sql: dump(`\connect `+controllerDBName, "x\ty")}, "unknown form"},
		"a dump that is cut":   {testArchive{sql: dump(`\connect ` + controllerDBName), cut: 8}, "postgres.sql.gz"},
		"no dump":              {testArchive{sql: "x", cut: 20}, "error opening postgres.sql.gz"},
		"a broken flynn.json":  {testArchive{sql: "x", json: "{"}, "decoding"},
	} {
		keys := secretbox.Wrapper(nil)
		if c.archive.key != nil {
			keys = anyKey{c.archive.key}
		}
		if err := openArchive(t, c.archive.write(t), keys).Check(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// anyKey opens the file of one backup.
type anyKey struct{ key *ct.SecretsBackupKey }

func (k anyKey) MasterKeyIDs() ([]string, error) { return nil, nil }
func (k anyKey) Wrap(secretbox.Use, string, string, []byte) (string, error) {
	return "", nil
}
func (k anyKey) Unwrap(secretbox.Use, string, string, string) ([]byte, error) {
	return k.key.File.Key, nil
}

// Each byte is read, also of a file that the restore does not know.
func TestCheckReadsTheWholeFile(t *testing.T) {
	master, key := testBackupKey(t, true)
	name := testArchive{key: key, sql: strings.Repeat("x", 100)}.write(t)
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// Longer than one chunk: only the last one is checked when it is opened.
	big := testArchive{key: key, sql: "x", pad: 300 << 10}.write(t)
	long, err := os.ReadFile(big)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{data[:len(data)-1], append(bytes.Clone(data), 0)} {
		if err := os.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenArchive(name, secretbox.Keys{master}); err == nil {
			t.Error("a file with another length opens")
		}
	}
	long[len(long)/2] ^= 1
	if err := os.WriteFile(big, long, 0600); err != nil {
		t.Fatal(err)
	}
	if err := openArchive(t, big, secretbox.Keys{master}).Check(); err == nil {
		t.Error("a change in the middle is not found")
	}
}
