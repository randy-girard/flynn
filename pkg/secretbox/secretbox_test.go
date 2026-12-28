package secretbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const clear = `{"DATABASE_URL":"postgres://u:s3cret-value@h/db"}`

var place = Place{Table: "releases", Column: "env", Row: "0b7e1a52"}

func masterKey(t *testing.T) *MasterKey {
	t.Helper()
	k, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func dataKey(t *testing.T) *DataKey {
	t.Helper()
	k, err := NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func seal(t *testing.T, k *DataKey, p Place, clear string) string {
	t.Helper()
	s, err := k.Seal(p, []byte(clear))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	k := dataKey(t)
	for _, v := range []string{"", "null", "{}", clear, strings.Repeat("x", 1<<20)} {
		s := seal(t, k, place, v)
		if !IsSealed(s) || IsSealed(v) {
			t.Fatalf("IsSealed: sealed %v, clear %v", IsSealed(s), IsSealed(v))
		}
		if v != "" && len(v) > 4 && strings.Contains(s, v) {
			t.Fatal("the sealed value has the clear text")
		}
		if id, err := KeyID(s); err != nil || id != k.ID() {
			t.Fatalf("KeyID is %q, %v, want %q", id, err, k.ID())
		}
		got, err := k.Open(place, s)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != v {
			t.Fatalf("got %d bytes back, want %d", len(got), len(v))
		}
	}
	if seal(t, k, place, clear) == seal(t, k, place, clear) {
		t.Fatal("two seals of one value are the same: the nonce is not random")
	}
}

// A value opens only in the place it was sealed for.
func TestAMovedValueIsRefused(t *testing.T) {
	k := dataKey(t)
	s := seal(t, k, place, clear)
	for name, p := range map[string]Place{
		"another row":    {place.Table, place.Column, "other"},
		"another column": {place.Table, "meta", place.Row},
		"another table":  {"resources", place.Column, place.Row},
		// The same letters, cut in another way.
		"shifted names": {place.Table + place.Column, "", place.Row},
		"shifted row":   {place.Table, place.Column + place.Row[:1], place.Row[1:]},
	} {
		if v, err := k.Open(p, s); err == nil || v != nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestAChangedValueIsRefused(t *testing.T) {
	k := dataKey(t)
	s := seal(t, k, place, clear)
	head, body := s[:strings.LastIndex(s, ":")+1], s[strings.LastIndex(s, ":")+1:]
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(raw); i++ {
		b := bytes.Clone(raw)
		b[i] ^= 1
		if _, err := k.Open(place, head+base64.RawURLEncoding.EncodeToString(b)); err == nil {
			t.Fatalf("opened with byte %d changed", i)
		}
	}
	for _, bad := range []string{
		"", clear, "flynn-enc:", "flynn-enc:1", "flynn-enc:1:" + k.ID(), "flynn-enc:1:" + k.ID() + ":", head + "AAAA",
		head + body[:len(body)-4], s + "=", s + ":x", "x" + s, strings.Replace(s, ":1:", ":2:", 1), "flynn-enc:1::" + body,
	} {
		if v, err := k.Open(place, bad); err == nil || v != nil {
			t.Errorf("opened %.40q", bad)
		}
	}
	other := dataKey(t)
	if _, err := other.Open(place, s); err == nil {
		t.Error("opened with another key")
	}
	// The id of the key in the value is not only a hint.
	if _, err := other.Open(place, strings.Replace(s, k.ID(), other.ID(), 1)); err == nil {
		t.Error("opened with another key under its id")
	}
	if _, err := KeyID(strings.Replace(s, ":1:", ":2:", 1)); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("a later format: %v", err)
	}
}

func TestWrap(t *testing.T) {
	a, b := masterKey(t), masterKey(t)
	k := dataKey(t)
	wrapped, err := k.Wrap(Keys{a, b}, b.ID())
	if err != nil {
		t.Fatal(err)
	}
	s := seal(t, k, place, clear)
	got, err := UnwrapDataKey(Keys{a, b}, k.ID(), b.ID(), wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := got.Open(place, s); err != nil || string(v) != clear {
		t.Fatalf("the unwrapped key does not open: %v", err)
	}

	var missing *MissingKeyError
	if _, err := UnwrapDataKey(Keys{a}, k.ID(), b.ID(), wrapped); !errors.As(err, &missing) || missing.ID != b.ID() {
		t.Errorf("without its master key: %v", err)
	}
	if _, err := k.Wrap(Keys{a}, b.ID()); !errors.As(err, &missing) {
		t.Errorf("wrap with a key that is not there: %v", err)
	}
	if _, err := UnwrapDataKey(Keys{a, b}, k.ID(), a.ID(), wrapped); err == nil {
		t.Error("unwrapped with another master key")
	}
	if _, err := UnwrapDataKey(Keys{a, b}, dataKey(t).ID(), b.ID(), wrapped); err == nil {
		t.Error("unwrapped as another data key")
	}
}

func TestKeyFile(t *testing.T) {
	a, b := masterKey(t), masterKey(t)
	keys, err := ParseKeys([]byte("# saved on Monday\n\n" + a.Encode() + "\r\n  " + b.Encode() + "  \n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0].ID() != a.ID() || keys[1].ID() != b.ID() {
		t.Fatalf("got %v", keys)
	}
	if keys, err := ParseKeys([]byte("# nothing\n")); err != nil || len(keys) != 0 {
		t.Fatalf("an empty file: %v, %v", keys, err)
	}
	secret := a.Encode()[strings.LastIndex(a.Encode(), ":")+1:]
	typo := "A"
	if strings.HasPrefix(secret, "A") {
		typo = "B"
	}
	for name, text := range map[string]string{
		"a typo":         strings.Replace(a.Encode(), secret, typo+secret[1:], 1),
		"cut":            a.Encode()[:len(a.Encode())-3],
		"the id of b":    strings.Replace(a.Encode(), a.ID(), b.ID(), 1),
		"only the key":   secret,
		"another format": strings.Replace(a.Encode(), ":1:", ":2:", 1),
		"twice":          a.Encode() + "\n" + a.Encode(),
	} {
		_, err := ParseKeys([]byte(text))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), secret[8:24]) {
			t.Errorf("%s: the error has a part of the key", name)
		}
	}
}

// The file is read again when it changes: flynn-host adds a key while the controller runs.
func TestFileKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets-key")
	f := FileKeys{Path: path}
	if ids, err := f.MasterKeyIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("no file: %v, %v", ids, err)
	}
	a, b := masterKey(t), masterKey(t)
	write := func(keys ...*MasterKey) {
		t.Helper()
		if err := os.WriteFile(path, Keys(keys).Encode(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(a)
	if ids, err := f.MasterKeyIDs(); err != nil || fmt.Sprint(ids) != fmt.Sprint([]string{a.ID()}) {
		t.Fatalf("%v, %v", ids, err)
	}
	k := dataKey(t)
	wrapped, err := k.Wrap(f, a.ID())
	if err != nil {
		t.Fatal(err)
	}
	write(b)
	if _, err := UnwrapDataKey(f, k.ID(), a.ID(), wrapped); err == nil || !strings.Contains(err.Error(), a.ID()) || !strings.Contains(err.Error(), path) {
		t.Errorf("the error does not say which key and file: %v", err)
	}
	write(a, b)
	if _, err := UnwrapDataKey(f, k.ID(), a.ID(), wrapped); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(path, []byte("not a key"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.MasterKeyIDs(); err == nil || strings.Contains(err.Error(), "not a key") {
		t.Errorf("a broken file: %v", err)
	}
}

// Neither a key nor a clear value gets into a log line or an error.
func TestNothingPrintsAKey(t *testing.T) {
	m := masterKey(t)
	d := dataKey(t)
	enc := m.Encode()
	secrets := []string{enc[strings.LastIndex(enc, ":")+1:], fmt.Sprintf("%x", m.key), fmt.Sprintf("%x", d.key), fmt.Sprint(m.key), fmt.Sprint(d.key)}
	check := func(what, out string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Errorf("%s prints a key", what)
			}
		}
		if strings.Contains(out, "s3cret-value") {
			t.Errorf("%s prints the clear text", what)
		}
	}
	for _, v := range []interface{}{m, *m, d, *d, Keys{m}, struct{ K *MasterKey }{m}, []*DataKey{d}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			check(fmt.Sprintf("%s of %T", verb, v), fmt.Sprintf(verb, v))
		}
		j, _ := json.Marshal(v)
		check(fmt.Sprintf("JSON of %T", v), string(j))
	}
	f := fileKey(t, m)
	secrets = append(secrets, fmt.Sprintf("%x", f.Key), fmt.Sprint(f.Key), base64.StdEncoding.EncodeToString(f.Key))
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		check(verb+" of a file key", fmt.Sprintf(verb+verb, f, *f))
	}
	s := seal(t, d, place, clear)
	_, err := d.Open(Place{"a", "b", "c"}, s)
	check("the error of Open", err.Error())
	if !strings.Contains(err.Error(), "a.b") || !strings.Contains(err.Error(), `"c"`) {
		t.Errorf("the error does not name the place: %v", err)
	}
	_, err = d.Open(place, clear)
	check("the error of Open for a clear text", err.Error())
	_, err = KeyID(clear)
	check("the error of KeyID", err.Error())
}
