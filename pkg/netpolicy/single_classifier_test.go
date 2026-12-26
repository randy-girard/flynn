package netpolicy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// trustCopyAllowed lists comparisons the guard would flag that are not a
// trust decision. Key: path relative to the repo root.
var trustCopyAllowed = map[string]string{
	"cli/limit.go":                   "flynn limit accepts the slugbuilder process name; no trust involved",
	"host/types/lifecycle.go":        "builderProcess picks the stop/restart policy of build jobs; no trust involved",
	"controller/types/types.go":      "IsBuilderProcessType names reserved process types for the controller API",
	"host/cli/run.go":                "flynn-host run marks its own job unless --meta says otherwise",
	"host/cli/collect-debug-info.go": "collects the logs of system jobs first; no trust involved",
}

// trustFuncNames are local classifier names that must not come back.
var trustFuncNames = map[string]bool{
	"issystemjob": true, "isbuildjob": true, "isbuilderjob": true, "istrustedjob": true,
	"hosttrusted": true, "ishosttrusted": true, "classifyjob": true, "isimagebuilder": true,
	"isimagebuilderjob": true, "istenantbuildjob": true,
}

var trustKeys = map[string]bool{"flynn-controller.type": true, "flynn-controller.app_name": true}

// hostTrustCopies parses every non-test, non-vendor Go file under root
// (except pkg/netpolicy) and reports each place that decides host trust on
// its own: a function named like a classifier, a read of the system-app
// marker, a comparison of a job's Partition with "system", a
// comparison with the app name "builder", or a comparison or switch of a
// job type or app name with slugbuilder/dockerbuilder. The marker on an app
// becomes the partition of its jobs, so only ct.SystemAppMeta may read it.
func hostTrustCopies(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			switch info.Name() {
			case "vendor", ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			if rel == "pkg/netpolicy" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil // not ours to judge (build-tagged fragments etc.)
		}
		report := func(n ast.Node, what string) {
			if _, ok := trustCopyAllowed[rel]; ok {
				return
			}
			found = append(found, rel+":"+strconv.Itoa(fset.Position(n.Pos()).Line)+": "+what)
		}
		written := map[ast.Expr]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if trustFuncNames[strings.ToLower(n.Name.Name)] {
					report(n, "local classifier "+n.Name.Name)
				}
			case *ast.AssignStmt:
				// A write is no decision.
				for _, e := range n.Lhs {
					written[e] = true
				}
			case *ast.IndexExpr:
				if what := systemAppMarker(n); what != "" && !written[n] && rel != "controller/types/types.go" {
					report(n, what+" read")
				}
			case *ast.BinaryExpr:
				if n.Op != token.EQL && n.Op != token.NEQ {
					return true
				}
				for _, pair := range [][2]ast.Expr{{n.X, n.Y}, {n.Y, n.X}} {
					lit, ok := stringLit(pair[0])
					if !ok {
						continue
					}
					other := pair[1]
					switch lit {
					case "system":
						if sel, ok := other.(*ast.SelectorExpr); ok && sel.Sel.Name == "Partition" {
							report(n, `Partition compared with "system"`)
						}
					case "builder":
						report(n, `comparison with the app name "builder"`)
					case "slugbuilder", "dockerbuilder":
						if key, ok := metadataKey(other); ok && trustKeys[key] {
							report(n, "job type compared with "+lit)
						} else if _, ok := other.(*ast.Ident); ok {
							report(n, "process type compared with "+lit)
						}
					}
				}
			case *ast.SwitchStmt:
				key, ok := metadataKey(n.Tag)
				if !ok || !trustKeys[key] {
					return true
				}
				for _, s := range n.Body.List {
					for _, e := range s.(*ast.CaseClause).List {
						if lit, ok := stringLit(e); ok && (lit == "slugbuilder" || lit == "dockerbuilder" || lit == "builder") {
							report(e, "switch on "+key+" with case "+lit)
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(found)
	return found
}

func stringLit(e ast.Expr) (string, bool) {
	b, ok := e.(*ast.BasicLit)
	if !ok || b.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(b.Value)
	return s, err == nil
}

// metadataKey matches x.Metadata["key"] (a host job's metadata) and
// x.Metadata[host.MetaControllerAppName].
func metadataKey(e ast.Expr) (string, bool) {
	idx, ok := e.(*ast.IndexExpr)
	if !ok {
		return "", false
	}
	sel, ok := idx.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Metadata" {
		return "", false
	}
	if lit, ok := stringLit(idx.Index); ok {
		return lit, true
	}
	if s, ok := idx.Index.(*ast.SelectorExpr); ok && s.Sel.Name == "MetaControllerAppName" {
		return "flynn-controller.app_name", true
	}
	return "", false
}

// systemAppMarker names the map of m["flynn-system-app"], also with a constant
// for the key. It is "" for any other index.
func systemAppMarker(idx *ast.IndexExpr) string {
	name := func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.SelectorExpr:
			return e.Sel.Name
		case *ast.Ident:
			return e.Name
		}
		return "map"
	}
	if key, _ := stringLit(idx.Index); key != "flynn-system-app" && !strings.EqualFold(name(idx.Index), "metaSystemApp") {
		return ""
	}
	return name(idx.X) + `["flynn-system-app"]`
}

// TestNoHostTrustCopiesOutsideNetpolicy fails when a host-trust decision is
// made anywhere but netpolicy.Classify (CORE-13). Call netpolicy.Classify,
// HostTrusted, IsBuildJob, IsSystemJob or DatastoreAppJob instead; if a
// caller needs more context, add it to Classify.
func TestNoHostTrustCopiesOutsideNetpolicy(t *testing.T) {
	root := os.Getenv("FLYNN_TRUST_GUARD_ROOT")
	if root == "" {
		root = filepath.Join("..", "..")
	}
	if got := hostTrustCopies(t, root); len(got) > 0 {
		t.Errorf("host-trust decisions outside pkg/netpolicy (use netpolicy.Classify, or ct.SystemAppMeta for an app):\n%s", strings.Join(got, "\n"))
	}
}

// TestHostTrustGuardCatchesTheOldCopies: the guard flags each shape the
// copies removed by CORE-13 had.
func TestHostTrustGuardCatchesTheOldCopies(t *testing.T) {
	dir := t.TempDir()
	src := `package main

func isBuildJob(job *Job) bool { return false }

func gate(job *Job, appName, procType string) bool {
	isSystemJob := job.Metadata["flynn-system-app"] == "true" || job.Partition == "system"
	if appName == "builder" || procType == "slugbuilder" {
		return true
	}
	switch job.Metadata["flynn-controller.type"] {
	case "dockerbuilder":
		return true
	}
	return isSystemJob || job.Metadata["flynn-controller.app_name"] == "builder"
}

func partition(app *App, meta map[string]string) bool {
	return app.Meta["flynn-system-app"] == "true" || meta[metaSystemApp] != "true"
}

func other(app *App) bool {
	if v, ok := app.Meta["flynn-system-app"]; ok && v == "true" {
		return true
	}
	m := app.Meta
	m["flynn-system-app"] = "true"
	return m["flynn-system-app"] == "true"
}
`
	if err := os.MkdirAll(filepath.Join(dir, "host"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "host", "copy.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	got := hostTrustCopies(t, dir)
	want := []string{
		"host/copy.go:11: switch on flynn-controller.type with case dockerbuilder",
		"host/copy.go:14: comparison with the app name \"builder\"",
		"host/copy.go:18: Meta[\"flynn-system-app\"] read",
		"host/copy.go:18: meta[\"flynn-system-app\"] read",
		"host/copy.go:22: Meta[\"flynn-system-app\"] read",
		"host/copy.go:27: m[\"flynn-system-app\"] read",
		"host/copy.go:3: local classifier isBuildJob",
		"host/copy.go:6: Metadata[\"flynn-system-app\"] read",
		"host/copy.go:6: Partition compared with \"system\"",
		"host/copy.go:7: comparison with the app name \"builder\"",
		"host/copy.go:7: process type compared with slugbuilder",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("guard found:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
