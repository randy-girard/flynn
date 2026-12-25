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
	"testing"
)

func TestRepoTokenIsLimitedToTheRepo(t *testing.T) {
	var body map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/7/access_tokens" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
		w.WriteHeader(http.StatusCreated)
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
		"/srv/git/a.git":                                  "/srv/git/a.git",
		"":                                                "",
	} {
		if got := StripCredentials(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// A real git must send the credential to this repository and to no other URL,
// also when it does not know anything about Flynn (an older taffy).
func TestGitAuthEnvAuthenticatesOnlyTheRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_1"))
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got[strings.TrimSuffix(r.URL.Path, "/info/refs")] = r.Header.Get("Authorization")
		http.NotFound(w, r)
	}))
	defer srv.Close()
	repo := srv.URL + "/a/b.git"
	env := append(os.Environ(), "HOME="+t.TempDir(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	for k, v := range GitAuthEnv(repo, "ghs_1") {
		env = append(env, k+"="+v)
	}
	for _, u := range []string{repo, srv.URL + "/a/other.git", srv.URL + "/a/b.git2"} {
		cmd := exec.Command("git", "ls-remote", u)
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		if strings.Contains(string(out), "ghs_1") {
			t.Errorf("git printed the token: %s", out)
		}
	}
	if got["/a/b.git"] != want {
		t.Errorf("repo got %q", got["/a/b.git"])
	}
	if len(got) != 3 || got["/a/other.git"] != "" || got["/a/b.git2"] != "" {
		t.Errorf("other repos got %v", got)
	}
	if len(GitAuthEnv(repo, "")) != 0 {
		t.Error("no token, but env")
	}
}
