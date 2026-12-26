// Package plugincheck holds checks that plugin repos run from their own unit
// tests. Plugins pin Flynn in go.mod, so a check here reaches every plugin
// at its next pin bump.
package plugincheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// SharedHelperFiles are file names of helpers that moved into Flynn:
// REF-APPLIANCE (the instance admin key helpers in pkg/appliancehttp and the
// datastore delete guard in pkg/datastoreguard) and REF-PLUGINKIT (the
// attached-env guard and the instance topology log in pkg/pluginkit) and
// REF-BACKUP (the tenant backup core, catalog/blobstore client and schedule
// loop in pkg/tenantbackup), and the add-on actions of the dashboard
// (pkg/pluginkit/dashres) and the caller check of the plugin API
// (pkg/pluginkit/pluginapi, NEW-105).
var SharedHelperFiles = []string{"adminauth.go", "keepdata.go", "envguard.go", "instance_log.go", "backup_client.go", "backup_schedule.go", "dashres.go"}

// SharedHelperFuncs are the top-level function names of those copies.
var SharedHelperFuncs = []string{
	// appliancehttp
	"applianceAuthKey", "applianceRequestKey", "applianceAuthorized",
	"setApplianceAuth", "writeApplianceUnauthorized", "appliancePublicStatus",
	"IsolateInstanceEnv", "InstanceKey",
	// datastoreguard
	"RefuseIfReferenced", "ReferencingApp", "References", "containsHost",
	"isServiceAlias",
	// pluginkit: maintenance targets
	"maintenanceAuto", "parseMaintenanceTargets", "maintenanceSelected",
	"maintenanceMissing",
	// pluginkit: adopt
	"rewriteReleaseIdentity", "originalScale",
	// pluginkit: attached-env guard
	"RejectAttachedURLSet",
	// pluginkit: instance topology log
	"topologyResourceApps", "writeResourceLogDefault", "buildResourceSyslog",
	"sendResourceSyslog", "runningRedisJob", "runningPostgresJob",
	"runningMysqlJob", "runningMongoJob", "runningKafkaJob",
	"runningClickHouseJob", "redisJob", "postgresJob", "mysqlJob",
	// pluginkit/dashres
	"dashCanManage", "dashCanAdmin", "dashAppRef", "dashUnsetAttachment",
	"dashConfirmed", "dashApplyEnv",
	// pluginkit/pluginapi
	"pluginAPIPublic", "peekJSON", "pluginAPIRequest", "pluginAPIRequestWith",
	"pluginAPIDo", "runMaintenanceTask", "runMaintenanceCommand",
	// tenantbackup: core
	"RunBackup", "RunRestore", "BackupMiss", "BackupDue", "BackupDueFor",
	"BackupPhase", "NextBackupSlot", "BackupRetryDelay", "BackupTimestamp",
	"ParseBackupTimestamp", "BackupOwnerSegment", "BackupObjectKey",
	"FilterBackupDatabases", "DumpBackendAllowed", "BackupDestinationFromEnv",
	"TimestampsToDelete", "AdmitBackups", "RunningFresh", "ListedTimestamp",
	"RedactSecret", "putDatabase", "failBackup", "pruneBackups", "beatUntil",
	// tenantbackup: the backup commands
	"backupCall", "backupAPIJSON", "pluginAPIJSON", "rejectBackupFileFlags",
	// tenantbackup: catalog and blobstore client
	"newHTTPStatus", "newHTTPBlobs", "backupHTTPClient", "blobKeyPath",
	// tenantbackup: schedule
	"planBackupPass", "resourceCreated",
}

// SharedHelperTypes are type names of those copies.
var SharedHelperTypes = []string{
	"backupView",
	"applianceAuthTransport", "ReleaseSource", "nameAdopter", "resourceLogTarget",
	"releaseOnce", "instanceReleases", "dashResourceClient",
	// tenantbackup
	"BackupStatus", "BackupDump", "BackupTarget", "BackupInput", "BackupResult",
	"BackupDestination", "BackupCandidate", "BlobStore", "StatusStore", "DumpClient",
	"httpStatus", "httpBlobs", "backupStatusJSON", "backupDumpJSON",
}

// SharedHelperValues are const and var names of those copies.
var SharedHelperValues = []string{
	"ApplianceKeyEnv", "ErrAttachedEnv", "logaggregatorSyslogAddrs", "syslogWrite",
	// tenantbackup
	"ErrBackupBusy", "ErrBackupBackend", "ErrBackupNotListed", "ErrBackupFollower",
	"ErrBackupLock", "BackupInterval", "BackupGrace", "BackupKeep", "BackupHostCap",
	"BackupTick", "BackupRunningStale", "BackupHeartbeatEvery", "BackupRetryMin",
	"BackupRetryMax", "backupTransferTimeout", "errBackupStatusMissing",
}

// SharedHelperImports are imports only the shared helpers need, with the
// helper to use instead: a key compare outside pkg/appliancehttp is a copy
// of Authorized, and syslog framing outside pkg/pluginkit is a copy of
// ResourceLog.
var SharedHelperImports = map[string]string{
	"crypto/subtle": "appliancehttp.Authorized",
	"github.com/randy-girard/flynn/pkg/syslog/rfc6587": "pluginkit.ResourceLog",
}

var skipDirs = map[string]bool{
	".git": true, "vendor": true, "node_modules": true, "dist": true,
	"testdata": true, "coverage": true, ".plugin-build-cache": true,
}

// SharedHelperCopies walks the non-test Go files under root and returns one
// line per local copy of a shared helper (file:line: what). Empty means
// none.
func SharedHelperCopies(root string) ([]string, error) {
	files := set(SharedHelperFiles)
	funcs := set(SharedHelperFuncs)
	types := set(SharedHelperTypes)
	values := set(SharedHelperValues)
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if files[name] {
			found = append(found, fmt.Sprintf("%s: file name of a shared helper copy", rel))
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		at := func(p token.Pos) string {
			return fmt.Sprintf("%s:%d", rel, fset.Position(p).Line)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if use, ok := SharedHelperImports[p]; ok {
				found = append(found, fmt.Sprintf("%s: imports %s (use %s)", at(imp.Pos()), p, use))
			}
		}
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Recv == nil && funcs[decl.Name.Name] {
					found = append(found, fmt.Sprintf("%s: func %s", at(decl.Pos()), decl.Name.Name))
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						if types[spec.Name.Name] {
							found = append(found, fmt.Sprintf("%s: type %s", at(spec.Pos()), spec.Name.Name))
						}
					case *ast.ValueSpec:
						for _, n := range spec.Names {
							if values[n.Name] {
								found = append(found, fmt.Sprintf("%s: %s %s", at(n.Pos()), decl.Tok, n.Name))
							}
						}
					}
				}
			}
		}
		return nil
	})
	sort.Strings(found)
	return found, err
}

func set(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
