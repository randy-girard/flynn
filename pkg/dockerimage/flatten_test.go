package dockerimage

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	tarclient "github.com/randy-girard/flynn/tarreceive/client"
)

// upload is a layer that a build sent to tarreceive.
type upload struct {
	id     string
	length int64
	// names in the order of the tar, without a leading "./" and a trailing "/"
	names   []string
	headers map[string]*tar.Header
	body    map[string]string
}

// recordUploads is a tarreceive that reads every layer as a tar. The first
// busy uploads are answered with a retryable 503 after a part of the body.
func recordUploads(t *testing.T, busy int) (*tarclient.Client, *[]upload) {
	t.Helper()
	uploads := &[]upload{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if busy > 0 {
			busy--
			io.CopyN(io.Discard, r.Body, 1000)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"code":"service_unavailable","message":"busy","retry":true}`))
			return
		}
		if r.Header.Get("X-Flynn-Flattened-Layer") != "1" {
			t.Error("the layer is not marked as a flat one")
		}
		up := upload{id: filepath.Base(r.URL.Path), length: r.ContentLength, headers: map[string]*tar.Header{}, body: map[string]string{}}
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("uploaded tar: %v", err)
				break
			}
			name := strings.TrimSuffix(strings.TrimPrefix(hdr.Name, "./"), "/")
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Errorf("uploaded tar: %s: %v", name, err)
			}
			up.names = append(up.names, name)
			up.headers[name], up.body[name] = hdr, string(data)
		}
		io.Copy(io.Discard, r.Body)
		*uploads = append(*uploads, up)
		fmt.Fprintf(w, `{"id":%q,"type":"squashfs","length":1,"hashes":{"sha512_256":"00"}}`, up.id)
	}))
	t.Cleanup(srv.Close)
	return tarclient.NewClient(srv.URL, "key"), uploads
}

// saveLayers writes a docker save directory with the given layers.
func saveLayers(t *testing.T, gz bool, layers ...[]*tar.Header) string {
	t.Helper()
	dir := t.TempDir()
	m := &Manifest{Config: "config.json"}
	for i, hdrs := range layers {
		name := fmt.Sprintf("layer%d.tar", i)
		m.Layers = append(m.Layers, name)
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var w io.WriteCloser = f
		if gz {
			w = gzip.NewWriter(f)
		}
		tw := tar.NewWriter(w)
		for _, hdr := range hdrs {
			// the body of a file is its Uname
			h := *hdr
			body := h.Uname
			h.Uname, h.Size = "", int64(len(body))
			if h.ModTime.IsZero() {
				h.ModTime = time.Unix(1500000000, 0)
			}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(tw, body); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if gz {
			w.Close()
		}
		f.Close()
	}
	for name, v := range map[string]interface{}{
		"config.json":   map[string]interface{}{"architecture": "amd64", "os": "linux", "config": map[string]interface{}{"Entrypoint": []string{"/bin/app"}}},
		"manifest.json": []*Manifest{m},
	} {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func tfile(name, body string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Uname: body}
}
func tdir(name string) *tar.Header {
	return &tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0755}
}

// push builds saveDir and returns the one layer that was uploaded.
func push(t *testing.T, saveDir string) upload {
	t.Helper()
	tc, uploads := recordUploads(t, 0)
	if _, err := BuildFromSaveDir(tc, saveDir); err != nil {
		t.Fatal(err)
	}
	if len(*uploads) != 1 {
		t.Fatalf("%d uploads", len(*uploads))
	}
	return (*uploads)[0]
}

// EDGE-107: names that differ only in case (terminfo has E and e) are
// different files in the image. The file system of a Mac has one file for both.
func TestBuildFromSaveDirKeepsPathsThatDifferInCase(t *testing.T) {
	for _, gz := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%v", gz), func(t *testing.T) {
			up := push(t, saveLayers(t, gz,
				[]*tar.Header{
					tdir("terminfo"), tdir("terminfo/E"), tfile("terminfo/E/Eterm", "upper"),
					tdir("terminfo/e"), tfile("terminfo/e/eterm", "lower"),
					tfile("README", "v1"), tfile("readme", "r1"),
				},
				[]*tar.Header{tfile("readme", "r2"), tfile("terminfo/e/.wh.eterm", ""), tfile("terminfo/e/new", "n")},
			))
			want := map[string]string{
				"terminfo": "", "terminfo/E": "", "terminfo/E/Eterm": "upper", "terminfo/e": "", "terminfo/e/new": "n",
				"README": "v1", "readme": "r2",
			}
			if !reflect.DeepEqual(up.body, want) {
				t.Errorf("layer = %q\nwant    %q", up.body, want)
			}
			if !sort.StringsAreSorted(up.names) {
				t.Errorf("not in sorted order: %q", up.names)
			}
		})
	}
}

// A Mac also has one file for the two ways Unicode writes an accent, and it
// refuses a name that is not UTF-8.
func TestBuildFromSaveDirKeepsNamesThatAMacCannotHave(t *testing.T) {
	want := map[string]string{"caf\u00e9": "one rune", "cafe\u0301": "two runes", "latin\xe9": "no UTF-8"}
	var hdrs []*tar.Header
	for name, body := range want {
		hdrs = append(hdrs, tfile(name, body))
	}
	if up := push(t, saveLayers(t, false, hdrs)); !reflect.DeepEqual(up.body, want) {
		t.Errorf("layer = %q, want %q", up.body, want)
	}
}

// EDGE-89: the layer is named by the hash of its tar, so the same image must
// give the same tar: at another time, in another directory, by another user
// and with another compression of the layers.
func TestMergedLayerIDIsStableAcrossPushes(t *testing.T) {
	layers := [][]*tar.Header{
		{tfile("z/new/dir/file", "made without an entry for its directories"), tdir("etc"), tfile("etc/b", "b"), tfile("etc/a", "a")},
		{tfile("etc/c", "changes the time of etc"), tfile("etc/.wh.b", "")},
	}
	first := push(t, saveLayers(t, false, layers...))
	time.Sleep(1100 * time.Millisecond)
	saveDir := saveLayers(t, true, layers...)
	for _, name := range []string{"another directory", "the same directory again"} {
		up := push(t, saveDir)
		if up.id != first.id {
			t.Errorf("%s: layer %s, want %s", name, up.id, first.id)
			for _, n := range up.names {
				if a, b := first.headers[n], up.headers[n]; a == nil || !a.ModTime.Equal(b.ModTime) {
					t.Errorf("%q: %+v, first %+v", n, b, a)
				}
			}
		}
	}
	for name, hdr := range first.headers {
		if hdr.Uname != "" || hdr.Gname != "" {
			t.Errorf("%s belongs to %q %q of this machine", name, hdr.Uname, hdr.Gname)
		}
	}
}

// The owner in the container is the one of the image, not the user who runs
// the push. The user namespace of an app has 65536 ids: a higher one is
// nobody, as the kernel shows it.
func TestMergedLayerKeepsTheOwnersOfTheImage(t *testing.T) {
	own := func(h *tar.Header, uid, gid int) *tar.Header {
		h.Uid, h.Gid = uid, gid
		return h
	}
	suid := own(tfile("bin/su", "s"), 0, 42)
	suid.Mode = 04755
	up := push(t, saveLayers(t, false, []*tar.Header{
		suid, own(tdir("data"), 999, 1000), own(tfile("data/x", "x"), 65535, 65535),
		own(tfile("big", "b"), 65536, 1516583083), own(tfile("new/dir/x", "x"), 7, 7),
		own(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "data", Mode: 0777}, 5, 6),
	}))
	got := map[string]string{}
	for name, h := range up.headers {
		got[name] = fmt.Sprintf("%d:%d %o", h.Uid, h.Gid, h.Mode)
	}
	want := map[string]string{
		"bin": "0:0 755", "bin/su": "0:42 4755", "data": "999:1000 755", "data/x": "65535:65535 644",
		"big": "65534:65534 644", "new": "0:0 755", "new/dir": "0:0 755", "new/dir/x": "7:7 644", "link": "5:6 777",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("owners = %v\nwant     %v", got, want)
	}
}

// The push needs no second copy of the image: nothing is left in the save
// directory, and a layer without compression is read where it is.
func TestBuildFromSaveDirLeavesTheSaveDirectory(t *testing.T) {
	saveDir := saveLayers(t, false, []*tar.Header{tfile("a", strings.Repeat("a", 5000))})
	list := func() (names []string) {
		entries, err := os.ReadDir(saveDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	before := list()
	push(t, saveDir)
	if after := list(); !reflect.DeepEqual(after, before) {
		t.Errorf("the save directory has %v, had %v", after, before)
	}
}

// A layer that cannot be read leaves nothing behind, and it is not uploaded.
func TestBuildFromSaveDirWithABadLayer(t *testing.T) {
	saveDir := saveLayers(t, true, []*tar.Header{tfile("a", "1")}, []*tar.Header{tfile("../b", "2")})
	tc, uploads := recordUploads(t, 0)
	_, err := BuildFromSaveDir(tc, saveDir)
	if err == nil || !strings.Contains(err.Error(), "layer1.tar") || len(*uploads) != 0 {
		t.Fatalf("err = %v, %d uploads", err, len(*uploads))
	}
	entries, err := os.ReadDir(saveDir)
	if err != nil || len(entries) != 4 {
		t.Errorf("the save directory has %v, %v", entries, err)
	}
}

// A push that ends in the middle of the upload closes the layer files, so
// nothing may read them any more.
func TestTarStreamCloseWaits(t *testing.T) {
	rootfs, err := flatten(saveLayers(t, false, []*tar.Header{tfile("a", strings.Repeat("a", 3<<20))}), []string{"layer0.tar"})
	if err != nil {
		t.Fatal(err)
	}
	defer rootfs.Close()
	r, err := rootfs.openTar()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, r, 1000); err != nil {
		t.Fatal(err)
	}
	r.Close()
	select {
	case <-r.(*tarStream).done:
	default:
		t.Error("Close returned while the tar was still being made")
	}
}

// EDGE-08 and EDGE-36: the layer is made while it is sent, but tarreceive
// still learns its length before the upload, and a busy tarreceive gets the
// whole layer again.
func TestBuildFromSaveDirSendsTheLayerAgainWhenBusy(t *testing.T) {
	saveDir := saveLayers(t, false, []*tar.Header{tfile("a", strings.Repeat("a", 3<<20)), tfile("b", "b")})
	want := push(t, saveDir)
	tc, uploads := recordUploads(t, 1)
	if _, err := BuildFromSaveDir(tc, saveDir); err != nil {
		t.Fatal(err)
	}
	if len(*uploads) != 1 || (*uploads)[0].id != want.id || !reflect.DeepEqual((*uploads)[0].body, want.body) {
		t.Fatalf("%d uploads, want the whole layer again", len(*uploads))
	}
	if n := (*uploads)[0].length; n < 3<<20 || n != want.length {
		t.Errorf("Content-Length = %d, the first was %d", n, want.length)
	}
}
