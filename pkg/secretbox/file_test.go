package secretbox

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
)

func fileKey(t *testing.T, master *MasterKey) *FileKey {
	t.Helper()
	k, err := NewFileKey(Keys{master}, master.ID())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// sealFile writes clear in pieces of any size.
func sealFile(t *testing.T, k *FileKey, clear []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := k.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	for rest := clear; len(rest) > 0; {
		n := min(len(rest), 1+rand.Intn(3*fileChunk))
		if got, err := w.Write(rest[:n]); got != n || err != nil {
			t.Fatalf("wrote %d of %d: %v", got, n, err)
		}
		rest = rest[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("a write after Close is no error")
	}
	if err := w.Close(); err == nil {
		t.Error("a second Close is no error")
	}
	return out.Bytes()
}

func openFile(sealed []byte, w Wrapper) ([]byte, error) {
	r, err := OpenFile(bytes.NewReader(sealed), int64(len(sealed)), w)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func randomText(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a' + byte(rand.Intn(26))
	}
	return b
}

func TestFileRoundTrip(t *testing.T) {
	master := masterKey(t)
	for _, size := range []int{0, 1, fileChunk - 1, fileChunk, fileChunk + 1, 2 * fileChunk, 3*fileChunk + 77} {
		clear := randomText(size)
		sealed := sealFile(t, fileKey(t, master), clear)
		if size > 20 && bytes.Contains(sealed, clear[:20]) {
			t.Error("the file has clear text")
		}
		if id, err := FileMasterKeyID(bytes.NewReader(sealed)); err != nil || id != master.ID() {
			t.Errorf("the file needs the key %q, %v", id, err)
		}
		got, err := openFile(sealed, Keys{masterKey(t), master})
		if err != nil || !bytes.Equal(got, clear) {
			t.Fatalf("size %d: got %d bytes, %v", size, len(got), err)
		}
		r, err := OpenFile(bytes.NewReader(sealed), int64(len(sealed)), Keys{master})
		if err != nil || r.Size() != int64(size) {
			t.Fatalf("size %d: %v", size, err)
		}
		for i := 0; i < 50 && size > 0; i++ {
			off, n := rand.Intn(size), 1+rand.Intn(2*fileChunk)
			p := make([]byte, n)
			got, err := r.ReadAt(p, int64(off))
			want := clear[off:min(size, off+n)]
			if !bytes.Equal(p[:got], want) || (err != nil) != (len(want) < n) {
				t.Fatalf("size %d: %d bytes at %d: got %d, %v", size, n, off, got, err)
			}
		}
	}
}

// Each change must give an error, and no wrong content.
func TestAChangedFileIsRefused(t *testing.T) {
	master := masterKey(t)
	k := fileKey(t, master)
	clear := randomText(3*fileChunk + 77)
	sealed := sealFile(t, k, clear)
	head := len(k.Header)
	at := func(n int) int { return head + n*sealedFileChunk }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	flip := func(i int) []byte {
		b := bytes.Clone(sealed)
		b[i] ^= 1
		return b
	}
	short := sealFile(t, k, clear[:2*fileChunk])
	other := sealFile(t, fileKey(t, master), clear)
	cases := map[string][]byte{
		"a bit of the first chunk":    flip(at(0)),
		"a bit of the second chunk":   flip(at(1) + 100),
		"a bit of the last chunk":     flip(len(sealed) - 1),
		"a bit of the wrapped key":    flip(head - 10),
		"the last byte is missing":    sealed[:len(sealed)-1],
		"the last chunk is missing":   sealed[:at(3)],
		"two chunks are missing":      sealed[:at(2)],
		"half a chunk is missing":     sealed[:at(3)-fileChunk/2],
		"all chunks are missing":      sealed[:head],
		"less than a tag is left":     sealed[:head+5],
		"only a tag is left":          sealed[:head+fileOverhead],
		"a tag at the end":            append(bytes.Clone(sealed[:at(3)]), make([]byte, fileOverhead)...),
		"more at the end":             append(bytes.Clone(sealed), 'x'),
		"the first chunk is missing":  join(sealed[:head], sealed[at(1):]),
		"two chunks are swapped":      join(sealed[:head], sealed[at(1):at(2)], sealed[at(0):at(1)], sealed[at(2):]),
		"a chunk of the same key":     join(sealed[:at(1)], short[at(1):at(2)], sealed[at(2):]),
		"the start of another file":   join(other[:head], sealed[head:]),
		"the content of another file": join(sealed[:head], other[head:]),
	}
	for name, file := range cases {
		if got, err := openFile(file, Keys{master}); !errors.Is(err, errFileChanged) {
			t.Errorf("%s: %v, and %d bytes", name, err, len(got))
		}
	}
	// Cut off while it is read: an io.EOF would look like the end of the content.
	if _, err := OpenFile(bytes.NewReader(sealed[:at(2)]), int64(len(sealed)), Keys{master}); !errors.Is(err, errFileChanged) {
		t.Errorf("a file that is shorter than its size: %v", err)
	}
	// The same file is read up to the change.
	r, err := OpenFile(bytes.NewReader(flip(at(1)+100)), int64(len(sealed)), Keys{master})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if !errors.Is(err, errFileChanged) || !bytes.Equal(got, clear[:fileChunk]) {
		t.Errorf("read %d bytes, %v", len(got), err)
	}
}

func TestFileNeedsItsMasterKey(t *testing.T) {
	master, other := masterKey(t), masterKey(t)
	sealed := sealFile(t, fileKey(t, master), []byte("clear"))
	for _, keys := range []Keys{nil, {other}} {
		_, err := openFile(sealed, keys)
		var missing *MissingKeyError
		if !errors.As(err, &missing) || missing.ID != master.ID() {
			t.Errorf("%d keys: %v, want the key %s to be missing", len(keys), err, master.ID())
		}
	}
	// A header that names another key does not make that key right.
	file := []byte(strings.Replace(string(sealed), master.ID(), other.ID(), 1))
	if _, err := openFile(file, Keys{master, other}); !errors.Is(err, errFileChanged) {
		t.Errorf("another key in the header: %v", err)
	}
	if _, err := NewFileKey(Keys{other}, master.ID()); err == nil {
		t.Error("a file key was made without the master key")
	}
	// A data key of the database does not open as a file key.
	d := dataKey(t)
	wrapped, err := d.Wrap(Keys{master}, master.ID())
	if err != nil {
		t.Fatal(err)
	}
	head := filePrefix + version + ":" + master.ID() + ":" + d.ID() + ":" + wrapped + "\n"
	if _, err := openFile([]byte(head+strings.Repeat("x", 50)), Keys{master}); err == nil || errors.Is(err, errFileChanged) {
		t.Errorf("a data key in the header: %v", err)
	}
}

// Whoever makes a backup knows the key of its file. That key must never seal a value of the
// database (CORE-69, review 7).
func TestAFileKeyIsNoDataKey(t *testing.T) {
	master := masterKey(t)
	ks := Keys{master}
	k := fileKey(t, master)
	h, err := readFileHeader(strings.NewReader(k.Header))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapDataKey(ks, h.id, master.ID(), h.wrapped); err == nil || !strings.Contains(err.Error(), "key of a file") {
		t.Errorf("the key of a file as a data key: %v", err)
	}
	// It is not the name alone.
	if _, err := ks.Unwrap(DataKeyUse, master.ID(), h.id, h.wrapped); err == nil {
		t.Error("the key of a file unwraps as a data key")
	}
	d := dataKey(t)
	wrapped, err := ks.Wrap(DataKeyUse, master.ID(), "file-1", d.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.Unwrap(FileKeyUse, master.ID(), "file-1", wrapped); err == nil {
		t.Error("a data key unwraps as the key of a file")
	}
	if _, err := UnwrapDataKey(ks, "file-1", master.ID(), wrapped); err == nil {
		t.Error("a data key has the id of a file key")
	}
	// The wrapping keys differ, and not only the bound text.
	files, err := ks.wrapping(FileKeyUse, master.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openBytes(files, wrapData(DataKeyUse, master.ID(), "file-1"), wrapped); err == nil {
		t.Error("both uses have one wrapping key")
	}
	if bytes.Equal(wrapData(DataKeyUse, "m", "k"), wrapData(FileKeyUse, "m", "k")) {
		t.Error("both uses have one bound text")
	}
}

func TestFilesThatAreNotSealed(t *testing.T) {
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{Name: "flynn.json", Size: 2}); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(w, "{}")
	w.Close()
	for _, file := range []string{"", "flynn", archive.String()} {
		if id, err := FileMasterKeyID(strings.NewReader(file)); id != "" || err != nil {
			t.Errorf("a clear file needs the key %q, %v", id, err)
		}
		if _, err := openFile([]byte(file), Keys{masterKey(t)}); err == nil || !strings.Contains(err.Error(), "is not encrypted") {
			t.Errorf("a clear file: %v", err)
		}
	}
	for file, want := range map[string]string{
		filePrefix + "1:abc":                                   "not complete",
		filePrefix + "1:abc\n":                                 "not complete",
		filePrefix + "1:abc:def:ghi\n":                         "not complete",
		filePrefix:                                             "not complete",
		filePrefix + "2:abc:file-def:ghi\n":                    "newer version",
		filePrefix + "1:" + strings.Repeat("x", maxFileHeader): "not complete",
	} {
		if _, err := FileMasterKeyID(strings.NewReader(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40q: %v, want %q", file, err, want)
		}
	}
}

// failingWriter fails once, when more than left was written.
type failingWriter struct{ left int }

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.left -= len(p); f.left < 0 {
		f.left = 1 << 30
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

func TestAFileThatCannotBeWritten(t *testing.T) {
	k := fileKey(t, masterKey(t))
	w, err := k.NewWriter(&failingWriter{left: len(k.Header) + sealedFileChunk})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := w.Write(randomText(3 * fileChunk)); err == nil || n == 3*fileChunk {
		t.Errorf("wrote %d, %v", n, err)
	}
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("Close: %v", err)
	}
	if _, err := k.NewWriter(&failingWriter{}); err == nil {
		t.Error("the header was not written, and that is no error")
	}
	if _, err := (&FileKey{Header: k.Header}).NewWriter(io.Discard); err == nil {
		t.Error("a file key without a key is no error")
	}
}
