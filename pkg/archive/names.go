package archive

import (
	"fmt"
	"path"
	"strings"
)

// maxSymlinks is how many symlinks one lookup follows, the limit Linux
// applies (ELOOP after 40).
const maxSymlinks = 40

// splitPath splits a path inside the root (or a symlink target) into its
// components.
func splitPath(p string) []string {
	var out []string
	for _, c := range strings.Split(p, "/") {
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// entryName turns a tar entry name into a clean path relative to the root:
// an absolute name is taken from the root ("/etc/x" is etc/x), a name that
// leaves the root with ".." is refused. The root itself is ".".
func entryName(name, dest string) (string, error) {
	n := path.Clean(name)
	if path.IsAbs(n) {
		// Clean already dropped any ".." right after the "/"
		n = strings.TrimLeft(n, "/")
		if n == "" {
			n = "."
		}
	} else if n == ".." || strings.HasPrefix(n, "../") {
		return "", fmt.Errorf("archive: %q is outside of %q", name, dest)
	}
	return n, nil
}
