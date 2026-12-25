package main

import (
	"os"
	"strings"
	"testing"
)

// dropInheritedGitEnv drops every GIT_* variable the test run was started
// with (EDGE-81). The tests run git in temp repositories they name by
// directory; a GIT_DIR from the environment, as git sets for a hook, would
// point those commands at the repository the tests are run from, and they
// write config there. TestMain calls it for the test run only: when this
// binary runs as a hook, git's own GIT_DIR is the one to use.
func dropInheritedGitEnv() {
	for _, kv := range os.Environ() {
		if name := strings.SplitN(kv, "=", 2)[0]; strings.HasPrefix(name, "GIT_") {
			os.Unsetenv(name)
		}
	}
}

func TestGitEnvironmentIsNotInherited(t *testing.T) {
	t.Setenv("GIT_DIR", "/nonexistent/repo/.git")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/repo")
	dropInheritedGitEnv()
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			t.Fatalf("%s reaches the tests", kv)
		}
	}
}
