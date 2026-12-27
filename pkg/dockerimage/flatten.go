package dockerimage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/randy-girard/flynn/pkg/archive"
)

// flatRootfs is the root file system of an image as one tree, without a
// directory for it on this machine (EDGE-107). The tar of it is made twice,
// for its hash and for the upload, and is never on the disk.
type flatRootfs struct {
	*archive.Tree
	files []io.Closer
	spool *os.File
}

// flatten applies the layers of a docker save directory. Layers without
// compression are read where they are; the contents of the others go to a
// temporary file in saveDir. Close removes it.
func flatten(saveDir string, layers []string) (_ *flatRootfs, err error) {
	spool, err := os.CreateTemp(saveDir, "contents")
	if err != nil {
		return nil, err
	}
	r := &flatRootfs{Tree: archive.NewTree(spool), spool: spool}
	defer func() {
		if err != nil {
			r.Close()
		}
	}()
	for _, path := range layers {
		f, err := openLayer(filepath.Join(saveDir, path))
		if err != nil {
			return nil, fmt.Errorf("error opening docker layer %s: %s", path, err)
		}
		r.files = append(r.files, f)
		if err := r.AddLayer(f); err != nil {
			return nil, fmt.Errorf("error applying docker layer %s: %s", path, err)
		}
	}
	return r, nil
}

func (r *flatRootfs) Close() error {
	for _, f := range r.files {
		f.Close()
	}
	r.spool.Close()
	return os.Remove(r.spool.Name())
}

// layerID returns the id of the layer, the SHA-256 of its tar, and the
// length of the tar.
func (r *flatRootfs) layerID() (id string, size int64, err error) {
	hash := sha256.New()
	var n counter
	if err := r.WriteTar(io.MultiWriter(hash, &n)); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), int64(n), nil
}

type counter int64

func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}

// openTar starts the tar from its beginning.
func (r *flatRootfs) openTar() (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	s := &tarStream{PipeReader: pr, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		pw.CloseWithError(r.WriteTar(pw))
	}()
	return s, nil
}

type tarStream struct {
	*io.PipeReader
	done chan struct{}
}

// Close ends the stream, also in the middle, and returns when nothing reads
// the layer files any more.
func (s *tarStream) Close() error {
	err := s.PipeReader.Close()
	<-s.done
	return err
}
