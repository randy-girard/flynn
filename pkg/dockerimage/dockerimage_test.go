package dockerimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io/ioutil"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

func TestManifestPlatformUsesTheImageArch(t *testing.T) {
	got := manifestPlatform("aarch64", "linux")
	if got.Architecture != "arm64" || got.OS != "linux" {
		t.Fatalf("%+v", got)
	}
	got = manifestPlatform("x86_64", "")
	if got.Architecture != "amd64" || got.OS != "linux" {
		t.Fatalf("%+v", got)
	}
	got = manifestPlatform("", "")
	if got.Architecture != runtime.GOARCH {
		t.Fatalf("empty arch %s", got.Architecture)
	}
}

func TestEntrypointEnvKeepsTabs(t *testing.T) {
	got := entrypointEnv([]string{"TAB=test\ttest", "PLAIN=value", "EMPTY=", "novalue"})
	if got["TAB"] != "test\ttest" {
		t.Fatalf("tab env = %q", got["TAB"])
	}
	if strings.Contains(got["TAB"], `\t`) {
		t.Fatalf("tab was escaped: %q", got["TAB"])
	}
	if got["PLAIN"] != "value" || got["EMPTY"] != "" {
		t.Fatalf("env = %#v", got)
	}
	if _, ok := got["novalue"]; ok {
		t.Fatal("a line without '=' was kept")
	}
}

func TestListenPort(t *testing.T) {
	tests := []struct {
		name    string
		exposed map[string]interface{}
		want    int
	}{
		{"empty", nil, 8080},
		{"prefer 80", map[string]interface{}{"80/tcp": struct{}{}}, 80},
		{"prefer 8080", map[string]interface{}{"3000/tcp": struct{}{}, "8080/tcp": struct{}{}}, 8080},
		{"lowest", map[string]interface{}{"9000/tcp": struct{}{}, "3000/tcp": struct{}{}}, 3000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ListenPort(tc.exposed); got != tc.want {
				t.Fatalf("ListenPort() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestResolveArgs(t *testing.T) {
	root := writeRoot(t, rfile("usr/local/bin/myapp"))
	args := ResolveArgs(root, []string{"myapp"}, []string{"start"})
	if len(args) != 2 || args[0] != "/usr/local/bin/myapp" || args[1] != "start" {
		t.Fatalf("ResolveArgs() = %#v", args)
	}
}

func TestBuildResultFromInspect(t *testing.T) {
	build := BuildResultFromInspect(
		[]string{"/entry"},
		[]string{"cmd"},
		[]string{"FOO=bar"},
		map[string]interface{}{"8080/tcp": struct{}{}},
	)
	if len(build.Args) != 2 || build.Args[0] != "/entry" || build.Args[1] != "cmd" {
		t.Fatalf("Args = %#v", build.Args)
	}
	if build.ListenPort != 8080 {
		t.Fatalf("ListenPort = %d", build.ListenPort)
	}
}

func TestNewAppRelease(t *testing.T) {
	prev := &ct.Release{
		Env: map[string]string{"KEEP": "yes"},
	}
	build := &BuildResult{
		Args:       []string{"/bin/sh", "-c", "app"},
		ListenPort: 3000,
		Config:     &Config{},
	}
	build.Config.Config.Env = []string{"IMAGE_ENV=1", "KEEP=overwrite"}

	release := NewAppRelease("myapp", prev, "artifact-id", build, ReleaseOptions{
		Env: map[string]string{"KEEP": "yes"},
		Meta: map[string]string{
			"git": "true",
		},
		ServiceHealthCheck: true,
	})

	if len(release.ArtifactIDs) != 1 || release.ArtifactIDs[0] != "artifact-id" {
		t.Fatalf("ArtifactIDs = %#v", release.ArtifactIDs)
	}
	proc := release.Processes["app"]
	if proc.Args[0] != "/bin/sh" {
		t.Fatalf("Args = %#v", proc.Args)
	}
	if proc.Command != "/bin/sh -c app" {
		t.Fatalf("Command = %q", proc.Command)
	}
	if proc.Ports[0].Port != 3000 {
		t.Fatalf("Port = %d", proc.Ports[0].Port)
	}
	if proc.Ports[0].Service.Check == nil {
		t.Fatal("expected health check")
	}
	if release.Env["KEEP"] != "yes" {
		t.Fatalf("Env KEEP = %q", release.Env["KEEP"])
	}
	if release.Env["IMAGE_ENV"] != "1" {
		t.Fatalf("Env IMAGE_ENV = %q", release.Env["IMAGE_ENV"])
	}
	if release.Meta["git"] != "true" {
		t.Fatalf("Meta = %#v", release.Meta)
	}
	if proc.Service != "myapp-web" {
		t.Fatalf("Service = %q, want myapp-web", proc.Service)
	}
	if proc.Ports[0].Service == nil || proc.Ports[0].Service.Name != "myapp-web" {
		t.Fatalf("port service = %#v", proc.Ports[0].Service)
	}
	if proc.RuntimeProfile != "small" {
		t.Fatalf("new process RuntimeProfile = %q, want small", proc.RuntimeProfile)
	}
}

func TestGitProcessName(t *testing.T) {
	if got := GitProcessName(nil); got != "web" {
		t.Fatalf("nil prev = %q, want web", got)
	}
	if got := GitProcessName(&ct.Release{Processes: map[string]ct.ProcessType{"web": {}}}); got != "web" {
		t.Fatalf("prev web = %q", got)
	}
	if got := GitProcessName(&ct.Release{Processes: map[string]ct.ProcessType{"app": {}}}); got != "app" {
		t.Fatalf("prev app-only = %q, want app", got)
	}
	if got := GitProcessName(&ct.Release{Processes: map[string]ct.ProcessType{"app": {}, "web": {}}}); got != "web" {
		t.Fatalf("prev app+web = %q, want web", got)
	}
}

func TestNewAppReleasePreservesExistingRuntimeProfile(t *testing.T) {
	prev := &ct.Release{Processes: map[string]ct.ProcessType{
		"app": {RuntimeProfile: "large", Args: []string{"/old"}},
	}}
	release := NewAppRelease("myapp", prev, "artifact-id", &BuildResult{Args: []string{"/bin/app"}, ListenPort: 8080}, ReleaseOptions{})
	if release.Processes["app"].RuntimeProfile != "large" {
		t.Fatalf("existing app profile = %q, want large", release.Processes["app"].RuntimeProfile)
	}
}

// CORE-90: the processes of a flynn.yml with several images name theirs. The new release has one.
func TestNewAppReleaseRunsTheNewImage(t *testing.T) {
	prev := &ct.Release{Processes: map[string]ct.ProcessType{"app": {Artifact: "old", RuntimeProfile: "large"}}}
	extra := map[string]ct.ProcessType{"job": {Artifact: "old", Args: []string{"/job"}}}
	release := NewAppRelease("shop", prev, "new", nil, ReleaseOptions{ExtraProcesses: extra})
	if p := release.Processes["app"]; p.Artifact != "" || p.RuntimeProfile != "large" {
		t.Errorf("app is %+v", p)
	}
	if p := release.Processes["job"]; p.Artifact != "" || p.Command != "/job" {
		t.Errorf("job is %+v", p)
	}
	if prev.Processes["app"].Artifact != "old" || extra["job"].Artifact != "old" {
		t.Error("the previous release changed")
	}
}

func TestNewAppReleaseContainerStack(t *testing.T) {
	release := NewAppRelease("upgrade-smoke-docker", nil, "artifact-id", &BuildResult{
		Args:       []string{"/bin/sh", "/start.sh"},
		ListenPort: 8080,
	}, ReleaseOptions{
		Meta: map[string]string{
			"git":              "true",
			"slugrunner.stack": "container",
		},
	})
	if !release.IsGitDeploy() {
		t.Fatal("container-stack git push must be a git deploy")
	}
	if release.IsSlugDeploy() {
		t.Fatal("container-stack git push must not use slugrunner")
	}
	proc, ok := release.Processes["app"]
	if !ok {
		t.Fatalf("Processes = %#v, want app", release.Processes)
	}
	if len(proc.Args) < 1 || proc.Args[0] == "/runner/init" {
		t.Fatalf("Args = %#v, must run the image as-is", proc.Args)
	}
	if proc.Service != "upgrade-smoke-docker-web" {
		t.Fatalf("Service = %q", proc.Service)
	}
	if proc.Ports[0].Port != 8080 {
		t.Fatalf("Port = %d", proc.Ports[0].Port)
	}
}

func TestNewAppReleaseFromArtifact(t *testing.T) {
	manifest := &ct.ImageManifest{
		Type: ct.ImageManifestTypeV1,
		Entrypoints: map[string]*ct.ImageEntrypoint{
			"_default": {
				Args: []string{"/docker-entrypoint.sh"},
				Env:  map[string]string{"PORT": "8080"},
			},
		},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	artifact := &ct.Artifact{
		ID:          "image-1",
		RawManifest: raw,
		Meta: map[string]string{
			MetaListenPort: "4000",
		},
	}

	release := NewAppReleaseFromArtifact("shop", nil, artifact, ReleaseOptions{})
	proc := release.Processes["app"]
	if proc.Args[0] != "/docker-entrypoint.sh" {
		t.Fatalf("Args = %#v", proc.Args)
	}
	if proc.Ports[0].Port != 4000 {
		t.Fatalf("Port = %d", proc.Ports[0].Port)
	}
}

func TestBuildFromSaveDir(t *testing.T) {
	saveDir := writeDockerSaveFixture(t)

	manifest, err := loadManifest(saveDir)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Config == "" || len(manifest.Layers) != 1 {
		t.Fatalf("manifest = %#v", manifest)
	}
	config, err := loadConfig(saveDir, manifest.Config)
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Config.Entrypoint) != 1 || config.Config.Entrypoint[0] != "/hello" {
		t.Fatalf("config = %#v", config.Config)
	}
}

func writeDockerSaveFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	layerName := "layer.tar"
	layerPath := filepath.Join(dir, layerName)
	if err := writeLayerTar(layerPath, "hello\n"); err != nil {
		t.Fatal(err)
	}

	config := map[string]interface{}{
		"config": map[string]interface{}{
			"Entrypoint":   []string{"/hello"},
			"ExposedPorts": map[string]interface{}{"8080/tcp": struct{}{}},
		},
	}
	configData, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	configName := "config.json"
	if err := ioutil.WriteFile(filepath.Join(dir, configName), configData, 0644); err != nil {
		t.Fatal(err)
	}

	manifest := []*Manifest{{
		Config: configName,
		Layers: []string{layerName},
	}}
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := ioutil.WriteFile(filepath.Join(dir, "manifest.json"), manifestData, 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeLayerTar(path, content string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "hello.txt",
		Mode: 0644,
		Size: int64(len(content)),
	}); err != nil {
		return err
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func TestUnpackSave(t *testing.T) {
	saveDir := writeDockerSaveFixture(t)
	var buf bytes.Buffer
	if err := packDir(&buf, saveDir); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	if err := UnpackSave(&buf, outDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); err != nil {
		t.Fatal(err)
	}
}

func packDir(w *bytes.Buffer, dir string) error {
	tw := tar.NewWriter(w)
	defer tw.Close()
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := ioutil.ReadFile(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: rel,
			Mode: int64(info.Mode()),
			Size: int64(len(data)),
		}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
}

// EDGE-117: the ENV of the last image is not a setting of the user.
func TestNewAppReleaseTakesTheEnvOfTheNewImage(t *testing.T) {
	image := func(env map[string]string) *ct.Artifact {
		m := &ct.ImageManifest{Type: ct.ImageManifestTypeV1, Entrypoints: map[string]*ct.ImageEntrypoint{"_default": {Env: env}}}
		return &ct.Artifact{ID: random.UUID(), RawManifest: m.RawManifest()}
	}
	first := image(map[string]string{"PATH": "/v1/bin:/bin", "GONE": "1", "SAME": "s", "CHANGED": "image", "UNSET": "image"})
	second := image(map[string]string{"PATH": "/v2/bin:/bin", "NEW": "1", "SAME": "s", "CHANGED": "image 2", "OWN": "image 2", "UNSET": "image 2"})
	prev := NewAppReleaseFromArtifact("shop", &ct.Release{Env: map[string]string{"OWN": "user"}}, first, ReleaseOptions{})
	prev.Env["CHANGED"] = "user"
	delete(prev.Env, "UNSET")
	before := len(prev.Env)
	for name, opts := range map[string]ReleaseOptions{
		"the env of prev": {PrevImage: first},
		"another env":     {PrevImage: first, Env: prev.Env},
	} {
		got := NewAppReleaseFromArtifact("shop", prev, second, opts).Env
		want := map[string]string{"PATH": "/v2/bin:/bin", "NEW": "1", "SAME": "s", "CHANGED": "user", "OWN": "user", "UNSET": "image 2"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v", name, got)
		}
	}
	if len(prev.Env) != before {
		t.Errorf("the previous release was changed: %v", prev.Env)
	}
	// An image that could not be read.
	if got := NewAppReleaseFromArtifact("shop", prev, second, ReleaseOptions{}).Env; got["PATH"] != "/v1/bin:/bin" || got["GONE"] != "1" {
		t.Errorf("without the last image: %v", got)
	}
}
