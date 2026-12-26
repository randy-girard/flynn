package utils

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/stream"
)

func flynnArtifact(t *testing.T, entrypoints map[string]*ct.ImageEntrypoint, layers []*ct.ImageLayer) *ct.Artifact {
	t.Helper()
	m := &ct.ImageManifest{
		Type:        ct.ImageManifestTypeV1,
		Entrypoints: entrypoints,
	}
	if layers != nil {
		m.Rootfs = []*ct.ImageRootfs{{Layers: layers}}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &ct.Artifact{
		ID:               "art-1",
		Type:             ct.ArtifactTypeFlynn,
		RawManifest:      raw,
		LayerURLTemplate: "http://blobstore.discoverd/layers/{id}.squashfs",
		Meta:             map[string]string{"blobstore": "true"},
	}
}

func TestProcessArgsPrefersImageWhenProcessIsSuffix(t *testing.T) {
	image := []string{"docker-php-entrypoint", "bin/start-web"}
	proc := []string{"bin/start-web"}
	got := processArgs(proc, image)
	if strings.Join(got, " ") != strings.Join(image, " ") {
		t.Fatalf("got %v", got)
	}
	if got := processArgs(nil, image); strings.Join(got, " ") != strings.Join(image, " ") {
		t.Fatalf("empty process: %v", got)
	}
	if got := processArgs(proc, nil); strings.Join(got, " ") != strings.Join(proc, " ") {
		t.Fatalf("empty image: %v", got)
	}
	explicit := []string{"/custom"}
	if got := processArgs(explicit, image); strings.Join(got, " ") != "/custom" {
		t.Fatalf("explicit process: %v", got)
	}
}

func TestGetEntrypointUsesTopOverlayThenDefault(t *testing.T) {
	base := flynnArtifact(t, map[string]*ct.ImageEntrypoint{
		"_default": {Args: []string{"/base"}},
		"web":      {Args: []string{"/base-web"}},
	}, nil)
	top := flynnArtifact(t, map[string]*ct.ImageEntrypoint{
		"web": {Args: []string{"/top-web"}},
	}, nil)
	docker := &ct.Artifact{Type: ct.DeprecatedArtifactTypeDocker}
	got := GetEntrypoint([]*ct.Artifact{base, docker, top}, "web")
	if got == nil || strings.Join(got.Args, " ") != "/top-web" {
		t.Fatalf("typed entrypoint: %+v", got)
	}
	got = GetEntrypoint([]*ct.Artifact{base, docker}, "worker")
	if got == nil || strings.Join(got.Args, " ") != "/base" {
		t.Fatalf("default entrypoint: %+v", got)
	}
	if GetEntrypoint([]*ct.Artifact{docker}, "web") != nil {
		t.Fatal("docker artifacts have no flynn entrypoints")
	}
}

func TestSetupMountspecsSkipsNonFlynnAndNonSquashfs(t *testing.T) {
	job := &host.Job{}
	art := flynnArtifact(t, nil, []*ct.ImageLayer{
		{ID: "skip-tar", Type: "application/vnd.flynn.image.tar.v1", Length: 1},
		{ID: "layer-a", Type: ct.ImageLayerTypeSquashfs, Length: 12, Hashes: map[string]string{"sha512_256": "abc"}},
	})
	SetupMountspecs(job, []*ct.Artifact{
		{Type: ct.DeprecatedArtifactTypeDocker},
		art,
		flynnArtifact(t, nil, nil),
	})
	if len(job.Mountspecs) != 1 || job.Mountspecs[0].ID != "layer-a" {
		t.Fatalf("mountspecs=%+v", job.Mountspecs)
	}
	if job.Mountspecs[0].URL != "http://blobstore.discoverd/layers/layer-a.squashfs" {
		t.Fatalf("url=%s", job.Mountspecs[0].URL)
	}
}

func TestJobConfigSystemPartitionEnvAndDeprecatedArgs(t *testing.T) {
	uid := uint32(1000)
	art := flynnArtifact(t, map[string]*ct.ImageEntrypoint{
		"_default": {Env: map[string]string{"FROM_IMAGE": "1"}, WorkingDir: "/app", Uid: &uid, Args: []string{"/img"}},
	}, nil)
	f := &ct.ExpandedFormation{
		App: &ct.App{
			ID:   "app-1",
			Name: "demo",
			Meta: map[string]string{"flynn-system-app": "true", "keep": "me"},
		},
		Release: &ct.Release{
			ID:  "rel-1",
			Env: map[string]string{"FOO": "release", "FROM_IMAGE": "2"},
			Processes: map[string]ct.ProcessType{
				"web": {
					Env:               map[string]string{"FOO": "proc"},
					LinuxCapabilities: []string{"NET_BIND_SERVICE"},
					Ports:             []ct.Port{{Proto: "tcp", Port: 8080}},
					HostNetwork:       true,
				},
			},
		},
		Artifacts: []*ct.Artifact{art},
	}
	job := JobConfig(f, "web", "host1", "job-uuid")
	if job.ID != "host1-job-uuid" {
		t.Fatalf("id=%s", job.ID)
	}
	if job.Partition != "system" {
		t.Fatal("system apps must land on the system partition")
	}
	if job.Config.Env["FOO"] != "proc" || job.Config.Env["FROM_IMAGE"] != "2" {
		t.Fatalf("env merge: %+v", job.Config.Env)
	}
	if job.Config.Env["FLYNN_APP_ID"] != "app-1" || job.Config.Env["FLYNN_JOB_ID"] != job.ID {
		t.Fatalf("flynn env: %+v", job.Config.Env)
	}
	if job.Metadata[host.MetaControllerName] == "" || job.Config.Env["FLYNN_JOB_NAME"] == "" {
		t.Fatal("JobConfig must stamp a process name so flynn-host ps is never blank")
	}
	if job.Metadata[host.MetaControllerName] != job.Config.Env["FLYNN_JOB_NAME"] {
		t.Fatalf("name meta=%q env=%q", job.Metadata[host.MetaControllerName], job.Config.Env["FLYNN_JOB_NAME"])
	}
	if job.Metadata["keep"] != "me" || job.Metadata["flynn-controller.app"] != "app-1" {
		t.Fatalf("metadata: %+v", job.Metadata)
	}
	if job.Config.LinuxCapabilities == nil || (*job.Config.LinuxCapabilities)[0] != "NET_BIND_SERVICE" {
		t.Fatal("capabilities")
	}
	f.Release.Processes["web"] = ct.ProcessType{
		RuntimeProfile: "large",
		Args:           []string{"/runner/init", "start", "web"},
		Command:        "bundle exec puma -C config/puma.rb",
	}
	profiled := JobConfig(f, "web", "host1", "job-uuid")
	if profiled.Metadata["flynn-controller.runtime"] != "large" {
		t.Fatalf("runtime metadata=%v", profiled.Metadata)
	}
	if profiled.Metadata[host.MetaControllerCommand] != "bundle exec puma -C config/puma.rb" {
		t.Fatalf("procfile command metadata=%v", profiled.Metadata)
	}
	if !job.Config.HostNetwork || len(job.Config.Ports) != 1 || job.Config.Ports[0].Port != 8080 {
		t.Fatalf("ports/host network: %+v", job.Config)
	}

	legacy := &ct.ExpandedFormation{
		App: &ct.App{ID: "a", Name: "n", Meta: map[string]string{}},
		Release: &ct.Release{
			ID: "r",
			Processes: map[string]ct.ProcessType{
				"web": {DeprecatedEntrypoint: []string{"/old"}, DeprecatedCmd: []string{"start"}},
			},
		},
	}
	got := JobConfig(legacy, "web", "h", "u")
	if strings.Join(got.Config.Args, " ") != "/old start" {
		t.Fatalf("deprecated args: %v", got.Config.Args)
	}
}

func TestJobMetaFromMetadataStripsControllerKeys(t *testing.T) {
	got := JobMetaFromMetadata(map[string]string{
		"flynn-controller.app": "secret-id",
		"keep":                 "yes",
	})
	if _, ok := got["flynn-controller.app"]; ok {
		t.Fatal("controller metadata must not leak into job meta")
	}
	if got["keep"] != "yes" {
		t.Fatalf("%v", got)
	}
}

func TestFormationTagsEqualAndAppName(t *testing.T) {
	a := map[string]map[string]string{"web": {"disk": "ssd"}}
	if !FormationTagsEqual(a, a) {
		t.Fatal("equal")
	}
	if FormationTagsEqual(a, map[string]map[string]string{"web": {"disk": "hdd"}}) {
		t.Fatal("different values")
	}
	if FormationTagsEqual(a, map[string]map[string]string{"web": {"disk": "ssd"}, "worker": {}}) {
		t.Fatal("different length")
	}
	if !AppNamePattern.MatchString("upgrade-smoke") || AppNamePattern.MatchString("Bad_Name") {
		t.Fatal("app name pattern")
	}
}

// The deployer ends an omni roll by clearing the process's flynn-host-ids
// tag (an empty inner map). That must not compare equal to the pinned tags,
// or the scheduler ignores the change and the omni process stays on the
// pinned hosts.
func TestFormationTagsEqualDetectsClearedTags(t *testing.T) {
	pinned := map[string]map[string]string{"app": {"flynn-host-ids": "devnode1"}}
	cleared := map[string]map[string]string{"app": {}}
	if FormationTagsEqual(pinned, cleared) {
		t.Fatal("pinned tags compared equal to cleared tags")
	}
	if FormationTagsEqual(cleared, pinned) {
		t.Fatal("cleared tags compared equal to pinned tags")
	}
	extra := map[string]map[string]string{"app": {"flynn-host-ids": "devnode1", "disk": "ssd"}}
	if FormationTagsEqual(extra, pinned) || FormationTagsEqual(pinned, extra) {
		t.Fatal("a tag present on one side only compared equal")
	}
	if FormationTagsEqual(pinned, map[string]map[string]string{"web": {"flynn-host-ids": "devnode1"}}) {
		t.Fatal("tags on a different process type compared equal")
	}
	if !FormationTagsEqual(cleared, map[string]map[string]string{"app": {}}) {
		t.Fatal("two cleared tag sets compared different")
	}
}

func TestReservedAppName(t *testing.T) {
	for _, name := range []string{
		"plugins", "Plugins", " system ", "plugin", "new",
		"postgres", "controller", "redis", "dashboard", "mysql", "otel",
		"letsencrypt", "minio", "scheduler", "sirenia", "nginx", "firewall",
		"bootstrap", "github", "volume", "log-sink", "change-password",
		"login", "signup", "sign-up", "auth",
		"kubernetes", "cron", "blog", "tos", "security", "docs", "privacy",
		// NEW-92: the plugins' own services and apps.
		"pipeline", "autoscale", "blueprint", "pipeline-plugin", "redis-plugin", "billing-plugin",
	} {
		if !ReservedAppName(name) {
			t.Fatalf("%q should be reserved", name)
		}
	}
	for _, p := range plugin.KnownPlugins() {
		for _, name := range append(p.Names(), p.Name+"-plugin") {
			if !ReservedAppName(name) {
				t.Errorf("plugin name %q should be reserved", name)
			}
		}
	}
	for _, name := range []string{"demo", "brand-new", "my-plugins", "myapp", ""} {
		if ReservedAppName(name) {
			t.Fatalf("%q should not be reserved", name)
		}
	}
}

func TestReservedAppNamesMatchPattern(t *testing.T) {
	for name := range reservedAppNames {
		if !AppNamePattern.MatchString(name) {
			t.Errorf("reserved name %q is not a valid app name", name)
		}
	}
}

func TestValidateAppNameAllowsSystemReserved(t *testing.T) {
	if err := ValidateAppName("postgres", false); err == nil {
		t.Fatal("user app named postgres should be reserved")
	}
	if err := ValidateAppName("postgres", true); err != nil {
		t.Fatalf("system postgres: %v", err)
	}
	if err := ValidateAppName("redis", true); err != nil {
		t.Fatalf("plugin redis: %v", err)
	}
	if err := ValidateAppName("demo", false); err != nil {
		t.Fatalf("demo: %v", err)
	}
	if err := ValidateAppName("Bad_Name", false); err == nil {
		t.Fatal("invalid pattern")
	}
}

func TestValidateAppNameRejectsUUID(t *testing.T) {
	for _, name := range []string{
		"11111111-2222-3333-4444-555555555555",
		"1111111122223333444455555555555a",
		"abcdef01-2345-6789-abcd-ef0123456789",
	} {
		for _, sys := range []bool{false, true} {
			if err := ValidateAppName(name, sys); err == nil {
				t.Errorf("ValidateAppName(%q, %v) = nil, want an error", name, sys)
			}
		}
	}
	if err := ValidateAppName("demo-1234", false); err != nil {
		t.Fatalf("ordinary name rejected: %v", err)
	}
}

type expandStub struct {
	app      *ct.App
	release  *ct.Release
	artifact *ct.Artifact
}

func (s expandStub) GetApp(string) (*ct.App, error) {
	if s.app == nil {
		return nil, errors.New("no app")
	}
	return s.app, nil
}
func (s expandStub) GetRelease(string) (*ct.Release, error) {
	if s.release == nil {
		return nil, errors.New("no release")
	}
	return s.release, nil
}
func (s expandStub) GetArtifact(string) (*ct.Artifact, error) {
	if s.artifact == nil {
		return nil, errors.New("no artifact")
	}
	return s.artifact, nil
}
func (expandStub) GetExpandedFormation(string, string) (*ct.ExpandedFormation, error) {
	return nil, errors.New("unused")
}
func (expandStub) CreateApp(*ct.App) error                 { return nil }
func (expandStub) CreateRelease(string, *ct.Release) error { return nil }
func (expandStub) CreateArtifact(*ct.Artifact) error       { return nil }
func (expandStub) PutFormation(*ct.Formation) error        { return nil }
func (expandStub) PutScaleRequest(*ct.ScaleRequest) error  { return nil }
func (expandStub) StreamFormations(*time.Time, chan<- *ct.ExpandedFormation) (stream.Stream, error) {
	return nil, errors.New("unused")
}
func (expandStub) AppList() ([]*ct.App, error) { return nil, nil }
func (expandStub) FormationListActive() ([]*ct.ExpandedFormation, error) {
	return nil, nil
}
func (expandStub) SetAppRelease(string, string) error { return nil }
func (expandStub) PutJob(*ct.Job) error               { return nil }
func (expandStub) JobListActive() ([]*ct.Job, error)  { return nil, nil }
func (expandStub) StreamSinks(*time.Time, chan *ct.Sink) (stream.Stream, error) {
	return nil, errors.New("unused")
}
func (expandStub) ListSinks() ([]*ct.Sink, error)    { return nil, nil }
func (expandStub) VolumeList() ([]*ct.Volume, error) { return nil, nil }
func (expandStub) PutVolume(*ct.Volume) error        { return nil }
func (expandStub) StreamVolumes(*time.Time, chan *ct.Volume) (stream.Stream, error) {
	return nil, errors.New("unused")
}

func TestExpandFormation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	f := &ct.Formation{AppID: "app-1", ReleaseID: "rel-1", Processes: map[string]int{"web": 1}, UpdatedAt: &now}
	stub := expandStub{
		app:      &ct.App{ID: "app-1", Name: "demo"},
		release:  &ct.Release{ID: "rel-1", ArtifactIDs: []string{"art-1"}},
		artifact: &ct.Artifact{ID: "art-1"},
	}
	ef, err := ExpandFormation(stub, f)
	if err != nil {
		t.Fatal(err)
	}
	if ef.App.Name != "demo" || ef.Release.ID != "rel-1" || len(ef.Artifacts) != 1 || ef.Processes["web"] != 1 {
		t.Fatalf("%+v", ef)
	}
	if !ef.UpdatedAt.Equal(now) {
		t.Fatalf("updated at %v", ef.UpdatedAt)
	}
	if _, err := ExpandFormation(expandStub{}, f); err == nil {
		t.Fatal("missing app must fail")
	}
}

func TestFormationKeyString(t *testing.T) {
	k := NewFormationKey("a", "r")
	if k.String() != "a:r" {
		t.Fatalf("%s", k)
	}
}

type fakeVolumeCreator struct {
	got *volume.Info
}

func (f *fakeVolumeCreator) CreateVolume(_ string, info *volume.Info) error {
	if info.ID == "" {
		info.ID = "vol-created"
	}
	cp := *info
	f.got = &cp
	return nil
}

func TestProvisionVolumeCopiesSize(t *testing.T) {
	const size int64 = 4 * 1024 * 1024 * 1024
	h := &fakeVolumeCreator{}
	job := &host.Job{Metadata: map[string]string{
		"flynn-controller.app":     "app",
		"flynn-controller.release": "rel",
		"flynn-controller.type":    "web",
	}}
	info, err := ProvisionVolume(&ct.VolumeReq{Path: "/data", Size: size}, h, job)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != size {
		t.Fatalf("returned Size=%d, want %d", info.Size, size)
	}
	if h.got == nil || h.got.Size != size {
		t.Fatalf("host create Size=%v, want %d", h.got, size)
	}
}

func TestJobConfigUsesProcessArtifact(t *testing.T) {
	web := flynnArtifact(t, map[string]*ct.ImageEntrypoint{
		"_default": {Args: []string{"/web"}},
	}, []*ct.ImageLayer{{ID: "layer-web", Type: ct.ImageLayerTypeSquashfs, Length: 1}})
	web.ID = "art-web"
	worker := flynnArtifact(t, map[string]*ct.ImageEntrypoint{
		"_default": {Args: []string{"/worker"}},
	}, []*ct.ImageLayer{{ID: "layer-worker", Type: ct.ImageLayerTypeSquashfs, Length: 1}})
	worker.ID = "art-worker"
	f := &ct.ExpandedFormation{
		App: &ct.App{ID: "app", Name: "demo", Meta: map[string]string{}},
		Release: &ct.Release{
			ID:          "rel",
			ArtifactIDs: []string{"art-web", "art-worker"},
			Processes: map[string]ct.ProcessType{
				"web":    {Artifact: "art-web", Args: []string{"/web"}},
				"worker": {Artifact: "art-worker", Args: []string{"/worker"}},
			},
		},
		Artifacts: []*ct.Artifact{web, worker},
	}
	job := JobConfig(f, "worker", "host", "uuid")
	if len(job.Mountspecs) != 1 || job.Mountspecs[0].ID != "layer-worker" {
		t.Fatalf("worker mounts %#v", job.Mountspecs)
	}
	if strings.Join(job.Config.Args, " ") != "/worker" {
		t.Fatalf("args %v", job.Config.Args)
	}
	f.Release.Processes["worker"] = ct.ProcessType{Artifact: "missing", Args: []string{"/worker"}}
	missing := JobConfig(f, "worker", "host", "uuid")
	if len(missing.Mountspecs) != 0 {
		t.Fatalf("missing artifact must not fall back to every image: %#v", missing.Mountspecs)
	}
	ids := JobArtifactIDs(f.Release, "web", nil)
	if len(ids) != 1 || ids[0] != "art-web" {
		t.Fatalf("ids %#v", ids)
	}
	explicit := JobArtifactIDs(f.Release, "worker", []string{"chosen"})
	if len(explicit) != 1 || explicit[0] != "chosen" {
		t.Fatalf("explicit %#v", explicit)
	}
}

func TestProvisionVolumeZeroSizeIsUnset(t *testing.T) {
	h := &fakeVolumeCreator{}
	job := &host.Job{Metadata: map[string]string{}}
	info, err := ProvisionVolume(&ct.VolumeReq{Path: "/data"}, h, job)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 0 {
		t.Fatalf("unset Size should stay 0 so the host applies DefaultSize, got %d", info.Size)
	}
}

// TestJobConfigStampsDiscoverdAllowFromFormation: the scheduler stamps the
// controller-computed attachment list (from resource rows), never one
// derived from release env, and app meta cannot override it.
func TestJobConfigStampsDiscoverdAllowFromFormation(t *testing.T) {
	const key = "flynn-controller.discoverd_allow"
	const engines = "flynn-controller.discoverd_engines"
	f := &ct.ExpandedFormation{
		App: &ct.App{ID: "app-1", Name: "demo", Meta: map[string]string{key: "redis-victim-1", engines: "frobdb-victim-1"}},
		Release: &ct.Release{
			ID:        "rel-1",
			Env:       map[string]string{"X": "leader.redis-victim-2.discoverd"},
			Processes: map[string]ct.ProcessType{"web": {}},
		},
		DiscoverdAllow: []string{"redis-lagoon-59415"},
	}
	if got := JobConfig(f, "web", "host1", "u1").Metadata[key]; got != "redis-lagoon-59415" {
		t.Fatalf("allow=%q", got)
	}
	if got := JobConfig(f, "web", "host1", "u1").Metadata[engines]; got != "" {
		t.Fatalf("engines=%q, want none: nothing is attached", got)
	}
	f.DiscoverdEngines = []string{"frobdb-harbor-48291"}
	if got := JobConfig(f, "web", "host1", "u1").Metadata[engines]; got != "frobdb-harbor-48291" {
		t.Fatalf("engines=%q", got)
	}

	f.DiscoverdAllow = []string{}
	if v, ok := JobConfig(f, "web", "host1", "u2").Metadata[key]; !ok || v != "" {
		t.Fatalf("no attachments: allow=%q present=%v, want empty stamp", v, ok)
	}

	// Older controllers do not send the list: leave the key off so the host
	// falls back as it did before, instead of cutting the app off.
	f.DiscoverdAllow = nil
	f.App.Meta = nil
	if _, ok := JobConfig(f, "web", "host1", "u3").Metadata[key]; ok {
		t.Fatal("nil list must not stamp")
	}
}

func TestExpandedFormationDiscoverdAllowJSONKeepsEmpty(t *testing.T) {
	raw, err := json.Marshal(&ct.ExpandedFormation{DiscoverdAllow: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	var back ct.ExpandedFormation
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.DiscoverdAllow == nil {
		t.Fatalf("empty list lost on the wire: %s", raw)
	}
}
