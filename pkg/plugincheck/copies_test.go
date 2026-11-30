package plugincheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The layout of a datastore plugin before REF-APPLIANCE: every copy is found.
func TestSharedHelperCopiesFindsEveryCopy(t *testing.T) {
	root := t.TempDir()
	write(t, root, "adminauth.go", `package redis
import "crypto/subtle"
const ApplianceKeyEnv = "APPLIANCE_KEY"
func applianceAuthKey() string { return "" }
func applianceAuthorized(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func IsolateInstanceEnv(env map[string]string, peer string) {}
type applianceAuthTransport struct{}
`)
	write(t, root, "cmd/flynn-redis-api/keepdata.go", `package main
type ReleaseSource interface{}
func RefuseIfReferenced(src ReleaseSource, app string) error { return nil }
func References(env map[string]string, app string) bool { return false }
`)
	// A helper renamed into another file is still a copy.
	write(t, root, "cmd/flynn-redis-api/guard.go", `package main
func ReferencingApp() {}
`)
	got, err := SharedHelperCopies(root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"adminauth.go: file name",
		"adminauth.go:2: imports crypto/subtle",
		"adminauth.go:3: const ApplianceKeyEnv",
		"adminauth.go:4: func applianceAuthKey",
		"adminauth.go:5: func applianceAuthorized",
		"adminauth.go:6: func IsolateInstanceEnv",
		"adminauth.go:7: type applianceAuthTransport",
		filepath.Join("cmd", "flynn-redis-api", "keepdata.go") + ": file name",
		filepath.Join("cmd", "flynn-redis-api", "keepdata.go") + ":2: type ReleaseSource",
		filepath.Join("cmd", "flynn-redis-api", "keepdata.go") + ":3: func RefuseIfReferenced",
		filepath.Join("cmd", "flynn-redis-api", "keepdata.go") + ":4: func References",
		filepath.Join("cmd", "flynn-redis-api", "guard.go") + ":2: func ReferencingApp",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

// Code that uses the shared packages, methods that share a name, tests,
// vendor and hidden directories are not copies.
func TestSharedHelperCopiesIgnoresUsesAndTests(t *testing.T) {
	root := t.TempDir()
	write(t, root, "handler.go", `package redis
import "github.com/randy-girard/flynn/pkg/appliancehttp"
var key = appliancehttp.InstanceKey()
type x struct{}
func (x) References() bool { return appliancehttp.Authorized(nil, key) }
`)
	write(t, root, "adminauth_test.go", `package redis
import "crypto/subtle"
func applianceAuthKey() string { _ = subtle.ConstantTimeCompare; return "" }
`)
	write(t, root, "vendor/x/keepdata.go", "package x\nfunc References() {}\n")
	write(t, root, ".worktree/keepdata.go", "package x\nfunc References() {}\n")
	got, err := SharedHelperCopies(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("false positives: %v", got)
	}
}

func TestSharedHelperCopiesReportsParseErrors(t *testing.T) {
	root := t.TempDir()
	write(t, root, "broken.go", "package x\nfunc (\n")
	if _, err := SharedHelperCopies(root); err == nil {
		t.Fatal("a file that does not parse must fail the check, not hide a copy")
	}
}

// Flynn itself defines the helpers only in their packages. Flynn's other
// key checks (controller, discoverd, host) use crypto/subtle on purpose, so
// only the names are checked here.
func TestFlynnHasNoOtherCopies(t *testing.T) {
	got, err := SharedHelperCopies("../..")
	if err != nil {
		t.Fatal(err)
	}
	var stray []string
	for _, f := range got {
		if strings.Contains(f, ": imports ") {
			continue
		}
		if strings.HasPrefix(f, filepath.Join("pkg", "appliancehttp")+string(filepath.Separator)) ||
			strings.HasPrefix(f, filepath.Join("pkg", "datastoreguard")+string(filepath.Separator)) {
			continue
		}
		stray = append(stray, f)
	}
	if len(stray) != 0 {
		t.Fatalf("copies of the shared datastore helpers outside their packages:\n%s", strings.Join(stray, "\n"))
	}
}
