package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// withStdin runs fn as the end of a pipe that brings data.
func withStdin(t *testing.T, data []byte, fn func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old; r.Close() }()
	go func() {
		w.Write(data)
		w.Close()
	}()
	fn()
}

// EDGE-92: when the pre-receive hook refuses a push (a submodule it may not fetch, a tree
// that cannot be unpacked), nothing comes. A build of that ran for nothing, and its errors
// hid the reason.
func TestRefusedArchiveStartsNoBuild(t *testing.T) {
	defer cleanupBuildInput()
	app := &ct.App{ID: "app", Name: "app"}
	withStdin(t, nil, func() {
		err := prepareReceiveManifest(app, map[string]string{}, "rev", nil)
		if !errors.Is(err, errNoArchive) {
			t.Fatalf("err=%v, want %v", err, errNoArchive)
		}
		if buildInput != nil {
			t.Fatal("a build could start")
		}
		if msg := exitMessage(err); msg != "" {
			t.Fatalf("%q follows the reason that the hook printed", msg)
		}
	})
	if msg := exitMessage(errors.New("no host")); msg != "ERROR: no host" {
		t.Fatalf("message %q", msg)
	}

	// A tree without a file is an archive.
	var empty bytes.Buffer
	tar.NewWriter(&empty).Close()
	withStdin(t, empty.Bytes(), func() {
		if err := prepareReceiveManifest(app, map[string]string{}, "rev", nil); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(archiveReader())
		if err != nil || !bytes.Equal(got, empty.Bytes()) {
			t.Fatalf("the build gets %d bytes of %d, %v", len(got), empty.Len(), err)
		}
	})
}
