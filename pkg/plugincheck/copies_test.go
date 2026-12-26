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

// REF-PLUGINKIT: the maintenance, adopt, attached-env guard and instance
// log copies that moved into pkg/pluginkit.
func TestSharedHelperCopiesFindsPluginKitCopies(t *testing.T) {
	root := t.TempDir()
	write(t, root, "envguard.go", `package kafka
import "errors"
var ErrAttachedEnv = errors.New("x")
func RejectAttachedURLSet(a map[string]string, u map[string]*string) error { return nil }
`)
	write(t, root, "cmd/flynn-kafka-api/instance_log.go", `package main
import "github.com/randy-girard/flynn/pkg/syslog/rfc6587"
type resourceLogTarget struct{}
var syslogWrite = func(string, []byte) error { return nil }
var logaggregatorSyslogAddrs = func() []string { return nil }
func buildResourceSyslog() {}
func sendResourceSyslog() { _ = rfc6587.Bytes }
func runningKafkaJob() {}
`)
	write(t, root, "cmd/flynn-kafka-api/maintenance.go", `package main
type nameAdopter interface{}
func maintenanceAuto() bool { return false }
func parseMaintenanceTargets() {}
func maintenanceSelected() {}
func maintenanceMissing() {}
func rewriteReleaseIdentity() {}
func originalScale() {}
func topologyResourceApps() {}
`)
	write(t, root, "cmd/flynn-kafka-api/fresh.go", `package main
type instanceReleases struct{}
type releaseOnce struct{}
`)
	got, err := SharedHelperCopies(root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, "\n")
	api := filepath.Join("cmd", "flynn-kafka-api")
	for _, want := range []string{
		"envguard.go: file name",
		"envguard.go:3: var ErrAttachedEnv",
		"envguard.go:4: func RejectAttachedURLSet",
		filepath.Join(api, "instance_log.go") + ": file name",
		filepath.Join(api, "instance_log.go") + ":2: imports github.com/randy-girard/flynn/pkg/syslog/rfc6587 (use pluginkit.ResourceLog)",
		filepath.Join(api, "instance_log.go") + ":3: type resourceLogTarget",
		filepath.Join(api, "instance_log.go") + ":4: var syslogWrite",
		filepath.Join(api, "instance_log.go") + ":5: var logaggregatorSyslogAddrs",
		filepath.Join(api, "instance_log.go") + ":6: func buildResourceSyslog",
		filepath.Join(api, "instance_log.go") + ":7: func sendResourceSyslog",
		filepath.Join(api, "instance_log.go") + ":8: func runningKafkaJob",
		filepath.Join(api, "maintenance.go") + ":2: type nameAdopter",
		filepath.Join(api, "maintenance.go") + ":3: func maintenanceAuto",
		filepath.Join(api, "maintenance.go") + ":4: func parseMaintenanceTargets",
		filepath.Join(api, "maintenance.go") + ":5: func maintenanceSelected",
		filepath.Join(api, "maintenance.go") + ":6: func maintenanceMissing",
		filepath.Join(api, "maintenance.go") + ":7: func rewriteReleaseIdentity",
		filepath.Join(api, "maintenance.go") + ":8: func originalScale",
		filepath.Join(api, "maintenance.go") + ":9: func topologyResourceApps",
		filepath.Join(api, "fresh.go") + ":2: type instanceReleases",
		filepath.Join(api, "fresh.go") + ":3: type releaseOnce",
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
			strings.HasPrefix(f, filepath.Join("pkg", "datastoreguard")+string(filepath.Separator)) ||
			strings.HasPrefix(f, filepath.Join("pkg", "pluginkit")+string(filepath.Separator)) ||
			strings.HasPrefix(f, filepath.Join("pkg", "tenantbackup")+string(filepath.Separator)) {
			continue
		}
		stray = append(stray, f)
	}
	if len(stray) != 0 {
		t.Fatalf("copies of the shared datastore helpers outside their packages:\n%s", strings.Join(stray, "\n"))
	}
}

// REF-BACKUP: the tenant backup core, its controller/blobstore client and
// the schedule loop that moved into pkg/tenantbackup.
func TestSharedHelperCopiesFindsTenantBackupCopies(t *testing.T) {
	root := t.TempDir()
	write(t, root, "backup.go", `package mongodb
var ErrBackupLock = 1
const BackupKeep = 7
type BackupStatus struct{}
type StatusStore interface{}
func RunBackup() {}
func BackupDueFor() {}
func pruneBackups() {}
`)
	write(t, root, "cmd/flynn-mongodb-api/backup_client.go", `package main
type httpStatus struct{}
func newHTTPBlobs() {}
`)
	write(t, root, "cmd/flynn-mongodb-api/backup_schedule.go", `package main
func planBackupPass() {}
`)
	got, err := SharedHelperCopies(root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, "\n")
	api := filepath.Join("cmd", "flynn-mongodb-api")
	for _, want := range []string{
		"backup.go:2: var ErrBackupLock",
		"backup.go:3: const BackupKeep",
		"backup.go:4: type BackupStatus",
		"backup.go:5: type StatusStore",
		"backup.go:6: func RunBackup",
		"backup.go:7: func BackupDueFor",
		"backup.go:8: func pruneBackups",
		filepath.Join(api, "backup_client.go") + ": file name",
		filepath.Join(api, "backup_client.go") + ":2: type httpStatus",
		filepath.Join(api, "backup_client.go") + ":3: func newHTTPBlobs",
		filepath.Join(api, "backup_schedule.go") + ": file name",
		filepath.Join(api, "backup_schedule.go") + ":2: func planBackupPass",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}
