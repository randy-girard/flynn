package plugin

import (
	"errors"
	"path/filepath"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type releaseMap map[string]*ct.Release

func (m releaseMap) GetAppRelease(appID string) (*ct.Release, error) {
	r, ok := m[appID]
	if !ok {
		return nil, errors.New("not found")
	}
	return r, nil
}

func TestClusterEnvRequiresControllerKey(t *testing.T) {
	_, err := ClusterEnv(releaseMap{})
	if err == nil {
		t.Fatal("missing controller/postgres releases must fail")
	}

	_, err = ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{"SINGLETON": "true"}},
		"postgres":   {Env: map[string]string{}},
	})
	if err == nil {
		t.Fatal("empty keys must fail closed")
	}
}

func TestClusterEnvPrefersControllerKeyOverAuthKey(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{
			"CONTROLLER_KEY":       "from-controller",
			"AUTH_KEY":             "legacy-auth",
			"CLUSTER_DOMAIN":       "example.local",
			"DEFAULT_ROUTE_DOMAIN": "routes.example.local",
			"SINGLETON":            "true",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["CONTROLLER_KEY"] != "from-controller" {
		t.Fatalf("CONTROLLER_KEY=%q", env["CONTROLLER_KEY"])
	}
	if env["CLUSTER_DOMAIN"] != "example.local" {
		t.Fatalf("CLUSTER_DOMAIN=%q", env["CLUSTER_DOMAIN"])
	}
	if env["DEFAULT_ROUTE_DOMAIN"] != "routes.example.local" {
		t.Fatalf("DEFAULT_ROUTE_DOMAIN=%q", env["DEFAULT_ROUTE_DOMAIN"])
	}
	if env["SINGLETON"] != "true" {
		t.Fatalf("SINGLETON=%q", env["SINGLETON"])
	}
}

func TestClusterEnvFallsBackToAuthKeyAndRouteDomain(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"postgres": {Env: map[string]string{
			"AUTH_KEY":             "legacy-auth",
			"DEFAULT_ROUTE_DOMAIN": "routes.example.local",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["CONTROLLER_KEY"] != "legacy-auth" {
		t.Fatalf("AUTH_KEY fallback: %q", env["CONTROLLER_KEY"])
	}
	if env["CLUSTER_DOMAIN"] != "routes.example.local" {
		t.Fatalf("CLUSTER_DOMAIN should copy DEFAULT_ROUTE_DOMAIN, got %q", env["CLUSTER_DOMAIN"])
	}
	if env["SINGLETON"] != "false" {
		t.Fatalf("default SINGLETON=%q", env["SINGLETON"])
	}
}

func TestClusterEnvCopiesDiscoverdAuthKey(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{"CONTROLLER_KEY": "ck"}},
		"discoverd":  {Env: map[string]string{"DISCOVERD_AUTH_KEY": "disc-secret"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["DISCOVERD_AUTH_KEY"] != "disc-secret" {
		t.Fatalf("DISCOVERD_AUTH_KEY=%q", env["DISCOVERD_AUTH_KEY"])
	}
}

func TestClusterEnvFallsBackToProcessDiscoverdAuthKey(t *testing.T) {
	t.Setenv("DISCOVERD_AUTH_KEY", "from-host-json")
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{"CONTROLLER_KEY": "ck"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["DISCOVERD_AUTH_KEY"] != "from-host-json" {
		t.Fatalf("DISCOVERD_AUTH_KEY=%q", env["DISCOVERD_AUTH_KEY"])
	}

	t.Setenv("DISCOVERD_AUTH_KEY", "from-env-ignored")
	env, err = ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{"CONTROLLER_KEY": "ck"}},
		"discoverd":  {Env: map[string]string{"DISCOVERD_AUTH_KEY": "from-discoverd"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["DISCOVERD_AUTH_KEY"] != "from-discoverd" {
		t.Fatalf("app release must win over process env, got %q", env["DISCOVERD_AUTH_KEY"])
	}
}

func TestClusterEnvCopiesGitreceiveAccessTokens(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{
			"CONTROLLER_KEY": "ck",
			"CLUSTER_DOMAIN": "ex.local",
		}},
		"gitreceive": {Env: map[string]string{
			"ACCESS_TOKEN_KEY":         "pub",
			"ACCESS_TOKEN_SIGNING_KEY": "priv",
			"GIT_URL":                  "https://git.ex.local",
			"IMAGE_URL":                "https://images.ex.local",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["ACCESS_TOKEN_KEY"] != "pub" {
		t.Fatalf("ACCESS_TOKEN_KEY=%q", env["ACCESS_TOKEN_KEY"])
	}
	if env["ACCESS_TOKEN_SIGNING_KEY"] != "priv" {
		t.Fatalf("ACCESS_TOKEN_SIGNING_KEY=%q", env["ACCESS_TOKEN_SIGNING_KEY"])
	}
	if env["ACCESS_TOKEN_PRIVATE_KEY"] != "priv" {
		t.Fatalf("ACCESS_TOKEN_PRIVATE_KEY=%q", env["ACCESS_TOKEN_PRIVATE_KEY"])
	}
	if env["GIT_URL"] != "https://git.ex.local" || env["IMAGE_URL"] != "https://images.ex.local" {
		t.Fatalf("urls %+v", env)
	}
}

func TestClusterEnvDerivesGitAndImageURLsFromDomain(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{
			"CONTROLLER_KEY":       "ck",
			"DEFAULT_ROUTE_DOMAIN": "demo.localflynn.com",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["GIT_URL"] != "https://git.demo.localflynn.com" {
		t.Fatalf("GIT_URL=%q", env["GIT_URL"])
	}
	if env["IMAGE_URL"] != "https://images.demo.localflynn.com" {
		t.Fatalf("IMAGE_URL=%q", env["IMAGE_URL"])
	}
}

func TestClusterEnvCopiesDashboardMetricsSecret(t *testing.T) {
	env, err := ClusterEnv(releaseMap{
		"controller": {Env: map[string]string{"CONTROLLER_KEY": "ck", "CLUSTER_DOMAIN": "x.local"}},
		"dashboard-plugin": {Env: map[string]string{
			"WEBHOOK_INGEST_SECRET": "ingest",
			"DATABASE_URL":          "postgres://dashboard-only",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if env["DASHBOARD_METRICS_SECRET"] != "ingest" {
		t.Fatalf("DASHBOARD_METRICS_SECRET=%q", env["DASHBOARD_METRICS_SECRET"])
	}
	if env["DASHBOARD_METRICS_URL"] != "http://dashboard.discoverd/webhooks/plugin-metrics" {
		t.Fatalf("DASHBOARD_METRICS_URL=%q", env["DASHBOARD_METRICS_URL"])
	}
	if env["DASHBOARD_SSO_JWKS_URL"] != "http://dashboard.discoverd/.well-known/jwks.json" {
		t.Fatalf("DASHBOARD_SSO_JWKS_URL=%q", env["DASHBOARD_SSO_JWKS_URL"])
	}
	if env["DATABASE_URL"] != "" {
		t.Fatalf("must not copy dashboard DATABASE_URL onto other plugins: %q", env["DATABASE_URL"])
	}
}

func TestReleaseEnvSetsDashboardJWKS(t *testing.T) {
	env := ReleaseEnv(&Manifest{Dashboard: &DashboardSpec{}}, "art", map[string]string{})
	if env["DASHBOARD_SSO_JWKS_URL"] != "http://dashboard.discoverd/.well-known/jwks.json" {
		t.Fatalf("%v", env["DASHBOARD_SSO_JWKS_URL"])
	}
	env = ReleaseEnv(&Manifest{
		Dashboard: &DashboardSpec{},
		InjectEnv: []string{"DASHBOARD_SSO_JWKS_URL"},
	}, "art", map[string]string{"DASHBOARD_SSO_JWKS_URL": "http://dashboard.discoverd/.well-known/jwks.json"})
	if env["DASHBOARD_SSO_JWKS_URL"] != "http://dashboard.discoverd/.well-known/jwks.json" {
		t.Fatalf("listed inject %v", env["DASHBOARD_SSO_JWKS_URL"])
	}
	plain := ReleaseEnv(&Manifest{}, "art", map[string]string{"DASHBOARD_SSO_JWKS_URL": "http://dashboard.discoverd/.well-known/jwks.json"})
	if plain["DASHBOARD_SSO_JWKS_URL"] != "" {
		t.Fatalf("plugin without a dashboard got %v", plain["DASHBOARD_SSO_JWKS_URL"])
	}
}

func TestEnsureClusterAuthEnvFillsMissingKeys(t *testing.T) {
	env := map[string]string{"CONTROLLER_KEY": ""}
	cluster := map[string]string{
		"AUTH_KEY":           "legacy",
		"DISCOVERD_AUTH_KEY": "disc",
		"ACCESS_TOKEN_KEY":   "pub",
	}
	if !EnsureClusterAuthEnv(env, cluster) {
		t.Fatal("expected change")
	}
	if env["CONTROLLER_KEY"] != "legacy" || env["DISCOVERD_AUTH_KEY"] != "disc" || env["ACCESS_TOKEN_KEY"] != "pub" {
		t.Fatalf("%v", env)
	}
	if EnsureClusterAuthEnv(env, map[string]string{"CONTROLLER_KEY": "other", "DISCOVERD_AUTH_KEY": "nope"}) {
		t.Fatal("must not overwrite")
	}
	if env["CONTROLLER_KEY"] != "legacy" {
		t.Fatalf("overwrote CONTROLLER_KEY: %v", env)
	}
}

func TestEnsureClusterAuthEnvNilSafe(t *testing.T) {
	if EnsureClusterAuthEnv(nil, map[string]string{"CONTROLLER_KEY": "k"}) {
		t.Fatal("nil env")
	}
	if EnsureClusterAuthEnv(map[string]string{}, nil) {
		t.Fatal("nil cluster")
	}
}

func TestFormationScaleAndGeneratedEnv(t *testing.T) {
	m := &Manifest{
		GenerateEnv: []string{"MYSQL_PWD"},
		Env:         map[string]string{"FLYNN_MYSQL": "mysql"},
		App: AppSpec{
			Processes: map[string]ct.ProcessType{
				"mysql": {},
				"web":   {},
			},
			Scale: map[string]int{"mysql": 0},
		},
	}
	scale := FormationScale(m, map[string]string{"SINGLETON": "true"})
	if scale["mysql"] != 0 || scale["web"] != 1 {
		t.Fatalf("%v", scale)
	}
	scale = FormationScale(m, nil)
	if scale["web"] != 2 {
		t.Fatalf("ha web=%v", scale)
	}

	dash := &Manifest{App: AppSpec{Processes: map[string]ct.ProcessType{"web": {}}}}
	if !pluginMustStopPreviousFirst(dash, map[string]string{"SINGLETON": "true"}, &ct.Formation{Processes: map[string]int{"web": 2}}) {
		t.Fatal("singleton must stop previous web before placing a replacement")
	}
	if !pluginMustStopPreviousFirst(dash, nil, &ct.Formation{Processes: map[string]int{"web": 1}}) {
		t.Fatal("web=1 must stop previous so the host can place the new job")
	}
	if pluginMustStopPreviousFirst(dash, map[string]string{"SINGLETON": "false"}, &ct.Formation{Processes: map[string]int{"web": 2}}) {
		t.Fatal("HA dashboard web=2 must keep old jobs up during plugin:update")
	}
	vol := &Manifest{App: AppSpec{Processes: map[string]ct.ProcessType{"web": {Volumes: []ct.VolumeReq{{Path: "/data"}}}}}}
	if !pluginMustStopPreviousFirst(vol, map[string]string{"SINGLETON": "false"}, &ct.Formation{Processes: map[string]int{"web": 2}}) {
		t.Fatal("volume plugins must stop the old job before starting the replacement")
	}
	// DATA-16: the plugin APIs have a volume for dump files. Each job makes
	// its own, so two releases can run next to each other.
	tmp := &Manifest{App: AppSpec{Processes: map[string]ct.ProcessType{"web": {Volumes: []ct.VolumeReq{{Path: "/tmp", DeleteOnStop: true}}}}}}
	if pluginMustStopPreviousFirst(tmp, map[string]string{"SINGLETON": "false"}, &ct.Formation{Processes: map[string]int{"web": 2}}) {
		t.Fatal("a scratch volume must not stop the old API during plugin:update")
	}
	// The mongodb and mysql manifests keep an engine process at 0.
	engine := &Manifest{App: AppSpec{
		Processes: map[string]ct.ProcessType{"mongodb": {Volumes: []ct.VolumeReq{{Path: "/data"}}}, "web": {}},
		Scale:     map[string]int{"mongodb": 0},
	}}
	ha := map[string]string{"SINGLETON": "false"}
	if pluginMustStopPreviousFirst(engine, ha, &ct.Formation{Processes: map[string]int{"mongodb": 0, "web": 2}}) {
		t.Fatal("the volume of a process that does not run must not stop the old API")
	}
	if !pluginMustStopPreviousFirst(engine, ha, nil) {
		t.Fatal("nothing is known about the old release")
	}
	if !pluginMustStopPreviousFirst(engine, ha, &ct.Formation{Processes: map[string]int{"mongodb": 1, "web": 2}}) {
		t.Fatal("the old release runs a process with a data volume")
	}
	engine.App.Scale["mongodb"] = 1
	if !pluginMustStopPreviousFirst(engine, ha, &ct.Formation{Processes: map[string]int{"web": 2}}) {
		t.Fatal("the new release runs a process with a data volume")
	}

	zeros := previousReleaseScaleDown(
		&ct.Release{Processes: map[string]ct.ProcessType{"web": {}, "worker": {}}},
		&ct.Formation{Processes: map[string]int{"web": 1}},
	)
	if zeros["web"] != 0 || zeros["worker"] != 0 || len(zeros) != 2 {
		t.Fatalf("scale-down: %v", zeros)
	}
	if got := previousReleaseScaleDown(nil, nil); len(got) != 0 {
		t.Fatalf("nil previous must not invent processes: %v", got)
	}

	env := ReleaseEnv(m, "art", map[string]string{})
	if env["FLYNN_MYSQL"] != "mysql" || len(env["MYSQL_PWD"]) != 32 {
		t.Fatalf("%v", env)
	}
	first := env["MYSQL_PWD"]
	PreserveGeneratedEnv(m, env, map[string]string{"MYSQL_PWD": "keep-me"})
	if env["MYSQL_PWD"] != "keep-me" {
		t.Fatalf("preserve: %q (generated %q)", env["MYSQL_PWD"], first)
	}
}

func TestInjectGitHubTokenFromCredentialsFile(t *testing.T) {
	t.Setenv(EnvGitHubToken, "")
	t.Setenv(EnvGitHubTokenAlt, "")
	path := filepath.Join(t.TempDir(), "plugin-credentials.json")
	if err := SetGitHubCredentials(path, "github.com", "ghp_from_file", ""); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{}
	injectGitHubToken(env, path)
	if env[EnvGitHubToken] != "ghp_from_file" {
		t.Fatalf("%s=%q", EnvGitHubToken, env[EnvGitHubToken])
	}
	if env[EnvGitHubTokenAlt] != "ghp_from_file" {
		t.Fatalf("%s=%q", EnvGitHubTokenAlt, env[EnvGitHubTokenAlt])
	}

	env = map[string]string{EnvGitHubToken: "keep-plugin", EnvGitHubTokenAlt: "keep-github"}
	injectGitHubToken(env, path)
	if env[EnvGitHubToken] != "ghp_from_file" {
		t.Fatalf("FLYNN_PLUGIN_GITHUB_TOKEN should follow host credentials, got %q", env[EnvGitHubToken])
	}
	if env[EnvGitHubTokenAlt] != "keep-github" {
		t.Fatalf("GITHUB_TOKEN must stay when already set, got %q", env[EnvGitHubTokenAlt])
	}

	injectGitHubToken(nil, path)
	empty := map[string]string{}
	injectGitHubToken(empty, filepath.Join(t.TempDir(), "missing.json"))
	if empty[EnvGitHubToken] != "" || empty[EnvGitHubTokenAlt] != "" {
		t.Fatalf("missing file must not set tokens: %v", empty)
	}
}

func TestReleaseEnvInjectsGitHubTokenFromHostEnv(t *testing.T) {
	t.Setenv(EnvGitHubToken, "from-host-env")
	t.Setenv(EnvGitHubTokenAlt, "")
	env := ReleaseEnv(&Manifest{Env: map[string]string{"FLYNN_WIDGET": "widget"}}, "art", map[string]string{})
	if env[EnvGitHubToken] != "from-host-env" {
		t.Fatalf("%s=%q", EnvGitHubToken, env[EnvGitHubToken])
	}
	if env[EnvGitHubTokenAlt] != "from-host-env" {
		t.Fatalf("%s=%q", EnvGitHubTokenAlt, env[EnvGitHubTokenAlt])
	}
	if env["FLYNN_WIDGET"] != "widget" {
		t.Fatalf("static env lost: %v", env)
	}
}
