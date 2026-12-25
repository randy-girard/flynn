package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/plugin"
)

var errCLITestsNoCluster = errors.New("cli tests do not use a live cluster")

func TestMain(m *testing.M) {
	fetchPluginCatalog = func() (*plugin.Catalog, error) {
		return nil, errCLITestsNoCluster
	}
	isolateFromCheckoutGit()
	os.Exit(m.Run())
}

// isolateFromCheckoutGit keeps the tests away from the git repository they
// are run in and from the developer's git and Flynn settings (EDGE-81). A
// command with no -a falls back to the `flynn` git remote of the working
// directory (app()), so a checkout that has such a remote made tests run
// "on" that app, and commands that add or remove remotes would edit the
// developer's checkout. git stops looking for a repository at the package's
// parent, so the package directory is not inside any repository as far as
// the tests can tell; a test that needs a repository makes its own in a
// temp directory.
func isolateFromCheckoutGit() {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	os.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(wd))
	// settings git or the CLI would read from the environment or the
	// developer's own config files
	for _, k := range os.Environ() {
		name := strings.SplitN(k, "=", 2)[0]
		if strings.HasPrefix(name, "GIT_CONFIG_") || name == "GIT_DIR" || name == "GIT_WORK_TREE" || name == "FLYNN_APP" || name == "FLYNN_REMOTE" {
			os.Unsetenv(name)
		}
	}
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
}

// The tests must not see the checkout's repository, its remotes, or an app
// chosen by the environment.
func TestCLITestsDoNotUseTheCheckoutGitRepository(t *testing.T) {
	if out, err := exec.Command("git", "rev-parse", "--git-dir").CombinedOutput(); err == nil {
		t.Fatalf("the tests run inside a git repository (%s)", strings.TrimSpace(string(out)))
	}
	if out, _ := exec.Command("git", "config", "remote.flynn.url").Output(); len(out) != 0 {
		t.Fatalf("the tests see a flynn git remote: %s", out)
	}
	for _, k := range []string{"FLYNN_APP", "FLYNN_REMOTE", "GIT_DIR", "GIT_CONFIG_COUNT"} {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("%s=%q reaches the tests", k, v)
		}
	}
	// a test that needs a repository still gets one in a temp directory
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init in a temp dir: %s %s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--git-dir").CombinedOutput(); err != nil {
		t.Fatalf("a temp repository is not found: %s %s", err, out)
	}
}

func TestCLITestsDoNotLoadALiveCluster(t *testing.T) {
	cat, err := clusterPluginCatalog()
	if cat != nil || !errors.Is(err, errCLITestsNoCluster) {
		t.Fatalf("got catalog=%v err=%v", cat, err)
	}
}
