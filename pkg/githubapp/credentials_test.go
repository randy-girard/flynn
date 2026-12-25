package githubapp

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

func TestRepoTokenIsLimitedToTheRepo(t *testing.T) {
	var body map[string]interface{}
	status := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/7/access_tokens" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"token":"ghs_repo"}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, 1, func() (string, error) { return "jwt", nil }, srv.Client())
	tok, err := c.RepoToken(7, "app")
	if err != nil || tok.Token != "ghs_repo" {
		t.Fatalf("%+v %v", tok, err)
	}
	raw, _ := json.Marshal(body)
	if string(raw) != `{"permissions":{"contents":"read"},"repositories":["app"]}` {
		t.Errorf("asked for %s", raw)
	}
	// GitHub refuses a name it does not know in the installation, and a
	// permission that the App does not have.
	status = http.StatusUnprocessableEntity
	if _, err := c.RepoToken(7, "app"); err == nil || !strings.Contains(err.Error(), "app") || !strings.Contains(err.Error(), "renamed") || !strings.Contains(err.Error(), "Contents") {
		t.Errorf("unknown repo: %v", err)
	}
	if _, err := c.RepoToken(7, " "); err == nil {
		t.Error("a token without a repo covers the whole installation")
	}
}

func TestStripCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://x-access-token:ghs_1@github.com/a/b.git": "https://github.com/a/b.git",
		"https://ghp_1@github.com/a/b.git":                "https://github.com/a/b.git",
		"https://u:p%40x@ghe.example.com:8443/a/b.git":    "https://ghe.example.com:8443/a/b.git",
		"HTTPS://u:p@github.com/a/b.git":                  "HTTPS://github.com/a/b.git",
		"https://github.com/a/b.git":                      "https://github.com/a/b.git",
		"https://u:%zz@github.com/a/b.git":                "https://github.com/a/b.git",
		"git@github.com:a/b.git":                          "git@github.com:a/b.git",
		"git@github.com:/a/b.git":                         "git@github.com:/a/b.git",
		"ssh://git@github.com/a/b.git":                    "ssh://git@github.com/a/b.git",
		"ssh://git:pw@github.com/a/b.git":                 "ssh://git@github.com/a/b.git",
		"https://github.com/a/b.git?x=user@example.com":   "https://github.com/a/b.git?x=user@example.com",
		" https://u:p@github.com/a/b.git":                 "https://github.com/a/b.git",
		"/srv/git/a.git":                                  "/srv/git/a.git",
		"":                                                "",
	} {
		if got := StripCredentials(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// authRepo is a git server that wants credentials for everything. It records
// the ones it gets by path.
func authRepo(t *testing.T) (*httptest.Server, func(path string) []string) {
	t.Helper()
	var mu sync.Mutex
	got := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			mu.Lock()
			path := strings.TrimSuffix(r.URL.Path, "/info/refs")
			got[path] = append(got[path], auth)
			mu.Unlock()
			http.NotFound(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv, func(path string) []string {
		mu.Lock()
		defer mu.Unlock()
		return got[path]
	}
}

// lsRemote runs git with only env as its configuration.
func lsRemote(t *testing.T, url string, env map[string]string) string {
	t.Helper()
	cmd := exec.Command("git", "ls-remote", url)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=", "GIT_CONFIG_NOSYSTEM=1")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Not in this checkout: git refuses to run at all in a linked worktree
	// whose main repository is not mounted.
	cmd.Dir = t.TempDir()
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// A real git must send the credential to this repository and to no other URL,
// also when it does not know anything about Flynn (an older taffy).
func TestGitAuthEnvAuthenticatesOnlyTheRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_1"))
	srv, got := authRepo(t)
	repo := srv.URL + "/a/b.git"
	env := GitAuthEnv(repo, "ghs_1")
	for _, u := range []string{repo, srv.URL + "/a/other.git", srv.URL + "/a/b.git2"} {
		if out := lsRemote(t, u, env); strings.Contains(out, "ghs_1") {
			t.Errorf("git printed the token: %s", out)
		}
	}
	if auth := got("/a/b.git"); len(auth) == 0 || auth[0] != want {
		t.Errorf("repo got %q", auth)
	}
	if other := append(got("/a/other.git"), got("/a/b.git2")...); len(other) != 0 {
		t.Errorf("other repos got %v", other)
	}
	if len(GitAuthEnv(repo, "")) != 0 {
		t.Error("no token, but env")
	}
	// Names decide what the controller hides in its logs (controller/redact).
	for k, v := range env {
		if strings.Contains(v, "ghs_1") && !strings.Contains(k, "TOKEN") {
			t.Errorf("%s has the token", k)
		}
	}
}

// git follows a redirect of the first request and sends the next ones to the
// new address. The host there must not get the token.
func TestGitAuthEnvStaysWithTheHostAfterARedirect(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	var mu sync.Mutex
	requests, leaked, asks := 0, []string{}, false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if auth := r.Header.Get("Authorization"); auth != "" {
			leaked = append(leaked, r.Method+" "+auth)
		}
		if asks {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write([]byte("001e# service=git-upload-pack\n0000000eversion 2\n000cls-refs\n0000"))
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		_, _ = w.Write([]byte("0000"))
	}))
	defer other.Close()
	for name, tc := range map[string]struct {
		login, otherAsks bool
		requests         int
	}{
		"at once":                          {false, false, 2},
		"at once, the other host asks too": {false, true, 1},
		// git does not go on there by itself in this case.
		"after login":                          {true, false, 1},
		"after login, the other host asks too": {true, true, 1},
	} {
		requests, asks = 0, tc.otherAsks
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.login && r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// Another name for the same machine is another host.
			http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+r.URL.String(), http.StatusMovedPermanently)
		}))
		repo := srv.URL + "/a/b.git"
		out := lsRemote(t, repo, GitAuthEnv(repo, "ghs_1"))
		srv.Close()
		if requests < tc.requests {
			t.Errorf("%s: the other host got %d requests, want %d: %s", name, requests, tc.requests, out)
		}
		if len(leaked) != 0 {
			t.Errorf("%s: the other host got %q", name, leaked)
		}
		leaked = nil
	}
}
