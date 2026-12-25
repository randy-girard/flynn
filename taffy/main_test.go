package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
