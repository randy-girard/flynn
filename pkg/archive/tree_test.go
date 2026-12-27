//go:build !windows
// +build !windows

package archive

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newTree applies layers, each a file as in a docker save directory or, with
// spooled, a reader of a compressed one.
func newTree(t *testing.T, spooled bool, layers ...io.Reader) (*Tree, error) {
	t.Helper()
	temp := func() *os.File {
		f, err := os.CreateTemp(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	tree := NewTree(temp())
	for _, l := range layers {
		if !spooled {
			f := temp()
			if _, err := io.Copy(f, l); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			l = f
		}
		if err := tree.AddLayer(l); err != nil {
			return nil, err
		}
	}
	return tree, nil
}

// tarEntries lists a tree as its tar has it, in order.
func tarEntries(t *testing.T, tree *Tree) []string {
	t.Helper()
	var buf bytes.Buffer
	if err := tree.WriteTar(&buf); err != nil {
		t.Fatal(err)
	}
	var out []string
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		s := fmt.Sprintf("%c %s %o %d:%d %d", hdr.Typeflag, hdr.Name, hdr.Mode, hdr.Uid, hdr.Gid, hdr.ModTime.Unix())
		if hdr.Linkname != "" {
			s += " -> " + hdr.Linkname
		}
		if hdr.Devmajor+hdr.Devminor != 0 {
			s += fmt.Sprintf(" dev %d,%d", hdr.Devmajor, hdr.Devminor)
		}
		if len(body) > 0 {
			s += " " + string(body)
		}
		out = append(out, s)
	}
}

func TestTreeLayers(t *testing.T) {
	at := func(e entry, sec int64, mode int64) entry {
		e.mtime, e.mode = time.Unix(sec, 5e8), mode
		return e
	}
	for _, tc := range []struct {
		name   string
		layers [][]entry
		want   []string
		err    error  // of the last layer
		errMsg string // of the last layer
	}{
		{"sorted, a directory before its content", [][]entry{{file("b", "1"), file("a/x", "2"), file("a-b", "3"), dir("a")}}, []string{
			"5 a/ 755 0:0 1500000000", "0 a/x 644 0:0 1500000000 2", "0 a-b 644 0:0 1500000000 3", "0 b 644 0:0 1500000000 1"}, nil, ""},
		{"an own directory has fixed values", [][]entry{{file("new/dir/x", "1")}}, []string{
			"5 new/ 755 0:0 0", "5 new/dir/ 755 0:0 0", "0 new/dir/x 644 0:0 1500000000 1"}, nil, ""},
		{"a later entry describes the directory", [][]entry{{file("d/x", "1")}, {at(dir("d"), 7, 0700)}, {file("d/y", "2")}}, []string{
			"5 d/ 700 0:0 7", "0 d/x 644 0:0 1500000000 1", "0 d/y 644 0:0 1500000000 2"}, nil, ""},
		{"the setuid and sticky bits stay", [][]entry{{at(file("su", "1"), 1, 0104755), at(dir("tmp"), 2, 041777)}}, []string{
			"0 su 4755 0:0 1 1", "5 tmp/ 1777 0:0 2"}, nil, ""},
		{"replaced nodes", [][]entry{
			{file("f", "1"), dir("d"), file("d/x", "2"), symlink("l", "d"), file("k", "3")},
			{dir("f"), file("d", "file"), dir("l"), symlink("k", "f")},
		}, []string{
			"0 d 644 0:0 1500000000 file", "5 f/ 755 0:0 1500000000", "2 k 777 0:0 1500000000 -> f", "5 l/ 755 0:0 1500000000"}, nil, ""},
		{"whiteouts", [][]entry{
			{file("a", "1"), file("d/x", "2"), file("d/s/y", "3"), file("o/x", "4"), file("o/s/y", "5"), file("keep", "6")},
			{file(".wh.a", ""), file("d/.wh.s", ""), file("o/.wh..wh..opq", ""), file("o/new", "7"), file(".wh..wh.plnk", ""), file(".wh.missing", "")},
		}, []string{
			"5 d/ 755 0:0 0", "0 d/x 644 0:0 1500000000 2", "0 keep 644 0:0 1500000000 6", "5 o/ 755 0:0 0", "0 o/new 644 0:0 1500000000 7"}, nil, ""},
		{"a hard link shares the content, also after its target is replaced", [][]entry{
			{at(file("m", "old"), 3, 0755), hardlink("z", "/m"), hardlink("a", "m")},
			{file("m", "new")},
		}, []string{
			"0 a 755 0:0 3 old", "0 m 644 0:0 1500000000 new", "1 z 755 0:0 3 -> a"}, nil, ""},
		{"a hard link through a symlink of the image", [][]entry{{file("usr/bin/x", "1"), symlink("bin", "/usr/bin"), hardlink("y", "bin/x")}}, []string{
			"2 bin 777 0:0 1500000000 -> /usr/bin", "5 usr/ 755 0:0 0", "5 usr/bin/ 755 0:0 0", "0 usr/bin/x 644 0:0 1500000000 1", "1 y 644 0:0 1500000000 -> usr/bin/x"}, nil, ""},
		{"a hard link to a symlink", [][]entry{{symlink("l", "nowhere"), hardlink("m", "l")}}, []string{
			"2 l 777 0:0 1500000000 -> nowhere", "2 m 777 0:0 1500000000 -> nowhere"}, nil, ""},
		{"parents that are symlinks", [][]entry{{symlink("lib", "/usr/lib"), symlink("up", "../../../etc"), symlink("a/l", "../b")}, {file("lib/x", "1"), file("up/y", "2"), file("a/l/z", "3")}}, []string{
			"5 a/ 755 0:0 0", "2 a/l 777 0:0 1500000000 -> ../b", "5 b/ 755 0:0 0", "0 b/z 644 0:0 1500000000 3",
			"5 etc/ 755 0:0 0", "0 etc/y 644 0:0 1500000000 2", "2 lib 777 0:0 1500000000 -> /usr/lib",
			"2 up 777 0:0 1500000000 -> ../../../etc", "5 usr/ 755 0:0 0", "5 usr/lib/ 755 0:0 0", "0 usr/lib/x 644 0:0 1500000000 1"}, nil, ""},
		{"names", [][]entry{{file("/abs", "1"), file("./dot", "2"), file("x/../y", "3"), dir("./"), {name: "p", typ: tar.TypeFifo, mode: 0600}}}, []string{
			"0 abs 644 0:0 1500000000 1", "0 dot 644 0:0 1500000000 2", "6 p 600 0:0 1500000000", "0 y 644 0:0 1500000000 3"}, nil, ""},
		{"a name outside the image", [][]entry{{file("../x", "1")}}, nil, nil, "outside of"},
		{"a file as a directory", [][]entry{{file("f", "1"), file("f/x", "2")}}, nil, syscall.ENOTDIR, ""},
		{"a symlink to a file as a directory", [][]entry{{file("f", "1"), symlink("l", "f"), file("l/x", "2")}}, nil, syscall.ENOTDIR, ""},
		{"a symlink loop", [][]entry{{symlink("l", "m"), symlink("m", "l"), file("l/x", "2")}}, nil, syscall.ELOOP, ""},
		{"a hard link to nothing", [][]entry{{hardlink("l", "gone")}}, nil, syscall.ENOENT, ""},
		{"a hard link to nothing in a missing directory", [][]entry{{hardlink("l", "gone/x")}}, nil, syscall.ENOENT, ""},
		{"a hard link to itself", [][]entry{{file("l", "1"), hardlink("l", "l")}}, nil, syscall.ENOENT, ""},
		{"a hard link to a directory", [][]entry{{dir("d"), hardlink("l", "d")}}, nil, syscall.EPERM, ""},
		{"a hard link outside the image", [][]entry{{hardlink("l", "../x")}}, nil, nil, "outside of"},
		{"a hard link to the root", [][]entry{{hardlink("l", "/")}}, nil, nil, "hardlink"},
		{"a whiteout of the parent", [][]entry{{file("d/.wh...", "")}}, nil, nil, "invalid whiteout"},
		{"a type that is unknown", [][]entry{{{name: "c", typ: tar.TypeCont}}}, nil, nil, "unhandled tar header type"},
	} {
		for _, spooled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/spooled=%v", tc.name, spooled), func(t *testing.T) {
				var layers []io.Reader
				for _, l := range tc.layers {
					layers = append(layers, layer(t, l...))
				}
				tree, err := newTree(t, spooled, layers...)
				if tc.err != nil || tc.errMsg != "" {
					if err == nil || tc.err != nil && !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.errMsg) {
						t.Fatalf("err = %v, want %v %s", err, tc.err, tc.errMsg)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 2; i++ {
					if got := tarEntries(t, tree); !reflect.DeepEqual(got, tc.want) {
						t.Fatalf("run %d:\n%s\nwant\n%s", i, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
					}
				}
			})
		}
	}
}

func TestTreeKeepsDevicesAndOwners(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "global", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "no file"}},
		{Name: "sda", Typeflag: tar.TypeBlock, Mode: 0660, Devmajor: 8, Devminor: 1, Gid: 6, Uname: "me", Gname: "disk"},
		{Name: "null", Typeflag: tar.TypeChar, Mode: 0666, Devmajor: 1, Devminor: 3, Uid: 65535, Gid: 65536},
		{Name: "far", Typeflag: tar.TypeDir, Mode: 0700, Uid: 1516583083, Gid: 65535},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	tree, err := newTree(t, false, &buf)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"5 far/ 700 65534:65535 0", "3 null 666 65535:65534 0 dev 1,3", "4 sda 660 0:6 0 dev 8,1"}
	if got := tarEntries(t, tree); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A sparse file has only its data in the layer, not the zeros between.
func TestTreeSparseFile(t *testing.T) {
	// GNU tar --sparse --format=posix (version 1.0): a map, then the data
	data := []byte("2\n0\n3\n1000\n3\n")
	data = append(data, make([]byte, 512-len(data))...)
	data = append(data, "abcxyz"...)
	hdr := &tar.Header{Name: "GNUSparseFile.0/s", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(data))}
	records := map[string]string{"GNU.sparse.major": "1", "GNU.sparse.minor": "0", "GNU.sparse.name": "sparse", "GNU.sparse.realsize": "1003"}
	var pax bytes.Buffer
	for _, k := range []string{"GNU.sparse.major", "GNU.sparse.minor", "GNU.sparse.name", "GNU.sparse.realsize"} {
		rec := " " + k + "=" + records[k] + "\n"
		n := len(rec) + 2
		pax.WriteString(fmt.Sprintf("%d%s", n, rec))
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// the writer refuses to make such a header, so it is patched to type x
	if err := tw.WriteHeader(&tar.Header{Name: "pax", Typeflag: tar.TypeReg, Size: int64(pax.Len())}); err != nil {
		t.Fatal(err)
	}
	tw.Write(pax.Bytes())
	tw.Flush()
	raw := buf.Bytes()
	raw[156] = tar.TypeXHeader
	sum := 0
	copy(raw[148:156], "        ")
	for _, b := range raw[:512] {
		sum += int(b)
	}
	copy(raw[148:156], fmt.Sprintf("%06o\x00 ", sum))
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	tw.Write(data)
	tw.WriteHeader(&tar.Header{Name: "after", Typeflag: tar.TypeReg, Size: 1})
	tw.Write([]byte("1"))
	tw.Close()

	tree, err := newTree(t, false, &buf)
	if err != nil {
		t.Fatal(err)
	}
	got := tarEntries(t, tree)
	want := []string{"0 after 0 0:0 0 1", "0 sparse 644 0:0 0 abc" + strings.Repeat("\x00", 997) + "xyz"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A layer that ends too early, or changes after it was read, is an error and
// not a shorter file.
func TestTreeTruncatedLayer(t *testing.T) {
	data, _ := io.ReadAll(layer(t, file("a", strings.Repeat("a", 2000))))
	for _, spooled := range []bool{false, true} {
		if _, err := newTree(t, spooled, bytes.NewReader(data[:1500])); err == nil {
			t.Errorf("spooled=%v: no error for a truncated layer", spooled)
		}
	}
	f, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Write(data)
	f.Seek(0, io.SeekStart)
	tree := NewTree(nil)
	if err := tree.AddLayer(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1500); err != nil {
		t.Fatal(err)
	}
	if err := tree.WriteTar(io.Discard); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v, want an unexpected EOF", err)
	}
}

// The tree of any layers is the one that UnpackFlat makes in a directory.
func TestTreeMatchesUnpackFlat(t *testing.T) {
	compared, refused := 0, 0
	for seed := int64(0); seed < 1000; seed++ {
		rng := rand.New(rand.NewSource(seed))
		var layers [][]byte
		var log []string
		for l := 1 + rng.Intn(3); l > 0; l-- {
			var entries []entry
			for n := 1 + rng.Intn(12); n > 0; n-- {
				e := randomEntry(rng)
				entries = append(entries, e)
				log = append(log, fmt.Sprintf("%d: %c %s %s %q", len(layers), e.typ, e.name, e.link, e.body))
			}
			data, err := io.ReadAll(layer(t, entries...))
			if err != nil {
				t.Fatal(err)
			}
			layers = append(layers, data)
		}
		want := t.TempDir()
		var unpackErr error
		var readers []io.Reader
		for _, data := range layers {
			readers = append(readers, bytes.NewReader(data))
			if unpackErr == nil {
				unpackErr = UnpackFlat(bytes.NewReader(data), want, false)
			}
		}
		tree, err := newTree(t, seed%2 == 0, readers...)
		if (err != nil) != (unpackErr != nil) {
			t.Fatalf("seed %d: tree: %v, UnpackFlat: %v\n%s", seed, err, unpackErr, strings.Join(log, "\n"))
		}
		if err != nil {
			refused++
			continue
		}
		var buf bytes.Buffer
		if err := tree.WriteTar(&buf); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		got := t.TempDir()
		if err := UnpackFlat(&buf, got, false); err != nil {
			t.Fatalf("seed %d: unpack of the tree: %v\n%s", seed, err, strings.Join(log, "\n"))
		}
		if a, b := listing(t, got), listing(t, want); !reflect.DeepEqual(a, b) {
			t.Fatalf("seed %d:\n%s\nwant\n%s\nlayers\n%s", seed, strings.Join(a, "\n"), strings.Join(b, "\n"), strings.Join(log, "\n"))
		}
		compared++
	}
	if compared < 200 || refused < 100 {
		t.Errorf("%d images were compared and %d refused, the test compares too little", compared, refused)
	}
}

func randomEntry(rng *rand.Rand) entry {
	pick := func(s ...string) string { return s[rng.Intn(len(s))] }
	p := pick("a", "b", "c", "d", "e")
	for rng.Intn(5) < 2 {
		p += "/" + pick("a", "b", "c", "d", "..", ".")
	}
	mode := []int64{0600, 0644, 0755, 0700}[rng.Intn(4)]
	mtime := time.Unix(1400000000+rng.Int63n(1000), 0)
	switch rng.Intn(16) {
	case 0, 1, 2:
		return entry{name: p, typ: tar.TypeDir, mode: 0700 | mode, mtime: mtime}
	case 3, 4:
		return entry{name: p, typ: tar.TypeSymlink, link: pick("a", "/a/b", "../b", "/", "c/d", "../../../c", "."), mode: 0777, mtime: mtime}
	case 5:
		return entry{name: p, typ: tar.TypeLink, link: pick("a", "/b", "a/b", "c/d", "b/a"), mode: mode, mtime: mtime}
	case 6:
		return entry{name: p + "/.wh..wh..opq", typ: tar.TypeReg}
	case 7, 8:
		return entry{name: filepath.Dir(p) + "/.wh." + pick("a", "b", "c", "d"), typ: tar.TypeReg}
	default:
		return entry{name: p, typ: tar.TypeReg, body: fmt.Sprint(rng.Int63()), mode: mode, mtime: mtime}
	}
}

// listing describes every file below root. The time of a directory that a
// later entry changed is the time of the unpack, so directories are listed
// without it.
func listing(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	inodes := map[uint64]string{}
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		s := fmt.Sprintf("%s %v", rel, fi.Mode())
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			s = rel + " -> " + target
		case fi.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			ino := uint64(fi.Sys().(*syscall.Stat_t).Ino)
			if inodes[ino] == "" {
				inodes[ino] = rel
			}
			s += fmt.Sprintf(" %q %d same as %s", data, fi.ModTime().Unix(), inodes[ino])
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
