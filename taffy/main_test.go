package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/githubapp"
)

// The meta goes into the release, which every reader of the app can see.
func TestMetaCloneURLHasNoCredentials(t *testing.T) {
	const clean = "https://github.com/acme/app.git"
	const secret = "https://x-access-token:ghs_secret@github.com/acme/app.git"
	for name, extra := range map[string]map[string]string{
		"from the repo argument": nil,
		"from --meta":            {"clone_url": secret, "github": "true"},
	} {
		meta := releaseMeta(secret, "main", "abc", "job-1", extra)
		if meta["clone_url"] != clean {
			t.Errorf("%s: clone_url %q", name, meta["clone_url"])
		}
		for k, v := range meta {
			if strings.Contains(v, "ghs_secret") {
				t.Errorf("%s: %s=%s", name, k, v)
			}
		}
		if meta["git"] != "true" || meta["branch"] != "main" || meta["rev"] != "abc" || meta["taffy_job"] != "job-1" {
			t.Errorf("%s: meta %v", name, meta)
		}
	}
	if got := releaseMeta("git@github.com:acme/app.git", "main", "abc", "", nil)["clone_url"]; got != "git@github.com:acme/app.git" {
		t.Errorf("ssh clone_url %q", got)
	}
}

// A receiver that refuses the build ends without reading the commit. The job of
// a large repository then never ended.
func TestReceiverThatDoesNotReadTheCommit(t *testing.T) {
	defer func(p string, d time.Duration) { receiverPath, receiverStop = p, d }(receiverPath, receiverStop)
	receiverStop = time.Second
	bin := t.TempDir()
	script := func(name, body string) string {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	got := filepath.Join(bin, "got")
	const large = "head -c 5000000 /dev/zero"
	for name, tc := range map[string]struct {
		git, receiver string
		fails         bool
		size          int64
	}{
		"refused":         {large, "exit 1", true, -1},
		"nothing to do":   {large, "exit 0", false, -1},
		"deployed":        {large, "cat >" + got, false, 5000000},
		"build failed":    {large, "cat >" + got + "; exit 1", true, 5000000},
		"unknown commit":  {"exit 128", "cat >" + got + "; echo deployed >>" + got, true, 0},
		"does not stop":   {"exit 128", "trap '' TERM; cat >" + got + "; echo deployed >>" + got, true, 0},
		"half the commit": {large + "; exit 128", "cat >" + got + "; echo deployed >>" + got, true, 5000000},
	} {
		os.Remove(got)
		script("git", tc.git)
		receiverPath = script("receiver", tc.receiver)
		done := make(chan error, 1)
		go func() { done <- runReceiver("app-1", "abc", nil, nil) }()
		select {
		case err := <-done:
			if (err != nil) != tc.fails {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: does not end", name)
		}
		if st, err := os.Stat(got); tc.size > 0 && !tc.fails && (err != nil || st.Size() != tc.size) {
			t.Errorf("%s: the receiver got %v %v", name, st, err)
		}
		if name == "does not stop" {
			time.Sleep(200 * time.Millisecond) // it had the end of its input just now
		}
		if raw, _ := os.ReadFile(got); strings.HasSuffix(string(raw), "deployed\n") {
			t.Errorf("%s: deployed", name)
		}
	}
}

// The receiver drops the build lease of the app when it is told to stop.
func TestReceiverIsToldToStop(t *testing.T) {
	defer func(p string) { receiverPath = p }(receiverPath)
	bin := t.TempDir()
	for name, body := range map[string]string{
		"git":      "exit 128",
		"receiver": "trap 'echo x >" + bin + "/clean; exit 1' TERM; while :; do sleep 0.1; done",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	receiverPath = filepath.Join(bin, "receiver")
	if err := runReceiver("app-1", "abc", nil, nil); err == nil {
		t.Error("git failed")
	}
	if _, err := os.Stat(bin + "/clean"); err != nil {
		t.Error(err)
	}
}

// GitHub deploys pass the token as git configuration in the environment. git
// needs it for the clone; flynn-receiver and the build, which inherit the
// environment, do not.
func TestCloneDropsGitAuthEnv(t *testing.T) {
	bin := t.TempDir()
	seen := filepath.Join(bin, "seen")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nenv >"+seen+"\nexit $GIT_EXIT\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CONTROLLER_KEY", "k")
	for _, exit := range []string{"0", "1"} {
		t.Setenv("GIT_EXIT", exit)
		auth := githubapp.GitAuthEnv("https://github.com/acme/app.git", "ghs_secret")
		for k, v := range auth {
			t.Setenv(k, v)
		}
		if err := cloneRepo("https://github.com/acme/app.git", "main"); (err != nil) != (exit == "1") {
			t.Fatalf("exit %s: %v", exit, err)
		}
		raw, err := os.ReadFile(seen)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range auth {
			if !strings.Contains(string(raw), k+"="+v+"\n") {
				t.Errorf("exit %s: git did not get %s", exit, k)
			}
			if _, ok := os.LookupEnv(k); ok {
				t.Errorf("exit %s: the receiver would get %s", exit, k)
			}
		}
		if os.Getenv("CONTROLLER_KEY") != "k" {
			t.Error("dropped CONTROLLER_KEY")
		}
	}
	// Git configuration that an operator gave taffy is not ours.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	if err := cloneRepo("https://github.com/acme/app.git", "main"); err == nil {
		t.Fatal("git exits 1")
	}
	if os.Getenv("GIT_CONFIG_COUNT") != "1" {
		t.Error("dropped the operator's git configuration")
	}
}
