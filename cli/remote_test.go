package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	cfg "github.com/randy-girard/flynn/cli/config"
	ct "github.com/randy-girard/flynn/controller/types"
)

func TestGitPreviewURLAndAppFromGitURL(t *testing.T) {
	conf := &cfg.Cluster{GitURL: "https://git.example.com"}
	if got := gitPreviewURL(conf, "shop"); got != "https://git.example.com/_preview/shop.git" {
		t.Fatalf("preview url %q", got)
	}
	prev := config
	config = &cfg.Config{Clusters: []*cfg.Cluster{conf}}
	t.Cleanup(func() { config = prev })

	if app := appFromGitURL("https://git.example.com/_preview/shop.git"); app != nil {
		t.Fatalf("preview remote must not resolve as an app: %+v", app)
	}
	if app := appFromGitURL("https://git.example.com/myapp.git"); app == nil || app.Name != "myapp" {
		t.Fatalf("app remote %+v", app)
	}
}

func TestPreviewRemoteURL(t *testing.T) {
	conf := &cfg.Cluster{GitURL: "https://git.example.com"}
	app := &ct.App{Name: "myapp", Meta: map[string]string{
		appMetaPipeline:      "shop",
		appMetaPreviewRemote: "true",
	}}
	got, err := previewRemoteURL(conf, app)
	if err != nil || got != "https://git.example.com/_preview/shop.git" {
		t.Fatalf("got %q %v", got, err)
	}

	app.Meta[appMetaPreviewRemote] = "false"
	if _, err := previewRemoteURL(conf, app); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("disabled: %v", err)
	}

	delete(app.Meta, appMetaPipeline)
	if _, err := previewRemoteURL(conf, app); err == nil || !strings.Contains(err.Error(), "not in a pipeline") {
		t.Fatalf("no pipeline: %v", err)
	}
}

// The first push to a new app must not use the login that the keychain keeps
// (NEW-86).
func TestSetGitRemoteRepairsTheGitConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "global"))
	git := func(args ...string) string {
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	const key = "credential.https://git.example.com.helper"
	git("init", "-q")
	git("config", "--global", key, "/opt/flynn git-credentials")
	for _, app := range []string{"one", "two"} {
		setGitRemote(&cfg.Cluster{GitURL: "https://git.example.com"}, "flynn", "https://git.example.com/"+app+".git")
		if got := git("remote", "get-url", "flynn"); got != "https://git.example.com/"+app+".git\n" {
			t.Fatalf("remote %q", got)
		}
	}
	// git forgets what is before the empty one.
	if got := git("config", "--global", "--get-all", key); got != "/opt/flynn git-credentials\n\n/opt/flynn git-credentials\n" {
		t.Fatalf("helpers %q", got)
	}
}
