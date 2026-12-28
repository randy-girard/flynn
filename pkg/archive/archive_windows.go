//go:build windows
// +build windows

package archive

import (
	"errors"
	"io"
)

func Unpack(decompressedArchive io.Reader, dest string, lchown bool) error {
	return errors.New("archive.Unpack is not supported on Windows")
}

func UnpackFlat(decompressedArchive io.Reader, dest string, lchown bool) error {
	return errors.New("archive.UnpackFlat is not supported on Windows")
}

func UnpackWith(decompressedArchive io.Reader, dest string, o Options) error {
	return errors.New("archive.UnpackWith is not supported on Windows")
}
