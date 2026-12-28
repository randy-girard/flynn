package secretskey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

func newKey(t *testing.T) *secretbox.MasterKey {
	t.Helper()
	k, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s := NewStore(filepath.Join(dir, "etc", "secrets-key"), filepath.Join(dir, "run"))
	s.InMemory = func(string) error { return nil }
	return s
}

func load(t *testing.T, s *Store) *Set {
	t.Helper()
	set, err := s.Load()
	must(t, err)
	return set
}

// jobKeys are the keys that a running job reads.
func jobKeys(t *testing.T, s *Store) []string {
	t.Helper()
	ids, err := secretbox.FileKeys{Path: filepath.Join(s.JobDir(), filepath.Base(JobFile))}.MasterKeyIDs()
	must(t, err)
	return ids
}

func TestSetFile(t *testing.T) {
	a, b := newKey(t), newKey(t)
	set := NewSet(a)
	if set.Cluster == "" || set.Cluster == NewSet(a).Cluster || set.Generation != 1 {
		t.Errorf("a new set is %v", set)
	}
	set = set.Next(b, a)
	got, err := Parse(set.Encode())
	if err != nil || !got.equal(set) || got.Generation != 2 || !reflect.DeepEqual(got.KeyIDs(), []string{b.ID(), a.ID()}) {
		t.Fatalf("read %v, %v, want %v", got, err, set)
	}
	if got.Keys[1].Encode() != a.Encode() {
		t.Error("the key itself is another one")
	}
	// Somebody may have copied only the line with the key.
	if got, err := Parse([]byte("\n" + a.Encode() + "\n")); err != nil || got.Cluster != "" || !got.Has(a.ID()) || got.Has(b.ID()) {
		t.Errorf("only the key: %v, %v", got, err)
	}
	for name, file := range map[string]string{
		"empty":             "",
		"no key":            setPrefix + "abc:1\n",
		"no generation":     setPrefix + "abc\n" + a.Encode(),
		"generation 0":      setPrefix + "abc:0\n" + a.Encode(),
		"no cluster":        setPrefix + ":1\n" + a.Encode(),
		"two sets":          setPrefix + "abc:1\n" + setPrefix + "abd:1\n" + a.Encode(),
		"another version":   strings.Replace(setPrefix, ":1:", ":2:", 1) + "abc:1\n" + a.Encode(),
		"a key with a typo": a.Encode()[:60] + "x" + a.Encode()[60:],
	} {
		_, err := Parse([]byte(file))
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if enc := a.Encode(); strings.Contains(err.Error(), enc[len(enc)-20:]) {
			t.Errorf("%s: the error has the key", name)
		}
	}
	// The line of the error is the line of the file.
	if _, err := Parse([]byte(setPrefix + "abc:1\n" + a.Encode() + "\nx\n")); err == nil || !strings.HasPrefix(err.Error(), "line 3:") {
		t.Errorf("a wrong line 3: %v", err)
	}
	enc := a.Encode()
	secret := enc[strings.LastIndex(enc, ":")+1:]
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if out := fmt.Sprintf(verb+verb, set, *set); strings.Contains(out, secret) || !strings.Contains(out, a.ID()) {
			t.Errorf("%s prints %q", verb, strings.ReplaceAll(out, secret, "THE KEY"))
		}
	}
}

func TestStore(t *testing.T) {
	s := newStore(t)
	if set := load(t, s); set != nil {
		t.Fatalf("an empty host has %v", set)
	}
	if s.JobDir() != "" {
		t.Error("a job gets a directory that is not there")
	}
	// The jobs get the directory before there is a key, and see the key when it comes.
	must(t, s.Publish())
	if s.JobDir() != s.memoryDir || jobKeys(t, s) != nil && len(jobKeys(t, s)) > 0 {
		t.Fatalf("without a key: %q", s.JobDir())
	}
	a, b := newKey(t), newKey(t)
	first := NewSet(a)
	must(t, s.Put(first))
	must(t, s.Put(first)) // again
	if got := jobKeys(t, s); !reflect.DeepEqual(got, []string{a.ID()}) {
		t.Errorf("a job has the keys %v", got)
	}
	for _, path := range []string{s.path, filepath.Join(s.memoryDir, "keys")} {
		if fi, err := os.Stat(path); err != nil || fi.Mode() != 0600 {
			t.Errorf("%s: %v, %v", path, fi, err)
		}
	}
	if fi, err := os.Stat(s.memoryDir); err != nil || fi.Mode().Perm() != 0700 {
		t.Errorf("%v, %v", fi, err)
	}

	second := first.Next(b, a)
	must(t, s.Put(second))
	if got := jobKeys(t, s); !load(t, s).equal(second) || !reflect.DeepEqual(got, []string{b.ID(), a.ID()}) {
		t.Errorf("after the second set: %v, jobs %v", load(t, s), got)
	}
	var conflict *ConflictError
	other := second.Next(newKey(t))
	for name, set := range map[string]*Set{
		"an older set":                      first,
		"another set of the generation":     {Cluster: second.Cluster, Generation: 2, Keys: second.Keys[:1]},
		"a newer set of another cluster":    {Cluster: "other", Generation: 9, Keys: other.Keys},
		"the same set, for another cluster": {Cluster: "other", Generation: 2, Keys: second.Keys},
	} {
		if err := s.Put(set); !errors.As(err, &conflict) {
			t.Errorf("%s: %v, want a ConflictError", name, err)
		}
	}
	for name, set := range map[string]*Set{
		"no cluster":    {Generation: 9, Keys: second.Keys},
		"no generation": {Cluster: second.Cluster, Keys: second.Keys},
		"no key":        {Cluster: second.Cluster, Generation: 9},
	} {
		if err := s.Put(set); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if !load(t, s).equal(second) || len(jobKeys(t, s)) != 2 {
		t.Errorf("a refused set changed the keys to %v", load(t, s))
	}
	// A host that was down gets a set that has none of its keys.
	must(t, s.Put(other.Next(other.Keys...)))
	if files, err := filepath.Glob(filepath.Join(filepath.Dir(s.path), ".*")); err != nil || len(files) > 0 {
		t.Errorf("left over: %v, %v", files, err)
	}
}

func TestStoreAfterAReboot(t *testing.T) {
	s := newStore(t)
	key := newKey(t)
	must(t, s.Put(NewSet(key)))
	must(t, os.RemoveAll(s.memoryDir))
	must(t, os.Chmod(s.path, 0644)) // somebody copied it here
	must(t, s.Publish())
	if got := jobKeys(t, s); !reflect.DeepEqual(got, []string{key.ID()}) {
		t.Errorf("after a reboot a job has the keys %v", got)
	}
	if fi, err := os.Stat(s.path); err != nil || fi.Mode() != 0600 {
		t.Errorf("the key file has the mode %v, %v", fi.Mode(), err)
	}
}

// What cannot be read may be the only copy.
func TestAKeyFileThatCannotBeReadStays(t *testing.T) {
	s := newStore(t)
	key := newKey(t)
	must(t, s.Put(NewSet(key)))
	for _, broken := range []string{"nonsense\n", key.Encode()} {
		must(t, os.WriteFile(s.path, []byte(broken), 0600))
		if err := s.Put(NewSet(newKey(t))); err == nil || !strings.Contains(err.Error(), s.path) {
			t.Errorf("Put: %v", err)
		}
		if err := s.Publish(); err == nil {
			t.Error("Publish: no error")
		}
		if got, _ := os.ReadFile(s.path); string(got) != broken {
			t.Error("the file was replaced")
		}
		if got := jobKeys(t, s); !reflect.DeepEqual(got, []string{key.ID()}) {
			t.Errorf("a running job lost its keys: %v", got)
		}
	}
	// Without the file the running jobs keep the key too.
	must(t, os.Remove(s.path))
	must(t, s.Publish())
	if got := jobKeys(t, s); !reflect.DeepEqual(got, []string{key.ID()}) {
		t.Errorf("a running job lost its keys: %v", got)
	}
}

// The keys are never given to a job from a disk.
func TestNoMemoryNoKeyForAJob(t *testing.T) {
	s := newStore(t)
	s.InMemory = func(string) error { return errors.New("no tmpfs") }
	for _, err := range []error{s.Put(NewSet(newKey(t))), s.Publish()} {
		if err == nil || !strings.Contains(err.Error(), "no tmpfs") {
			t.Errorf("got %v", err)
		}
	}
	if files, _ := os.ReadDir(s.memoryDir); len(files) > 0 {
		t.Errorf("the job has %v", files)
	}
}

func TestAFailedWriteLeavesNothing(t *testing.T) {
	s := newStore(t)
	must(t, os.MkdirAll(filepath.Join(s.memoryDir, "keys"), 0700))
	if err := s.Put(NewSet(newKey(t))); err == nil {
		t.Error("no error")
	}
	if files, _ := os.ReadDir(s.memoryDir); len(files) != 1 {
		t.Errorf("left over: %v", files)
	}
}

func TestTheControllerReadsTheJobFile(t *testing.T) {
	if data.SecretsKeyFile != JobFile {
		t.Errorf("the controller reads %s, and the host writes %s", data.SecretsKeyFile, JobFile)
	}
}
