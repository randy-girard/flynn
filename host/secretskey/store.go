package secretskey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	// DefaultPath is the key file of a host.
	DefaultPath = "/etc/flynn/secrets-key"
	// MemoryDir is where a host has the keys for its jobs, in memory.
	MemoryDir = "/run/flynn-secrets"
	// JobFile is where a job of the controller finds them.
	JobFile = "/run/flynn-secrets/keys"
)

// Store is the keys of one host.
type Store struct {
	path, memoryDir string
	mtx             sync.Mutex
	// InMemory makes a directory a file system in memory. Only root can.
	InMemory func(dir string) error
}

func NewStore(path, memoryDir string) *Store {
	return &Store{path: path, memoryDir: memoryDir, InMemory: inMemory}
}

// Load is the set of this host, nil when it has none.
func (s *Store) Load() (*Set, error) {
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	set, err := Parse(data)
	if err == nil && set.Cluster == "" {
		err = errors.New("the line with " + setPrefix + " is missing")
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return set, nil
}

// ConflictError is a set that does not fit to the one of this host, which stays.
type ConflictError struct{ msg string }

func (e *ConflictError) Error() string { return e.msg }

// keptName is where the keys with these ids stay when another set takes their place.
func keptName(path string, ids []string) string { return path + ".old-" + strings.Join(ids, "-") }

// Put stores set and gives it to the running jobs. It never replaces a set that is as new or
// newer. It replaces the set of another cluster only when replace names its keys, and keeps a
// copy: it can be the only one. The same set again is no error.
func (s *Store) Put(set *Set, replace ...string) error {
	if set.Cluster == "" || set.Generation < 1 || len(set.Keys) == 0 {
		return errors.New("the set of secrets keys is not complete")
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	// A file that cannot be read may have the only copy of a key: it stays too.
	cur, err := s.Load()
	if err != nil {
		return err
	}
	switch {
	case cur == nil:
	case cur.Cluster != set.Cluster && slices.Equal(cur.KeyIDs(), replace):
		if err := writeFile(keptName(s.path, replace), cur.Encode()); err != nil {
			return err
		}
	case cur.Cluster != set.Cluster:
		return &ConflictError{fmt.Sprintf("this host has the secrets key %s of another cluster: when that cluster is gone and its key is saved, delete %s here and try again", cur.KeyIDs()[0], s.path)}
	case cur.equal(set):
		return s.publish(cur)
	case cur.Generation >= set.Generation:
		return &ConflictError{fmt.Sprintf("this host has other secrets keys, which are as new or newer (generation %d, and not %d)", cur.Generation, set.Generation)}
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		return err
	}
	if err := writeFile(s.path, set.Encode()); err != nil {
		return err
	}
	return s.publish(set)
}

// Publish gives the keys of this host to its jobs. The place for them is there without a key
// too: a job that runs already gets the key later.
func (s *Store) Publish() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if err := s.makeMemoryDir(); err != nil {
		return err
	}
	set, err := s.Load()
	if set == nil {
		// What the jobs have stays: the running controllers need it.
		return err
	}
	if err := os.Chmod(s.path, 0600); err != nil {
		return err
	}
	return s.publish(set)
}

func (s *Store) publish(set *Set) error {
	if err := s.makeMemoryDir(); err != nil {
		return err
	}
	return writeFile(filepath.Join(s.memoryDir, filepath.Base(JobFile)), set.Keys.Encode())
}

func (s *Store) makeMemoryDir() error {
	if err := os.MkdirAll(s.memoryDir, 0700); err != nil {
		return err
	}
	if err := s.InMemory(s.memoryDir); err != nil {
		return fmt.Errorf("cannot keep the secrets keys in memory at %s: %w", s.memoryDir, err)
	}
	return os.Chmod(s.memoryDir, 0700)
}

// JobDir is the directory that a job of the controller gets at filepath.Dir(JobFile), "" when
// it could not be made. It is the directory and not the file, so that a job sees each change.
func (s *Store) JobDir() string {
	if fi, err := os.Stat(s.memoryDir); err != nil || !fi.IsDir() {
		return ""
	}
	return s.memoryDir
}

// writeFile replaces path at once: a reader has the old content or the new one, also after a
// power cut.
func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*") // with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ReadFile reads a key file that somebody has saved.
func ReadFile(path string) (*Set, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	set, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return set, nil
}
