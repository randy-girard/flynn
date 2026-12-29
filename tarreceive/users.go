package main

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/archive"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/uploadlimit"
)

// Limits for what a caller who is no admin sends (CORE-90).
const (
	// maxManifest is far more than an image has: its env, its command and about
	// 200 bytes for each layer. An admin may send maxAdminManifest.
	maxManifest      = 1 << 20
	maxAdminManifest = 16 << 20
	// maxManifests is how many manifests are taken at a time, and
	// maxUserManifests how many of one user, or of the builds of one app.
	maxManifests     = 16
	maxUserManifests = 2
	// maxLayers is as in Docker. A host mounts all of them at once.
	maxLayers = 127
	// maxUserUploads is how many layers one user sends at a time. docker:push
	// sends one.
	maxUserUploads = 2
)

func badRequest(w http.ResponseWriter, msg string) { refuse(w, http.StatusBadRequest, msg) }

// badInput is answered with 400 and its message.
func badInput(format string, args ...interface{}) error {
	return httphelper.JSONError{Code: httphelper.ValidationErrorCode, Message: fmt.Sprintf(format, args...)}
}

// sentManifest is what of the manifest of a build or a user is used. A small
// JSON object of the full type takes 20 times its length in memory.
type sentManifest struct {
	Rootfs []struct {
		Platform *ct.ImagePlatform `json:"platform"`
		Layers   []struct {
			ID string `json:"id"`
		} `json:"layers"`
	} `json:"rootfs"`
	Entrypoints map[string]*ct.ImageEntrypoint `json:"entrypoints"`
}

// readManifest is the manifest that a build or a user sends. It answers the
// request itself when it returns false.
func (s *server) readManifest(w http.ResponseWriter, r *http.Request) (*sentManifest, bool) {
	idle := uploadlimit.NewIdleBody(w, r.Body, s.idleTimeout)
	defer idle.Done()
	data, err := io.ReadAll(http.MaxBytesReader(w, idle, maxManifest))
	if idle.TimedOut() {
		s.bodyIdle(w)
		return nil, false
	}
	if err == nil {
		// One at a time: until the checks it takes more memory than it has bytes.
		s.decoding.Lock()
		defer s.decoding.Unlock()
		in := &sentManifest{}
		if err = json.Unmarshal(data, in); err == nil {
			err = in.check()
		}
		if err == nil {
			return in, true
		}
	}
	manifestError(w, err, maxManifest)
	return nil, false
}

func manifestError(w http.ResponseWriter, err error, limit int) {
	if e := new(http.MaxBytesError); errors.As(err, &e) {
		refuse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the manifest of an image can have at most %d MiB", limit>>20))
		return
	}
	httphelper.Error(w, err)
}

func (in *sentManifest) check() error {
	if len(in.Rootfs) != 1 {
		return badInput("an image has one root file system")
	}
	if n := len(in.Rootfs[0].Layers); n == 0 || n > maxLayers {
		return badInput("an image has between 1 and %d layers", maxLayers)
	}
	for _, l := range in.Rootfs[0].Layers {
		if !layerIDPattern.MatchString(l.ID) {
			return badInput("a layer is named by the SHA256 of its tar")
		}
	}
	return nil
}

// checkManifest is the manifest of a new image of app, from what a build or a
// user sent. A host reads each layer with the cluster key at the URL that the ID
// gives, so a layer is one that tarreceive stored for this app, with the length
// and the hash of then. Nothing that Flynn does not know gets into the manifest.
func (s *server) checkManifest(app string, in *sentManifest) (*ct.ImageManifest, error) {
	root := &ct.ImageRootfs{Platform: in.Rootfs[0].Platform}
	for _, l := range in.Rootfs[0].Layers {
		stored, err := s.fetchLayer(app, l.ID)
		if errors.Is(err, ct.ErrNotFound) {
			return nil, badInput("layer %s was not sent for this app", l.ID)
		}
		if err != nil {
			return nil, err
		}
		root.Layers = append(root.Layers, stored)
	}
	out := &ct.ImageManifest{Type: ct.ImageManifestTypeV1, Rootfs: []*ct.ImageRootfs{root}}
	for name, e := range in.Entrypoints {
		if e == nil {
			continue
		}
		e.LinuxCapabilities = nil
		if out.Entrypoints == nil {
			out.Entrypoints = map[string]*ct.ImageEntrypoint{}
		}
		out.Entrypoints[name] = e
	}
	return out, nil
}

// layerLimits is what the layer of a user may become. A layer over it is one that
// an admin has to push.
type layerLimits struct {
	files int64 // with directories and links
	depth int   // directories below each other
	// The files take at most times the size of the tar and more bytes of the disk.
	times, more int64
}

// defaultLayerLimits: the largest images have some 100,000 files, and mksquashfs
// takes 350 MB of memory for a million. A tar has at least 512 bytes for a file and
// 1024 for one that is not empty, which are one and two blocks of the disk. So a
// tar that names what it has is never over 8 times its size.
var defaultLayerLimits = layerLimits{files: 1000000, depth: 256, times: 2 * blockSize / 1024, more: 16 << 20}

const (
	// blockSize is what the smallest file and each directory take of the disk.
	blockSize = 4096
	// maxPath is the longest path that Linux opens.
	maxPath = 4096
)

// diskSize is what a file with size bytes takes: its blocks and one for the rest.
func diskSize(size int64) int64 { return (size+blockSize-1)/blockSize*blockSize + blockSize }

// unpack unpacks the tar at path into dir. space hears of everything that it makes.
func (s *server) unpack(path, dir string, flat, user bool, space *reservation) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	l := s.userLayer
	o := archive.Options{Lchown: true, Flat: flat}
	if user {
		o.MaxDepth = l.depth
	}
	var files, made int64
	o.Making = func(size int64) error {
		files++
		made += diskSize(size)
		if user && files > l.files {
			return tooManyFiles(l)
		}
		if user && made > l.times*info.Size()+l.more {
			return badInput("the files of the layer take more than %d times the size of its tar: it names many directories that it has no entry for", l.times)
		}
		return space.file(diskSize(size))
	}
	err = archive.UnpackWith(f, dir, o)
	if errors.Is(err, archive.ErrTooDeep) {
		return badInput("the layer has more than %d directories below each other", l.depth)
	}
	if e := (httphelper.JSONError{}); errors.As(err, &e) {
		return e
	}
	return err
}

func tooManyFiles(l layerLimits) error {
	return badInput("the layer has more than %d files; an administrator can push the image", l.files)
}

// checkUserLayer looks through the tar of a user before it is unpacked. A file with
// holes has a size and no bytes, so together the files may not be larger than the
// tar. The trusted.* attributes are those of the overlay file system of the host.
func (s *server) checkUserLayer(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	left := info.Size()
	var files int64
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return badInput("the layer is not a tar: %s", err)
		}
		if files++; files > s.userLayer.files {
			return tooManyFiles(s.userLayer)
		}
		if len(h.Name) > maxPath || len(h.Linkname) > maxPath {
			return badInput("the layer has a path of more than %d bytes", maxPath)
		}
		if left -= h.Size; left < 0 || h.Size < 0 {
			return badInput("the layer has files that are larger than its tar")
		}
		for k := range h.PAXRecords {
			if strings.HasPrefix(k, "SCHILY.xattr.trusted.") {
				return badInput("file %q of the layer has the attribute %s, which is for the host", h.Name, strings.TrimPrefix(k, "SCHILY.xattr."))
			}
		}
	}
}

// userUploads counts the layers that users send.
type userUploads struct {
	mu    sync.Mutex
	all   int
	users map[string]int
}

// half is what users together may take of n slots, so that the builds and the
// admins always find one.
func half(n int) int { return max(1, n/2) }

// setConcurrency is how many layers unpack at once; 0 is no limit.
func (s *server) setConcurrency(n int64) {
	s.sem, s.userSem = nil, nil
	if n > 0 {
		s.sem, s.userSem = make(chan struct{}, n), make(chan struct{}, half(int(n)))
	}
}

// userSlot takes one of the upload slots of users. It answers the request itself
// when it returns false; the client tries again.
func (s *server) userSlot(w http.ResponseWriter, user string) (func(), bool) {
	u := &s.users
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.users[user] >= maxUserUploads {
		refuse(w, http.StatusServiceUnavailable, fmt.Sprintf("you are already sending %d layers; try again when one is done", maxUserUploads))
		return nil, false
	}
	if n := cap(s.uploads); n > 0 && u.all >= half(n) {
		refuse(w, http.StatusServiceUnavailable, fmt.Sprintf("tarreceive is already receiving %d layers of users, half of MAX_CONCURRENT_UPLOADS=%d; try again shortly", u.all, n))
		return nil, false
	}
	if u.users == nil {
		u.users = map[string]int{}
	}
	u.users[user]++
	u.all++
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.users[user]--; u.users[user] == 0 {
			delete(u.users, user)
		}
		u.all--
	}, true
}
