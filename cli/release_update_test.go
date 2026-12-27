package main

import (
	"reflect"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
)

func releaseToUpdate() *ct.Release {
	limit := int64(5)
	return &ct.Release{
		ID:               "rel",
		ArtifactIDs:      []string{"old-image", "old-slug"},
		LegacyArtifactID: "old-image",
		Env:              map[string]string{"A": "1", "B": "2"},
		Meta:             map[string]string{"git": "true"},
		Processes: map[string]ct.ProcessType{
			"web": {
				Args: []string{"/runner/init", "start", "web"}, Command: "bin/web", Omni: true, Service: "app-web",
				Env:       map[string]string{"P": "1"},
				Resources: resource.Resources{resource.TypeMaxFD: resource.Spec{Limit: &limit}},
			},
			"worker": {Args: []string{"work"}},
		},
	}
}

func TestReleaseUpdateTakesEveryField(t *testing.T) {
	r, err := updatedRelease(releaseToUpdate(), []byte(`{
		"artifacts": ["new-image"],
		"env": {"B": "3", "C": "4"},
		"processes": {
			"web": {"command": "bin/new", "runtime": "large", "writeable_cgroups": true, "omni": false, "env": {"Q": "2"}},
			"worker": {"resources": {"max_fd": {"limit": 9}}},
			"cron": {"args": ["cron"]}
		}
	}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.ArtifactIDs, []string{"new-image"}) || r.LegacyArtifactID != "new-image" {
		t.Errorf("artifacts = %v, artifact = %q", r.ArtifactIDs, r.LegacyArtifactID)
	}
	if r.ID != "" {
		t.Errorf("the new release has the ID of the old one: %q", r.ID)
	}
	if want := (map[string]string{"A": "1", "B": "3", "C": "4"}); !reflect.DeepEqual(r.Env, want) {
		t.Errorf("env = %v, want %v", r.Env, want)
	}
	if r.Meta["git"] != "true" {
		t.Errorf("meta = %v", r.Meta)
	}
	web := r.Processes["web"]
	if web.Command != "bin/new" || web.RuntimeProfile != "large" || !web.WriteableCgroups || web.Omni {
		t.Errorf("web = %+v", web)
	}
	if web.Service != "app-web" || len(web.Args) != 3 || web.Env["P"] != "1" || web.Env["Q"] != "2" || *web.Resources[resource.TypeMaxFD].Limit != 5 {
		t.Errorf("web lost a value that the file does not name: %+v", web)
	}
	if got := r.Processes["worker"].Resources[resource.TypeMaxFD].Limit; got == nil || *got != 9 {
		t.Errorf("worker has no limit: %+v", r.Processes["worker"])
	}
	if len(r.Processes["cron"].Args) != 1 {
		t.Errorf("cron = %+v", r.Processes["cron"])
	}
}

func TestReleaseUpdateKeepsTheImageWithoutArtifacts(t *testing.T) {
	for _, clean := range []bool{false, true} {
		r, err := updatedRelease(releaseToUpdate(), []byte(`{"env": {"C": "4"}}`), clean)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(r.ArtifactIDs, []string{"old-image", "old-slug"}) || r.LegacyArtifactID != "old-image" {
			t.Errorf("clean %v: artifacts = %v, artifact = %q", clean, r.ArtifactIDs, r.LegacyArtifactID)
		}
		if n := len(r.Processes); clean == (n > 0) {
			t.Errorf("clean %v: %d processes", clean, n)
		}
		if _, ok := r.Env["A"]; ok == clean {
			t.Errorf("clean %v: env = %v", clean, r.Env)
		}
	}
	r, err := updatedRelease(releaseToUpdate(), []byte(`{"artifacts": ["new-image"]}`), true)
	if err != nil || !reflect.DeepEqual(r.ArtifactIDs, []string{"new-image"}) {
		t.Errorf("--clean ignores the artifacts: %v %v", r, err)
	}
}

func TestReleaseUpdateRefusesAnUnknownField(t *testing.T) {
	for _, file := range []string{`{"artefacts": ["x"]}`, `{"processes": {"web": {"cmmand": "x"}}}`, `{"Env": {"A": "5"}}`, `{"processes": {"web": {"Args": ["x"]}}}`} {
		_, err := updatedRelease(releaseToUpdate(), []byte(file), false)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: %v", file, err)
		}
	}
	// what release:show --json prints can be used again
	if _, err := updatedRelease(releaseToUpdate(), []byte(`{"id":"rel","app_id":"a","created_at":"2026-12-26T00:00:00Z","blob_available":true,"env":{"A":"5"}}`), false); err != nil {
		t.Error(err)
	}
}

func TestReleaseUpdateWithTheOldNameOfTheImage(t *testing.T) {
	r, err := updatedRelease(releaseToUpdate(), []byte(`{"artifact": "new-image"}`), false)
	if err != nil || !reflect.DeepEqual(r.ArtifactIDs, []string{"new-image"}) {
		t.Errorf("artifacts = %v %v", r.ArtifactIDs, err)
	}
}

func TestReleaseUpdateWithTheOldNameOfTheRuntime(t *testing.T) {
	old := releaseToUpdate()
	web := old.Processes["web"]
	web.RuntimeProfile = "small"
	old.Processes["web"] = web
	r, err := updatedRelease(old, []byte(`{"processes": {"web": {"runtime_profile": "large"}}}`), false)
	if err != nil || r.Processes["web"].RuntimeProfile != "large" {
		t.Errorf("web = %+v %v", r, err)
	}
}
