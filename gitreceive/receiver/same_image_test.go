package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/dockerimage"
	"github.com/randy-girard/flynn/pkg/flynnyml"
	"github.com/randy-girard/flynn/pkg/httphelper"
	tarclient "github.com/randy-girard/flynn/tarreceive/client"
)

// uniqueImages is a controller that has one artifact for a type and URI, as the
// real one: a second one with the same URI gets the id of the first.
type uniqueImages struct {
	controller.Client
	artifacts map[string]*ct.Artifact // by URI
	release   *ct.Release
}

func (c *uniqueImages) CreateArtifact(a *ct.Artifact) error {
	if old, ok := c.artifacts[a.URI]; ok {
		a.ID, a.Meta = old.ID, old.Meta
		return nil
	}
	c.artifacts[a.URI] = a
	return nil
}

func (c *uniqueImages) GetArtifact(id string) (*ct.Artifact, error) {
	if id == "dockerbuilder" {
		return &ct.Artifact{ID: id}, nil
	}
	for _, a := range c.artifacts {
		if a.ID == id {
			return a, nil
		}
	}
	return nil, controller.ErrNotFound
}

var errReleased = errors.New("the test ends at the release")

func (c *uniqueImages) CreateRelease(_ string, r *ct.Release) error {
	c.release = r
	return errReleased
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// buildSameImage makes every build of the receiver give the same image, and does
// with it what dockerbuilder does. It returns the layers that are stored.
func buildSameImage(t *testing.T) (*uniqueImages, map[string]bool) {
	t.Helper()
	layers := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := path.Base(r.URL.Path)
		if r.Method == "GET" && !layers[id] {
			http.NotFound(w, r)
			return
		}
		io.Copy(io.Discard, r.Body)
		layers[id] = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"type":"squashfs","length":1,"hashes":{"sha512_256":"00"}}`, id)
	}))
	t.Cleanup(srv.Close)

	saveDir := t.TempDir()
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	if err := tw.WriteHeader(&tar.Header{Name: "app", Typeflag: tar.TypeReg, Mode: 0755}); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	for name, body := range map[string]string{
		"layer.tar":     layer.String(),
		"config.json":   `{"architecture":"amd64","os":"linux","config":{"Entrypoint":["/app"]}}`,
		"manifest.json": `[{"Config":"config.json","Layers":["layer.tar"]}]`,
	} {
		if err := os.WriteFile(filepath.Join(saveDir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	client := &uniqueImages{artifacts: map[string]*ct.Artifact{}}
	origBuild, origBlobs := runScheduledBuild, httphelper.RetryClient
	t.Cleanup(func() { runScheduledBuild, httphelper.RetryClient = origBuild, origBlobs })
	httphelper.RetryClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "blobstore.discoverd" {
			return http.DefaultTransport.RoundTrip(r)
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
	})}
	runScheduledBuild = func(_ controller.Client, app *ct.App, _ *ct.Release, _ *ct.Artifact, jobEnv map[string]string, _ string, _ []string, _ resource.Resources, _ map[string]string, _, _ io.Writer) (string, error) {
		ids := []string{jobEnv["IMAGE_ARTIFACT_ID"]}
		if spec := strings.Split(jobEnv["FLYNN_BUILD_SPEC"], "\n"); len(spec) > 1 {
			ids = nil
			for i := 1; i+4 < len(spec); i += 5 { // no build arguments
				ids = append(ids, spec[i])
			}
		}
		for _, id := range ids {
			if _, err := dockerimage.ImportSaveDir(saveDir, dockerimage.ImportOptions{
				TarClient:        tarclient.NewClient(srv.URL, "key"),
				ControllerClient: client,
				ArtifactID:       id,
				AppID:            app.ID,
			}); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	t.Setenv("DOCKERBUILDER_24_IMAGE_ID", "dockerbuilder")
	return client, layers
}

func gitPush(t *testing.T, client *uniqueImages, prev *ct.Release, tree *flynnyml.Tree) *ct.Release {
	t.Helper()
	resetFlynnTree()
	t.Cleanup(resetFlynnTree)
	cachedFlynnTree, cachedFlynnTreeSet = tree, true
	args := &docopt.Args{String: map[string]string{"<rev>": "abc"}}
	err := deployContainer(client, &ct.App{ID: "app-1", Name: "shop"}, prev, args, map[string]string{}, nil, nil)
	if !errors.Is(err, errReleased) && (err == nil || !strings.Contains(err.Error(), errReleased.Error())) {
		t.Fatalf("the push fails: %v", err)
	}
	return client.release
}

// EDGE-107: the same image has the same layer id, so its manifest was the same too.
// The controller then gave the artifact of the first push, and the receiver did not
// find the one that it had named: "Error getting image artifact".
func TestGitPushOfAnUnchangedImage(t *testing.T) {
	client, layers := buildSameImage(t)
	first := gitPush(t, client, &ct.Release{}, nil)
	second := gitPush(t, client, first, nil)
	if first.ArtifactIDs[0] == second.ArtifactIDs[0] {
		t.Errorf("both releases have the artifact %s", first.ArtifactIDs[0])
	}
	oneLayer(t, client, layers, 2)
}

func TestGitPushOfAFlynnYmlWithTheSameImageTwice(t *testing.T) {
	var repo bytes.Buffer
	tw := tar.NewWriter(&repo)
	for name, body := range map[string]string{
		"Dockerfile": "FROM scratch AS web\nFROM scratch AS worker\n",
		"flynn.yml":  "build:\n  docker:\n    web:\n      dockerfile: Dockerfile\n      target: web\n    worker:\n      dockerfile: Dockerfile\n      target: worker\nrun:\n  web: /app\n  worker: /app\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, body)
	}
	tw.Close()
	tree, err := flynnyml.ReadTree(bytes.NewReader(repo.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	client, layers := buildSameImage(t)
	first := gitPush(t, client, &ct.Release{}, tree)
	second := gitPush(t, client, first, tree)
	if len(first.ArtifactIDs) == 0 || len(second.ArtifactIDs) == 0 {
		t.Fatalf("releases without an image: %v, %v", first.ArtifactIDs, second.ArtifactIDs)
	}
	oneLayer(t, client, layers, 4)
}

// oneLayer checks that the images share one stored layer: it counts once toward
// APP_QUOTA, and the controller deletes it with the last artifact that has it.
func oneLayer(t *testing.T, client *uniqueImages, layers map[string]bool, images int) {
	t.Helper()
	if len(client.artifacts) != images || len(layers) != 1 {
		t.Fatalf("%d images with %d layers, want %d with 1", len(client.artifacts), len(layers), images)
	}
	urls := map[string]bool{}
	for uri, a := range client.artifacts {
		var m ct.ImageManifest
		if err := json.Unmarshal(a.RawManifest, &m); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(uri, "/"+m.ID()+".json") {
			t.Errorf("%s is not named by its content", uri)
		}
		urls[a.LayerURL(a.Manifest().Rootfs[0].Layers[0])] = true
	}
	if len(urls) != 1 {
		t.Errorf("the images have layers %v", urls)
	}
}
