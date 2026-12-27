package archive

import (
	"archive/tar"
	"bufio"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Tree is the file tree that the layers of a Docker image give, the one that
// UnpackFlat makes in a directory, but only as an index: names, owners, modes
// and times are in memory, the contents stay in the layer files. So the
// result does not depend on the machine: names that differ only in case stay
// apart on a Mac, and the owners are the ones of the image (EDGE-107).
//
// A Tree that returned an error from AddLayer must not be used any more.
type Tree struct {
	root *node
	// spool holds the contents that cannot be read from a layer file, up to
	// the offset spooled.
	spool   *os.File
	spooled int64
}

// node is a file of the tree. A hard link is a second name of the same node.
type node struct {
	typ          byte
	mode         int64
	uid, gid     int
	mtime        time.Time
	link         string // of a symlink
	major, minor int64
	children     map[string]*node // of a directory
	linked       bool             // more than one name

	// the content of a regular file
	src       io.ReaderAt
	off, size int64
}

func newDir() *node {
	// a directory that no layer describes: the same on every machine
	return &node{typ: tar.TypeDir, mode: 0755, mtime: time.Unix(0, 0), children: map[string]*node{}}
}

// NewTree returns an empty tree. The contents of compressed layers go to
// spool; it and the layer files must stay open as long as the tree is used.
func NewTree(spool *os.File) *Tree {
	return &Tree{root: newDir(), spool: spool}
}

// level is one step of a path without symlinks.
type level struct {
	name string
	node *node
}

// walk looks names up from the root the way the kernel does in a container:
// an absolute symlink target starts again at the root, and ".." stops there.
// The last component is followed too. With create, missing directories are
// made.
func (t *Tree) walk(names []string, create bool) ([]level, error) {
	var stack []level
	pending := names
	links := 0
	for len(pending) > 0 {
		cur := t.root
		if n := len(stack); n > 0 {
			cur = stack[n-1].node
		}
		if cur.typ != tar.TypeDir {
			return nil, syscall.ENOTDIR
		}
		c := pending[0]
		pending = pending[1:]
		switch c {
		case ".":
			continue
		case "..":
			if n := len(stack); n > 0 {
				stack = stack[:n-1]
			}
			continue
		}
		next := cur.children[c]
		if next == nil {
			if !create {
				return nil, syscall.ENOENT
			}
			next = newDir()
			cur.children[c] = next
		}
		if next.typ != tar.TypeSymlink {
			stack = append(stack, level{c, next})
			continue
		}
		if links++; links > maxSymlinks {
			return nil, syscall.ELOOP
		}
		if strings.HasPrefix(next.link, "/") {
			stack = nil
		}
		pending = append(splitPath(next.link), pending...)
	}
	return stack, nil
}

// dir returns the directory name.
func (t *Tree) dir(name string, create bool) (*node, error) {
	stack, err := t.walk(splitPath(name), create)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	if len(stack) == 0 {
		return t.root, nil
	}
	d := stack[len(stack)-1].node
	if d.typ != tar.TypeDir {
		return nil, &os.PathError{Op: "open", Path: name, Err: syscall.ENOTDIR}
	}
	return d, nil
}

// Resolve follows every symlink of the path p, the last component too, and
// returns the absolute path in the image and whether it is a directory. The
// error of a missing name is os.ErrNotExist, the one of a loop ELOOP.
func (t *Tree) Resolve(p string) (resolved string, dir bool, err error) {
	stack, err := t.walk(splitPath(p), false)
	if err != nil {
		return "", false, &os.PathError{Op: "resolve", Path: p, Err: err}
	}
	if len(stack) == 0 {
		return "/", true, nil
	}
	for _, l := range stack {
		resolved += "/" + l.name
	}
	return resolved, stack[len(stack)-1].node.typ == tar.TypeDir, nil
}

// AddLayer applies the next layer, an uncompressed tar. The contents of a
// layer that is a file are read from there later; those of any other reader
// are copied to the spool file.
func (t *Tree) AddLayer(r io.Reader) error {
	file, _ := r.(*os.File)
	spool := bufio.NewWriterSize(io.NewOffsetWriter(t.spool, t.spooled), 256*1024)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return spool.Flush()
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := entryName(hdr.Name, "/")
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		hdr.Name = name
		n, err := t.addEntry(hdr)
		if err != nil {
			return err
		}
		if n == nil || n.typ != tar.TypeReg || hdr.Typeflag == tar.TypeLink {
			continue
		}
		n.size = hdr.Size
		if file != nil && !sparse(hdr) {
			// the reader has read the header and nothing of the content
			if n.off, err = file.Seek(0, io.SeekCurrent); err != nil {
				return err
			}
			n.src = file
			continue
		}
		n.src, n.off = t.spool, t.spooled
		written, err := io.Copy(spool, tr)
		if err != nil {
			return err
		}
		t.spooled += written
	}
}

// sparse reports whether the content of the entry is not in the layer as it
// is: the tar has only the parts that are not zero.
func sparse(hdr *tar.Header) bool {
	for k := range hdr.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// addEntry applies one entry of a layer with the rules of unpack and
// flatWhiteoutConverter, and returns the node it made or changed, nil for a
// whiteout.
func (t *Tree) addEntry(hdr *tar.Header) (*node, error) {
	d, err := t.dir(path.Dir(hdr.Name), true)
	if err != nil {
		return nil, fmt.Errorf("archive: %s: %w", hdr.Name, err)
	}
	base := path.Base(hdr.Name)
	old := d.children[base]
	if old != nil && old.typ == tar.TypeDir && hdr.Typeflag == tar.TypeDir {
		old.describe(hdr)
		return old, nil
	}
	delete(d.children, base)

	switch {
	case base == whiteoutOpaqueDir:
		d.children = map[string]*node{}
		return nil, nil
	case strings.HasPrefix(base, whiteoutPrefix):
		// also .wh..wh.plnk of AUFS: it removes nothing, no file has that name
		name, err := whiteoutName(base)
		if err != nil {
			return nil, err
		}
		delete(d.children, name)
		return nil, nil
	}

	n := &node{typ: hdr.Typeflag}
	n.describe(hdr)
	switch hdr.Typeflag {
	case tar.TypeDir:
		n.children = map[string]*node{}
	case tar.TypeReg:
	case tar.TypeSymlink:
		n.link = hdr.Linkname
	case tar.TypeBlock, tar.TypeChar, tar.TypeFifo:
		n.major, n.minor = hdr.Devmajor, hdr.Devminor
	case tar.TypeLink:
		// the link has the owner, mode and times of its target
		if n, err = t.linkTarget(hdr.Linkname); err != nil {
			return nil, fmt.Errorf("archive: hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
		}
		n.linked = true
	default:
		return nil, fmt.Errorf("unhandled tar header type %d", hdr.Typeflag)
	}
	d.children[base] = n
	return n, nil
}

// linkTarget finds the file that a hard link names, an earlier entry. A
// symlink there is not followed, as link(2) does not.
func (t *Tree) linkTarget(name string) (*node, error) {
	target, err := entryName(name, "/")
	if err != nil {
		return nil, err
	}
	d, err := t.dir(path.Dir(target), false)
	if err != nil {
		return nil, err
	}
	n := d.children[path.Base(target)]
	if n == nil {
		return nil, syscall.ENOENT
	}
	if n.typ == tar.TypeDir {
		return nil, syscall.EPERM
	}
	return n, nil
}

func (n *node) describe(hdr *tar.Header) {
	n.mode = hdr.Mode & 07777
	n.uid, n.gid = hdr.Uid, hdr.Gid
	// squashfs has whole seconds
	n.mtime = time.Unix(hdr.ModTime.Unix(), 0)
}

// WriteTar writes the tree as one tar. Every directory comes before its
// content, names are in sorted order, and nothing in it comes from this
// machine: the same image gives the same bytes. Extended attributes are left
// out. It can run more than once at the same time.
func (t *Tree) WriteTar(w io.Writer) error {
	bw := bufio.NewWriterSize(w, 256*1024)
	tw := &treeWriter{Writer: tar.NewWriter(bw), names: map[*node]string{}, buf: make([]byte, 256*1024)}
	if err := tw.dir(t.root, ""); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return bw.Flush()
}

type treeWriter struct {
	*tar.Writer
	names map[*node]string // the first name of a file that has more than one
	buf   []byte
}

func (w *treeWriter) dir(d *node, prefix string) error {
	names := make([]string, 0, len(d.children))
	for name := range d.children {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		n := d.children[name]
		if err := w.node(n, prefix+name); err != nil {
			return fmt.Errorf("archive: %s%s: %w", prefix, name, err)
		}
		if n.typ == tar.TypeDir {
			if err := w.dir(n, prefix+name+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *treeWriter) node(n *node, name string) error {
	hdr := &tar.Header{
		Typeflag: n.typ,
		Name:     name,
		Mode:     n.mode,
		Uid:      containerID(n.uid),
		Gid:      containerID(n.gid),
		ModTime:  n.mtime,
	}
	switch n.typ {
	case tar.TypeDir:
		hdr.Name += "/"
	case tar.TypeSymlink:
		hdr.Linkname = n.link
	case tar.TypeBlock, tar.TypeChar:
		hdr.Devmajor, hdr.Devminor = n.major, n.minor
	case tar.TypeReg:
		if first, ok := w.names[n]; ok {
			hdr.Typeflag, hdr.Linkname = tar.TypeLink, first
			return w.WriteHeader(hdr)
		}
		if n.linked {
			w.names[n] = name
		}
		hdr.Size = n.size
	}
	if err := w.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Size == 0 {
		return nil
	}
	written, err := io.CopyBuffer(struct{ io.Writer }{w.Writer}, io.NewSectionReader(n.src, n.off, n.size), w.buf)
	if err == nil && written != n.size {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// containerID is the owner id for the container of an app. Its user namespace
// has 65536 ids; the kernel shows any other id as 65534 (nobody), but then not
// even root in the container may write the file.
func containerID(id int) int {
	if id < 0 || id > 65535 {
		return 65534
	}
	return id
}
