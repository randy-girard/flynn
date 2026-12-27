package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	cfg "github.com/randy-girard/flynn/cli/config"
)

// EDGE-104: `git push` alone corrects the git settings that an older CLI wrote.
// A keychain that comes first, as Apple's git has it, then no longer answers
// with the login of an earlier push.
func TestPushAfterTheLoginOfTheLastOneExpired(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	keychain := filepath.Join(dir, "keychain")
	helper := filepath.Join(dir, "osxkeychain")
	global := filepath.Join(dir, "global")
	for path, data := range map[string]string{
		// It answers with what it stored, whether it expired or not.
		helper:   "#!/bin/sh\ncase $1 in\nget) cat " + keychain + " 2>/dev/null ;;\nstore) grep -E '^(username|password)=' > " + keychain + " ;;\nerase) rm -f " + keychain + " ;;\nesac\nexit 0\n",
		global:   "[credential]\n\thelper = " + helper + "\n",
		keychain: "username=user\npassword=flynn_pat_1\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{
		"HOME": dir, "XDG_CONFIG_HOME": dir, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": global,
		"GIT_TERMINAL_PROMPT": "0", "GIT_SSL_NO_VERIFY": "1", "FLYNNRC": filepath.Join(dir, "flynnrc"), "FLYNN_TEST_GIT_HELPER": "1",
	} {
		t.Setenv(k, v)
	}

	var valid atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pw, _ := r.BasicAuth(); pw != valid.Load() {
			w.Header().Set("WWW-Authenticate", "Basic")
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		args := []string{"receive-pack", "--stateless-rpc", filepath.Join(dir, "app.git")}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
			fmt.Fprint(w, "001f# service=git-receive-pack\n0000")
			args = append(args, "--http-backend-info-refs")
		} else {
			w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		}
		cmd := exec.Command("git", args...)
		cmd.Stdin, cmd.Stdout = r.Body, w
		if err := cmd.Run(); err != nil {
			t.Errorf("git receive-pack: %v", err)
		}
	}))
	defer srv.Close()

	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", args...).CombinedOutput()
		return string(out), err
	}
	// Apple's git has the real keychain in a file that GIT_CONFIG_SYSTEM does not replace.
	if out, err := git("config", "--get-all", "credential.helper"); err != nil || out != helper+"\n" {
		t.Fatalf("git would ask a helper of this machine: %q %v", out, err)
	}
	for _, args := range [][]string{
		{"init", "-q", "--bare", "app.git"},
		{"init", "-q", "src"},
		{"-C", "src", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "one"},
		{"config", "--global", "credential." + srv.URL + ".helper", os.Args[0] + " git-credentials"}, // what the older CLI wrote
	} {
		if out, err := git(args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// The login of every push is another one; the keychain has the one of push 1.
	push := func(n int) (string, error) {
		login := fmt.Sprintf("flynn_pat_%d", n)
		valid.Store(login)
		conf := &cfg.Config{Clusters: []*cfg.Cluster{{Name: "test", GitURL: srv.URL, Key: login}}}
		if err := conf.SaveTo(os.Getenv("FLYNNRC")); err != nil {
			t.Fatal(err)
		}
		return git("-C", "src", "push", srv.URL+"/app.git", fmt.Sprintf("HEAD:refs/heads/b%d", n))
	}
	if out, err := push(2); err == nil || !strings.Contains(out, "Authentication failed") {
		t.Fatalf("the keychain of this test does not answer first: %v\n%s", err, out)
	}
	for n := 3; n < 6; n++ {
		if out, err := push(n); err != nil {
			t.Fatalf("push %d: %v\n%s", n, err, out)
		}
	}
	if b, err := os.ReadFile(keychain); err == nil {
		t.Fatalf("the keychain was given a login: %s", b)
	}
}
