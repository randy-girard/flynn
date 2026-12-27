package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/pkg/plugin"
)

var errCLITestsNoCluster = errors.New("cli tests do not use a live cluster")

func TestMain(m *testing.M) {
	if os.Getenv("FLYNN_TEST_GIT_HELPER") != "" { // git runs this binary as "flynn git-credentials <operation>"
		if err := runGitCredentials(&docopt.Args{String: map[string]string{"<operation>": os.Args[2]}}); err != nil {
			panic(err)
		}
		return
	}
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
// temp directory. Every GIT_* variable is dropped (GIT_DIR and GIT_CONFIG
// name a repository or a config file outright, as git does for a hook), the
// user and system git config are not read, no app, remote or cluster comes
// from the environment, and the CLI config is an empty file, not ~/.flynnrc.
func isolateFromCheckoutGit() {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	for _, kv := range os.Environ() {
		name := strings.SplitN(kv, "=", 2)[0]
		if strings.HasPrefix(name, "GIT_") || name == "FLYNN_APP" || name == "FLYNN_REMOTE" || name == "FLYNN_CLUSTER" {
			os.Unsetenv(name)
		}
	}
	os.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(wd))
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1") // Apple's git has one more file, with the user's keychain
	// flagCluster took FLYNN_CLUSTER when the package was initialised
	flagCluster = ""
	rc, err := os.MkdirTemp("", "flynn-cli-test-rc-")
	if err != nil {
		panic(err)
	}
	os.Setenv("FLYNNRC", filepath.Join(rc, "flynnrc"))
}

// The tests must not see the checkout's repository, its remotes, or an app,
// remote, cluster or git config chosen by the environment. The hostile
// values are set here and the isolation is applied again, so the test does
// not depend on where or how the suite is run.
func TestCLITestsDoNotUseTheCheckoutGitRepository(t *testing.T) {
	// what the suite itself runs with
	if out, err := exec.Command("git", "rev-parse", "--git-dir").CombinedOutput(); err == nil {
		t.Fatalf("the tests run inside a git repository (%s)", strings.TrimSpace(string(out)))
	}
	if rc := os.Getenv("FLYNNRC"); rc == "" || !strings.Contains(rc, "flynn-cli-test-rc-") {
		t.Fatalf("FLYNNRC=%q: the tests would read the developer's ~/.flynnrc", rc)
	}

	// a repository with a flynn remote, reached every way git offers
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "flynn", "https://git.example.com/core-a.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %s", args, err, out)
		}
	}
	cfgFile := filepath.Join(repo, ".git", "config")
	saved := map[string]string{}
	for _, kv := range os.Environ() {
		p := strings.SplitN(kv, "=", 2)
		saved[p[0]] = p[1]
	}
	oldCluster := flagCluster
	defer func() {
		os.Clearenv()
		for k, v := range saved {
			os.Setenv(k, v)
		}
		flagCluster = oldCluster
	}()
	hostile := map[string]string{
		"GIT_DIR":            filepath.Join(repo, ".git"),
		"GIT_CONFIG":         cfgFile,
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "remote.flynn.url",
		"GIT_CONFIG_VALUE_0": "https://git.example.com/core-a.git",
		"GIT_CONFIG_GLOBAL":  cfgFile,
		"FLYNN_APP":          "core-a",
		"FLYNN_REMOTE":       "flynn",
		"FLYNN_CLUSTER":      "prod",
		"FLYNNRC":            filepath.Join(repo, "flynnrc"),
	}
	for k, v := range hostile {
		os.Setenv(k, v)
	}
	flagCluster = "prod"
	if out, _ := exec.Command("git", "config", "remote.flynn.url").Output(); len(out) == 0 {
		t.Fatal("the hostile environment does not show a flynn remote: the test proves nothing")
	}

	isolateFromCheckoutGit()

	if out, err := exec.Command("git", "rev-parse", "--git-dir").CombinedOutput(); err == nil {
		t.Fatalf("a repository is found (%s)", strings.TrimSpace(string(out)))
	}
	for _, key := range []string{"remote.flynn.url", "flynn.remote"} {
		if out, _ := exec.Command("git", "config", key).Output(); len(out) != 0 {
			t.Fatalf("git config %s = %s", key, out)
		}
	}
	for _, k := range []string{"FLYNN_APP", "FLYNN_REMOTE", "FLYNN_CLUSTER", "GIT_DIR", "GIT_CONFIG", "GIT_CONFIG_COUNT"} {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("%s=%q reaches the tests", k, v)
		}
	}
	if flagCluster != "" {
		t.Fatalf("flagCluster = %q", flagCluster)
	}
	if rc := os.Getenv("FLYNNRC"); rc == hostile["FLYNNRC"] || rc == "" {
		t.Fatalf("FLYNNRC=%q", rc)
	}

	// the ceiling: a package directory inside a repository does not see it
	pkg := filepath.Join(repo, "cli")
	if err := os.Mkdir(pkg, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "remote")
	cmd.Dir = pkg
	cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+repo)
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("git remote inside a repository behind the ceiling answered %q", out)
	}
	// a test that needs a repository still gets one in a temp directory
	if out, err := exec.Command("git", "-C", repo, "remote").Output(); err != nil || strings.TrimSpace(string(out)) != "flynn" {
		t.Fatalf("a temp repository is not usable: %q %v", out, err)
	}
}
