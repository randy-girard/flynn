//go:build !windows

package archive

import (
	"archive/tar"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// limitsTar is a tar of the entries; a regular file has its Linkname as its content.
func limitsTar(t *testing.T, entries ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		h.Mode, h.Uid, h.Gid = 0755, os.Getuid(), os.Getgid()
		var content string
		if h.Typeflag == tar.TypeReg {
			content, h.Linkname = h.Linkname, ""
			h.Size = int64(len(content))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := -1 // dir itself
	err := filepath.WalkDir(dir, func(string, fs.DirEntry, error) error { n++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// CORE-90: whoever unpacks the tar of a user hears of everything before it is made, also of the
// directories that no entry names.
func TestUnpackSaysWhatItMakes(t *testing.T) {
	for name, tc := range map[string]struct {
		entries []tar.Header
		want    []int64
	}{
		"a file, a directory and links": {[]tar.Header{
			{Name: "d", Typeflag: tar.TypeDir},
			{Name: "d/f", Typeflag: tar.TypeReg, Linkname: "12345"},
			{Name: "d/hard", Typeflag: tar.TypeLink, Linkname: "d/f"},
			{Name: "soft", Typeflag: tar.TypeSymlink, Linkname: "d/f"},
		}, []int64{0, 5, 0, 0}},
		"directories without an entry": {[]tar.Header{
			{Name: "a/b/c/f", Typeflag: tar.TypeReg, Linkname: "x"},
			{Name: "a/b/g", Typeflag: tar.TypeReg},
		}, []int64{0, 0, 0, 1, 0}},
		"directories that a link names": {[]tar.Header{
			{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/x/y/z"},
			{Name: "l/f", Typeflag: tar.TypeReg},
		}, []int64{0, 0, 0, 0, 0}},
		"attributes": {[]tar.Header{
			{Name: "f", Typeflag: tar.TypeReg, Linkname: "123", Format: tar.FormatPAX, PAXRecords: map[string]string{"SCHILY.xattr.user.a": "1234"}},
		}, []int64{3 + int64(len("user.a")) + 4}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var got []int64
			err := UnpackWith(limitsTar(t, tc.entries...), dir, Options{Making: func(size int64) error {
				if n := countFiles(t, dir); n != len(got) {
					t.Errorf("%d are made, heard of %d", n, len(got))
				}
				got = append(got, size)
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) || countFiles(t, dir) != len(got) {
				t.Errorf("heard %v, want %v; %d are made", got, tc.want, countFiles(t, dir))
			}
		})
	}
}

func TestUnpackStopsWhenItMay(t *testing.T) {
	stop := errors.New("enough")
	for _, entry := range []tar.Header{
		{Name: "a/b/c/d/f", Typeflag: tar.TypeReg, Linkname: "x"},
		{Name: "a/b/c/.wh.d", Typeflag: tar.TypeReg},
	} {
		for made := range 4 {
			dir, n := t.TempDir(), 0
			err := UnpackWith(limitsTar(t, entry), dir, Options{Making: func(int64) error {
				if n++; n > made {
					return stop
				}
				return nil
			}})
			if !errors.Is(err, stop) || countFiles(t, dir) > made {
				t.Errorf("%s: %v, %d are made of %d", entry.Name, err, countFiles(t, dir), made)
			}
		}
	}
}

func TestUnpackHasADepth(t *testing.T) {
	deep := func(n int) string { return strings.Repeat("d/", n) }
	for name, tc := range map[string]struct {
		entries []tar.Header
		ok      bool
	}{
		"a file at the limit":        {[]tar.Header{{Name: deep(4) + "f", Typeflag: tar.TypeReg}}, true},
		"a file below it":            {[]tar.Header{{Name: deep(5) + "f", Typeflag: tar.TypeReg}}, false},
		"directories one by one":     {[]tar.Header{{Name: deep(1), Typeflag: tar.TypeDir}, {Name: deep(2), Typeflag: tar.TypeDir}, {Name: deep(3), Typeflag: tar.TypeDir}, {Name: deep(4), Typeflag: tar.TypeDir}}, true},
		"one more":                   {[]tar.Header{{Name: deep(4), Typeflag: tar.TypeDir}, {Name: deep(5), Typeflag: tar.TypeDir}}, false},
		"a link that goes deeper":    {[]tar.Header{{Name: deep(3) + "l", Typeflag: tar.TypeSymlink, Linkname: "x/y"}, {Name: deep(3) + "l/f", Typeflag: tar.TypeReg}}, false},
		"a link back to the root":    {[]tar.Header{{Name: deep(3) + "l", Typeflag: tar.TypeSymlink, Linkname: "/"}, {Name: deep(3) + "l/f", Typeflag: tar.TypeReg}}, true},
		"a name with many parts":     {[]tar.Header{{Name: "a", Typeflag: tar.TypeDir}, {Name: strings.Repeat("a/../", 20) + "a/f", Typeflag: tar.TypeReg}}, true},
		"a directory through a link": {[]tar.Header{{Name: "l", Typeflag: tar.TypeSymlink, Linkname: deep(4)}, {Name: "l/x", Typeflag: tar.TypeDir}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			err := UnpackWith(limitsTar(t, tc.entries...), dir, Options{MaxDepth: 4})
			if (err == nil) != tc.ok || !tc.ok && !errors.Is(err, ErrTooDeep) {
				t.Errorf("%v, ok should be %v", err, tc.ok)
			}
			if _, err := os.Lstat(filepath.Join(dir, deep(5))); err == nil {
				t.Error("the directory that is too deep was made")
			}
			if err := UnpackWith(limitsTar(t, tc.entries...), t.TempDir(), Options{}); err != nil {
				t.Errorf("without a limit: %v", err)
			}
		})
	}
}
