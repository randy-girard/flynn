package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
)

// CORE-90: what the layers of users take of the temp disk.

const testDisk = int64(20 << 30) // the volume of a tarreceive

func diskOf(free int64) *diskGuard {
	return &diskGuard{minFree: defaultMinFreeDisk, free: func(string) (int64, error) { return free, nil }, checkEvery: diskCheckEvery}
}

func (u *usersServer) build(app string) string {
	return u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: app, Permissions: []string{authz.PermAppWrite}}}})
}

// declares sends the start of a layer of length bytes. The answer comes after end.
func (u *usersServer) declares(token, app string, length int64) (end func() *httptest.ResponseRecorder) {
	u.t.Helper()
	started, more := make(chan struct{}, 1), make(chan struct{})
	req := httptest.NewRequest("POST", "/layer/"+strings.Repeat("c", 64)+"?app="+app, &slowBody{strings.NewReader("x"), strings.NewReader(""), started, more})
	req.ContentLength = length
	bearer(token)(req)
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() { u.ServeHTTP(rec, req); close(done) }()
	select {
	case <-started:
	case <-done:
	}
	return func() *httptest.ResponseRecorder { close(more); <-done; return rec }
}

func TestALayerHoldsNoMoreThanHasArrived(t *testing.T) {
	u := newUsersServer(t)
	u.disk = diskOf(testDisk)
	a := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	b := u.grants(u.login("b"), "b", on("app-2", authz.PermAppDeploy))
	first := u.declares(a, "app-1", 5<<30)
	body, id := layerTar(t, "a small image")
	if rec := postLayer(u.server, "/layer/"+id+"?app=app-2", body, bearer(b)); rec.Code != 200 {
		t.Errorf("another user = %d %s", rec.Code, rec.Body.String())
	}
	second := u.declares(b, "app-2", 5<<30)
	third := u.declares(u.build("app-3"), "app-3", 5<<30)
	for name, end := range map[string]func() *httptest.ResponseRecorder{"first": first, "second": second, "of the build": third} {
		// All were taken: they are not the tar that they say.
		if rec := end(); rec.Code != 500 {
			t.Errorf("the %s big layer = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if n := u.disk.outstandingBytes(); n != 0 {
		t.Errorf("%d bytes are still reserved", n)
	}
}

func TestALayerThatNeverFitsIsNotSentAgain(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	build := u.build("app-1")
	for name, tc := range map[string]struct {
		token  string
		length int64
		want   int
	}{
		"half of the disk, twice":  {user, 5 << 30, 500},
		"a user with more":         {user, 5<<30 + 1, 507},
		"a build with the same":    {build, 5<<30 + 1, 500},
		"a build with all of it":   {build, 19 << 29, 500},
		"a build with too much":    {build, 19<<29 + 1, 507},
		"a user with the build's":  {user, 19 << 29, 507},
		"nobody has so much space": {user, 30 << 30, 507},
	} {
		u.disk = diskOf(testDisk)
		rec := u.declares(tc.token, "app-1", tc.length)()
		if rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body.String(), tc.want)
		}
		if tc.want == 507 && (rec.Header().Get("Retry-After") != "" || strings.Contains(rec.Body.String(), `"retry":true`)) {
			t.Errorf("%s is to be sent again: %s", name, rec.Body.String())
		}
	}
}

// onDisk is what the files below dir take, themselves included.
func onDisk(t *testing.T, dir string) (used int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		used += info.Sys().(*syscall.Stat_t).Blocks * 512
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return used
}

// filesTar is a tar of n files with size bytes. With dirs each is in directories of its own,
// which have no entry.
func filesTar(t *testing.T, n, size int, dirs string) ([]byte, string) {
	t.Helper()
	var entries []*tar.Header
	for i := range n {
		entries = append(entries, &tar.Header{Name: fmt.Sprintf("%d", i) + dirs, Typeflag: tar.TypeReg, Size: int64(size)})
	}
	return tarOf(t, entries...)
}

// A tar has 512 bytes for a file that takes a block of the disk, and none for the directories
// that it only names on the way to a file.
func TestTheFilesOfALayerAreCounted(t *testing.T) {
	u := newUsersServer(t)
	u.tempDir = t.TempDir()
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	for name, tc := range map[string]struct {
		files, size int
		dirs        string
		auth        func(*http.Request)
		want        int
	}{
		"files of one byte":            {3000, 1, "", bearer(user), 200},
		"some directories":             {200, 1, strings.Repeat("/a", 9), bearer(user), 200},
		"many directories":             {200, 1, strings.Repeat("/a", 200), bearer(user), 400},
		"deep ones":                    {1, 1, strings.Repeat("/a", 300), bearer(user), 400},
		"deep ones of an admin":        {1, 1, strings.Repeat("/a", 300), clusterKey, 200},
		"many directories of an admin": {100, 1, strings.Repeat("/a", 200), clusterKey, 200},
	} {
		t.Run(name, func(t *testing.T) {
			u.up.urls = nil
			var used, held, written int64
			u.squash = func(src, dst string) error {
				used, held, written = onDisk(t, src), testHeld(u.disk), u.disk.written
				return fakeSquash(src, dst)
			}
			body, id := filesTar(t, tc.files, tc.size, tc.dirs)
			rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, tc.auth)
			if rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == 200 && used > held {
				t.Errorf("a tar of %d bytes takes %d of the disk, %d are counted", len(body), used, held)
			}
			// The tar is gone, and a user has room for the image in its place.
			if want := int64(tc.files) * (diskSize(int64(tc.size)) + blockSize*int64(strings.Count(tc.dirs, "/"))); tc.want == 200 && (written != want || !strings.Contains(name, "admin") && held < want+int64(len(body))) {
				t.Errorf("%d bytes are written and %d held, want %d and the size of the tar, %d", written, held, want, len(body))
			}
			if tc.want != 200 && len(u.up.list()) != 0 {
				t.Errorf("stored %v", u.up.list())
			}
			if left, _ := os.ReadDir(u.tempDir); len(left) != 0 || testHeld(u.disk) != 0 {
				t.Errorf("%v is left, and %d bytes are counted", left, testHeld(u.disk))
			}
		})
	}
}

// growing is a disk that has less free space with each byte of the layers.
func growing(size int64) *diskGuard {
	g := diskOf(0)
	g.free = func(string) (int64, error) { return size - g.written, nil }
	return g
}

func TestTheLayersOfAUserGrow(t *testing.T) {
	g := growing(testDisk)
	chunk := make([]byte, 1<<20)
	layer := func(user string, length int64) *reservation {
		t.Helper()
		r, err := g.reserve("", length, user)
		if err != nil {
			t.Fatalf("%s: %v", user, err)
		}
		return r
	}
	write := func(r *reservation, n int64) error {
		for w := r.writer(io.Discard); n > 0; n -= int64(len(chunk)) {
			if _, err := w.Write(chunk); err != nil {
				return err
			}
		}
		return nil
	}
	refused := func(err error, busy bool) {
		t.Helper()
		var de *diskError
		if !errors.As(err, &de) || de.busy != busy {
			t.Fatalf("%v, busy should be %v", err, busy)
		}
	}
	holds := func(want, step int64) {
		t.Helper()
		if n := testHeld(g); n < want || n > want+step {
			t.Fatalf("%d MiB are held, want %d", n>>20, want>>20)
		}
	}

	a := layer("a", 5<<30)
	holds(0, diskStep)
	if err := write(a, 1<<30); err != nil {
		t.Fatal(err)
	}
	holds(2<<30, diskStep)
	if err := write(a, 4<<30); err != nil {
		t.Fatal(err)
	}
	holds(10<<30, 0) // half of the disk
	_, err := g.reserve("", 1, "a")
	refused(err, true)
	_, err = g.reserve("", 5<<30, "b") // it fits when a is done
	refused(err, true)
	b := layer("b", 2<<30)
	if err := write(b, 2<<30); err != nil {
		t.Fatal(err)
	}
	holds(14<<30, 0)
	_, err = g.reserve("", 200<<20, "c") // the users have three quarters
	refused(err, true)
	build := layer("", 2<<30)
	holds(18<<30, 0)
	build.release()

	// The tar goes when the files are there, and the image takes its place.
	if err := a.file(5 << 30); err != nil {
		t.Fatal(err)
	}
	holds(14<<30, 0)
	refused(a.file(1<<20), true)
	a.wrote(-5 << 30)
	holds(14<<30, 0)
	a.release()
	holds(4<<30, 0)

	// Files that take more than the tar said, until the disk is full.
	c := layer("c", 5<<30)
	if err := b.file(4 << 30); err != nil {
		t.Fatal(err)
	}
	if err := write(c, 3<<30); err != nil {
		t.Fatal(err)
	}
	refused(write(c, 2<<30), true)
	refused(b.file(3<<30), true)
	b.release()
	if err := write(c, 512<<20); err != nil {
		t.Fatal(err)
	}
	c.release()

	d := layer("d", 5<<30)
	if err := write(d, 5<<30); err != nil {
		t.Fatal(err)
	}
	if err := d.file(5<<30 - 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := d.file(1 << 20); err != nil { // the last bytes of its half
		t.Fatal(err)
	}
	refused(d.file(1), false) // more than half, with nobody else
	d.release()

	e := layer("e", 50<<20)
	if err := write(e, 50<<20); err != nil {
		t.Fatal(err)
	}
	holds(100<<20, 0) // twice the tar and not a whole step more
	// Something else fills the disk while the files are unpacked.
	g.free = func(string) (int64, error) { return g.minFree - 1, nil }
	refused(e.file(diskCheckEvery-e.unchecked), false)
	e.release()
	if g.outstanding != 0 || g.written != 0 || g.allUsers != 0 || len(g.users) != 0 {
		t.Errorf("left: %d reserved, %d written, %d of users, %v", g.outstanding, g.written, g.allUsers, g.users)
	}
}

// The layers in progress take the free space, and are gone soon: that is no reason to say that a
// layer never fits.
func TestADiskInUseIsNotAFullOne(t *testing.T) {
	g := growing(testDisk)
	first, err := g.reserve("", 9<<30, "")
	if err != nil {
		t.Fatal(err)
	}
	w := first.writer(io.Discard)
	for chunk, n := make([]byte, 1<<20), 0; n < 9<<10; n++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	for name, user := range map[string]string{"a build": "", "a user": "a"} {
		var de *diskError
		if _, err := g.reserve("", 5<<30, user); !errors.As(err, &de) || !de.busy {
			t.Errorf("%s: %v", name, err)
		}
	}
	first.release()
	for name, user := range map[string]string{"a build": "", "a user": "a"} {
		r, err := g.reserve("", 5<<30, user)
		if err != nil {
			t.Fatalf("%s afterwards: %v", name, err)
		}
		r.release()
	}
}

func TestALayerHasALimitOfFiles(t *testing.T) {
	u := newUsersServer(t)
	u.userLayer.files = 20
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	link := func(name string, typ byte, to string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: typ, Linkname: to}
	}
	for name, tc := range map[string]struct {
		make func() ([]byte, string)
		auth func(*http.Request)
		want int
	}{
		"at the limit":               {func() ([]byte, string) { return filesTar(t, 20, 0, "") }, bearer(user), 200},
		"one more":                   {func() ([]byte, string) { return filesTar(t, 21, 0, "") }, bearer(user), 400},
		"an admin":                   {func() ([]byte, string) { return filesTar(t, 21, 0, "") }, clusterKey, 200},
		"directories it only names":  {func() ([]byte, string) { return filesTar(t, 6, 0, "/a/b/c") }, bearer(user), 400},
		"a path that no host opens":  {func() ([]byte, string) { return tarOf(t, link("a", tar.TypeSymlink, strings.Repeat("a/", 2100))) }, bearer(user), 400},
		"a name that no host opens":  {func() ([]byte, string) { return tarOf(t, link(strings.Repeat("a/../", 1000)+"a", tar.TypeReg, "")) }, bearer(user), 400},
		"a link to such a path once": {func() ([]byte, string) { return tarOf(t, link("a", tar.TypeSymlink, strings.Repeat("a/", 400))) }, bearer(user), 200},
	} {
		t.Run(name, func(t *testing.T) {
			body, id := tc.make()
			if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, tc.auth); rec.Code != tc.want {
				t.Errorf("%d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

func testHeld(g *diskGuard) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.outstanding + g.written
}

// A tar with too many entries is refused before any of them is made.
func TestTheFilesOfALayerAreCountedFirst(t *testing.T) {
	u := newUsersServer(t)
	u.userLayer.files = 20
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	var entries []*tar.Header
	for i := range 21 {
		entries = append(entries, &tar.Header{Name: fmt.Sprint(i), Typeflag: tar.TypeReg})
	}
	body, id := tarOf(t, append(entries, xattr("trusted.overlay.redirect"))...)
	if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, bearer(user)); rec.Code != 400 || !strings.Contains(rec.Body.String(), "more than 20 files") {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
}
