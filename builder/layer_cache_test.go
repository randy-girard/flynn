package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestCachedLayerFromFilesRequiresSquashfs(t *testing.T) {
	dir := t.TempDir()
	id := "abc123"
	squashfs := filepath.Join(dir, id+".squashfs")
	config := filepath.Join(dir, id+".json")
	layer := &ct.ImageLayer{ID: id, Length: 4096, Type: ct.ImageLayerTypeSquashfs}
	raw, err := json.Marshal(layer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, raw, 0644); err != nil {
		t.Fatal(err)
	}

	got, err := cachedLayerFromFiles(squashfs, config)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("json-only cache must be a miss, got %+v", got)
	}

	if err := os.WriteFile(squashfs, make([]byte, 4096), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = cachedLayerFromFiles(squashfs, config)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != id || got.Length != 4096 {
		t.Fatalf("complete cache hit = %+v", got)
	}

	if err := os.WriteFile(squashfs, make([]byte, 8), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = cachedLayerFromFiles(squashfs, config)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("size mismatch must be a miss, got %+v", got)
	}
}

// flynn-host removes a squashfs without a sidecar from the layer cache every
// 15 minutes, also while the builder copies one there. The release then lists
// a layer whose blob is gone.
func TestStoreLayerIsNeverWithoutItsSidecar(t *testing.T) {
	b := &Builder{layerCacheDir: t.TempDir()}
	const id, blob = "layer", "a squashfs"
	hostCleanup := func() {
		if _, err := os.Stat(b.layerConfigPath(id)); os.IsNotExist(err) {
			os.Remove(b.layerPath(id))
		}
	}
	src := &hookReader{r: strings.NewReader(blob), hook: hostCleanup}
	if _, err := b.storeLayer(id, src, int64(len(blob))); err != nil {
		t.Fatal(err)
	}
	layer, err := cachedLayerFromFiles(b.layerPath(id), b.layerConfigPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if layer == nil || layer.Length != int64(len(blob)) {
		t.Fatalf("the cache has no usable layer: %+v", layer)
	}
	entries, err := os.ReadDir(b.layerCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("the cache holds %v, want the squashfs and its sidecar", entries)
	}
}

// A copy that breaks off leaves no blob under the layer's name.
func TestStoreLayerLeavesNoPartOfALayer(t *testing.T) {
	b := &Builder{layerCacheDir: t.TempDir()}
	src := io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errors.New("disk gone")))
	if _, err := b.storeLayer("layer", src, 100); err == nil {
		t.Fatal("no error for a broken copy")
	}
	entries, err := os.ReadDir(b.layerCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the cache holds %v after a broken copy", entries)
	}
}

type hookReader struct {
	r    io.Reader
	hook func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	h.hook()
	return h.r.Read(p)
}
