package secretbox

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

const (
	keySize      = 32
	masterPrefix = "flynn-secrets-key:1:"
)

// MasterKey wraps the data keys. It is in no database, no backup and no log: Encode
// is the only way to get it out.
type MasterKey struct {
	id  string
	key [keySize]byte
}

func NewMasterKey() (*MasterKey, error) {
	var key [keySize]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	return newMasterKey(key), nil
}

func newMasterKey(key [keySize]byte) *MasterKey {
	// The id is made from the key, so a key that was copied with a typo is found.
	sum := sha256.Sum256(append([]byte("flynn secrets key id\x00"), key[:]...))
	return &MasterKey{id: hex.EncodeToString(sum[:8]), key: key}
}

// ID names the key. It says nothing about it.
func (k *MasterKey) ID() string { return k.id }

// Encode is the line that a key file has, with the key.
func (k *MasterKey) Encode() string {
	return masterPrefix + k.id + ":" + base64.RawURLEncoding.EncodeToString(k.key[:])
}

// Format prints the id for every verb.
func (k MasterKey) Format(s fmt.State, _ rune) { fmt.Fprint(s, "secrets key ", k.id) }

// derive makes the key for one use of the master key.
func (k *MasterKey) derive(use string) ([]byte, error) {
	return hkdf.Key(sha256.New, k.key[:], nil, "flynn "+use, keySize)
}

// ParseKeys reads a key file: a key on each line, with "#" for a comment. An error
// names the line and not what is in it.
func ParseKeys(file []byte) (Keys, error) {
	var keys Keys
	for i, line := range strings.Split(string(file), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		k, err := parseMasterKey(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if keys.find(k.id) != nil {
			return nil, fmt.Errorf("line %d: the secrets key %s is there twice", i+1, k.id)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

func parseMasterKey(line string) (*MasterKey, error) {
	rest, ok := strings.CutPrefix(line, masterPrefix)
	if !ok {
		return nil, errors.New("not a secrets key of this version of Flynn")
	}
	id, enc, _ := strings.Cut(rest, ":")
	raw, err := base64.RawURLEncoding.Strict().DecodeString(enc)
	if err != nil || len(raw) != keySize {
		return nil, errors.New("the secrets key is not complete")
	}
	k := newMasterKey([keySize]byte(raw))
	if k.id != id {
		return nil, errors.New("the secrets key does not match its id: it was not copied right")
	}
	return k, nil
}

// Use is what a wrapped key is for. A key that was wrapped for one use does not unwrap for
// another: who makes a backup knows the key of its file, and that key may never seal a value.
type Use string

const (
	DataKeyUse Use = "data key"
	FileKeyUse Use = "file key"
)

// Wrapper wraps and unwraps data keys and the keys of files. An outside key service can be one.
type Wrapper interface {
	// MasterKeyIDs are the keys that Wrap and Unwrap can use now.
	MasterKeyIDs() ([]string, error)
	// Wrap encrypts key, which has the id keyID, with a master key.
	Wrap(use Use, masterKeyID, keyID string, key []byte) (string, error)
	Unwrap(use Use, masterKeyID, keyID, wrapped string) ([]byte, error)
}

// MissingKeyError is a master key that is needed and not there.
type MissingKeyError struct {
	ID string
	// Path is the file that should have it.
	Path string
}

func (e *MissingKeyError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("the secrets key %s is missing", e.ID)
	}
	return fmt.Sprintf("the secrets key %s is not in %s", e.ID, e.Path)
}

// Keys are master keys in memory.
type Keys []*MasterKey

func (ks Keys) find(id string) *MasterKey {
	for _, k := range ks {
		if k.id == id {
			return k
		}
	}
	return nil
}

// Encode is a file that ParseKeys reads.
func (ks Keys) Encode() []byte {
	var b strings.Builder
	for _, k := range ks {
		b.WriteString(k.Encode() + "\n")
	}
	return []byte(b.String())
}

func (ks Keys) MasterKeyIDs() ([]string, error) {
	ids := make([]string, len(ks))
	for i, k := range ks {
		ids[i] = k.id
	}
	return ids, nil
}

func (ks Keys) Wrap(use Use, masterKeyID, keyID string, key []byte) (string, error) {
	aead, err := ks.wrapping(use, masterKeyID)
	if err != nil {
		return "", err
	}
	return sealBytes(aead, wrapData(use, masterKeyID, keyID), key)
}

func (ks Keys) Unwrap(use Use, masterKeyID, keyID, wrapped string) ([]byte, error) {
	aead, err := ks.wrapping(use, masterKeyID)
	if err != nil {
		return nil, err
	}
	key, err := openBytes(aead, wrapData(use, masterKeyID, keyID), wrapped)
	if err != nil {
		return nil, fmt.Errorf("the secrets key %s does not open the %s %s: the stored %s was changed", masterKeyID, use, keyID, use)
	}
	return key, nil
}

func (ks Keys) wrapping(use Use, masterKeyID string) (cipher.AEAD, error) {
	k := ks.find(masterKeyID)
	if k == nil {
		return nil, &MissingKeyError{ID: masterKeyID}
	}
	key, err := k.derive(string(use) + " wrapping")
	if err != nil {
		return nil, err
	}
	return newAEAD(key)
}

func wrapData(use Use, masterKeyID, keyID string) []byte {
	return additionalData("flynn "+string(use)+" 1", masterKeyID, keyID)
}

// FileKeys are the keys of a file, which is read for each use: a key can come and go
// while the process runs. No file is no key.
type FileKeys struct{ Path string }

func (f FileKeys) keys() (Keys, error) {
	data, err := os.ReadFile(f.Path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	keys, err := ParseKeys(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	}
	return keys, nil
}

func (f FileKeys) MasterKeyIDs() ([]string, error) {
	keys, err := f.keys()
	if err != nil {
		return nil, err
	}
	return keys.MasterKeyIDs()
}

func (f FileKeys) Wrap(use Use, masterKeyID, keyID string, key []byte) (string, error) {
	keys, err := f.keys()
	if err != nil {
		return "", err
	}
	wrapped, err := keys.Wrap(use, masterKeyID, keyID, key)
	return wrapped, f.name(err)
}

func (f FileKeys) Unwrap(use Use, masterKeyID, keyID, wrapped string) ([]byte, error) {
	keys, err := f.keys()
	if err != nil {
		return nil, err
	}
	key, err := keys.Unwrap(use, masterKeyID, keyID, wrapped)
	return key, f.name(err)
}

func (f FileKeys) name(err error) error {
	if missing, ok := err.(*MissingKeyError); ok {
		missing.Path = f.Path
	}
	return err
}
