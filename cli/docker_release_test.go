package main

import (
	"errors"
	"io"
	"log"
	"os"
	"reflect"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dockerimage"
)

type imageClient struct {
	controller.Client
	images map[string]*ct.Artifact
}

func (c *imageClient) GetArtifact(id string) (*ct.Artifact, error) {
	if a := c.images[id]; a != nil {
		return a, nil
	}
	return nil, errors.New("no answer")
}

// EDGE-117: what the ENV of the last image put into the app goes with that image.
func TestAPushedImageBringsItsOwnEnv(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	image := func(env map[string]string) *ct.Artifact {
		m := &ct.ImageManifest{Type: ct.ImageManifestTypeV1, Entrypoints: map[string]*ct.ImageEntrypoint{"_default": {Env: env}}}
		return &ct.Artifact{RawManifest: m.RawManifest()}
	}
	client := &imageClient{images: map[string]*ct.Artifact{
		"slug":  image(map[string]string{"OLD": "1"}),
		"other": image(map[string]string{"USER": "1"}),
	}}
	build := dockerimage.BuildResultFromInspect(nil, []string{"serve"}, []string{"NEW=1"}, nil)
	for name, tc := range map[string]struct {
		artifacts []string
		want      map[string]string
	}{
		"the first artifact is the image": {[]string{"slug", "other"}, map[string]string{"NEW": "1", "USER": "1"}},
		"no answer":                       {[]string{"gone"}, map[string]string{"NEW": "1", "USER": "1", "OLD": "1"}},
		"the first push":                  {nil, map[string]string{"NEW": "1", "USER": "1", "OLD": "1"}},
	} {
		prev := &ct.Release{ArtifactIDs: tc.artifacts, Env: map[string]string{"OLD": "1", "USER": "1"}, Meta: map[string]string{"m": "1"}}
		got := dockerPushRelease(client, &ct.App{Name: "shop"}, prev, "new", build)
		if !reflect.DeepEqual(got.Env, tc.want) || got.Meta["m"] != "1" || !reflect.DeepEqual(got.ArtifactIDs, []string{"new"}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
