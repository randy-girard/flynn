package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// Limits for what a caller who is no admin sends (CORE-90).
const (
	// maxManifest is far more than an image has: its env and its command.
	maxManifest = 16 << 20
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

// checkManifest is the manifest of a new image of app, from what a build or a
// user sent. A host reads each layer with the cluster key at the URL that the ID
// gives, so a layer is one that tarreceive stored for this app, with the length
// and the hash of then. Nothing that Flynn does not know gets into the manifest.
func (s *server) checkManifest(app string, in *ct.ImageManifest) (*ct.ImageManifest, error) {
	if len(in.Rootfs) != 1 || in.Rootfs[0] == nil {
		return nil, badInput("an image has one root file system")
	}
	from := in.Rootfs[0]
	if len(from.Layers) == 0 || len(from.Layers) > maxLayers {
		return nil, badInput("an image has between 1 and %d layers", maxLayers)
	}
	root := &ct.ImageRootfs{Platform: from.Platform}
	for _, l := range from.Layers {
		if l == nil || !layerIDPattern.MatchString(l.ID) {
			return nil, badInput("a layer is named by the SHA256 of its tar")
		}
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
		entry := *e
		entry.LinuxCapabilities = nil
		if out.Entrypoints == nil {
			out.Entrypoints = map[string]*ct.ImageEntrypoint{}
		}
		out.Entrypoints[name] = &entry
	}
	return out, nil
}

// checkUserLayer looks through the tar of a user before it is unpacked. The disk
// has room for its length once more, so what it unpacks to may not be more: a
// file with holes has a size and no bytes. The trusted.* attributes are those of
// the overlay file system of the host.
func checkUserLayer(path string) error {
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
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return badInput("the layer is not a tar: %s", err)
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
