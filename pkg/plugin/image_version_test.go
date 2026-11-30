package plugin

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func imageVersionManifest(imageVersion int, actions ...CLIAction) *Manifest {
	return &Manifest{
		Name:         "cache",
		Kind:         KindResourceProvider,
		Provider:     &Provider{Name: "cache", URL: "http://cache.discoverd/clusters"},
		App:          AppSpec{Processes: map[string]ct.ProcessType{"web": {}}},
		ImageVersion: imageVersion,
		CLI: &CLI{
			Command:     "cache",
			ResourceEnv: "FLYNN_CACHE",
			Actions:     actions,
		},
	}
}

// NEW-54: an action that runs in the resource's image can name the oldest
// image it works with. The manifest must say which image version its own
// image is, and an action cannot ask for more than that.
func TestManifestValidatesMinImageVersion(t *testing.T) {
	client := CLIAction{Name: "client", Args: []string{"/bin/cache-cli"}, MinImageVersion: 2}
	if err := imageVersionManifest(2, client).Validate(); err != nil {
		t.Fatalf("min equal to image_version: %v", err)
	}
	if err := imageVersionManifest(0, CLIAction{Name: "client", Args: []string{"/bin/cache-cli"}}).Validate(); err != nil {
		t.Fatalf("no versions at all: %v", err)
	}
	for name, tc := range map[string]struct {
		m    *Manifest
		want string
	}{
		"above image_version": {imageVersionManifest(1, client), "above image_version 1"},
		"no image_version":    {imageVersionManifest(0, client), "above image_version 0"},
		"negative image":      {imageVersionManifest(-1), "image_version must not be negative"},
		"negative min": {imageVersionManifest(2, CLIAction{Name: "client", Args: []string{"x"}, MinImageVersion: -1}),
			"min_image_version must not be negative"},
		"owned": {imageVersionManifest(2, CLIAction{Name: "maintenance", Args: []string{"x"}, Owned: true, MinImageVersion: 1}),
			"plugin's current image"},
		"flynn builtin": {imageVersionManifest(2, CLIAction{Name: "route", Flynn: "route", MinImageVersion: 1}),
			"plugin's current image"},
		"cluster scope": {imageVersionManifest(2, CLIAction{Name: "maintenance", Args: []string{"x"}, Scope: CLIScopeCluster, MinImageVersion: 1}),
			"plugin's current image"},
	} {
		err := tc.m.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	noResource := imageVersionManifest(2, client)
	noResource.CLI.ResourceEnv = ""
	if err := noResource.Validate(); err == nil || !strings.Contains(err.Error(), "plugin's current image") {
		t.Fatalf("a plugin without resources runs every action in its own image: %v", err)
	}
}

func TestArtifactImageVersion(t *testing.T) {
	for _, tc := range []struct {
		meta  map[string]string
		want  int
		known bool
	}{
		{nil, 0, false},
		{map[string]string{"flynn.plugin.version": "dev"}, 0, false},
		{map[string]string{ArtifactMetaImageVersion: "3"}, 3, true},
		{map[string]string{ArtifactMetaImageVersion: " 3 "}, 3, true},
		{map[string]string{ArtifactMetaImageVersion: "x"}, 0, false},
		{map[string]string{ArtifactMetaImageVersion: "-2"}, 0, false},
	} {
		got, known := ArtifactImageVersion(&ct.Artifact{Meta: tc.meta})
		if got != tc.want || known != tc.known {
			t.Fatalf("%v: got %d %v", tc.meta, got, known)
		}
	}
	if _, known := ArtifactImageVersion(nil); known {
		t.Fatal("nil artifact")
	}
}

func TestCheckImageVersion(t *testing.T) {
	v1 := &ct.Artifact{Meta: map[string]string{ArtifactMetaImageVersion: "1"}}
	v2 := &ct.Artifact{Meta: map[string]string{ArtifactMetaImageVersion: "2"}}
	old := &ct.Artifact{Meta: map[string]string{"flynn.plugin.version": "dev"}}
	if err := CheckImageVersion("cache-1", old, 0); err != nil {
		t.Fatalf("no minimum, unknown image: %v", err)
	}
	if err := CheckImageVersion("cache-1", nil, 0); err != nil {
		t.Fatalf("no minimum, no artifact: %v", err)
	}
	if err := CheckImageVersion("cache-1", v2, 2); err != nil {
		t.Fatalf("current: %v", err)
	}
	err := CheckImageVersion("cache-1", v1, 2)
	tooOld, ok := err.(*ImageTooOldError)
	if !ok || tooOld.Resource != "cache-1" || tooOld.Have != 1 || !tooOld.Known || tooOld.Need != 2 {
		t.Fatalf("older: %#v", err)
	}
	if !strings.Contains(err.Error(), "cache-1 runs image version 1") || !strings.Contains(err.Error(), "image version 2 or newer") {
		t.Fatalf("older text: %v", err)
	}
	err = CheckImageVersion("cache-1", old, 1)
	tooOld, ok = err.(*ImageTooOldError)
	if !ok || tooOld.Known || tooOld.Need != 1 {
		t.Fatalf("unknown: %#v", err)
	}
	if !strings.Contains(err.Error(), "records no image version") || !strings.Contains(err.Error(), "image version 1 or newer") {
		t.Fatalf("unknown text: %v", err)
	}
}

// The installer stamps the manifest's image_version on the artifact it
// creates, so the controller can tell which image a resource runs.
func TestUploadArtifactStampsImageVersion(t *testing.T) {
	dist := testUploadDist(t, bytes.Repeat([]byte("O"), 8), bytes.Repeat([]byte("D"), 8))
	store := newFakeBlobstore()
	srv := httptest.NewServer(store)
	defer srv.Close()
	t.Setenv(EnvImagesJSON, filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv(EnvLayersDir, t.TempDir())

	client := &artifactFakeClient{}
	var log bytes.Buffer
	in := &Installer{Client: client, HTTP: srv.Client(), Stdout: &log, BlobstorePrefix: srv.URL + "/plugins", LayerCacheDir: t.TempDir()}
	art, err := in.uploadArtifact("cache", dist, 3)
	if err != nil {
		t.Fatal(err)
	}
	if art.Meta[ArtifactMetaImageVersion] != "3" || client.created[0].Meta[ArtifactMetaImageVersion] != "3" {
		t.Fatalf("meta %v", art.Meta)
	}

	// No image_version: nothing is stamped.
	client.created = nil
	art, err = in.uploadArtifact("cache", dist, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := art.Meta[ArtifactMetaImageVersion]; ok {
		t.Fatalf("stamped without image_version: %v", art.Meta)
	}

	// The same image bytes already exist with another version: the
	// controller keeps the stored artifact, so say so.
	client.existing = map[string]string{ArtifactMetaImageVersion: "2"}
	log.Reset()
	if _, err := in.uploadArtifact("cache", dist, 3); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "image_version") || !strings.Contains(log.String(), "rebuild") {
		t.Fatalf("no warning: %q", log.String())
	}
}

type artifactFakeClient struct {
	metaFakeClient
	created  []*ct.Artifact
	existing map[string]string
}

func (f *artifactFakeClient) CreateArtifact(a *ct.Artifact) error {
	meta := make(map[string]string, len(a.Meta))
	for k, v := range a.Meta {
		meta[k] = v
	}
	f.created = append(f.created, &ct.Artifact{URI: a.URI, Meta: meta})
	if f.existing != nil {
		a.Meta = f.existing
	}
	return nil
}

func (f *artifactFakeClient) ArtifactList() ([]*ct.Artifact, error) { return nil, nil }
