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

// SharedHelperFiles are file names of helpers that moved into Flynn
// (REF-APPLIANCE): the instance admin key helpers (pkg/appliancehttp) and
// the datastore delete guard (pkg/datastoreguard).
var SharedHelperFiles = []string{"adminauth.go", "keepdata.go"}

// SharedHelperFuncs are the top-level function names of those copies.
var SharedHelperFuncs = []string{
	// appliancehttp
	"applianceAuthKey", "applianceRequestKey", "applianceAuthorized",
	"setApplianceAuth", "writeApplianceUnauthorized", "appliancePublicStatus",
	"IsolateInstanceEnv", "InstanceKey",
	// datastoreguard
	"RefuseIfReferenced", "ReferencingApp", "References", "containsHost",
	"isServiceAlias",
}

// SharedHelperTypes are type names of those copies.
var SharedHelperTypes = []string{"applianceAuthTransport", "ReleaseSource"}

// SharedHelperValues are const and var names of those copies.
var SharedHelperValues = []string{"ApplianceKeyEnv"}

// SharedHelperImports are imports only the shared helpers need: a key
// compare outside pkg/appliancehttp is a copy of Authorized.
var SharedHelperImports = []string{"crypto/subtle"}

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
	imports := set(SharedHelperImports)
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
			if p, _ := strconv.Unquote(imp.Path.Value); imports[p] {
				found = append(found, fmt.Sprintf("%s: imports %s (use appliancehttp.Authorized)", at(imp.Pos()), p))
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
