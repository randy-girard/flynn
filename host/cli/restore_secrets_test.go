package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/host/secretskey"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

func testSecretsKey(t *testing.T) *secretbox.MasterKey {
	t.Helper()
	key, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testKeyStore(t *testing.T, set *secretskey.Set) *secretskey.Store {
	t.Helper()
	dir := t.TempDir()
	store := secretskey.NewStore(filepath.Join(dir, "secrets-key"), filepath.Join(dir, "run"))
	store.InMemory = func(string) error { return nil }
	if set != nil {
		if err := store.Put(set); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func testKeyFile(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "saved-key")
	if err := os.WriteFile(file, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

// testBackupFile is a backup, encrypted when key is set. dataKeyOf is the master key of the
// values in the database, "" for clear ones.
func testBackupFile(t *testing.T, key *secretbox.MasterKey, dataKeyOf string) string {
	t.Helper()
	sql := "\\connect cdb\nCOPY public.secrets_data_keys (key_id, master_key_id, wrapped, created_at, retired_at) FROM stdin;\n"
	if dataKeyOf != "" {
		sql += "d\t" + dataKeyOf + "\tw\t2026-01-01\t\\N\n"
	}
	var gz, tarball, out bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, sql+"\\.\n")
	zw.Close()
	tw := tar.NewWriter(&tarball)
	for _, f := range [][2]string{
		{"flynn.json", `{"controller": {"release": {"env": {"PGDATABASE": "cdb"}}}}`}, {"postgres.sql.gz", gz.String()},
	} {
		tw.WriteHeader(&tar.Header{Name: "flynn-backup/" + f[0], Mode: 0600, Size: int64(len(f[1]))})
		io.WriteString(tw, f[1])
	}
	tw.Close()
	if key == nil {
		out = tarball
	} else {
		fk, err := secretbox.NewFileKey(secretbox.Keys{key}, key.ID())
		if err != nil {
			t.Fatal(err)
		}
		w, err := fk.NewWriter(&out)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(tarball.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(file, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestOpenBackup(t *testing.T) {
	a, b := testSecretsKey(t), testSecretsKey(t)
	setA := secretskey.NewSet(a)
	savedA := testKeyFile(t, string(setA.Encode()))
	savedB := testKeyFile(t, string(secretskey.NewSet(b).Encode()))
	encrypted := testBackupFile(t, a, a.ID())
	clear := testBackupFile(t, nil, "")
	sealedRows := testBackupFile(t, nil, a.ID()) // made by an older flynn-host

	for _, c := range []struct {
		name, file, keyFile string
		local               *secretskey.Set
		wantKey             string // "new" for one that nobody had
	}{
		{"encrypted, with the saved key", encrypted, savedA, nil, a.ID()},
		{"encrypted, with the key of the host", encrypted, "", setA, a.ID()},
		{"clear, no key", clear, "", nil, "new"},
		{"clear, with a saved key", clear, savedB, nil, b.ID()},
		{"clear, with the key of the host", clear, "", setA, a.ID()},
		{"clear file with encrypted values", sealedRows, savedA, nil, a.ID()},
	} {
		store := testKeyStore(t, c.local)
		var out bytes.Buffer
		archive, set, err := openBackup(c.file, c.keyFile, store, &out)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if _, err := archive.File("flynn.json"); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		archive.Close()
		if id := set.KeyIDs()[0]; c.wantKey != "new" && id != c.wantKey || c.wantKey == "new" && (set.Has(a.ID()) || set.Has(b.ID())) {
			t.Errorf("%s: the hosts get the key %s, want %s", c.name, id, c.wantKey)
		}
		if got, _ := store.Load(); (got == nil) != (c.local == nil) {
			t.Errorf("%s: it changed the key of the host", c.name)
		}
		if !strings.Contains(out.String(), "Checking the backup") {
			t.Errorf("%s: it says %q", c.name, &out)
		}
	}

	broken, brokenClear := testBackupFile(t, a, a.ID()), testBackupFile(t, nil, "")
	for file, cut := range map[string]int{broken: 1, brokenClear: 1600} { // a tar ends with 1024 zeros
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data[:len(data)-cut], 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, file, keyFile string
		want                string
	}{
		{"encrypted, no key", encrypted, "", "give the saved key file with --secrets-key-file"},
		{"encrypted, a wrong key", encrypted, savedB, "the key file has only " + b.ID()},
		{"clear file with encrypted values, no key", sealedRows, "", "the backup needs the secrets key " + a.ID()},
		{"clear file with encrypted values, a wrong key", sealedRows, savedB, "the backup needs the secrets key " + a.ID()},
		{"a file that is no key", encrypted, encrypted, "error reading the secrets key"},
		{"no key file", encrypted, encrypted + ".none", "error reading the secrets key"},
		{"a backup that was cut", broken, savedA, "error opening backup file"},
		{"a clear backup that was cut", brokenClear, "", "error reading backup file"},
		{"no backup", encrypted + ".none", savedA, "error opening backup file"},
	} {
		if _, _, err := openBackup(c.file, c.keyFile, testKeyStore(t, nil), io.Discard); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		} else if s := err.Error(); strings.Contains(s, string(setA.Encode())) {
			t.Errorf("%s: the error shows a key", c.name)
		}
	}
	// A key file of this host that is broken must not look like no key.
	store := secretskey.NewStore(testKeyFile(t, "x"), t.TempDir())
	if _, _, err := openBackup(clear, "", store, io.Discard); err == nil {
		t.Error("a broken key file of this host is ignored")
	}
}

func TestCheckBackup(t *testing.T) {
	key := testSecretsKey(t)
	set := secretskey.NewSet(key)
	for _, c := range []struct{ file, want string }{
		{testBackupFile(t, key, key.ID()), "flynn.json\npostgres.sql.gz\nThe backup is good. A restore needs the secrets key " + key.ID()},
		{testBackupFile(t, nil, ""), "flynn.json\npostgres.sql.gz\nThe backup is good. It needs no secrets key"},
	} {
		var out bytes.Buffer
		if err := checkBackup(c.file, testKeyFile(t, string(set.Encode())), testKeyStore(t, nil), &out); err != nil || !strings.Contains(out.String(), c.want) {
			t.Errorf("it says %q, %v, want %q", &out, err, c.want)
		}
	}
	if err := checkBackup(testBackupFile(t, key, key.ID()), "", testKeyStore(t, nil), io.Discard); err == nil || !strings.Contains(err.Error(), key.ID()) {
		t.Errorf("without the key: %v", err)
	}
	// Both forms of the command.
	for _, argv := range []string{"backup", "backup --file=x", "backup --check --file=x", "backup --check --file=x --secrets-key-file=y"} {
		args, err := docopt.Parse(commands["backup"].usage, strings.Fields(argv), false, "", false, false)
		if err != nil || args.Bool["--check"] != strings.Contains(argv, "--check") || strings.Contains(argv, "--file") && args.String["--file"] != "x" {
			t.Errorf("%s: %v, %v", argv, args, err)
		}
	}
}

func TestPrintSaveSecretsKey(t *testing.T) {
	key := testSecretsKey(t)
	var out bytes.Buffer
	if err := printSaveSecretsKey(&out, testKeyStore(t, nil)); err != nil || out.Len() != 0 {
		t.Errorf("without a key: %q, %v", &out, err)
	}
	set := secretskey.NewSet(key)
	if err := printSaveSecretsKey(&out, testKeyStore(t, set)); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, key.ID()) || !strings.Contains(s, "secrets:export-key") {
		t.Errorf("it says %q", s)
	}
	if strings.Contains(out.String(), string(set.Encode())) {
		t.Error("it shows the key")
	}
}

// The restore must not change anything before the backup and its key are checked.
func TestRestoreChecksTheBackupFirst(t *testing.T) {
	src, err := os.ReadFile("bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	body = body[strings.Index(body, "func runBootstrapBackup("):]
	check := strings.Index(body, "openBackup(")
	for _, change := range []string{"plugin.WriteInstalled(", "RunWithState(", `"secrets-key"`} {
		if at := strings.Index(body, change); check < 0 || at < check {
			t.Errorf("%s at %d is before the check at %d", change, at, check)
		}
	}
	key, controller := strings.Index(body, `"secrets-key"`), strings.Index(body, `step("controller", "run-app"`)
	enable, scheduler := strings.Index(body, `"secrets-enable"`), strings.Index(body, `map[string]int{"scheduler": 1}`)
	if !(key < controller && controller < enable && enable < scheduler) {
		t.Errorf("the order of the steps: key %d, controller %d, enable %d, scheduler %d", key, controller, enable, scheduler)
	}
}
