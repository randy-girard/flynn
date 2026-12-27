package types

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	host "github.com/randy-girard/flynn/host/types"
)

func TestDefaultImagePlatformMatchesTheBuild(t *testing.T) {
	if DefaultImagePlatform == nil || DefaultImagePlatform.OS != "linux" {
		t.Fatalf("platform %+v", DefaultImagePlatform)
	}
	if DefaultImagePlatform.Architecture != runtime.GOARCH {
		t.Fatalf("image platform %q does not match this build's %q", DefaultImagePlatform.Architecture, runtime.GOARCH)
	}
	if got := ImagePlatformFor("aarch64"); got.Architecture != "arm64" || got.OS != "linux" {
		t.Fatalf("aarch64: %+v", got)
	}
	if got := ImagePlatformFor("x86_64"); got.Architecture != "amd64" || got.OS != "linux" {
		t.Fatalf("x86_64: %+v", got)
	}
	amd := ImagePlatformFor("amd64")
	other := ImagePlatformFor("amd64")
	amd.OS = "changed"
	if other.OS == "changed" || DefaultImagePlatform.OS == "changed" {
		t.Fatal("image platforms must not share one struct")
	}
}

func TestParseJobRestartInterval(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantDur time.Duration
		wantErr bool
	}{
		{"", "24h", 24 * time.Hour, false},
		{"  24H ", "24h", 24 * time.Hour, false},
		{"72h", "72h", 72 * time.Hour, false},
		{"1h", "1h", time.Hour, false},
		{"0", "off", 0, false},
		{"0s", "off", 0, false},
		{"off", "off", 0, false},
		{"Disabled", "off", 0, false},
		{"59m", "", 0, true},
		{"-24h", "", 0, true},
		{"soon", "", 0, true},
	}
	for _, tc := range cases {
		got, dur, err := ParseJobRestartInterval(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%q: err=%v wantErr=%t", tc.in, err, tc.wantErr)
		}
		if got != tc.want || dur != tc.wantDur {
			t.Fatalf("%q: got (%q, %s), want (%q, %s)", tc.in, got, dur, tc.want, tc.wantDur)
		}
	}
}

func TestWithoutBuildPlaceholders(t *testing.T) {
	placeholder := &Release{ID: "ph", Meta: map[string]string{MetaBuildPlaceholder: "true"}}
	real := &Release{ID: "real"}
	other := &Release{ID: "other", Meta: map[string]string{"git": "true"}}
	got := WithoutBuildPlaceholders([]*Release{real, placeholder, nil, other})
	if len(got) != 2 || got[0].ID != "real" || got[1].ID != "other" {
		t.Fatalf("got %#v, want the real releases only", got)
	}
}

func TestProcessCap(t *testing.T) {
	if n, unlimited := (*RuntimeSettings)(nil).ProcessCap(); unlimited || n != DefaultMaxProcesses {
		t.Fatalf("nil settings = %d unlimited=%t, want default 10", n, unlimited)
	}
	if n, unlimited := (&RuntimeSettings{}).ProcessCap(); !unlimited || n != 0 {
		t.Fatalf("null cap = %d unlimited=%t, want unlimited", n, unlimited)
	}
	ten := 10
	if n, unlimited := (&RuntimeSettings{MaxProcesses: &ten}).ProcessCap(); unlimited || n != 10 {
		t.Fatalf("stored 10 = %d unlimited=%t", n, unlimited)
	}
	zero := 0
	if n, unlimited := (&RuntimeSettings{MaxProcesses: &zero}).ProcessCap(); unlimited || n != DefaultMaxProcesses {
		t.Fatalf("corrupt 0 = %d unlimited=%t, want default and not unlimited", n, unlimited)
	}
	var decoded RuntimeSettings
	if err := json.Unmarshal([]byte(`{"max_processes":null}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, unlimited := decoded.ProcessCap(); !unlimited {
		t.Fatal("JSON null must be unlimited")
	}
	if err := json.Unmarshal([]byte(`{"max_processes":10}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if n, unlimited := decoded.ProcessCap(); unlimited || n != 10 {
		t.Fatalf("JSON 10 = %d unlimited=%t", n, unlimited)
	}
	copied := decoded.Copy()
	*decoded.MaxProcesses = 4
	if n, _ := copied.ProcessCap(); n != 10 {
		t.Fatalf("copy aliased the cap: %d", n)
	}
	fresh := (*RuntimeSettings)(nil).Copy()
	if n, unlimited := fresh.ProcessCap(); unlimited || n != DefaultMaxProcesses {
		t.Fatalf("nil copy = %d unlimited=%t", n, unlimited)
	}
}

func TestJobRestartIntervalDurationDefaultsOn(t *testing.T) {
	var nilSettings *RuntimeSettings
	for name, s := range map[string]*RuntimeSettings{
		"nil":     nilSettings,
		"empty":   {},
		"invalid": {JobRestartInterval: "bogus"},
	} {
		if got := s.JobRestartIntervalDuration(); got != 24*time.Hour {
			t.Fatalf("%s: got %s, want 24h (enabled by default)", name, got)
		}
	}
	if got := (&RuntimeSettings{JobRestartInterval: "off"}).JobRestartIntervalDuration(); got != 0 {
		t.Fatalf("off: got %s, want 0", got)
	}
	if got := (&RuntimeSettings{JobRestartInterval: "48h"}).JobRestartIntervalDuration(); got != 48*time.Hour {
		t.Fatalf("48h: got %s", got)
	}
}

func TestRedisApplianceStrategy(t *testing.T) {
	app := NewRedisApplianceApp("redis-11111111-2222-3333-4444-555555555555")
	if !app.RedisAppliance() {
		t.Fatal("NewRedisApplianceApp must be classified as a redis appliance")
	}
	if app.Strategy != RedisApplianceStrategy {
		t.Fatalf("Strategy = %q, want %q", app.Strategy, RedisApplianceStrategy)
	}
	if app.EnsureRedisApplianceStrategy() {
		t.Fatal("already-correct strategy must be a no-op")
	}

	stale := &App{
		Name:     "redis-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Meta:     map[string]string{"flynn-system-app": "true"},
		Strategy: "all-at-once",
	}
	if !stale.EnsureRedisApplianceStrategy() {
		t.Fatal("all-at-once redis appliance must switch to one-down-one-up")
	}
	if stale.Strategy != RedisApplianceStrategy {
		t.Fatalf("Strategy = %q, want %q", stale.Strategy, RedisApplianceStrategy)
	}

	user := &App{Name: "upgrade-smoke", Strategy: "all-at-once"}
	if user.EnsureRedisApplianceStrategy() {
		t.Fatal("non-appliance apps must not have their strategy rewritten")
	}
	if user.Strategy != "all-at-once" {
		t.Fatalf("user Strategy = %q, want all-at-once", user.Strategy)
	}
}

func TestRedisApplianceClassification(t *testing.T) {
	system := map[string]string{"flynn-system-app": "true"}
	cases := []struct {
		name string
		meta map[string]string
		want bool
	}{
		{"redis-11111111-2222-3333-4444-555555555555", system, true},
		{"redis", system, false}, // redis-api system app is not an appliance
		{"redis-11111111-2222-3333-4444-555555555555", nil, false},
		{"redis-11111111-2222-3333-4444-555555555555", map[string]string{"flynn-system-app": "false"}, false},
		{"redis-11111111-2222-3333-4444-555555555555", map[string]string{"flynn-system-app": "true"}, true},
		{"upgrade-smoke", system, false},
		{"mariadb", system, false},
	}
	for _, c := range cases {
		app := &App{Name: c.name, Meta: c.meta}
		if got := app.RedisAppliance(); got != c.want {
			t.Errorf("RedisAppliance name=%q system=%v = %v, want %v", c.name, c.meta != nil, got, c.want)
		}
	}
}

func TestPluginMeta(t *testing.T) {
	app := &App{Name: "widget", Meta: map[string]string{"flynn-plugin": "true", "flynn-system-app": "true"}}
	if !app.Plugin() || !app.System() {
		t.Fatal("plugin apps are system apps with flynn-plugin=true")
	}
	if (&App{Name: "widget"}).Plugin() {
		t.Fatal("missing meta is not a plugin")
	}
}

func TestDatastore(t *testing.T) {
	system := map[string]string{"flynn-system-app": "true"}
	if !(&App{Name: "pg-x", Meta: map[string]string{"flynn-datastore": "true"}}).Datastore() {
		t.Fatal("flynn-datastore meta")
	}
	for _, name := range []string{
		"postgres", "postgres-plugin", "pg-amber-abcdef",
		"mysql", "mysql-plugin", "mysql-amber-abcdef", "mariadb",
		"mongodb", "mongodb-plugin", "mongodb-grove-xyzxyz",
		"redis", "redis-plugin", "redis-11111111-2222-3333-4444-555555555555", "redis-harbor-abcdef",
		"kafka", "kafka-plugin", "kafka-delta-abcdef",
		"clickhouse", "clickhouse-plugin", "clickhouse-fjord-abcdef",
	} {
		if !(&App{Name: name, Meta: system}).Datastore() {
			t.Fatalf("%s system app must be a datastore without flynn-datastore meta", name)
		}
	}
	if !NewRedisApplianceApp("redis-deadbeef-0000-0000-0000-000000000000").Datastore() {
		t.Fatal("redis appliance")
	}
	if (&App{Name: "mysql-reports"}).Datastore() {
		t.Fatal("user app named like a store prefix is not a datastore")
	}
	if (&App{Name: "shop"}).Datastore() {
		t.Fatal("user app")
	}
	if (&App{Name: "controller", Meta: system}).Datastore() {
		t.Fatal("controller is not a datastore")
	}
	if (&App{Name: "dashboard", Meta: map[string]string{"flynn-system-app": "true", "flynn-plugin": "true"}}).Datastore() {
		t.Fatal("non-store plugin is not a datastore")
	}
	var nilApp *App
	if nilApp.Datastore() {
		t.Fatal("nil app")
	}
}

func TestNewRedisApplianceAppMetaAndStrategy(t *testing.T) {
	app := NewRedisApplianceApp("redis-deadbeef-0000-0000-0000-000000000000")
	if app.Meta["flynn-system-app"] != "true" || app.Meta["flynn-datastore"] != "true" {
		t.Fatalf("Meta = %v, want flynn-system-app and flynn-datastore", app.Meta)
	}
	if RedisApplianceStrategy != "one-down-one-up" {
		t.Fatalf("RedisApplianceStrategy = %q, want one-down-one-up", RedisApplianceStrategy)
	}
}

func TestEnsureRedisApplianceStrategyEmptyAndOneByOne(t *testing.T) {
	for _, stale := range []string{"", "all-at-once", "one-by-one"} {
		app := &App{
			Name:     "redis-11111111-2222-3333-4444-555555555555",
			Meta:     map[string]string{"flynn-system-app": "true"},
			Strategy: stale,
		}
		if !app.EnsureRedisApplianceStrategy() {
			t.Fatalf("strategy %q must switch to one-down-one-up", stale)
		}
		if app.Strategy != RedisApplianceStrategy {
			t.Fatalf("Strategy = %q after %q", app.Strategy, stale)
		}
	}
	if (&App{}).EnsureRedisApplianceStrategy() {
		t.Fatal("nil-name app must not be treated as a redis appliance")
	}
	already := NewRedisApplianceApp("redis-11111111-2222-3333-4444-555555555555")
	if already.EnsureRedisApplianceStrategy() {
		t.Fatal("one-down-one-up must be a no-op when already set")
	}
}

func TestEnsureRouterStrategy(t *testing.T) {
	system := map[string]string{"flynn-system-app": "true"}
	router := &App{Name: "router", Meta: system, Strategy: "all-at-once"}
	if !router.Router() {
		t.Fatal("system app named router must be classified as the cluster router")
	}
	if !router.EnsureRouterStrategy() {
		t.Fatal("all-at-once router must switch to one-down-one-up")
	}
	if router.Strategy != RouterStrategy {
		t.Fatalf("Strategy = %q, want %q", router.Strategy, RouterStrategy)
	}
	if router.EnsureRouterStrategy() {
		t.Fatal("already-correct router strategy must be a no-op")
	}

	for _, stale := range []string{"", "all-at-once", "one-by-one"} {
		app := &App{Name: "router", Meta: system, Strategy: stale}
		if !app.EnsureRouterStrategy() {
			t.Fatalf("strategy %q must switch to one-down-one-up", stale)
		}
	}

	user := &App{Name: "router", Strategy: "all-at-once"}
	if user.Router() || user.EnsureRouterStrategy() {
		t.Fatal("non-system app named router must not have its strategy rewritten")
	}
	other := &App{Name: "blobstore", Meta: system, Strategy: "all-at-once"}
	if other.EnsureRouterStrategy() {
		t.Fatal("other system apps must not have their strategy rewritten")
	}
	if (&App{}).EnsureRouterStrategy() {
		t.Fatal("empty app must not be treated as the router")
	}
	if RouterStrategy != "one-down-one-up" {
		t.Fatalf("RouterStrategy = %q, want one-down-one-up", RouterStrategy)
	}
}

func TestEnsureControllerStrategy(t *testing.T) {
	system := map[string]string{"flynn-system-app": "true"}
	controller := &App{Name: "controller", Meta: system, Strategy: "one-by-one"}
	if !controller.Controller() {
		t.Fatal("system app named controller must be classified as the cluster controller")
	}
	if !controller.EnsureControllerStrategy(1) {
		t.Fatal("one-by-one controller must switch to all-at-once on 1 host")
	}
	if controller.Strategy != ControllerStrategy {
		t.Fatalf("Strategy = %q, want %q", controller.Strategy, ControllerStrategy)
	}
	if controller.EnsureControllerStrategy(1) {
		t.Fatal("already-correct 1-host controller strategy must be a no-op")
	}

	ha := &App{Name: "controller", Meta: system, Strategy: "all-at-once"}
	if !ha.EnsureControllerStrategy(3) {
		t.Fatal("all-at-once controller must switch to one-by-one on 3 hosts")
	}
	if ha.Strategy != ControllerHAStrategy {
		t.Fatalf("HA Strategy = %q, want %q", ha.Strategy, ControllerHAStrategy)
	}
	if ha.EnsureControllerStrategy(3) {
		t.Fatal("already-correct HA controller strategy must be a no-op")
	}

	for _, stale := range []string{"", "one-by-one", "one-down-one-up"} {
		app := &App{Name: "controller", Meta: system, Strategy: stale}
		if !app.EnsureControllerStrategy(1) {
			t.Fatalf("strategy %q must switch to all-at-once on 1 host", stale)
		}
	}

	user := &App{Name: "controller", Strategy: "one-by-one"}
	if user.Controller() || user.EnsureControllerStrategy(1) {
		t.Fatal("non-system app named controller must not have its strategy rewritten")
	}
	other := &App{Name: "blobstore", Meta: system, Strategy: "one-by-one"}
	if other.EnsureControllerStrategy(1) {
		t.Fatal("other system apps must not have their strategy rewritten")
	}
	if (&App{}).EnsureControllerStrategy(1) {
		t.Fatal("empty app must not be treated as the controller")
	}
	if ControllerStrategy != "all-at-once" {
		t.Fatalf("ControllerStrategy = %q, want all-at-once", ControllerStrategy)
	}
	if ControllerHAStrategy != "one-by-one" {
		t.Fatalf("ControllerHAStrategy = %q, want one-by-one", ControllerHAStrategy)
	}
}

func TestReleaseDeployKind(t *testing.T) {
	cases := []struct {
		name   string
		rel    *Release
		git    bool
		slug   bool
		docker bool
	}{
		{name: "nil", rel: nil},
		{name: "empty", rel: &Release{}},
		{
			name: "slug heroku-24",
			rel:  &Release{Meta: map[string]string{"git": "true", "slugrunner.stack": "heroku-24"}},
			git:  true, slug: true,
		},
		{
			name: "slug default stack",
			rel:  &Release{Meta: map[string]string{"git": "true"}},
			git:  true, slug: true,
		},
		{
			name: "container stack",
			rel:  &Release{Meta: map[string]string{"git": "true", "slugrunner.stack": "container"}},
			git:  true, slug: false,
		},
		{
			name:   "docker receive",
			rel:    &Release{Meta: map[string]string{"docker-receive": "true"}},
			docker: true,
		},
	}
	for _, tc := range cases {
		if got := tc.rel.IsGitDeploy(); got != tc.git {
			t.Errorf("%s IsGitDeploy=%v want %v", tc.name, got, tc.git)
		}
		if got := tc.rel.IsSlugDeploy(); got != tc.slug {
			t.Errorf("%s IsSlugDeploy=%v want %v", tc.name, got, tc.slug)
		}
		if got := tc.rel.IsDockerReceiveDeploy(); got != tc.docker {
			t.Errorf("%s IsDockerReceiveDeploy=%v want %v", tc.name, got, tc.docker)
		}
	}
}

func TestIsSireniaSingleton(t *testing.T) {
	if (*Release)(nil).IsSireniaSingleton() {
		t.Fatal("nil release must not be a sirenia singleton")
	}
	ha := &Release{Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "false"}}
	if ha.IsSireniaSingleton() {
		t.Fatal("HA postgres (SINGLETON=false) must not defer as singleton")
	}
	unset := &Release{Env: map[string]string{"SIRENIA_PROCESS": "postgres"}}
	if unset.IsSireniaSingleton() {
		t.Fatal("sirenia without SINGLETON=true must not be treated as singleton")
	}
	one := &Release{Env: map[string]string{"SIRENIA_PROCESS": "postgres", "SINGLETON": "true"}}
	if !one.IsSirenia() || !one.IsSireniaSingleton() {
		t.Fatal("SINGLETON=true postgres must be a sirenia singleton")
	}
}

func TestArtifactIsSlugrunner(t *testing.T) {
	if (*Artifact)(nil).IsSlugrunner() {
		t.Fatal("nil artifact must not be slugrunner")
	}
	if (&Artifact{Meta: map[string]string{"flynn.component": "slugbuilder-24"}}).IsSlugrunner() {
		t.Fatal("slugbuilder must not count as slugrunner")
	}
	if !(&Artifact{Meta: map[string]string{"flynn.component": "slugrunner"}}).IsSlugrunner() {
		t.Fatal("legacy slugrunner alias must match")
	}
	if !(&Artifact{Meta: map[string]string{"flynn.component": "slugrunner-24"}}).IsSlugrunner() {
		t.Fatal("heroku-24 slugrunner-24 must be updated on flynn-host update")
	}
}

func TestIsInternalProcessType(t *testing.T) {
	for _, name := range []string{"slugbuilder", "SlugBuilder", "slugbuilder-24", "dockerbuilder", "slugrunner", "slugrunner-24"} {
		if !IsInternalProcessType(name) {
			t.Fatalf("%q must be an internal process type", name)
		}
	}
	for _, name := range []string{"web", "worker", "run", "runner", "console", "release", "postgres", ""} {
		if IsInternalProcessType(name) {
			t.Fatalf("%q must not be an internal process type", name)
		}
	}
}

func TestArchivesJobOutput(t *testing.T) {
	for _, name := range []string{"slugbuilder", "SlugBuilder", "slugbuilder-24", "dockerbuilder", "dockerbuilder-24", "release", "postdeploy", "Postdeploy"} {
		if !ArchivesJobOutput(name) {
			t.Fatalf("%q must be stored when the job stops", name)
		}
	}
	for _, name := range []string{"web", "worker", "run", "runner", "console", "slugrunner", "slugrunner-24", "flynn-app-json", ""} {
		if ArchivesJobOutput(name) {
			t.Fatalf("%q must not be stored as deploy output", name)
		}
	}
}

func TestAppIsBuilding(t *testing.T) {
	if AppIsBuilding([]*Job{{Type: "web", State: JobStateUp}}) {
		t.Fatal("user jobs are not a git-push build")
	}
	if !AppIsBuilding([]*Job{{Type: "slugbuilder", State: JobStateUp}}) {
		t.Fatal("running slugbuilder is a git-push build")
	}
	if !AppIsBuilding([]*Job{{Type: "dockerbuilder", State: JobStateStarting}}) {
		t.Fatal("starting dockerbuilder is a git-push build")
	}
	if AppIsBuilding([]*Job{{Type: "release", State: JobStateUp}}) {
		t.Fatal("release jobs must not pin building after the command exits")
	}
	if AppIsBuilding([]*Job{{Type: "slugbuilder", State: JobStateStopping}}) {
		t.Fatal("stopping builder must not pin building")
	}
	if AppIsBuilding([]*Job{{Type: "slugbuilder", State: JobStateDown}}) {
		t.Fatal("finished builder is not building")
	}
	if IsBuilderProcessType("slugrunner") || IsBuilderProcessType("web") {
		t.Fatal("slugrunner/web are not builder jobs")
	}
}

func TestAppMetaIsBuilding(t *testing.T) {
	now := time.Date(2026, 10, 3, 15, 0, 0, 0, time.UTC)
	if AppMetaIsBuilding(nil, now) {
		t.Fatal("empty meta is not building")
	}
	if !AppMetaIsBuilding(map[string]string{MetaAppBuilding: now.Add(-time.Minute).Format(time.RFC3339)}, now) {
		t.Fatal("fresh git-push mark is building")
	}
	if AppMetaIsBuilding(map[string]string{MetaAppBuilding: now.Add(-31 * time.Minute).Format(time.RFC3339)}, now) {
		t.Fatal("stale git-push mark expired")
	}
	if !AppMetaIsBuilding(map[string]string{MetaAppBuilding: "true"}, now) {
		t.Fatal("true is building")
	}
	meta := MarkAppBuildingMeta(nil)
	if !AppMetaIsBuilding(meta, time.Now()) {
		t.Fatal("MarkAppBuildingMeta must be readable")
	}
	if AppMetaIsBuilding(ClearAppBuildingMeta(meta), time.Now()) {
		t.Fatal("cleared mark is not building")
	}
}

func TestAppBuildingShownDropsACancelledPush(t *testing.T) {
	now := time.Date(2026, 10, 16, 15, 0, 0, 0, time.UTC)
	fresh := map[string]string{MetaAppBuilding: now.Add(-5 * time.Second).Format(time.RFC3339)}
	old := map[string]string{MetaAppBuilding: now.Add(-2 * time.Minute).Format(time.RFC3339)}
	if !AppBuildingShown(fresh, nil, now) {
		t.Fatal("a new mark with no job yet is still compiling")
	}
	if AppBuildingShown(old, nil, now) {
		t.Fatal("a mark with no builder job is a cancelled push")
	}
	running := []*Job{{Type: "slugbuilder", State: JobStateUp}}
	if !AppBuildingShown(old, running, now) {
		t.Fatal("a running builder is compiling even when the mark is old")
	}
	if AppBuildingShown(old, []*Job{{Type: "slugbuilder", State: JobStateDown}}, now) {
		t.Fatal("a finished builder must not keep the compiling flag")
	}
}

func TestIsReleaseProcessType(t *testing.T) {
	if !IsReleaseProcessType("release") || !IsReleaseProcessType("Release") {
		t.Fatal("release must match")
	}
	if IsReleaseProcessType("web") || IsReleaseProcessType("release-web") || IsReleaseProcessType("") {
		t.Fatal("non-release types must not match")
	}
}

func TestProcessDisplayCommand(t *testing.T) {
	if got := ProcessDisplayCommand(ProcessType{Command: "rake db:migrate", Args: []string{"/runner/init", "start", "release"}}); got != "rake db:migrate" {
		t.Fatalf("procfile = %q", got)
	}
	if got := ProcessDisplayCommand(ProcessType{Args: []string{"/bin/app", "serve"}}); got != "/bin/app serve" {
		t.Fatalf("docker args = %q", got)
	}
	if got := ProcessDisplayCommand(ProcessType{Args: []string{"/runner/init", "start", "web"}}); got != "web" {
		t.Fatalf("slug wrapper fallback = %q", got)
	}
}

func TestWithoutReleaseProcessCounts(t *testing.T) {
	got := WithoutReleaseProcessCounts(map[string]int{"web": 2, "release": 1, "worker": 3})
	if _, ok := got["release"]; ok {
		t.Fatalf("release still present: %#v", got)
	}
	if got["web"] != 2 || got["worker"] != 3 {
		t.Fatalf("got %#v", got)
	}
	if WithoutReleaseProcessCounts(nil) != nil {
		t.Fatal("nil in must stay nil")
	}
}

func TestReleasePhaseNewJob(t *testing.T) {
	if ReleasePhaseNewJob(nil) != nil {
		t.Fatal("nil release")
	}
	if ReleasePhaseNewJob(&Release{Processes: map[string]ProcessType{"web": {}}}) != nil {
		t.Fatal("no release type")
	}
	rel := &Release{
		ID: "rel-1",
		Processes: map[string]ProcessType{
			ProcessTypeRelease: {Args: []string{"/runner/init", "start", "release"}, Command: "rake db:migrate"},
		},
	}
	job := ReleasePhaseNewJob(rel)
	if job == nil || job.Type != ProcessTypeRelease || job.ReleaseID != "rel-1" {
		t.Fatalf("job = %#v", job)
	}
	if len(job.Args) != 3 || job.Args[2] != "release" {
		t.Fatalf("args = %#v", job.Args)
	}
	if len(job.ArtifactIDs) != 0 {
		t.Fatalf("empty process artifact must keep the release artifacts, got %#v", job.ArtifactIDs)
	}
	rel.Processes[ProcessTypeRelease] = ProcessType{Args: []string{"./deployment-tasks.sh"}, Artifact: "art-rel"}
	picked := ReleasePhaseNewJob(rel)
	if picked == nil || len(picked.ArtifactIDs) != 1 || picked.ArtifactIDs[0] != "art-rel" {
		t.Fatalf("release image %#v", picked)
	}
}

func TestReleasePhaseCompleted(t *testing.T) {
	zero := int32(0)
	fail := int32(1)
	jobs := []*Job{
		{ReleaseID: "rel-1", Type: ProcessTypeRelease, State: JobStateDown, ExitStatus: &zero},
	}
	if !ReleasePhaseCompleted(jobs, "rel-1") {
		t.Fatal("successful release job should complete the phase")
	}
	if ReleasePhaseCompleted(jobs, "rel-2") {
		t.Fatal("other release must not count")
	}
	if ReleasePhaseCompleted([]*Job{{ReleaseID: "rel-1", Type: ProcessTypeRelease, State: JobStateDown, ExitStatus: &fail}}, "rel-1") {
		t.Fatal("failed exit must not complete the phase")
	}
}

// flynn kill, or a host that shuts down, gives the job an exit status of its own (EDGE-126).
func TestAStoppedReleaseJobIsNotACompletedRun(t *testing.T) {
	status := int32(host.StoppedExitStatus)
	if ReleasePhaseCompleted([]*Job{{ReleaseID: "rel-1", Type: ProcessTypeRelease, State: JobStateDown, ExitStatus: &status}}, "rel-1") {
		t.Error("the next deploy would not run the command")
	}
	if got := ReleasePhaseExitError(int(status)).Error(); got != "release command was stopped before its end (exit status 143)" {
		t.Error(got)
	}
	if got := ReleasePhaseExitError(1).Error(); got != "release command failed with exit status 1" {
		t.Error(got)
	}
}

func TestNewJobProcessType(t *testing.T) {
	if got := NewJobProcessType(NewJob{}, false); got != ProcessTypeRunner {
		t.Fatalf("detached = %q, want runner", got)
	}
	if got := NewJobProcessType(NewJob{TTY: true}, false); got != ProcessTypeConsole {
		t.Fatalf("tty = %q, want console", got)
	}
	if got := NewJobProcessType(NewJob{}, true); got != ProcessTypeConsole {
		t.Fatalf("attach = %q, want console", got)
	}
	if got := NewJobProcessType(NewJob{Type: "custom"}, true); got != "custom" {
		t.Fatalf("explicit = %q, want custom", got)
	}
}

func TestManagedCertificateAddErrorSetsLastError(t *testing.T) {
	cert := &ManagedCertificate{Domain: "ex.com"}
	cert.AddError("order_error", "rate limited")
	if len(cert.Errors) != 1 || cert.Errors[0].Type != "order_error" {
		t.Fatalf("Errors = %+v", cert.Errors)
	}
	if cert.LastError == nil || *cert.LastError != "order_error: rate limited" {
		t.Fatalf("LastError = %v", cert.LastError)
	}
	if cert.LastErrorAt == nil {
		t.Fatal("LastErrorAt not set")
	}
}

func TestProcessTypeUnmarshalRuntime(t *testing.T) {
	var next ProcessType
	if err := json.Unmarshal([]byte(`{"runtime":"large"}`), &next); err != nil {
		t.Fatal(err)
	}
	if next.RuntimeProfile != "large" {
		t.Fatalf("runtime = %q", next.RuntimeProfile)
	}
	var legacy ProcessType
	if err := json.Unmarshal([]byte(`{"runtime_profile":"small"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.RuntimeProfile != "small" {
		t.Fatalf("legacy runtime_profile = %q", legacy.RuntimeProfile)
	}
	raw, err := json.Marshal(ProcessType{RuntimeProfile: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"runtime":"medium"`) {
		t.Fatalf("marshal = %s", raw)
	}
	if strings.Contains(string(raw), "runtime_profile") {
		t.Fatalf("marshal still used runtime_profile: %s", raw)
	}
}

func TestImageManifestRawManifestEscapesTabs(t *testing.T) {
	manifest := ImageManifest{
		Type: ImageManifestTypeV1,
		Entrypoints: map[string]*ImageEntrypoint{
			"_default": {Env: map[string]string{"TAB": "test\ttest"}},
		},
	}
	raw := manifest.RawManifest()
	if !json.Valid(raw) {
		t.Fatalf("manifest is not valid JSON: %q", raw)
	}
	var back ImageManifest
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, raw)
	}
	got := back.Entrypoints["_default"].Env["TAB"]
	if got != "test\ttest" {
		t.Fatalf("TAB = %q", got)
	}
}

func TestReleasePhaseRunning(t *testing.T) {
	zero := int32(0)
	jobs := []*Job{
		{ID: "done", ReleaseID: "rel-1", Type: ProcessTypeRelease, State: JobStateDown, ExitStatus: &zero},
		{ID: "web", ReleaseID: "rel-1", Type: "web", State: JobStateUp},
		{ID: "other", ReleaseID: "rel-2", Type: ProcessTypeRelease, State: JobStateUp},
	}
	if j := ReleasePhaseRunning(jobs, "rel-1"); j != nil {
		t.Fatalf("a finished release job counted as running: %s", j.ID)
	}
	if j := ReleasePhaseRunning(jobs, "rel-2"); j == nil || j.ID != "other" {
		t.Fatalf("running release job of rel-2 not found: %v", j)
	}
	for _, st := range []JobState{JobStatePending, JobStateBlocked, JobStateStarting, JobStateUp, JobStateStopping} {
		if ReleasePhaseRunning([]*Job{{ID: "r", ReleaseID: "rel-1", Type: "Release", State: st}}, "rel-1") == nil {
			t.Fatalf("state %s not counted as running", st)
		}
	}
	if ReleasePhaseRunning(jobs, "") != nil {
		t.Fatal("empty release id matched")
	}
}

// A release job that is down without an exit status did not report success.
func TestReleasePhaseCompletedNeedsAnExitStatus(t *testing.T) {
	if ReleasePhaseCompleted([]*Job{{ReleaseID: "rel-1", Type: ProcessTypeRelease, State: JobStateDown}}, "rel-1") {
		t.Fatal("a release job with no exit status counted as completed")
	}
}

// A release job that went down without an exit status a moment ago may
// still be running on a host the scheduler does not follow.
func TestReleasePhaseUnsettled(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	hostErr := "failed to start"
	zero := int32(0)
	job := func(j Job) []*Job {
		j.ReleaseID, j.Type = "rel-1", ProcessTypeRelease
		return []*Job{&j}
	}
	for name, tc := range map[string]struct {
		jobs []*Job
		want bool
	}{
		"down without exit, recent": {job(Job{State: JobStateDown, UpdatedAt: at(time.Minute)}), true},
		"down without exit, old":    {job(Job{State: JobStateDown, UpdatedAt: at(time.Hour)}), false},
		"down with exit":            {job(Job{State: JobStateDown, ExitStatus: &zero, UpdatedAt: at(time.Minute)}), false},
		"failed to start":           {job(Job{State: JobStateDown, HostError: &hostErr, UpdatedAt: at(time.Minute)}), false},
		"running":                   {job(Job{State: JobStateUp, UpdatedAt: at(time.Minute)}), false},
		"another release":           {[]*Job{{ReleaseID: "rel-2", Type: ProcessTypeRelease, State: JobStateDown, UpdatedAt: at(time.Minute)}}, false},
		"another process type":      {[]*Job{{ReleaseID: "rel-1", Type: "web", State: JobStateDown, UpdatedAt: at(time.Minute)}}, false},
	} {
		if got := ReleasePhaseUnsettled(tc.jobs, "rel-1", 10*time.Minute, now) != nil; got != tc.want {
			t.Errorf("%s: unsettled = %v, want %v", name, got, tc.want)
		}
	}
}
