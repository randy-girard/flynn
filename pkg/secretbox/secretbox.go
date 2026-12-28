// Package secretbox seals the secrets that Flynn stores (CORE-69). A data key seals the
// values with AES-256-GCM. A master key, which is not stored beside them, wraps the data
// keys.
//
// No error and no printed key of this package has a key or a clear text.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Prefix is the start of every sealed value. No clear text may start with it: Seal does
// not check that, whoever stores clear text does.
const Prefix = "flynn-enc:"

// version is the format after the prefix: "1:<id of the data key>:<nonce and ciphertext>".
const version = "1"

// Place is where a value is stored. A sealed value opens only in its place, so it cannot
// be moved to a row that somebody else can read.
type Place struct{ Table, Column, Row string }

func (p Place) String() string { return fmt.Sprintf("%s.%s of row %q", p.Table, p.Column, p.Row) }

// DataKey seals values.
type DataKey struct {
	id   string
	key  []byte
	aead cipher.AEAD
}

func NewDataKey() (*DataKey, error) {
	b := make([]byte, 8+keySize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return newDataKey(hex.EncodeToString(b[:8]), b[8:])
}

func newDataKey(id string, key []byte) (*DataKey, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &DataKey{id: id, key: key, aead: aead}, nil
}

func (k *DataKey) ID() string { return k.id }

// Format prints the id for every verb.
func (k DataKey) Format(s fmt.State, _ rune) { fmt.Fprint(s, "data key ", k.id) }

// Wrap is the data key, encrypted with a master key of w. UnwrapDataKey reads it.
func (k *DataKey) Wrap(w Wrapper, masterKeyID string) (string, error) {
	return w.Wrap(DataKeyUse, masterKeyID, k.id, k.key)
}

func UnwrapDataKey(w Wrapper, id, masterKeyID, wrapped string) (*DataKey, error) {
	if strings.HasPrefix(id, fileKeyPrefix) {
		return nil, fmt.Errorf("%s is the key of a file and no data key", id)
	}
	key, err := w.Unwrap(DataKeyUse, masterKeyID, id, wrapped)
	if err != nil {
		return nil, err
	}
	return newDataKey(id, key)
}

func (k *DataKey) Seal(p Place, clear []byte) (string, error) {
	enc, err := sealBytes(k.aead, k.valueData(p), clear)
	if err != nil {
		return "", err
	}
	return SealedWith(k.id) + enc, nil
}

// SealedWith is how every value starts that the data key with this id has sealed.
func SealedWith(dataKeyID string) string { return Prefix + version + ":" + dataKeyID + ":" }

func (k *DataKey) Open(p Place, sealed string) ([]byte, error) {
	id, enc, err := parse(sealed)
	if err != nil {
		return nil, fmt.Errorf("cannot decrypt %s: %w", p, err)
	}
	if id != k.id {
		return nil, fmt.Errorf("cannot decrypt %s: it is sealed with the data key %s and not %s", p, id, k.id)
	}
	clear, err := openBytes(k.aead, k.valueData(p), enc)
	if err != nil {
		return nil, fmt.Errorf("cannot decrypt %s with the data key %s: the value was changed or belongs to another row", p, id)
	}
	return clear, nil
}

func (k *DataKey) valueData(p Place) []byte {
	return additionalData("flynn value 1", k.id, p.Table, p.Column, p.Row)
}

// IsSealed is true for a value of Seal, also for one that was cut or changed since.
func IsSealed(s string) bool { return strings.HasPrefix(s, Prefix) }

// KeyID is the data key that a sealed value needs.
func KeyID(sealed string) (string, error) {
	id, _, err := parse(sealed)
	return id, err
}

// ErrNewerFormat is of a value that a newer version of Flynn can read.
var ErrNewerFormat = errors.New("the value has the format of a newer version of Flynn")

func parse(sealed string) (id, enc string, err error) {
	rest, ok := strings.CutPrefix(sealed, Prefix)
	if !ok {
		return "", "", errors.New("the value is not sealed")
	}
	v, rest, _ := strings.Cut(rest, ":")
	if v != version {
		return "", "", ErrNewerFormat
	}
	id, enc, _ = strings.Cut(rest, ":")
	if id == "" || enc == "" {
		return "", "", errors.New("the sealed value is not complete")
	}
	return id, enc, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, errors.New("an encryption key has the wrong size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealBytes is a random nonce and the ciphertext, in base64.
func sealBytes(aead cipher.AEAD, data, clear []byte) (string, error) {
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(clear)+aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, clear, data)), nil
}

var errOpen = errors.New("cannot decrypt")

func openBytes(aead cipher.AEAD, data []byte, enc string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(enc)
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, errOpen
	}
	clear, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], data)
	if err != nil {
		return nil, errOpen
	}
	return clear, nil
}

// additionalData joins what a ciphertext is bound to. Each part has its length before it,
// so no two lists give the same bytes.
func additionalData(parts ...string) []byte {
	var b []byte
	for _, p := range parts {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	return b
}
