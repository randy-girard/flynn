package txcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoTxLeaksInRepo walks every non-vendor Go source file in the repository
// and fails when a function opens a transaction with Begin() and can return
// without Commit or Rollback on it (CORE-22, EDGE-19, CORE-22-F1). See the
// package comment for what passes and how to mark a real hand-off.
//
// It also checks what the walk saw, so a wrong root or skip list cannot make
// it pass by reading nothing.
func TestNoTxLeaksInRepo(t *testing.T) {
	problems, begins, err := Check("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("transaction may leak: %s", p)
	}
	// Every Begin in the tree is either followed or reported (see
	// TestCheckerFindsLeaks), so these only prove the walk reached the
	// packages that open transactions.
	for _, path := range []string{
		"controller/data/app.go",
		"controller/data/formation.go",
		"controller/data/volume.go",
		"blobstore/data/file_repo.go",
		"blobstore/migrate.go",
		"appliance/postgresql/process.go",
		"pkg/postgres/migrate.go",
		"pkg/postgres/postgres.go",
		"controller/worker/app_deletion/app_deletion.go",
	} {
		n, ok := begins[path]
		if !ok {
			t.Errorf("%s was not read by the walk", path)
		} else if n < 1 {
			t.Errorf("%s: the checker saw no transaction opened there", path)
		}
	}
	for path := range begins {
		if strings.HasPrefix(path, "vendor/") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testdata/") {
			t.Errorf("the walk read %s", path)
		}
	}
}

// TestCheckWalk runs Check on a small tree: it reports the leak in an
// ordinary file, with a path relative to the root, uses a helper declared in
// another file of the same directory, and does not read vendor, testdata, dot
// directories or test files.
func TestCheckWalk(t *testing.T) {
	root := t.TempDir()
	leaky := `package p
func leak(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	return nil
}
`
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/b/leaky.go", leaky)
	write("a/b/leaky_test.go", leaky)
	write("vendor/x/leaky.go", leaky)
	write("a/vendor/x/leaky.go", leaky)
	write("a/testdata/leaky.go", leaky)
	write("node_modules/x/leaky.go", leaky)
	write(".hidden/leaky.go", leaky)
	write("a/b/_old.go", "not go at all")
	write("a/b/._leaky.go", "\x00\x05\x16\x07")
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "a", "b", "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nobody@host.123", filepath.Join(root, "a", "b", ".#leaky.go")); err != nil {
		t.Fatal(err)
	}
	write("a/clean.go", "package a\nfunc f() {}\n")
	write("h/helper.go", `package h
func openTx(db DB) (*Tx, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return tx, nil
}
`)
	write("h/user.go", `package h
func viaHelper(db DB) error {
	tx, err := openTx(db)
	if err != nil {
		return err
	}
	return nil
}
`)
	// the same call in another directory is not a known helper
	write("other/user.go", `package other
func notAHelper(db DB) error {
	tx, err := openTx(db)
	if err != nil {
		return err
	}
	return nil
}
`)
	problems, begins, err := Check(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a/b/leaky.go:7:2 leak", "h/user.go:7:2 viaHelper"}
	if strings.Join(problems, "|") != strings.Join(want, "|") {
		t.Errorf("problems = %q, want %q", problems, want)
	}
	wantBegins := map[string]int{"a/b/leaky.go": 1, "a/clean.go": 0, "h/helper.go": 1, "h/user.go": 1, "other/user.go": 0}
	if len(begins) != len(wantBegins) {
		t.Errorf("files read = %v, want %v", begins, wantBegins)
	}
	for path, n := range wantBegins {
		if got, ok := begins[path]; !ok || got != n {
			t.Errorf("begins[%s] = %d (read %v), want %d", path, got, ok, n)
		}
	}
	if _, _, err := Check(filepath.Join(root, "missing")); err == nil {
		t.Error("Check on a missing root returned no error")
	}
}

// TestCheckerFindsLeaks makes sure the checker itself flags the shapes it is
// meant to catch and accepts the safe ones.
func TestCheckerFindsLeaks(t *testing.T) {
	src := `package x
func leakEarlyReturn(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func leakSwitchDefault(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	switch k {
	case 1:
		err = use(tx)
	default:
		return errBad
	}
	if err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
func leakFallOff(db DB) {
	tx, _ := db.Begin()
	use(tx)
}
func okDefer(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func okExplicit(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := use(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}
func okHandOff(db DB) (*Tx, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return tx, nil
}
func leakIfInit(db DB) error {
	var tx *Tx
	var err error
	if tx, err = db.Begin(); err != nil {
		return err
	}
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func okIfInit(db DB) error {
	var tx *Tx
	var err error
	if tx, err = db.Begin(); err != nil {
		return err
	}
	if bad() {
		tx.Rollback()
		return errBad
	}
	return tx.Commit()
}
func leakPlainAssign(db DB) error {
	var tx *Tx
	var err error
	tx, err = db.Begin()
	if err != nil {
		return err
	}
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func okMarkedHandOff(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	// txcheck:handoff the stream rolls back when closed
	return s, nil
}
func okMarkedSameLine(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	return s, nil // txcheck:handoff the stream rolls back when closed
}
func leakBareMarker(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	// txcheck:handoff
	return s, nil
}
func leakMarkerTooFar(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	// txcheck:handoff the stream rolls back when closed
	s := open(db)
	return s, nil
}
func leakContinue(db DB) error {
	for _, m := range ms {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if done(m) {
			continue
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
func okContinue(db DB) error {
	for _, m := range ms {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if done(m) {
			tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
func leakBreak(db DB) error {
	for {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if done() {
			break
		}
		tx.Rollback()
	}
	return nil
}
func okBreakInnerSwitch(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	switch k {
	case 1:
		break
	}
	return tx.Commit()
}
func leakNestedFallOff(db DB) error {
	if want() {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		use(tx)
	}
	return nil
}
func leakOuterVarAfterBlock(db DB) error {
	var tx *Tx
	var err error
	if want() {
		if tx, err = db.Begin(); err != nil {
			return err
		}
	}
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func okOuterVarDefer(db DB) error {
	var tx *Tx
	var err error
	if want() {
		if tx, err = db.Begin(); err != nil {
			return err
		}
		defer tx.Rollback()
	}
	if bad() {
		return errBad
	}
	return tx.Commit()
}
func leakElseOfErrCheck(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	} else if bad() {
		return errBad
	}
	return tx.Commit()
}
func leakElseOfIfInit(db DB) error {
	var tx *Tx
	var err error
	if tx, err = db.Begin(); err != nil {
		return err
	} else if bad() {
		return errBad
	}
	return tx.Commit()
}
func okElseOfErrCheck(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	} else {
		defer tx.Rollback()
	}
	return tx.Commit()
}
func leakWideErrCheck(db DB) error {
	tx, err := db.Begin()
	if err != nil || bad() {
		return errBad
	}
	return tx.Commit()
}
func leakWideIfInit(db DB) error {
	var tx *Tx
	var err error
	if tx, err = db.Begin(); err != nil || bad() {
		return errBad
	}
	return tx.Commit()
}
func leakIgnoredBeginErr(db DB) error {
	tx, _ := db.Begin()
	if err := use(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func leakReturnCallOnTx(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	return tx.Exec("DELETE FROM t")
}
func leakReturnCallWithTx(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	return use(tx)
}
func okReturnWrapped(db DB) (*DBTx, error) {
	tx, err := db.Begin()
	return &DBTx{tx, db}, err
}
func leakBlockMarker(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	/* txcheck:handoff */
	return s, nil
}
func leakProseMarker(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	// TODO: is a txcheck:handoff marker right here?
	return s, nil
}
func leakMarkerOnPreviousStatement(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db) // txcheck:handoff this trails another statement
	return s, nil
}
func okTwoLineMarker(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	// txcheck:handoff the stream rolls back when closed, and the reason
	// runs over two lines
	return s, nil
}
func openHelper(db DB) (*Tx, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return tx, nil
}
func leakViaHelper(db DB) error {
	tx, err := openHelper(db)
	if err != nil {
		return err
	}
	return nil
}
func okViaHelper(db DB) error {
	tx, err := openHelper(db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return nil
}
func leakInFuncLit(db DB) {
	run(func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		return nil
	})
}
func okLabelledLoop(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
outer:
	for _, x := range xs {
		if skip(x) {
			continue
		}
		for {
			select {
			case <-c:
				break outer
			}
		}
	}
	return tx.Commit()
}
func leakLabelOutside(db DB) error {
outer:
	for _, x := range xs {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for {
			if done(x) {
				continue outer
			}
			break
		}
		tx.Rollback()
	}
	return nil
}
func leakGoto(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if bad() {
		goto out
	}
	tx.Rollback()
out:
	return nil
}
func leakSelectCase(db DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	select {
	case <-c:
		return errBad
	default:
	}
	return tx.Commit()
}
func leakOtherErrVar(db DB) error {
	tx, e := db.Begin()
	if err != nil {
		return err
	}
	_ = e
	return tx.Commit()
}
func leakReturnTxWithErr(db DB) (*Tx, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	if err := tx.Exec("SET LOCAL x"); err != nil {
		return tx, err
	}
	return tx, nil
}
func leakReturnTxCompared(db DB) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	return tx != nil, nil
}
func leakReturnFieldKey(db DB) (*file, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return &file{tx: nil}, nil
}
func leakReturnTxField(db DB) (*DB, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return tx.db, nil
}
func okReturnFieldValue(db DB) (*file, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return &file{tx: tx}, nil
}
func unseenVarBegin(db DB) error {
	var tx, err = db.Begin()
	if err != nil {
		return err
	}
	return nil
}
func unseenBeginIso(db DB) error {
	tx, err := db.BeginIso("serializable")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return nil
}
func unseenFieldBegin(s *S, db DB) error {
	var err error
	s.tx, err = db.Begin()
	return err
}
func okMarkerSecondLine(db DB) (Stream, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	s := open(db)
	// The stream owns it.
	// txcheck:handoff the stream rolls back when closed
	return s, nil
}
func okMarkerAfterMultiLineReturn(db DB) (*S, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	return &S{
		a: 1,
	}, nil // txcheck:handoff S closes it
}
func okNoTxHere(db DB) error {
	// txcheck:handoff nothing to hand off, so this marker is reported
	return nil
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	// key each report by the top-level function it is in
	enclosing := func(line int) string {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fset.Position(fn.Pos()).Line <= line && line <= fset.Position(fn.End()).Line {
				return fn.Name.Name
			}
		}
		return ""
	}
	got, unrecognised, unusedMarker := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range LeaksInAST(fset, f) {
		parts := strings.SplitN(p, " ", 2)
		line, err := strconv.Atoi(strings.Split(parts[0], ":")[1])
		if err != nil {
			t.Fatalf("report %q: %s", p, err)
		}
		name := enclosing(line)
		switch {
		case strings.HasPrefix(parts[1], "unrecognised-Begin"):
			unrecognised[name] = true
		case strings.HasPrefix(parts[1], "unused-txcheck:handoff-marker"):
			unusedMarker[name] = true
		default:
			got[name] = true
		}
	}
	for _, name := range []string{"unseenVarBegin", "unseenBeginIso", "unseenFieldBegin"} {
		if !unrecognised[name] {
			t.Errorf("a Begin the checker cannot follow in %s was not reported (got %v)", name, unrecognised)
		}
	}
	if len(unrecognised) != 3 {
		t.Errorf("unrecognised Begin reports = %v, want only the three unseen* functions", unrecognised)
	}
	for _, name := range []string{"okNoTxHere", "leakMarkerTooFar", "leakMarkerOnPreviousStatement"} {
		if !unusedMarker[name] {
			t.Errorf("the marker in %s suppresses nothing and was not reported (got %v)", name, unusedMarker)
		}
	}
	if len(unusedMarker) != 3 {
		t.Errorf("unused marker reports = %v, want only okNoTxHere, leakMarkerTooFar, leakMarkerOnPreviousStatement", unusedMarker)
	}
	for _, name := range []string{"leakEarlyReturn", "leakSwitchDefault", "leakFallOff", "leakIfInit", "leakPlainAssign", "leakBareMarker", "leakMarkerTooFar",
		"leakContinue", "leakBreak", "leakNestedFallOff", "leakOuterVarAfterBlock", "leakElseOfErrCheck", "leakElseOfIfInit",
		"leakWideErrCheck", "leakWideIfInit", "leakIgnoredBeginErr", "leakReturnCallOnTx", "leakReturnCallWithTx",
		"leakBlockMarker", "leakProseMarker", "leakMarkerOnPreviousStatement", "leakViaHelper",
		"leakInFuncLit", "leakLabelOutside", "leakGoto", "leakSelectCase", "leakOtherErrVar", "leakReturnTxWithErr",
		"leakReturnTxCompared", "leakReturnFieldKey", "leakReturnTxField",
	} {
		if !got[name] {
			t.Errorf("checker missed leak in %s (got %v)", name, got)
		}
	}
	ok := map[string]bool{}
	for _, name := range []string{"okDefer", "okExplicit", "okHandOff", "okIfInit", "okMarkedHandOff", "okMarkedSameLine",
		"okContinue", "okBreakInnerSwitch", "okOuterVarDefer", "okElseOfErrCheck", "okReturnWrapped", "okTwoLineMarker",
		"openHelper", "okViaHelper",
		"okLabelledLoop", "okReturnFieldValue", "okMarkerSecondLine", "okMarkerAfterMultiLineReturn",
	} {
		ok[name] = true
		if got[name] {
			t.Errorf("checker flagged safe function %s", name)
		}
	}
	// nothing else may be reported as a leak: every flagged function is one
	// of the leak* cases
	for name := range got {
		if !strings.HasPrefix(name, "leak") {
			if !ok[name] {
				t.Errorf("checker flagged %s, which is not a leak case", name)
			}
		}
	}
}
