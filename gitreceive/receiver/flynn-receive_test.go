package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/httpclient"
	router "github.com/randy-girard/flynn/router/types"
)

func TestBuildJob(t *testing.T) {
	app := &ct.App{ID: "app-id", Name: "myapp"}
	prev := &ct.Release{ID: "rel-id"}
	env := map[string]string{"FOO": "bar"}
	job := buildJob(&ct.Artifact{ID: "art"}, app, prev, env, "dockerbuilder", "/builder/build.sh")

	if len(job.Config.Args) != 1 || job.Config.Args[0] != "/builder/build.sh" {
		t.Fatalf("unexpected args: %v", job.Config.Args)
	}
	if !job.Config.Stdin {
		t.Fatal("expected Stdin to be set")
	}
	if job.Config.DisableLog {
		t.Fatal("build logs must reach the log aggregator so the dashboard can stream them")
	}
	if job.Config.Env["FOO"] != "bar" {
		t.Fatal("job env not passed through")
	}
	if job.Partition != "background" {
		t.Fatalf("expected background partition, got %q", job.Partition)
	}
	wantMeta := map[string]string{
		"flynn-controller.app":      "app-id",
		"flynn-controller.app_name": "myapp",
		"flynn-controller.release":  "rel-id",
		"flynn-controller.type":     "dockerbuilder",
	}
	for k, v := range wantMeta {
		if job.Metadata[k] != v {
			t.Fatalf("metadata[%q] = %q, want %q", k, job.Metadata[k], v)
		}
	}
	if job.Resources == nil {
		t.Fatal("expected default resources")
	}
}

func TestDockerBuildJobEnv(t *testing.T) {
	env := dockerBuildJobEnv("secret-key", "artifact-id", "abc123", nil, "app-1")
	if _, ok := env["CONTROLLER_KEY"]; ok {
		t.Fatal("CONTROLLER_KEY must not be copied into dockerbuilder env")
	}
	if env["IMAGE_ARTIFACT_ID"] != "artifact-id" {
		t.Fatalf("IMAGE_ARTIFACT_ID = %q", env["IMAGE_ARTIFACT_ID"])
	}
	if env["SOURCE_VERSION"] != "abc123" {
		t.Fatalf("SOURCE_VERSION = %q", env["SOURCE_VERSION"])
	}
	if env["BUILDKITD_FLAGS"] != "--root=/tmp/buildkitd --oci-worker-snapshotter=native" {
		t.Fatalf("BUILDKITD_FLAGS = %q", env["BUILDKITD_FLAGS"])
	}
	if env["CI"] != "true" || env["BUILDKIT_PROGRESS"] != "plain" {
		t.Fatal("expected CI and BUILDKIT_PROGRESS to be set")
	}
	if _, ok := env["DOCKERFILE"]; ok {
		t.Fatal("DOCKERFILE should be absent when not in release env")
	}
	if !strings.Contains(env["BUILD_CACHE_URL"], "app-1-docker-cache.tgz") {
		t.Fatalf("BUILD_CACHE_URL = %q", env["BUILD_CACHE_URL"])
	}
	if !strings.Contains(env["BUILD_CACHE_PUT_URL"], "app-1-docker-cache.tgz") || env["BUILD_CACHE_PUT_URL"] == env["BUILD_CACHE_URL"] {
		t.Fatalf("BUILD_CACHE_PUT_URL = %q", env["BUILD_CACHE_PUT_URL"])
	}

	env = dockerBuildJobEnv("k", "a", "v", map[string]string{"DOCKERFILE": "Dockerfile.prod"}, "app-1")
	if env["DOCKERFILE"] != "Dockerfile.prod" {
		t.Fatalf("DOCKERFILE = %q, want Dockerfile.prod", env["DOCKERFILE"])
	}
	env = dockerBuildJobEnv("k", "a", "v", map[string]string{
		"DOCKERFILE":          "Dockerfile.prod",
		"CONTROLLER_KEY":      "cluster-god-key",
		"FLYNN_RECEIVE_TOKEN": "receive-token-value",
	}, "app-1")
	if _, ok := env["CONTROLLER_KEY"]; ok {
		t.Fatal("CONTROLLER_KEY must not be copied into dockerbuilder env from the release")
	}
	if _, ok := env["FLYNN_RECEIVE_TOKEN"]; ok {
		t.Fatal("FLYNN_RECEIVE_TOKEN must not be copied into dockerbuilder env")
	}
}

func TestSetControllerAuthUsesReceiveToken(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://pipeline.discoverd/apps/a/environment", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLYNN_RECEIVE_TOKEN", "receive-token-value")
	t.Setenv("CONTROLLER_KEY", "cluster-god-key")
	setControllerAuth(req)
	if got := req.Header.Get("Authorization"); got != "Bearer receive-token-value" {
		t.Fatalf("auth=%q", got)
	}
	t.Setenv("FLYNN_RECEIVE_TOKEN", "")
	req.Header.Del("Authorization")
	setControllerAuth(req)
	_, pass, ok := req.BasicAuth()
	if !ok || pass != "cluster-god-key" {
		t.Fatalf("basic ok=%v pass=%q", ok, pass)
	}
}

// TestManifestControllerClientUsesClusterKey keeps flynn-app.json applying on
// a git push. The applier opens with GET /plugin-catalog and reads
// GET /acme/config, and both are user-session routes: a gitreceive:build token
// is never user-bound (see TestBuildCredentialIsNotUserSession in controller),
// so a push of a repo with the file was refused with 403 before the build
// started. The applier uses the cluster key gitreceive already holds, and the
// rest of flynn-receive stays on the scoped token.
func TestManifestControllerClientUsesClusterKey(t *testing.T) {
	var auth string
	var pass string
	var basic bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plugin-catalog" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_, pass, basic = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"commands":[]}`))
	}))
	defer srv.Close()

	t.Setenv("CONTROLLER_KEY", "cluster-god-key")
	t.Setenv("FLYNN_RECEIVE_TOKEN", "receive-token-value")
	client, err := manifestControllerClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.GetPluginCatalog(&struct{}{}); err != nil {
		t.Fatal(err)
	}
	if !basic || pass != "cluster-god-key" {
		t.Fatalf("manifest applier must call with CONTROLLER_KEY, basic=%v pass=%q auth=%q", basic, pass, auth)
	}

	// A gitreceive release with no CONTROLLER_KEY keeps using the token.
	t.Setenv("CONTROLLER_KEY", "")
	client, err = manifestControllerClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.GetPluginCatalog(&struct{}{}); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer receive-token-value" {
		t.Fatalf("without the cluster key the applier falls back to the token, got %q", auth)
	}
}

func TestScrubReleaseEnvDropsClusterSecrets(t *testing.T) {
	env := map[string]string{
		"CONTROLLER_KEY":           "cluster-god-key",
		"AUTH_KEY":                 "auth",
		"FLYNN_RECEIVE_TOKEN":      "receive-token-value",
		"ACCESS_TOKEN_SIGNING_KEY": "sign",
		"ACCESS_TOKEN_PRIVATE_KEY": "priv",
		"DATABASE_URL":             "postgres://app",
	}
	scrubReleaseEnv(env)
	for _, k := range []string{"CONTROLLER_KEY", "AUTH_KEY", "FLYNN_RECEIVE_TOKEN", "ACCESS_TOKEN_SIGNING_KEY", "ACCESS_TOKEN_PRIVATE_KEY"} {
		if _, ok := env[k]; ok {
			t.Fatalf("user release env still has %s", k)
		}
	}
	if env["DATABASE_URL"] != "postgres://app" {
		t.Fatalf("app env = %v", env)
	}
}

func TestDefaultScaleProcess(t *testing.T) {
	if got := defaultScaleProcess(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
	if got := defaultScaleProcess(map[string]ct.ProcessType{"worker": {}}); got != "" {
		t.Fatalf("worker-only = %q", got)
	}
	if got := defaultScaleProcess(map[string]ct.ProcessType{"web": {}}); got != "web" {
		t.Fatalf("web = %q", got)
	}
	if got := defaultScaleProcess(map[string]ct.ProcessType{"app": {}}); got != "app" {
		t.Fatalf("app = %q", got)
	}
	if got := defaultScaleProcess(map[string]ct.ProcessType{"app": {}, "web": {}}); got != "web" {
		t.Fatalf("app+web = %q", got)
	}
}

func TestSlugReleaseProcessesDefaultsNewTypesToSmall(t *testing.T) {
	prev := &ct.Release{Processes: map[string]ct.ProcessType{
		"web":         {RuntimeProfile: "medium", Service: "myapp-web"},
		"slugbuilder": {RuntimeProfile: "large"},
	}}
	procs := slugReleaseProcesses(map[string]string{"web": "bin/web", "worker": "bin/worker", "": "ignored"}, prev, "myapp")
	if procs["web"].RuntimeProfile != "medium" {
		t.Fatalf("existing web = %q, want medium", procs["web"].RuntimeProfile)
	}
	if procs["web"].Service != "myapp-web" {
		t.Fatalf("existing web service = %q", procs["web"].Service)
	}
	if procs["worker"].RuntimeProfile != "small" {
		t.Fatalf("new worker = %q, want small", procs["worker"].RuntimeProfile)
	}
	if procs["slugbuilder"].RuntimeProfile != "large" {
		t.Fatalf("slugbuilder = %q", procs["slugbuilder"].RuntimeProfile)
	}
	if procs["web"].Command != "bin/web" || procs["worker"].Command != "bin/worker" {
		t.Fatalf("commands web=%q worker=%q", procs["web"].Command, procs["worker"].Command)
	}
	first := slugReleaseProcesses(map[string]string{"web": "bin/http"}, nil, "myapp")
	if first["web"].RuntimeProfile != "small" {
		t.Fatalf("first web = %q, want small", first["web"].RuntimeProfile)
	}
	if first["web"].Service != "myapp-web" {
		t.Fatalf("first web service = %q", first["web"].Service)
	}
	if len(first["web"].Ports) != 1 || first["web"].Ports[0].Port != 8080 {
		t.Fatalf("web PORT must be 8080, got %#v", first["web"].Ports)
	}
	if first["web"].Command != "bin/http" {
		t.Fatalf("first web command = %q", first["web"].Command)
	}
}

func TestProcessCommandsFromMeta(t *testing.T) {
	got := processCommandsFromMeta(map[string]string{
		"slugbuilder.process_types":    "web,release,worker",
		"slugbuilder.process_commands": `{"web":"bin/web","release":"rake db:migrate","worker":"sidekiq"}`,
	})
	if got["web"] != "bin/web" || got["release"] != "rake db:migrate" || got["worker"] != "sidekiq" {
		t.Fatalf("got %#v", got)
	}
	namesOnly := processCommandsFromMeta(map[string]string{"slugbuilder.process_types": "web, worker"})
	if _, ok := namesOnly["web"]; !ok {
		t.Fatalf("names-only = %#v", namesOnly)
	}
	if namesOnly["worker"] != "" {
		t.Fatalf("empty command want \"\", got %#v", namesOnly)
	}
}

func TestDefaultScaleProcessIgnoresRelease(t *testing.T) {
	if got := defaultScaleProcess(map[string]ct.ProcessType{"release": {}}); got != "" {
		t.Fatalf("release-only = %q", got)
	}
	if got := defaultScaleProcess(map[string]ct.ProcessType{"release": {}, "web": {}}); got != "web" {
		t.Fatalf("web+release = %q", got)
	}
}

func TestResolveStack(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{name: "default", env: nil, want: stackHeroku24},
		{name: "empty value", env: map[string]string{"FLYNN_STACK": ""}, want: stackHeroku24},
		{name: "heroku-24", env: map[string]string{"FLYNN_STACK": stackHeroku24}, want: stackHeroku24},
		{name: "container", env: map[string]string{"FLYNN_STACK": stackContainer}, want: stackContainer},
		{name: "unknown", env: map[string]string{"FLYNN_STACK": "bogus"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStack(tc.env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.env["FLYNN_STACK"])
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if got != tc.want {
				t.Fatalf("resolveStack = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLocalHostID(t *testing.T) {
	cases := map[string]string{
		"node1-0ae0f774-b30b-42ae-953f-c16cfecc559c": "node1",
		"host2-abc":    "host2",
		"":             "",
		"nodash":       "",
		"-leadingdash": "",
	}
	for jobID, want := range cases {
		t.Setenv("FLYNN_JOB_ID", jobID)
		if got := localHostID(); got != want {
			t.Fatalf("localHostID(%q) = %q, want %q", jobID, got, want)
		}
	}
}

// newBuildKeyPair returns a signer and the base64url PKIX public key that the
// authorizer expects, so tests can mint then verify a build token.
func newBuildKeyPair(t *testing.T) (*tokensigner.Signer, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %s", err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %s", err)
	}
	return tokensigner.New(priv), base64.URLEncoding.EncodeToString(pub)
}

// TestMintBuildToken verifies a minted token is scoped to build:artifacts + the
// target app, and round-trips through the authorizer.
func TestMintBuildToken(t *testing.T) {
	signer, pubKey := newBuildKeyPair(t)
	app := &ct.App{ID: "app-1", Name: "myapp"}

	tokenStr, err := mintBuildToken(signer, app, defaultBuildTimeout)
	if err != nil {
		t.Fatalf("mint: %s", err)
	}

	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatalf("parse token key: %s", err)
	}
	tok, err := authorizer.New(nil, nil, pk, time.Hour).AuthorizeToken(tokenStr)
	if err != nil {
		t.Fatalf("authorize minted token: %s", err)
	}
	if tok.HasClusterAdmin() {
		t.Fatal("minted build token must not have cluster admin")
	}
	if len(tok.Scopes) != 1 || tok.Scopes[0] != authz.ScopeBuildArtifacts {
		t.Fatalf("scopes = %v, want [%s]", tok.Scopes, authz.ScopeBuildArtifacts)
	}
	if len(tok.AppGrants) != 1 || tok.AppGrants[0].AppID != "app-1" {
		t.Fatalf("app grants = %v, want app-1", tok.AppGrants)
	}
	if tok.UserID != "" {
		t.Fatalf("user id = %q, want empty when the app has no owner", tok.UserID)
	}
	// The token must satisfy both build routes for its own app only.
	// These are the requirements of POST /artifacts and of an app write
	// route (controller registerRoutes).
	if !authz.BuildArtifact().Allows(tok, "", nil) {
		t.Fatal("minted token should be allowed to POST /artifacts")
	}
	if !authz.TarreceiveAllowed(tok) {
		t.Fatal("minted token should be allowed to push to tarreceive")
	}
	if authz.App(authz.PermAppWrite).Allows(tok, "other", nil) {
		t.Fatal("minted token must not write to other apps")
	}
}

func TestMintBuildTokenRateLimitIdentityFromOwner(t *testing.T) {
	signer, pubKey := newBuildKeyPair(t)
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatalf("parse token key: %s", err)
	}
	auth := authorizer.New(nil, nil, pk, time.Hour)
	check := func(app *ct.App, want string) {
		t.Helper()
		tokenStr, err := mintBuildToken(signer, app, defaultBuildTimeout)
		if err != nil {
			t.Fatalf("mint: %s", err)
		}
		tok, err := auth.AuthorizeToken(tokenStr)
		if err != nil {
			t.Fatalf("authorize: %s", err)
		}
		if tok.UserID != want {
			t.Fatalf("owner %q created_by %q: user id = %q, want %q", app.OwnerAccount, app.CreatedBy, tok.UserID, want)
		}
	}
	check(&ct.App{ID: "app-1", Name: "myapp", OwnerAccount: "user:abc", CreatedBy: "old"}, "build:abc")
	check(&ct.App{ID: "app-1", Name: "myapp", OwnerAccount: "org:xyz", CreatedBy: "old"}, "build:org:xyz")
	check(&ct.App{ID: "app-1", Name: "myapp", CreatedBy: "creator"}, "build:creator")
	check(&ct.App{ID: "app-1", Name: "myapp"}, "")
}

// TestApplyBuildCredentialWithSigner verifies that when a signer is configured
// the token is delivered via a root-only secret mount and CONTROLLER_KEY is
// stripped from the job env (SEC-011).
func TestApplyBuildCredentialWithSigner(t *testing.T) {
	signer, _ := newBuildKeyPair(t)
	app := &ct.App{ID: "app-1", Name: "myapp"}
	job := &host.Job{Config: host.ContainerConfig{Env: map[string]string{
		"CONTROLLER_KEY":      "cluster-god-key",
		"FLYNN_RECEIVE_TOKEN": "receive-token-value",
		"SLUG_IMAGE_ID":       "x",
	}}}

	if err := applyBuildCredential(signer, job, app, nil); err != nil {
		t.Fatalf("applyBuildCredential: %s", err)
	}
	if _, ok := job.Config.Env["CONTROLLER_KEY"]; ok {
		t.Fatal("CONTROLLER_KEY must not remain in build job env when a scoped token is mounted")
	}
	if _, ok := job.Config.Env["FLYNN_RECEIVE_TOKEN"]; ok {
		t.Fatal("FLYNN_RECEIVE_TOKEN must not be copied into build job env")
	}
	if job.Config.Env["SLUG_IMAGE_ID"] != "x" {
		t.Fatal("unrelated env should be preserved")
	}
	if len(job.Config.Secrets) != 1 || job.Config.Secrets[0].Path != buildTokenPath {
		t.Fatalf("expected token secret at %s, got %v", buildTokenPath, job.Config.Secrets)
	}
	if len(job.Config.Secrets[0].Data) == 0 {
		t.Fatal("secret token data must not be empty")
	}
}

// TestApplyBuildCredentialRequiresSigner is the exploit regression: a build
// with no ACCESS_TOKEN_SIGNING_KEY used to keep CONTROLLER_KEY in job env
// (cluster-admin, visible in container config and /proc until build.sh
// relocated it). That fallback is gone; the job must not start.
func TestApplyBuildCredentialRequiresSigner(t *testing.T) {
	app := &ct.App{ID: "app-1", Name: "myapp"}
	job := &host.Job{Config: host.ContainerConfig{Env: map[string]string{
		"CONTROLLER_KEY": "cluster-god-key",
	}}}

	err := applyBuildCredential(nil, job, app, nil)
	if err == nil {
		t.Fatal("expected error when no signer; CONTROLLER_KEY fallback is removed")
	}
	if !strings.Contains(err.Error(), "ACCESS_TOKEN_SIGNING_KEY") {
		t.Fatalf("error = %q, want ACCESS_TOKEN_SIGNING_KEY", err)
	}
	if _, ok := job.Config.Env["CONTROLLER_KEY"]; ok {
		t.Fatal("CONTROLLER_KEY must be stripped even when the build is rejected")
	}
	if len(job.Config.Secrets) != 0 {
		t.Fatal("no secret should be added when no signer configured")
	}
}

// TestResolveBuildTimeout verifies the operator override is honored, clamped to
// the 30m cluster cap, and falls back safely on invalid or missing values.
func TestResolveBuildTimeout(t *testing.T) {
	// Ensure no ambient process-env override leaks into the table cases.
	t.Setenv(buildTimeoutEnv, "")

	cases := []struct {
		name       string
		releaseEnv map[string]string
		want       time.Duration
	}{
		{"default_when_unset", nil, defaultBuildTimeout},
		{"empty_value", map[string]string{buildTimeoutEnv: ""}, defaultBuildTimeout},
		{"valid_override", map[string]string{buildTimeoutEnv: "25m"}, 25 * time.Minute},
		{"clamped_to_max", map[string]string{buildTimeoutEnv: "2h"}, maxBuildTimeout},
		{"exactly_max", map[string]string{buildTimeoutEnv: "30m"}, maxBuildTimeout},
		{"invalid_falls_back", map[string]string{buildTimeoutEnv: "notaduration"}, defaultBuildTimeout},
		{"zero_falls_back", map[string]string{buildTimeoutEnv: "0s"}, defaultBuildTimeout},
		{"negative_falls_back", map[string]string{buildTimeoutEnv: "-5m"}, defaultBuildTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveBuildTimeout(tc.releaseEnv); got != tc.want {
				t.Fatalf("resolveBuildTimeout(%v) = %s, want %s", tc.releaseEnv, got, tc.want)
			}
		})
	}
}

// TestBuildSignerRequiresVerifyKey verifies scoped build tokens are only minted
// when both the signing key and the matching public verify key are configured.
func TestBuildSignerRequiresVerifyKey(t *testing.T) {
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACCESS_TOKEN_SIGNING_KEY", privKey)

	t.Setenv("ACCESS_TOKEN_KEY", "")
	signer, err := buildSigner()
	if err != nil {
		t.Fatal(err)
	}
	if signer != nil {
		t.Fatal("expected nil signer without ACCESS_TOKEN_KEY")
	}

	t.Setenv("ACCESS_TOKEN_KEY", pubKey)
	signer, err = buildSigner()
	if err != nil {
		t.Fatal(err)
	}
	if signer == nil {
		t.Fatal("expected signer when keypair is valid")
	}

	t.Setenv("ACCESS_TOKEN_KEY", pubKey+"x")
	signer, err = buildSigner()
	if err != nil {
		t.Fatal(err)
	}
	if signer != nil {
		t.Fatal("expected nil signer when public key does not match signing key")
	}
}

// TestResolveBuildTimeoutProcessEnvFallback verifies a gitreceive app-level
// default (process env) is used when the built app's release env has no
// override, and is still capped at the cluster max.
func TestResolveBuildTimeoutProcessEnvFallback(t *testing.T) {
	t.Setenv(buildTimeoutEnv, "20m")
	if got := resolveBuildTimeout(nil); got != 20*time.Minute {
		t.Fatalf("process-env fallback = %s, want 20m", got)
	}
	// Release env takes precedence over process env.
	if got := resolveBuildTimeout(map[string]string{buildTimeoutEnv: "10m"}); got != 10*time.Minute {
		t.Fatalf("release env precedence = %s, want 10m", got)
	}
	// Process-env override is still clamped to the cap.
	t.Setenv(buildTimeoutEnv, "45m")
	if got := resolveBuildTimeout(nil); got != maxBuildTimeout {
		t.Fatalf("process-env clamp = %s, want %s", got, maxBuildTimeout)
	}
}

// flushWriter should pass bytes through unchanged when wrapping a file.
func TestSyncStdoutPassthrough(t *testing.T) {
	// A non-*os.File writer is returned as-is (no flushing wrapper).
	var buf bytes.Buffer
	if got := syncStdout(&buf); got != &buf {
		t.Fatal("syncStdout should return non-file writers unchanged")
	}
}

func TestGitPushFilterDropsMetricsLines(t *testing.T) {
	var buf bytes.Buffer
	w := newGitPushFilter(&buf)
	chunk := "-----> Building app...\nmetrics cpu_percent=1.5 memory_bytes=10 flynn-postgres sample#tables=1\n       go build\nmetrics dashboard ready\n"
	if _, err := io.WriteString(w, chunk); err != nil {
		t.Fatal(err)
	}
	w.flush()
	got := buf.String()
	if strings.Contains(got, "cpu_percent=") || strings.Contains(got, "sample#") {
		t.Fatalf("metrics leaked: %q", got)
	}
	if !strings.Contains(got, "-----> Building app...\n") || !strings.Contains(got, "       go build\n") {
		t.Fatalf("build output dropped: %q", got)
	}
	if !strings.Contains(got, "metrics dashboard ready\n") {
		t.Fatalf("app line that mentions metrics was dropped: %q", got)
	}
}

func TestGitPushFilterDropsBuilderStart(t *testing.T) {
	var buf bytes.Buffer
	w := newGitPushFilter(&buf)
	chunk := "-----> Building app...\nslugbuilder process started with command `/builder/build.sh` (slugbuilder.2270)\nStarting slugbuilder process with command `/builder/build.sh`\n       go build\nweb process started with command `/runner/init start web`\n"
	if _, err := io.WriteString(w, chunk); err != nil {
		t.Fatal(err)
	}
	w.flush()
	got := buf.String()
	if strings.Contains(got, "slugbuilder process started") || strings.Contains(got, "Starting slugbuilder process") {
		t.Fatalf("builder start leaked: %q", got)
	}
	if !strings.Contains(got, "-----> Building app...\n") || !strings.Contains(got, "       go build\n") {
		t.Fatalf("build output dropped: %q", got)
	}
	if !strings.Contains(got, "web process started") {
		t.Fatalf("app process start was dropped: %q", got)
	}
}

func TestGitPushFilterSplitsChunks(t *testing.T) {
	var buf bytes.Buffer
	w := newGitPushFilter(&buf)
	if _, err := w.Write([]byte("hello\nmetr")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("ics cpu_percent=0 memory_bytes=1\nworld")); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "hello\n" {
		t.Fatalf("before flush: %q", buf.String())
	}
	w.flush()
	if buf.String() != "hello\nworld" {
		t.Fatalf("after flush: %q", buf.String())
	}
}

func TestBuildCacheEnvSignsExpiringSeparateURLs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := map[string]string{}
	addBuildCacheEnv(env, "app-1", "cluster-key", "cache", now)

	get, put := env["BUILD_CACHE_URL"], env["BUILD_CACHE_PUT_URL"]
	if get == "" || put == "" || get == put {
		t.Fatalf("want distinct read and write URLs, got %q and %q", get, put)
	}
	for _, tc := range []struct{ raw, method string }{{get, "GET"}, {put, "PUT"}} {
		if !strings.HasPrefix(tc.raw, blobstoreURL+"/app-1-cache.tgz?") {
			t.Fatalf("%s", tc.raw)
		}
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if !blobstoreauth.ValidCacheRequest(tc.method, u.Path, q.Get("token"), q.Get("exp"), []string{"cluster-key"}, now) {
			t.Fatalf("%s URL does not verify for %s: %s", tc.method, tc.method, tc.raw)
		}
		other := "PUT"
		if tc.method == "PUT" {
			other = "GET"
		}
		if blobstoreauth.ValidCacheRequest(other, u.Path, q.Get("token"), q.Get("exp"), []string{"cluster-key"}, now) {
			t.Fatalf("%s URL must not authorize %s", tc.method, other)
		}
		if blobstoreauth.ValidCacheRequest(tc.method, u.Path, q.Get("token"), q.Get("exp"), []string{"cluster-key"}, now.Add(blobstoreauth.CacheTokenTTL+time.Minute)) {
			t.Fatalf("%s URL must expire", tc.method)
		}
	}

	dockerEnv := map[string]string{}
	addBuildCacheEnv(dockerEnv, "app-1", "cluster-key", "docker-cache", now)
	if !strings.Contains(dockerEnv["BUILD_CACHE_URL"], "app-1-docker-cache.tgz") || !strings.Contains(dockerEnv["BUILD_CACHE_PUT_URL"], "app-1-docker-cache.tgz") {
		t.Fatalf("docker cache env %v", dockerEnv)
	}
	other := map[string]string{}
	addBuildCacheEnv(other, "app-1", "other-key", "cache", now)
	if other["BUILD_CACHE_URL"] == get {
		t.Fatal("different keys must produce different tokens")
	}
}

func TestParsePairs(t *testing.T) {
	got, err := parsePairs(&docopt.Args{All: map[string]interface{}{"<var>": []string{"A=1", "B=x=y"}}}, "<var>")
	if err != nil || got["A"] != "1" || got["B"] != "x=y" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := parsePairs(&docopt.Args{All: map[string]interface{}{"<var>": []string{"novalue"}}}, "<var>"); err == nil {
		t.Fatal("malformed pair")
	}
}

func TestWatchInitialScaleIgnoresTransientDown(t *testing.T) {
	cb := watchInitialScale("web")
	if err := cb(&ct.Job{State: ct.JobStateDown}); err != nil {
		t.Fatalf("first down must wait for a replacement: %v", err)
	}
	if err := cb(&ct.Job{State: ct.JobStateUp}); err != nil {
		t.Fatalf("up after a crash must succeed: %v", err)
	}
}

func TestWatchInitialScaleFailsAfterRepeatedDown(t *testing.T) {
	cb := watchInitialScale("web")
	for i := 0; i < initialJobDownThreshold; i++ {
		if err := cb(&ct.Job{State: ct.JobStateDown}); err != nil {
			t.Fatalf("down %d must be ignored: %v", i+1, err)
		}
	}
	if err := cb(&ct.Job{State: ct.JobStateDown}); err == nil {
		t.Fatal("repeated downs must fail the initial scale")
	}
}

func TestPrintQemuTranslationNotice(t *testing.T) {
	var buf bytes.Buffer
	printQemuTranslationNotice(&buf)
	got := buf.String()
	if runtime.GOARCH == "arm64" {
		if !strings.Contains(got, "qemu-user is translating x86_64") {
			t.Fatalf("arm64 git push must notice qemu mode: %q", got)
		}
		return
	}
	if got != "" {
		t.Fatalf("native amd64 git push must not print qemu notice: %q", got)
	}
}

func TestPrintRouteURLs(t *testing.T) {
	var buf bytes.Buffer
	printRouteURLs(&buf, []*router.Route{
		{Type: "http", Domain: "app-one.1.localflynn.com"},
		{Type: "http", Domain: "www.example.com"},
	}, "1.localflynn.com")
	got := buf.String()
	for _, want := range []string{
		"=====> URLs",
		"https://app-one.1.localflynn.com",
		"http://app-one.1.localflynn.com",
		"http://www.example.com",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "https://www.example.com") {
		t.Fatalf("custom domain without cert must not list https: %q", got)
	}
}

type fakeBuildingStore struct {
	app *ct.App
	err error
}

func (f *fakeBuildingStore) GetApp(string) (*ct.App, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.app, nil
}

func (f *fakeBuildingStore) UpdateAppMeta(app *ct.App) error {
	if f.err != nil {
		return f.err
	}
	meta := map[string]string{}
	for k, v := range app.Meta {
		meta[k] = v
	}
	f.app = &ct.App{ID: app.ID, Name: app.Name, Meta: meta}
	return nil
}

type releaseStub struct {
	created []*ct.Release
	deleted []string
}

func (s *releaseStub) CreateRelease(appID string, rel *ct.Release) error {
	rel.ID = "rel-placeholder"
	cp := *rel
	if rel.Meta != nil {
		cp.Meta = map[string]string{}
		for k, v := range rel.Meta {
			cp.Meta[k] = v
		}
	}
	cp.ArtifactIDs = append([]string{}, rel.ArtifactIDs...)
	s.created = append(s.created, &cp)
	return nil
}

func (s *releaseStub) DeleteRelease(appID, releaseID string) (*ct.ReleaseDeletion, error) {
	s.deleted = append(s.deleted, releaseID)
	return &ct.ReleaseDeletion{ReleaseID: releaseID}, nil
}

func TestEnsureBuildReleaseIsNotARollbackTarget(t *testing.T) {
	stub := &releaseStub{}
	app := &ct.App{ID: "app"}
	prev := &ct.Release{}
	id, err := ensureBuildRelease(stub, app, prev, &ct.Artifact{ID: "builder"})
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || prev.ID != id {
		t.Fatalf("job release = %q, placeholder = %q", prev.ID, id)
	}
	if prev.Meta[ct.MetaBuildPlaceholder] == "true" {
		t.Fatal("marker must stay off the previous release so the deployed release does not inherit it")
	}
	if len(stub.created) != 1 || stub.created[0].Meta[ct.MetaBuildPlaceholder] != "true" {
		t.Fatalf("created release = %#v", stub.created)
	}
	if len(stub.created[0].ArtifactIDs) != 0 {
		t.Fatal("placeholder must not reference the builder image")
	}
	if err := dropBuildPlaceholder(stub, app, id); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 || stub.deleted[0] != id {
		t.Fatalf("deleted %v, want %s", stub.deleted, id)
	}

	kept := &ct.Release{ID: "already"}
	id, err = ensureBuildRelease(stub, app, kept, &ct.Artifact{ID: "builder"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "" || kept.ID != "already" || len(stub.created) != 1 {
		t.Fatal("an existing release must be left in place")
	}
	if err := dropBuildPlaceholder(stub, app, ""); err != nil {
		t.Fatal(err)
	}
	if len(stub.deleted) != 1 {
		t.Fatal("an empty id must not delete a release")
	}
}

// phaseStub is a controller that refuses the release command with refuse, or runs it.
type phaseStub struct {
	controller.Client
	refuse error
	// runs is what the release of the app has, open what an unfinished deployment has.
	runs, open map[string]int
	// jobs has what each answer to a list of the jobs shows, the last one again and again.
	jobs     [][]*ct.Job
	listed   int
	deployed int
	// early is that the deployment came before the job list had the end of the command.
	early bool
}

func (s *phaseStub) CreateRelease(string, *ct.Release) error { return nil }
func (s *phaseStub) RunJobAttached(string, *ct.NewJob) (httpclient.ReadWriteCloser, error) {
	if s.refuse != nil {
		return nil, s.refuse
	}
	return &attachedExit{}, nil
}
func (s *phaseStub) DeploymentList(string) ([]*ct.Deployment, error) {
	now := time.Now()
	list := []*ct.Deployment{{ID: "done", FinishedAt: &now, Processes: map[string]int{"web": 1}}}
	if s.open != nil {
		list = append(list, &ct.Deployment{ID: "open", Processes: s.open})
	}
	return list, nil
}
func (s *phaseStub) GetAppRelease(string) (*ct.Release, error) {
	if s.runs == nil {
		return nil, controller.ErrNotFound
	}
	return &ct.Release{ID: "current"}, nil
}
func (s *phaseStub) GetFormation(appID, releaseID string) (*ct.Formation, error) {
	if releaseID != "current" {
		return &ct.Formation{Processes: map[string]int{"web": 1}}, nil // Left by a failed deployment.
	}
	return &ct.Formation{Processes: s.runs}, nil
}
func (s *phaseStub) JobList(string) ([]*ct.Job, error) {
	if len(s.jobs) == 0 {
		return nil, errors.New("forbidden")
	}
	jobs := s.jobs[min(s.listed, len(s.jobs)-1)]
	s.listed++
	return jobs, nil
}
func (s *phaseStub) DeployAppRelease(string, string, <-chan struct{}) error {
	s.deployed++
	s.early = s.listed < len(s.jobs)
	return nil
}
func (s *phaseStub) PutReleaseOutput(string, string, []byte) error { return nil }
func (s *phaseStub) AppRouteList(string) ([]*router.Route, error)  { return nil, nil }

// attachedExit is a job that ends with 0 at once.
type attachedExit struct{ sent bool }

func (a *attachedExit) Read(p []byte) (int, error) {
	if a.sent {
		return 0, io.EOF
	}
	a.sent = true
	return copy(p, []byte{host.AttachExit, 0, 0, 0, 0}), nil
}
func (a *attachedExit) Write(p []byte) (int, error) { return len(p), nil }
func (a *attachedExit) Close() error                { return nil }
func (a *attachedExit) CloseWrite() error           { return nil }

func finishPhaseDeploy(stub *phaseStub) error {
	rel := &ct.Release{ID: "new", Processes: map[string]ct.ProcessType{"web": {}, "release": {Args: []string{"migrate"}}}}
	skipDefaultScale = true
	defer func() { skipDefaultScale = false }()
	return finishDeploy(stub, &ct.App{ID: "app"}, &ct.Release{ID: "old"}, rel, rel.Processes, "")
}

func releaseJob(state ct.JobState, exit int32) []*ct.Job {
	j := &ct.Job{ReleaseID: "new", Type: "release", State: state}
	if state == ct.JobStateDown {
		j.ExitStatus = &exit
	}
	return []*ct.Job{j}
}

// An account that uses all of its quota has no room for the release command beside its processes. The
// deployment has, and runs the command itself. It does so only for an app that runs something.
func TestTheDeployRunsAReleaseCommandThatDoesNotFit(t *testing.T) {
	full := errors.New("validation_error: max_processes account quota exceeded")
	web, none := map[string]int{"web": 1}, map[string]int{"web": 0, "release": 1}
	done := [][]*ct.Job{releaseJob(ct.JobStateDown, 0)}
	for _, c := range []struct {
		name       string
		refuse     error
		runs, open map[string]int
		jobs       [][]*ct.Job
		deploys    int
		want       string
	}{
		{"the account is full", full, web, nil, done, 1, ""},
		{"another deploy is not done yet", full, none, web, done, 1, ""},
		{"the jobs cannot be read", full, web, nil, nil, 1, ""},
		{"nothing runs any more when it deploys", full, web, nil, [][]*ct.Job{nil}, 1, "without its release command"},
		{"the first deploy", full, nil, nil, done, 0, full.Error()},
		{"only a release that is not the current one runs", full, none, none, done, 0, full.Error()},
		{"another error", errors.New("no host"), web, nil, done, 0, "no host"},
	} {
		stub := &phaseStub{refuse: c.refuse, runs: c.runs, open: c.open, jobs: c.jobs}
		err := finishPhaseDeploy(stub)
		if stub.deployed != c.deploys || (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, %d deploys", c.name, err, stub.deployed)
		}
	}
}

// The end of the command is in the list of jobs a moment later. A deploy before that would still count
// it as a process of the account.
func TestTheDeployWaitsForTheEndOfTheReleaseCommand(t *testing.T) {
	defer func(d time.Duration) { releaseCommandEndWait = d }(releaseCommandEndWait)
	stub := &phaseStub{jobs: [][]*ct.Job{nil, releaseJob(ct.JobStateUp, 0), releaseJob(ct.JobStateDown, 0)}}
	if err := finishPhaseDeploy(stub); err != nil || stub.deployed != 1 || stub.early {
		t.Errorf("%v, %d deploys, early %t", err, stub.deployed, stub.early)
	}
	releaseCommandEndWait = 300 * time.Millisecond
	for name, jobs := range map[string][][]*ct.Job{"never": {releaseJob(ct.JobStateUp, 0)}, "not to be read": nil} {
		if stub := (&phaseStub{jobs: jobs}); finishPhaseDeploy(stub) != nil || stub.deployed != 1 {
			t.Errorf("%s: %d deploys", name, stub.deployed)
		}
	}
}

func TestFinishDeployDropsBuildPlaceholder(t *testing.T) {
	body, err := os.ReadFile("flynn-receive.go")
	if err != nil {
		t.Fatal(err)
	}
	fn := functionBody(string(body), "finishDeploy")
	if fn == "" {
		t.Fatal("missing finishDeploy")
	}
	if !strings.Contains(fn, "dropBuildPlaceholder(") {
		t.Fatal("finishDeploy must delete the compile-only release after the real release is deployed so it is not a rollback target")
	}
}

func TestCompileUsesScheduledBuild(t *testing.T) {
	body, err := os.ReadFile("flynn-receive.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	if strings.Contains(src, "func buildJobCmd(") {
		t.Fatal("buildJobCmd pins the compile to a host; delete it")
	}
	for _, name := range []string{"deployBuildpack", "deployContainer"} {
		fn := functionBody(src, name)
		if fn == "" {
			t.Fatalf("missing %s", name)
		}
		if strings.Contains(fn, "buildJobCmd(") || strings.Contains(fn, "applyBuildCredential(") {
			t.Fatalf("%s still starts the compile itself; call runScheduledBuild and let the controller mint the token at start", name)
		}
		if !strings.Contains(fn, "runScheduledBuild(") {
			t.Fatalf("%s must call runScheduledBuild", name)
		}
	}
}

func functionBody(src, name string) string {
	start := strings.Index(src, "func "+name+"(")
	if start < 0 {
		return ""
	}
	rest := src[start+1:]
	next := strings.Index(rest, "\nfunc ")
	if next < 0 {
		return src[start:]
	}
	return src[start : start+1+next]
}

func TestRunMarksBuildingBeforeCompile(t *testing.T) {
	body, err := os.ReadFile("flynn-receive.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	// beginBuild takes the build lease and marks the app (EDGE-09)
	mark := strings.Index(src, "beginBuild(client, app, meta)")
	pack := strings.Index(src, "deployBuildpack(")
	container := strings.Index(src, "deployContainer(")
	if mark < 0 || pack < 0 || container < 0 {
		t.Fatal("missing beginBuild or deploy calls")
	}
	if mark > pack || mark > container {
		t.Fatal("building mark must run before compile")
	}
}

func TestMarkAndClearAppBuilding(t *testing.T) {
	store := &fakeBuildingStore{app: &ct.App{ID: "app-1", Name: "app-1", Meta: map[string]string{"keep": "me"}}}
	app := &ct.App{ID: "app-1", Name: "app-1", Meta: map[string]string{"keep": "me"}}
	if err := markAppBuilding(store, app); err != nil {
		t.Fatal(err)
	}
	if store.app.Meta["keep"] != "me" {
		t.Fatal("existing meta must stay")
	}
	if !ct.AppMetaIsBuilding(store.app.Meta, time.Now()) {
		t.Fatalf("expected building meta, got %#v", store.app.Meta)
	}
	if err := clearAppBuilding(store, app); err != nil {
		t.Fatal(err)
	}
	if ct.AppMetaIsBuilding(store.app.Meta, time.Now()) {
		t.Fatal("cleared building meta")
	}
	if store.app.Meta["keep"] != "me" {
		t.Fatal("existing meta must stay after clear")
	}
	if store.app.Meta[metaAppBuildFailed] != "" {
		t.Fatal("a successful finish must not leave a failed timestamp")
	}
}

func TestFinishAppBuildRecordsFailure(t *testing.T) {
	meta := map[string]string{
		"keep":             "me",
		metaAppBuildFailed: "2026-10-20T23:00:00Z",
		ct.MetaAppBuilding: "2026-10-20T23:04:00Z",
	}
	store := &fakeBuildingStore{app: &ct.App{ID: "app-1", Name: "app-1", Meta: meta}}
	app := &ct.App{ID: "app-1", Name: "app-1", Meta: meta}
	if err := markAppBuilding(store, app); err != nil {
		t.Fatal(err)
	}
	if store.app.Meta[metaAppBuildFailed] != "" {
		t.Fatal("a new push clears the previous failure")
	}
	if err := finishAppBuild(store, app, true); err != nil {
		t.Fatal(err)
	}
	if ct.AppMetaIsBuilding(store.app.Meta, time.Now()) {
		t.Fatal("failed finish must clear compiling")
	}
	if store.app.Meta[metaAppBuildFailed] == "" {
		t.Fatal("failed finish must record a timestamp")
	}
	if store.app.Meta["keep"] != "me" {
		t.Fatal("existing meta must stay")
	}
	first := store.app.Meta[metaAppBuildFailed]
	if err := finishAppBuild(store, app, true); err != nil {
		t.Fatal(err)
	}
	if store.app.Meta[metaAppBuildFailed] != first {
		t.Fatal("a second finish must keep the first failure time")
	}
}

type fakePolicyStore struct {
	pol   *ct.ClusterPolicy
	err   error
	calls int
}

func (f *fakePolicyStore) GetClusterPolicy() (*ct.ClusterPolicy, error) {
	f.calls++
	return f.pol, f.err
}

func TestAllowedBuildpacks(t *testing.T) {
	app := &ct.App{Name: "myapp"}
	pol := &ct.ClusterPolicy{AllowedBuildpacks: []string{"go", "nodejs"}, Enforced: true}
	got, err := allowedBuildpacks(&fakePolicyStore{pol: pol}, app)
	if err != nil || got != "go nodejs" {
		t.Fatalf("enforced: got %q, %v", got, err)
	}

	stored := &ct.ClusterPolicy{AllowedBuildpacks: []string{"go"}}
	if got, err := allowedBuildpacks(&fakePolicyStore{pol: stored}, app); err != nil || got != "" {
		t.Fatalf("not enforced (plugin uninstalled): got %q, %v", got, err)
	}

	sys := &fakePolicyStore{pol: pol}
	if got, err := allowedBuildpacks(sys, &ct.App{Name: "router", Meta: map[string]string{"flynn-system-app": "true"}}); err != nil || got != "" || sys.calls != 0 {
		t.Fatalf("system app: got %q, %v, calls=%d", got, err, sys.calls)
	}

	if _, err := allowedBuildpacks(&fakePolicyStore{err: errors.New("down")}, app); err == nil {
		t.Fatal("controller error must fail the build")
	}
}

// BUILD-08: the cluster SSH client key is readable by whatever buildpack runs,
// so it is forwarded only to apps the operator opted in.
func TestAddSSHClientEnvOnlyForOptedInApps(t *testing.T) {
	base := map[string]string{
		"SSH_CLIENT_KEY":   "-----BEGIN KEY-----",
		"SSH_CLIENT_HOSTS": "github.com ssh-ed25519 AAAA",
	}
	cases := []struct {
		name string
		apps string
		app  *ct.App
		want bool
	}{
		{"unset forwards nothing", "", &ct.App{ID: "id1", Name: "web"}, false},
		{"wildcard is single-tenant mode", "*", &ct.App{ID: "id1", Name: "web"}, true},
		{"listed by name", "api, web", &ct.App{ID: "id1", Name: "web"}, true},
		{"listed by id", "id1", &ct.App{ID: "id1", Name: "web"}, true},
		{"unlisted app", "api", &ct.App{ID: "id1", Name: "web"}, false},
		{"partial name does not match", "webapp", &ct.App{ID: "id1", Name: "web"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			getenv := func(k string) string {
				if k == "SSH_CLIENT_KEY_APPS" {
					return c.apps
				}
				return base[k]
			}
			addSSHClientEnv(env, c.app, getenv)
			_, key := env["SSH_CLIENT_KEY"]
			_, hosts := env["SSH_CLIENT_HOSTS"]
			if key != c.want || hosts != c.want {
				t.Fatalf("key=%v hosts=%v, want %v (env %v)", key, hosts, c.want, env)
			}
		})
	}
	env := map[string]string{}
	addSSHClientEnv(env, &ct.App{Name: "web"}, func(k string) string {
		if k == "SSH_CLIENT_KEY_APPS" {
			return "*"
		}
		return ""
	})
	if len(env) != 0 {
		t.Fatalf("nothing configured must forward nothing: %v", env)
	}
}
