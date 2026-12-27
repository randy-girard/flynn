package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/callergrants"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeApps struct {
	apps map[string]*ct.App
}

func (f *fakeApps) GetApp(id string) (*ct.App, error) {
	if f == nil {
		return nil, controller.ErrNotFound
	}
	if app, ok := f.apps[id]; ok {
		return app, nil
	}
	return nil, controller.ErrNotFound
}

func TestGitHandlerAuthAndRouting(t *testing.T) {
	auth := authorizer.New([]string{"cluster-secret"}, nil, nil, 0)
	h := newGitHandler(nil, auth)

	var forwarded string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forwarded = string(b)
		w.WriteHeader(204)
	}))
	defer upstream.Close()
	h.webhookURL = upstream.URL
	h.httpClient = upstream.Client()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", status.Path, nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/github/webhook", strings.NewReader(`{"zen":"ok"}`)))
	if rec.Code != 204 {
		t.Fatalf("webhook proxy=%d body=%s", rec.Code, rec.Body.String())
	}
	if forwarded != `{"zen":"ok"}` {
		t.Fatalf("forwarded body %q", forwarded)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/myapp.git/info/refs", nil))
	if rec.Code != 401 {
		t.Fatalf("unauthed=%d", rec.Code)
	}

	authed := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("", "cluster-secret")
		h.ServeHTTP(rec, req)
		return rec
	}
	if got := authed("/not-a-git-service"); got.Code != 403 {
		t.Fatalf("unknown service=%d", got.Code)
	}
	if got := authed("/Bad_Name.git/info/refs"); got.Code != 403 {
		t.Fatalf("invalid app name=%d", got.Code)
	}
}

func TestParseGitRepoPath(t *testing.T) {
	kind, name := parseGitRepoPath("/myapp.git/info/refs", "/info/refs")
	if kind != "app" || name != "myapp" {
		t.Fatalf("app %s %s", kind, name)
	}
	kind, name = parseGitRepoPath("/_preview/shop.git/info/refs", "/info/refs")
	if kind != "preview" || name != "shop" {
		t.Fatalf("preview %s %s", kind, name)
	}
	kind, name = parseGitRepoPath("/_preview/shop/git-receive-pack", "/git-receive-pack")
	if kind != "preview" || name != "shop" {
		t.Fatalf("preview receive %s %s", kind, name)
	}
	if kind, name = parseGitRepoPath("/_preview/Bad_Name.git/info/refs", "/info/refs"); kind != "" || name != "" {
		t.Fatalf("invalid preview %s %s", kind, name)
	}
}

type fakePreview struct {
	info *previewRemoteInfo
	err  error
}

func (f *fakePreview) PreviewRemote(string) (*previewRemoteInfo, error) {
	if f == nil {
		return nil, fmt.Errorf("preview remotes require the pipelines plugin")
	}
	return f.info, f.err
}

func (f *fakePreview) EnsurePreview(string, string, string) (*previewEnsureResult, error) {
	return &previewEnsureResult{AppName: "shop-feat"}, nil
}

func TestGitHandlerPreviewRemote(t *testing.T) {
	auth := authorizer.New([]string{"cluster-secret"}, nil, nil, 0)
	apps := &fakeApps{apps: map[string]*ct.App{"myapp": {ID: "uuid-1", Name: "myapp"}}}
	h := newGitHandler(apps, auth)
	h.preview = &fakePreview{info: &previewRemoteInfo{Available: false, Reason: "preview apps are not enabled on this pipeline"}}
	h.prepare = func(cacheKey string) (string, error) {
		return "", fmt.Errorf("prepare should not run")
	}

	do := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("", "cluster-secret")
		h.ServeHTTP(rec, req)
		return rec
	}

	if got := do("/_preview/shop.git/info/refs?service=git-receive-pack"); got.Code != 404 || !strings.Contains(got.Body.String(), "not enabled") {
		t.Fatalf("disabled=%d %s", got.Code, got.Body.String())
	}

	var prepared string
	h.preview = &fakePreview{info: &previewRemoteInfo{Available: true, ID: shopID, Pipeline: "shop", AppIDs: []string{"uuid-1"}, AppNames: []string{"myapp"}}}
	h.prepare = func(cacheKey string) (string, error) {
		prepared = cacheKey
		dir := t.TempDir()
		cmd := exec.Command("git", "init", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git init: %s: %s", err, out)
		}
		return dir, nil
	}
	if got := do("/_preview/shop.git/info/refs?service=git-receive-pack"); got.Code != 200 {
		t.Fatalf("enabled=%d %s", got.Code, got.Body.String())
	}
	if prepared != "pipeline-"+shopID {
		t.Fatalf("prepare cacheKey=%q", prepared)
	}

	h.preview = nil
	if got := do("/_preview/shop.git/info/refs?service=git-receive-pack"); got.Code != 404 {
		t.Fatalf("no plugin=%d", got.Code)
	}
}

func TestGitHandlerDropsDeletedPreviewBranch(t *testing.T) {
	auth := authorizer.New([]string{"cluster-secret"}, nil, nil, 0)
	h := newGitHandler(&fakeApps{apps: map[string]*ct.App{}}, auth)
	template := t.TempDir()
	gitIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = template
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	gitIn("init", "-b", "main")
	gitIn("config", "user.email", "t@example.com")
	gitIn("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(template, "a"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn("add", "a")
	gitIn("commit", "-m", "a")
	gitIn("branch", "test")
	gitIn("branch", "keep")

	h.prepare = func(cacheKey string) (string, error) {
		if cacheKey != "pipeline-"+shopID {
			t.Fatalf("cacheKey=%q", cacheKey)
		}
		dest := t.TempDir()
		cmd := exec.Command("cp", "-a", template+"/.", dest)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("cp: %s: %s", err, out)
		}
		return dest, nil
	}
	var uploaded []string
	expectKeep := true
	h.upload = func(path, cacheKey string) error {
		uploaded = append(uploaded, cacheKey)
		testRef := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/test")
		testRef.Dir = path
		keepRef := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/keep")
		keepRef.Dir = path
		if testRef.Run() == nil || (expectKeep && keepRef.Run() != nil) || (!expectKeep && keepRef.Run() == nil) {
			t.Errorf("uploaded refs did not match live branches")
		}
		return nil
	}
	do := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/_preview/shop.git/info/refs?service=git-receive-pack", nil)
		req.SetBasicAuth("", "cluster-secret")
		h.ServeHTTP(rec, req)
		return rec
	}

	// An older pipeline plugin omits branches. Leftover refs stay advertised.
	h.preview = &fakePreview{info: &previewRemoteInfo{Available: true, ID: shopID, Pipeline: "shop"}}
	if got := do(); got.Code != 200 || !strings.Contains(got.Body.String(), "refs/heads/test") || len(uploaded) != 0 {
		t.Fatalf("unknown branches=%d uploads=%v\n%s", got.Code, uploaded, got.Body.String())
	}

	h.preview = &fakePreview{info: &previewRemoteInfo{Available: true, ID: shopID, Pipeline: "shop", Branches: []string{"keep"}}}
	got := do()
	if got.Code != 200 {
		t.Fatalf("prune=%d %s", got.Code, got.Body.String())
	}
	if strings.Contains(got.Body.String(), "refs/heads/test") || !strings.Contains(got.Body.String(), "refs/heads/keep") {
		t.Fatalf("advertisement:\n%s", got.Body.String())
	}
	if len(uploaded) != 1 || uploaded[0] != "pipeline-"+shopID {
		t.Fatalf("uploads=%v", uploaded)
	}

	expectKeep = false
	h.preview = &fakePreview{info: &previewRemoteInfo{Available: true, ID: shopID, Pipeline: "shop", Branches: []string{}}}
	got = do()
	if got.Code != 200 {
		t.Fatalf("empty=%d %s", got.Code, got.Body.String())
	}
	if strings.Contains(got.Body.String(), "refs/heads/") {
		t.Fatalf("advertised a branch after every preview app was deleted:\n%s", got.Body.String())
	}
	if len(uploaded) != 2 {
		t.Fatalf("uploads=%v", uploaded)
	}
}

func TestGitPktLineAndSubCommand(t *testing.T) {
	if subCommand("git-receive-pack") != "receive-pack" || subCommand("git-upload-pack") != "upload-pack" {
		t.Fatal("subCommand")
	}
	var buf bytes.Buffer
	if err := pktLine(&buf, "ok"); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "0006ok" {
		t.Fatalf("pktLine=%q", got)
	}
	if err := pktFlush(&buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(buf.Bytes(), []byte("0000")) {
		t.Fatalf("%q", buf.Bytes())
	}

	cmd, _ := gitCommand(gitEnv{App: "demo"}, "true")
	found := false
	for _, e := range cmd.Env {
		if e == "RECEIVE_APP=demo" {
			found = true
			break
		}
		if strings.HasPrefix(e, "FLYNN_RECEIVE_TOKEN=") {
			t.Fatal("empty receive token must not be put on the hook env")
		}
	}
	if !found {
		t.Fatalf("env=%v", cmd.Env)
	}
	cmd, _ = gitCommand(gitEnv{App: "demo", ReceiveToken: "receive-token-value"}, "true")
	found = false
	for _, e := range cmd.Env {
		if e == "FLYNN_RECEIVE_TOKEN=receive-token-value" {
			found = true
		}
	}
	if !found {
		t.Fatal("git hook env must carry FLYNN_RECEIVE_TOKEN")
	}
}

func TestGitHandlerTokenGrants(t *testing.T) {
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := tokensigner.ParseSigningKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := authorizer.New([]string{"cluster-secret"}, nil, pk, time.Hour)
	apps := &fakeApps{apps: map[string]*ct.App{
		"myapp": {ID: "uuid-1", Name: "myapp"},
		"other": {ID: "uuid-2", Name: "other"},
	}}
	h := newGitHandler(apps, auth)

	var prepared string
	h.prepare = func(cacheKey string) (string, error) {
		prepared = cacheKey
		dir := t.TempDir()
		cmd := exec.Command("git", "init", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git init: %s: %s", err, out)
		}
		return dir, nil
	}

	var forwarded string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forwarded = string(b)
		if got := r.Header.Get("X-Hub-Signature-256"); got != "sha256=abc" {
			t.Errorf("webhook HMAC header not forwarded: %q", got)
		}
		w.WriteHeader(204)
	}))
	defer upstream.Close()
	h.webhookURL = upstream.URL
	h.httpClient = upstream.Client()

	signTok := func(scopes []string, appID string, perms []string) string {
		t.Helper()
		now := time.Now()
		tok := &api.AccessToken{
			IssueTime:  timestamppb.New(now),
			ExpireTime: timestamppb.New(now.Add(10 * time.Minute)),
			Scopes:     scopes,
		}
		if appID != "" {
			tok.AppGrants = []*api.AppGrant{{AppId: appID, Permissions: perms}}
		}
		s, err := sign.Sign(tok)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	do := func(method, path, cred string, body io.Reader) *httptest.ResponseRecorder {
		t.Helper()
		prepared = ""
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, body)
		switch {
		case cred == "":
		case cred == "cluster":
			req.SetBasicAuth("", "cluster-secret")
		default:
			req.Header.Set("Authorization", "Bearer "+cred)
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	pushPath := "/myapp.git/info/refs?service=git-receive-pack"
	fetchPath := "/myapp.git/info/refs?service=git-upload-pack"
	postPush := "/myapp.git/git-receive-pack"

	// Webhook is HMAC-authenticated upstream; gitreceive must not require git creds.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/github/webhook", strings.NewReader(`{"zen":"ok"}`))
	req.Header.Set("X-Hub-Signature-256", "sha256=abc")
	h.ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatalf("webhook proxy=%d body=%s", rec.Code, rec.Body.String())
	}
	if forwarded != `{"zen":"ok"}` {
		t.Fatalf("forwarded body %q", forwarded)
	}

	if got := do("GET", pushPath, "", nil); got.Code != 401 {
		t.Fatalf("unauthed push=%d", got.Code)
	}

	cases := []struct {
		name     string
		method   string
		path     string
		cred     string
		want     int
		wantPrep string
		skipPrep bool
	}{
		{"cluster_key_push", "GET", pushPath, "cluster", 200, "uuid-1", false},
		{"cluster_key_push_other", "GET", "/other.git/info/refs?service=git-receive-pack", "cluster", 200, "uuid-2", false},
		{"admin_jwt_push", "GET", pushPath, signTok([]string{"cluster:admin"}, "", nil), 200, "uuid-1", false},
		{"deploy_push_own", "GET", pushPath, signTok(nil, "uuid-1", []string{"app:deploy"}), 200, "uuid-1", false},
		{"write_push_own", "GET", pushPath, signTok(nil, "uuid-1", []string{"app:write"}), 200, "uuid-1", false},
		{"build_token_push_own", "GET", pushPath, signTok([]string{"build:artifacts"}, "uuid-1", []string{"app:write"}), 200, "uuid-1", false},
		{"build_token_cannot_push_other", "GET", "/other.git/info/refs?service=git-receive-pack", signTok([]string{"build:artifacts"}, "uuid-1", []string{"app:write"}), 403, "", true},
		{"read_cannot_push", "GET", pushPath, signTok(nil, "uuid-1", []string{"app:read"}), 403, "", true},
		{"read_can_fetch_own", "GET", fetchPath, signTok(nil, "uuid-1", []string{"app:read"}), 200, "uuid-1", false},
		{"read_cannot_fetch_other", "GET", "/other.git/info/refs?service=git-upload-pack", signTok(nil, "uuid-1", []string{"app:read"}), 403, "", true},
		{"wrong_app_cannot_push", "GET", pushPath, signTok(nil, "uuid-2", []string{"app:write"}), 403, "", true},
		{"read_post_receive_pack", "POST", postPush, signTok(nil, "uuid-1", []string{"app:read"}), 403, "", true},
		{"unknown_app", "GET", "/missing.git/info/refs?service=git-receive-pack", "cluster", 404, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := do(tc.method, tc.path, tc.cred, strings.NewReader(""))
			if got.Code != tc.want {
				t.Fatalf("status=%d body=%s, want %d", got.Code, got.Body.String(), tc.want)
			}
			if tc.skipPrep {
				if prepared != "" {
					t.Fatalf("prepare ran for denied/unknown request: %s", prepared)
				}
				return
			}
			if prepared != tc.wantPrep {
				t.Fatalf("prepare cacheKey=%q, want %q", prepared, tc.wantPrep)
			}
		})
	}
}

func TestRepairDanglingHEAD(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(dir, ".git", "HEAD")
	missing := "fde5360677540c4e27a73aad4be3d7baf7727231"
	if err := os.WriteFile(head, []byte(missing+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := repairDanglingHEAD(dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(head)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q", got)
	}

	// A detached HEAD whose object exists is a valid repo and must be kept.
	write := exec.Command("git", "config", "user.email", "t@example.com")
	write.Dir = dir
	if err := write.Run(); err != nil {
		t.Fatal(err)
	}
	write = exec.Command("git", "config", "user.name", "t")
	write.Dir = dir
	if err := write.Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hi\n"), 0644); err != nil {
		t.Fatal(err)
	}
	add := exec.Command("git", "add", "f.txt")
	add.Dir = dir
	if err := add.Run(); err != nil {
		t.Fatal(err)
	}
	commit := exec.Command("git", "commit", "-q", "-m", "init")
	commit.Dir = dir
	if err := commit.Run(); err != nil {
		t.Fatal(err)
	}
	rev := exec.Command("git", "rev-parse", "HEAD")
	rev.Dir = dir
	out, err := rev.Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	if err := os.WriteFile(head, []byte(sha+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := repairDanglingHEAD(dir); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(head)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != sha {
		t.Fatalf("existing object HEAD changed to %q", got)
	}
}

func TestArchiveTreeLeavesHEADAlone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if strings.Contains(archiveTreeFunc, "git checkout --force --quiet $1") || strings.Contains(string(previewPrereceiveHook), "unset GIT_QUARANTINE_PATH") {
		t.Fatal("preview hook still checks out into the receive repository")
	}
	dir := t.TempDir()
	script := []struct {
		name string
		args []string
	}{
		{"init", []string{"init", "-q"}},
		{"email", []string{"config", "user.email", "t@example.com"}},
		{"name", []string{"config", "user.name", "t"}},
	}
	for _, step := range script {
		cmd := exec.Command("git", step.args...)
		cmd.Dir = dir
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "file.txt"), []byte("hi\n"), 0644); err != nil {
		t.Fatal(err)
	}
	add := exec.Command("git", "add", "app/file.txt")
	add.Dir = dir
	if err := add.Run(); err != nil {
		t.Fatal(err)
	}
	commit := exec.Command("git", "commit", "-q", "-m", "init")
	commit.Dir = dir
	if err := commit.Run(); err != nil {
		t.Fatal(err)
	}
	revCmd := exec.Command("git", "rev-parse", "HEAD")
	revCmd.Dir = dir
	revOut, err := revCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	rev := strings.TrimSpace(string(revOut))
	before, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	tarPath := filepath.Join(dir, "out.tar")
	hook := exec.Command("bash", "-c", archiveTreeFunc+`
git-archive-all "$1" > "$2"
`, "bash", rev, tarPath)
	hook.Dir = filepath.Join(dir, ".git")
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("archive: %v\n%s", err, out)
	}
	after, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("HEAD changed from %q to %q", before, after)
	}
	list := exec.Command("tar", "-tf", tarPath)
	listed, err := list.Output()
	if err != nil {
		t.Fatalf("tar: %v", err)
	}
	if !strings.Contains(string(listed), "app/file.txt") {
		t.Fatalf("archive missing file: %s", listed)
	}
}

func TestArchiveTreeIncludesSubmoduleDuringQuarantine(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	sub := t.TempDir()
	runGit(t, sub, "init", "-q", "-b", "main")
	runGit(t, sub, "config", "user.email", "t@example.com")
	runGit(t, sub, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(sub, "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, sub, "add", "main.go")
	runGit(t, sub, "commit", "-q", "-m", "sub")
	subRev := strings.TrimSpace(string(mustGit(t, sub, "rev-parse", "HEAD")))

	parent := t.TempDir()
	runGit(t, parent, "init", "-q", "-b", "main")
	runGit(t, parent, "config", "user.email", "t@example.com")
	runGit(t, parent, "config", "user.name", "t")
	modules := "[submodule \"go-flynn-example\"]\n\tpath = go-flynn-example\n\turl = file://" + sub + "\n"
	if err := os.WriteFile(filepath.Join(parent, ".gitmodules"), []byte(modules), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "keep.txt"), []byte("keep\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, parent, "add", ".gitmodules", "keep.txt")
	runGit(t, parent, "update-index", "--add", "--cacheinfo", "160000,"+subRev+",go-flynn-example")
	runGit(t, parent, "commit", "-q", "-m", "parent")
	rev := strings.TrimSpace(string(mustGit(t, parent, "rev-parse", "HEAD")))
	before, err := os.ReadFile(filepath.Join(parent, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}

	tarPath := filepath.Join(parent, "out.tar")
	hook := exec.Command("bash", "-c", archiveTreeFunc+`
git-archive-all "$1" > "$2"
`, "bash", rev, tarPath)
	hook.Dir = filepath.Join(parent, ".git")
	// A checker stand-in that allows file:// so the fetch runs offline; the
	// real check refuses local URLs (TestSubmoduleCloneRefusesUnsafeURL).
	stub := filepath.Join(t.TempDir(), "check")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf 'file\\n%s\\n\\n' \"$2\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	hook.Env = append(os.Environ(),
		"GIT_DIR="+filepath.Join(parent, ".git"),
		"GIT_QUARANTINE_PATH="+t.TempDir(),
		"SUBMODULE_URL_CHECK="+stub,
	)
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("archive: %v\n%s", err, out)
	}
	after, err := os.ReadFile(filepath.Join(parent, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("HEAD changed from %q to %q", before, after)
	}
	listed, err := exec.Command("tar", "-tf", tarPath).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listed), "go-flynn-example/main.go") {
		t.Fatalf("archive missing submodule file: %s", listed)
	}
	if !strings.Contains(string(listed), "keep.txt") {
		t.Fatalf("archive missing parent file: %s", listed)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := gitCmd(dir, args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func mustGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	out, err := gitCmd(dir, args...).Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// gitCmd ends after two minutes: a git that waits for the server for ever would
// take the whole test run with it.
func gitCmd(dir string, args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	context.AfterFunc(ctx, cancel)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second // its children keep the output open
	return cmd
}

// Git 2.50 refuses a push to the symbolic HEAD of a non-bare repo even when
// that branch does not exist yet. initRepo is non-bare; the work tree is unused.
func TestInitRepoAcceptsPushToCheckedOutBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	if err := initRepo(repo); err != nil {
		t.Fatal(err)
	}
	// The shipped hook execs flynn-receiver. This test only checks the ref update.
	hook := filepath.Join(repo, ".git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	branchCmd := exec.Command("git", "symbolic-ref", "--short", "HEAD")
	branchCmd.Dir = repo
	branchOut, err := branchCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	branch := strings.TrimSpace(string(branchOut))
	if branch == "" {
		t.Fatal("empty HEAD branch")
	}

	src := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(src, "init", "-q", "-b", branch)
	run(src, "config", "user.email", "smoke@flynn.test")
	run(src, "config", "user.name", "smoke")
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run(src, "add", "a.txt")
	run(src, "commit", "-q", "-m", "init")
	run(src, "remote", "add", "dest", repo)
	run(src, "push", "dest", "HEAD")

	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run(src, "commit", "-q", "-am", "second")
	run(src, "push", "dest", "HEAD")
}

// fakeCallers answers GET /whoami/grants by the credential on the request.
type fakeCallers struct {
	byCred  map[string]*ct.CallerGrants
	blocked map[string]bool
	broken  map[string]bool
	calls   int
}

func (f *fakeCallers) CallerGrants(r *http.Request) (*ct.CallerGrants, error) {
	f.calls++
	cred := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		cred = strings.TrimPrefix(auth, "Bearer ")
	} else {
		_, cred, _ = r.BasicAuth()
	}
	if f.broken[cred] {
		return nil, errors.New("connection refused")
	}
	if f.blocked[cred] {
		return nil, callergrants.ErrForbidden
	}
	if g, ok := f.byCred[cred]; ok {
		return g, nil
	}
	return nil, callergrants.ErrUnauthorized
}

// TestGitHandlerTenantGrantsFromController: a tenant's login token names the
// user but carries no app grants; the controller expands it per request.
// gitreceive must ask the controller for the caller's grants, so a tenant can
// push and fetch its own app, and still not another tenant's.
func TestGitHandlerTenantGrantsFromController(t *testing.T) {
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := tokensigner.ParseSigningKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := authorizer.New([]string{"cluster-secret"}, nil, pk, time.Hour)
	apps := &fakeApps{apps: map[string]*ct.App{
		"mine":   {ID: "uuid-a", Name: "mine"},
		"theirs": {ID: "uuid-b", Name: "theirs"},
		// An app named after another app's id must not pick up that grant.
		"uuid-a": {ID: "uuid-c", Name: "uuid-a"},
	}}
	h := newGitHandler(apps, auth)
	var prepared string
	h.prepare = func(cacheKey string) (string, error) {
		prepared = cacheKey
		dir := t.TempDir()
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git init: %s: %s", err, out)
		}
		return dir, nil
	}

	userTok := func(userID string) string {
		t.Helper()
		now := time.Now()
		s, err := sign.Sign(&api.AccessToken{
			UserId:     userID,
			UserEmail:  userID + "@flynn.test",
			IssueTime:  timestamppb.New(now),
			ExpireTime: timestamppb.New(now.Add(10 * time.Minute)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	tenantA := userTok("user-a")
	viewer := userTok("viewer")
	suspended := userTok("suspended")
	unknown := userTok("unknown")
	ownGrant := []ct.CallerAppGrant{{AppID: "uuid-a", Permissions: []string{"app:admin"}}}
	callers := &fakeCallers{byCred: map[string]*ct.CallerGrants{
		tenantA:                 {UserID: "user-a", AppGrants: ownGrant},
		"flynn_pat_tenant-a":    {UserID: "user-a", AppGrants: ownGrant},
		"flynn_pat_admin":       {UserID: "admin", ClusterAdmin: true},
		viewer:                  {UserID: "viewer", AppGrants: []ct.CallerAppGrant{{AppID: "uuid-a", Permissions: []string{"app:read"}}}},
		unknown:                 {UserID: "unknown"},
		"flynn_pat_by_app_name": {UserID: "user-a", AppGrants: []ct.CallerAppGrant{{AppID: "mine", Permissions: []string{"app:admin"}}}},
	}, blocked: map[string]bool{suspended: true}}
	h.callers = callers

	do := func(path, cred string, basic bool) int {
		t.Helper()
		prepared = ""
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		if basic {
			req.SetBasicAuth("Bearer", cred)
		} else {
			req.Header.Set("Authorization", "Bearer "+cred)
		}
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	push := func(app string) string { return "/" + app + ".git/info/refs?service=git-receive-pack" }
	fetch := func(app string) string { return "/" + app + ".git/info/refs?service=git-upload-pack" }

	cases := []struct {
		name     string
		path     string
		cred     string
		basic    bool
		want     int
		wantPrep string
	}{
		{"tenant_push_own", push("mine"), tenantA, false, 200, "uuid-a"},
		// git-credentials sends username=Bearer and the token as password.
		{"tenant_push_own_basic", push("mine"), tenantA, true, 200, "uuid-a"},
		{"tenant_fetch_own", fetch("mine"), tenantA, false, 200, "uuid-a"},
		{"tenant_cannot_push_other", push("theirs"), tenantA, false, 403, ""},
		{"tenant_cannot_fetch_other", fetch("theirs"), tenantA, false, 403, ""},
		{"tenant_cannot_push_app_named_like_own_id", push("uuid-a"), tenantA, false, 403, ""},
		{"viewer_cannot_push", push("mine"), viewer, false, 403, ""},
		{"viewer_can_fetch", fetch("mine"), viewer, false, 200, "uuid-a"},
		{"user_without_apps_cannot_push", push("mine"), unknown, false, 403, ""},
		{"pat_push_own", push("mine"), "flynn_pat_tenant-a", true, 200, "uuid-a"},
		{"pat_cannot_push_other", push("theirs"), "flynn_pat_tenant-a", true, 403, ""},
		{"admin_pat_push_any", push("theirs"), "flynn_pat_admin", true, 200, "uuid-b"},
		{"pat_grant_keyed_by_name_ignored", push("mine"), "flynn_pat_by_app_name", true, 403, ""},
		{"unknown_pat_unauthorized", push("mine"), "flynn_pat_nope", true, 401, ""},
		{"not_a_pat_unauthorized", push("mine"), "garbage", true, 401, ""},
		{"suspended_user_forbidden", push("mine"), suspended, false, 403, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := do(tc.path, tc.cred, tc.basic); got != tc.want {
				t.Fatalf("status=%d, want %d", got, tc.want)
			}
			if prepared != tc.wantPrep {
				t.Fatalf("prepare cacheKey=%q, want %q", prepared, tc.wantPrep)
			}
		})
	}

	// A token that already carries the grant, the cluster key, and a
	// cluster:admin token without a user are decided locally; the controller
	// is not asked.
	callers.calls = 0
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", push("theirs"), nil)
	req.SetBasicAuth("", "cluster-secret")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("cluster key push=%d", rec.Code)
	}
	now := time.Now()
	adminJWT, err := sign.Sign(&api.AccessToken{IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(time.Minute)), Scopes: []string{"cluster:admin"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := do(push("theirs"), adminJWT, false); got != 200 {
		t.Fatalf("admin jwt push=%d", got)
	}
	deployTok, err := sign.Sign(&api.AccessToken{IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(time.Minute)), AppGrants: []*api.AppGrant{{AppId: "uuid-a", Permissions: []string{"app:deploy"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := do(push("mine"), deployTok, false); got != 200 {
		t.Fatalf("app-scoped token push=%d", got)
	}
	if callers.calls != 0 {
		t.Fatalf("controller asked %d times for locally decided credentials", callers.calls)
	}

	// The rights of an admin's login token are those that the user has now (CORE-77).
	admins := map[string]string{}
	for _, user := range []string{"admin", "demoted", "deleted", "suspended-admin", "unanswered"} {
		if admins[user], err = sign.Sign(&api.AccessToken{UserId: user, IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(time.Minute)), Scopes: []string{"cluster:admin"}}); err != nil {
			t.Fatal(err)
		}
	}
	callers.byCred[admins["admin"]] = &ct.CallerGrants{UserID: "admin", ClusterAdmin: true}
	callers.byCred[admins["demoted"]] = &ct.CallerGrants{UserID: "demoted", AppGrants: ownGrant}
	callers.blocked[admins["suspended-admin"]] = true
	callers.broken = map[string]bool{admins["unanswered"]: true, "flynn_pat_unanswered": true}
	for _, tc := range []struct {
		cred, app string
		want      int
	}{
		{admins["admin"], "theirs", 200}, {admins["demoted"], "theirs", 403}, {admins["demoted"], "mine", 200},
		{admins["deleted"], "theirs", 401}, {admins["suspended-admin"], "theirs", 403},
		// git forgets a credential after a 401.
		{admins["unanswered"], "theirs", 503}, {"flynn_pat_unanswered", "mine", 503},
	} {
		if got := do(push(tc.app), tc.cred, true); got != tc.want {
			t.Errorf("push to %s = %d, want %d (%+v)", tc.app, got, tc.want, callers.byCred[tc.cred])
		}
	}
}

// EDGE-08: a push whose body passes MAX_PUSH_SIZE is refused with 413, git
// stops reading it and the ref does not move. A push under the limit still
// lands.
func TestGitHandlerRejectsOversizePush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	auth := authorizer.New([]string{"cluster-secret"}, nil, nil, 0)
	h := newGitHandler(&fakeApps{apps: map[string]*ct.App{"myapp": {ID: "app-1", Name: "myapp"}}}, auth)
	h.maxPushSize = 64 << 10

	repo := t.TempDir()
	if err := initRepo(repo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	h.prepare = func(string) (string, error) {
		// the handler removes the returned directory; hand it a copy
		dest := t.TempDir()
		if out, err := exec.Command("cp", "-a", repo+"/.", dest).CombinedOutput(); err != nil {
			return "", fmt.Errorf("cp: %s: %s", err, out)
		}
		return dest, nil
	}
	var uploads int
	h.upload = func(path, _ string) error {
		uploads++
		// keep the pushed refs for the next request, as the blobstore would
		if err := os.RemoveAll(repo); err != nil {
			return err
		}
		out, err := exec.Command("cp", "-a", path, repo).CombinedOutput()
		if err != nil {
			return fmt.Errorf("cp: %s: %s", err, out)
		}
		return nil
	}
	srv := httptest.NewServer(httphelper.ContextInjector("gitreceive", httphelper.NewRequestLogger(h)))
	defer srv.Close()
	remote := strings.Replace(srv.URL, "http://", "http://user:cluster-secret@", 1) + "/myapp.git"

	src := t.TempDir()
	runGit(t, src, "init", "-q", "-b", "main")
	runGit(t, src, "config", "user.email", "t@example.com")
	runGit(t, src, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(src, "small.txt"), []byte("small\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", "small.txt")
	runGit(t, src, "commit", "-q", "-m", "small")
	if out, err := gitCmd(src, "push", remote, "HEAD:refs/heads/main").CombinedOutput(); err != nil {
		t.Fatalf("small push failed: %s\n%s", err, out)
	}
	if uploads != 1 {
		t.Fatalf("uploads after the small push = %d, want 1", uploads)
	}

	// random bytes do not compress, so the pack is about this size
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "big.bin"), big, 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, src, "add", "big.bin")
	runGit(t, src, "commit", "-q", "-m", "big")
	out, err := gitCmd(src, "push", remote, "HEAD:refs/heads/main").CombinedOutput()
	if err == nil {
		t.Fatalf("oversize push succeeded:\n%s", out)
	}
	// EDGE-37: git prints the limit and the setting, not a bare 413
	if !strings.Contains(string(out), "MAX_PUSH_SIZE") || !strings.Contains(string(out), "[remote rejected]") {
		t.Fatalf("oversize push did not report the limit:\n%s", out)
	}
	// git sends a tiny probe RPC before a large chunked body; that probe
	// may upload the unchanged repo, but the refused pack never lands
	head := strings.TrimSpace(string(mustGit(t, repo, "rev-parse", "refs/heads/main")))
	small := strings.TrimSpace(string(mustGit(t, src, "rev-parse", "HEAD~1")))
	if head != small {
		t.Fatalf("main moved to %s after the refused push, want %s", head, small)
	}
}
