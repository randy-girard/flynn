package main

import (
	"os"
	"strings"
	"testing"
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

// GitHub deploys pass the token as git configuration in the environment. The
// receiver and the build do not need it.
func TestDropGitAuthEnv(t *testing.T) {
	for _, k := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		t.Setenv(k, "x")
	}
	t.Setenv("CONTROLLER_KEY", "k")
	dropGitAuthEnv()
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_CONFIG_") {
			t.Errorf("left %s", kv)
		}
	}
	if os.Getenv("CONTROLLER_KEY") != "k" {
		t.Error("dropped CONTROLLER_KEY")
	}
}
