package archive

import "errors"

// ErrTooDeep is the error for a tar with more directories below each other than
// Options.MaxDepth.
var ErrTooDeep = errors.New("the directories are too deep")

// Options are for UnpackWith.
type Options struct {
	// Lchown sets the owners of the tar.
	Lchown bool
	// Flat is for UnpackFlat: a whiteout deletes what it names.
	Flat bool
	// Making is called before anything is made: for each entry with the size of
	// its content, and with 0 for each directory that is missing on the way to
	// it. A small tar can name a great many of these. An error ends the unpack,
	// which returns it.
	Making func(size int64) error
	// MaxDepth is how many directories may be below each other; 0 is no limit.
	MaxDepth int
}
