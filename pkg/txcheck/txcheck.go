// Package txcheck finds functions that open a database transaction with
// Begin() and can return without closing it. A leaked transaction keeps its
// pool connection until the process exits, and the pools are small (five
// connections per controller process, CORE-22; the blobstore wedged the same
// way, EDGE-19).
//
// It is a source check used from tests: see TestNoTxLeaksInRepo in this
// package, which walks every non-vendor Go file in the repository.
//
// A function passes when it has `defer tx.Rollback()` (safe after Commit in
// pgx), or when every way out after Begin (return, break or continue out of
// the block that owns the transaction, or the end of that block) follows a
// statement that commits or rolls back, commits or rolls back in the return
// itself, or returns the transaction to the caller. The body of the
// `if err != nil` right after Begin is exempt, because no transaction was
// opened.
//
// A return that hands the open transaction to something the checker cannot
// see (for example a stream that rolls back when it is closed) is marked with
// a line comment on the same line, or in a comment of its own that ends on
// the line above:
//
//	// txcheck:handoff <who closes the transaction>
//
// The reason is required. A marker that suppresses nothing is reported, so a
// stale one does not stay behind.
//
// What it recognises, and what it does not:
//
//   - A transaction is opened by `tx, err := x.Begin()` or `tx, err =
//     x.Begin()` with no arguments, as a statement or as the init of an if
//     statement, and by a call to a plain function of the same package whose
//     first result is a pointer to a type named ...Tx (beginBoundedRead). Any
//     other no-argument Begin() call, and BeginIso, BeginEx or BeginTx in any
//     form, is reported as unrecognised, so it cannot go unchecked without a
//     word. Methods, and functions of other packages, that return an open
//     transaction are not seen.
//   - Only direct tx.Commit() and tx.Rollback() calls close a transaction,
//     as a statement, in a return, or in the init of an if. A rollback inside
//     a deferred function literal, inside a helper that is given tx, or under
//     a condition (`if tx != nil { tx.Rollback() }`) does not count, and
//     neither does an if/else or switch whose every branch closes it: those
//     are reported, and `defer tx.Rollback()` settles them.
//   - Returning tx hands it to the caller. Next to an error value
//     (`return tx, err`) that only counts right after Begin; later returns
//     must end in a literal nil, because a caller that gets an error will
//     not close anything.
//   - The error check exempted after Begin is exactly `if err != nil` on the
//     variable Begin assigned, as the next statement.
//   - `defer tx.Rollback()` inside a loop passes, although the transactions
//     then stay open until the function returns. Do not do that.
//   - A goto with the transaction open is reported. A labelled break or
//     continue is reported when its label is outside the transaction.
//   - One marker covers every transaction that is open at its return.
//   - Test files, files whose name starts with . or _, and the vendor,
//     testdata, node_modules and dot directories are not read.
//   - It is a syntax check with no data flow: it does not follow a panic or
//     a transaction stored in a struct field.
package txcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// LeaksInTree parses every non-test Go file under root (skipping vendor,
// testdata, node_modules and dot directories) and returns the leaks found,
// sorted, with paths relative to root.
func LeaksInTree(root string) ([]string, error) {
	problems, _, err := Check(root)
	return problems, err
}

// Check is LeaksInTree that also returns how many transactions it saw being
// opened in each file it read (slash paths relative to root; files with none
// are present with 0), so a test can tell a clean tree from a walk that read
// nothing.
func Check(root string) (problems []string, begins map[string]int, err error) {
	begins = map[string]int{}
	type parsed struct {
		rel  string
		fset *token.FileSet
		f    *ast.File
	}
	var files []parsed
	helpers := map[string]map[string]bool{} // directory -> helper names
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			name := info.Name()
			if path != root && (name == "vendor" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		// the go tool ignores files that start with . or _, and editors
		// leave lock files and symlinks named like sources
		name := info.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
		if err != nil {
			return err
		}
		files = append(files, parsed{rel, fset, f})
		dir := filepath.ToSlash(filepath.Dir(rel))
		for name := range TxHelpers(f) {
			if helpers[dir] == nil {
				helpers[dir] = map[string]bool{}
			}
			helpers[dir][name] = true
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, p := range files {
		leaks, n := leaksInAST(p.fset, p.f, helpers[filepath.ToSlash(filepath.Dir(p.rel))])
		problems = append(problems, leaks...)
		begins[p.rel] = n
	}
	sort.Strings(problems)
	return problems, begins, nil
}

// A marker is a line comment that starts with the directive and a reason.
var handoffRe = regexp.MustCompile(`^//\s*txcheck:handoff\s+\S`)

type handoffMark struct {
	pos token.Pos
	// sameLine is the line of a marker that trails code; above is the line
	// right after a comment group that stands alone and starts with a
	// marker (so the reason may run over several comment lines).
	sameLine, above int
	used            bool
}

// handoffMarks returns the txcheck:handoff markers in f, which must have been
// parsed with parser.ParseComments.
func handoffMarks(fset *token.FileSet, f *ast.File) []*handoffMark {
	// lines that hold code, to tell a trailing comment from one on its own
	codeLines := map[int]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n.(type) {
		case nil, *ast.Comment, *ast.CommentGroup, *ast.File:
			return true
		case ast.Stmt, ast.Expr:
			codeLines[fset.Position(n.Pos()).Line] = true
			codeLines[fset.Position(n.End()).Line] = true
		}
		return true
	})
	var marks []*handoffMark
	for _, cg := range f.Comments {
		var mark *ast.Comment
		for _, c := range cg.List {
			if handoffRe.MatchString(c.Text) {
				mark = c
				break
			}
		}
		if mark == nil {
			continue
		}
		m := &handoffMark{pos: mark.Pos()}
		if line := fset.Position(cg.Pos()).Line; codeLines[line] {
			m.sameLine = line
		} else {
			m.above = fset.Position(cg.End()).Line + 1
		}
		marks = append(marks, m)
	}
	return marks
}

// LeaksInAST returns one "file:line:col funcName" entry for each return,
// break, continue or end of block in f that can leave a transaction opened
// with Begin() neither committed, rolled back nor handed to the caller, and
// one for each txcheck:handoff marker that suppresses nothing. f must have
// been parsed with parser.ParseComments.
func LeaksInAST(fset *token.FileSet, f *ast.File) []string {
	out, _ := leaksInAST(fset, f, TxHelpers(f))
	return out
}

// TxHelpers returns the names of the plain functions in f whose first result
// is a pointer to a type named ...Tx. A call to one opens a transaction for
// the caller just as Begin does.
func TxHelpers(f *ast.File) map[string]bool {
	out := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
			continue
		}
		star, ok := fn.Type.Results.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		var typ string
		switch x := star.X.(type) {
		case *ast.Ident:
			typ = x.Name
		case *ast.SelectorExpr:
			typ = x.Sel.Name
		}
		if strings.HasSuffix(typ, "Tx") {
			out[fn.Name.Name] = true
		}
	}
	return out
}

func leaksInAST(fset *token.FileSet, f *ast.File, helpers map[string]bool) ([]string, int) {
	marks := handoffMarks(fset, f)
	handedOff := func(line, endLine int) bool {
		ok := false
		for _, m := range marks {
			if (m.sameLine >= line && m.sameLine <= endLine) || m.above == line {
				m.used = true
				ok = true
			}
		}
		return ok
	}
	begins := 0
	var out []string
	claimed := map[*ast.CallExpr]bool{}
	check := func(name string, body *ast.BlockStmt) {
		if body == nil {
			return
		}
		for _, b := range findBegins(body, helpers) {
			begins++
			claimed[b.call] = true
			for _, x := range unclosedReturns(body, b) {
				p := fset.Position(x.pos)
				if handedOff(p.Line, fset.Position(x.end).Line) {
					continue
				}
				out = append(out, p.String()+" "+name)
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			check(fn.Name.Name, fn.Body)
		case *ast.FuncLit:
			check("func literal", fn.Body)
		}
		return true
	})
	// A transaction opened in a form findBegins does not follow would go
	// unchecked without a word, so say so.
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || claimed[call] {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch {
		case sel.Sel.Name == "Begin" && len(call.Args) == 0:
		case sel.Sel.Name == "BeginIso" || sel.Sel.Name == "BeginEx" || sel.Sel.Name == "BeginTx":
		default:
			return true
		}
		begins++
		out = append(out, fset.Position(call.Pos()).String()+" unrecognised-Begin:write-`tx,-err-:=-x.Begin()`-as-a-statement-of-its-own")
		return true
	})
	// two Begin sites on one variable can report the same way out twice
	seen := map[string]bool{}
	uniq := out[:0]
	for _, o := range out {
		if !seen[o] {
			seen[o] = true
			uniq = append(uniq, o)
		}
	}
	out = uniq
	for _, m := range marks {
		if !m.used {
			out = append(out, fset.Position(m.pos).String()+" unused-txcheck:handoff-marker")
		}
	}
	return out, begins
}

// exit is a way out of a function or block with the transaction open: a
// return (pos to end), a branch statement or a closing brace.
type exit struct{ pos, end token.Pos }

type beginSite struct {
	tx    string
	call  *ast.CallExpr
	stmt  ast.Stmt
	block *ast.BlockStmt
	index int
	// ifInit is set when Begin is the init of an if statement, which is then
	// the error check itself.
	ifInit bool
	define bool
	errVar string
	up     []frame
}

type frame struct {
	block *ast.BlockStmt
	index int
	loop  bool // the child block is a loop body
}

func assignInfo(s ast.Stmt) (bool, string) {
	as := s.(*ast.AssignStmt)
	e := ""
	if len(as.Lhs) > 1 {
		if id, ok := as.Lhs[1].(*ast.Ident); ok {
			e = id.Name
		}
	}
	return as.Tok == token.DEFINE, e
}

func isLoop(s ast.Stmt) bool {
	if l, ok := s.(*ast.LabeledStmt); ok {
		s = l.Stmt
	}
	switch s.(type) {
	case *ast.ForStmt, *ast.RangeStmt:
		return true
	}
	return false
}

// beginAssign returns the transaction variable when s is `tx, err := x.Begin()`
// or `tx, err = x.Begin()`.
func beginAssign(s ast.Stmt, helpers map[string]bool) (string, *ast.CallExpr) {
	as, ok := s.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 || len(as.Lhs) < 1 {
		return "", nil
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return "", nil
	}
	var name string
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	case *ast.Ident:
		name = fn.Name
	}
	switch {
	case name == "Begin" && len(call.Args) == 0:
	case helpers[name]:
		// a function of the same package that opens a transaction and
		// returns it, such as beginBoundedRead(db, timeout)
		if _, plain := call.Fun.(*ast.Ident); !plain {
			return "", nil
		}
	default:
		return "", nil
	}
	id, ok := as.Lhs[0].(*ast.Ident)
	if !ok || id.Name == "_" {
		return "", nil
	}
	return id.Name, call
}

// findBegins returns the statements that open a transaction, directly in body
// or its nested blocks, not inside nested function literals: an assignment
// from Begin(), or an if statement whose init is one
// (`if tx, err = db.Begin(); err != nil {`).
func findBegins(body *ast.BlockStmt, helpers map[string]bool) []beginSite {
	var out []beginSite
	var walkBlock func(*ast.BlockStmt, []frame)
	walkBlock = func(b *ast.BlockStmt, up []frame) {
		for i, s := range b.List {
			if tx, call := beginAssign(s, helpers); call != nil {
				out = append(out, beginSite{tx: tx, call: call, stmt: s, block: b, index: i, up: up})
				l := &out[len(out)-1]
				l.define, l.errVar = assignInfo(s)
			} else if is, ok := s.(*ast.IfStmt); ok && is.Init != nil {
				if tx, call := beginAssign(is.Init, helpers); call != nil {
					// the if is its own error check, so the walk starts
					// after it
					out = append(out, beginSite{tx: tx, call: call, stmt: s, block: b, index: i, ifInit: true, up: up})
					l := &out[len(out)-1]
					l.define, l.errVar = assignInfo(is.Init)
				}
			}
		}
		for i, s := range b.List {
			for _, nb := range childBlocks(s) {
				walkBlock(nb, append(append([]frame(nil), up...), frame{b, i, isLoop(s)}))
			}
		}
	}
	walkBlock(body, nil)
	return out
}

// childBlocks returns the blocks directly nested in s (if/else, for, range,
// switch cases, select cases, bare blocks), not inside function literals.
func childBlocks(s ast.Stmt) []*ast.BlockStmt {
	switch st := s.(type) {
	case *ast.BlockStmt:
		return []*ast.BlockStmt{st}
	case *ast.IfStmt:
		out := []*ast.BlockStmt{st.Body}
		if st.Else != nil {
			out = append(out, childBlocks(st.Else)...)
		}
		return out
	case *ast.ForStmt:
		return []*ast.BlockStmt{st.Body}
	case *ast.RangeStmt:
		return []*ast.BlockStmt{st.Body}
	case *ast.SwitchStmt:
		return caseBlocks(st.Body)
	case *ast.TypeSwitchStmt:
		return caseBlocks(st.Body)
	case *ast.SelectStmt:
		return caseBlocks(st.Body)
	case *ast.LabeledStmt:
		return childBlocks(st.Stmt)
	}
	return nil
}

func caseBlocks(b *ast.BlockStmt) []*ast.BlockStmt {
	var out []*ast.BlockStmt
	for _, s := range b.List {
		switch c := s.(type) {
		case *ast.CaseClause:
			out = append(out, &ast.BlockStmt{Lbrace: c.Colon, List: c.Body, Rbrace: c.End()})
		case *ast.CommClause:
			out = append(out, &ast.BlockStmt{Lbrace: c.Colon, List: c.Body, Rbrace: c.End()})
		}
	}
	return out
}

func inspectNoFuncLit(n ast.Node, fn func(ast.Node)) {
	ast.Inspect(n, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if n != nil {
			fn(n)
		}
		return true
	})
}

// closesTx reports whether n calls tx.Commit() or tx.Rollback() (outside
// function literals).
func closesTx(n ast.Node, tx string) bool {
	found := false
	inspectNoFuncLit(n, func(n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Commit" && sel.Sel.Name != "Rollback") {
			return
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == tx {
			found = true
		}
	})
	return found
}

// closingStmt reports whether a statement, once executed, leaves tx closed on
// every path that continues past it: a bare Commit/Rollback call or
// assignment, or an if/switch whose init does it.
func closingStmt(s ast.Stmt, tx string) bool {
	switch st := s.(type) {
	case *ast.ExprStmt, *ast.AssignStmt, *ast.DeferStmt:
		if d, ok := st.(*ast.DeferStmt); ok {
			return closesTx(d.Call, tx)
		}
		return closesTx(st, tx)
	case *ast.IfStmt:
		return st.Init != nil && closesTx(st.Init, tx)
	case *ast.SwitchStmt:
		return st.Init != nil && closesTx(st.Init, tx)
	}
	return false
}

// handsOff reports whether the return gives tx itself to the caller: tx as a
// result, or as an element or field value of a composite literal (also
// behind &). Passing tx to a call, calling a method on it, comparing it,
// indexing with it or reading a field of it does not count; that leaves it
// open with nobody to close it.
//
// A hand-off next to an error (`return tx, err`) counts only when the return
// is the statement right after Begin, which is how a wrapper passes Begin's
// own result on. Anywhere else the caller sees an error, returns, and nobody
// closes the transaction; such a return must end in a literal nil.
func handsOff(r *ast.ReturnStmt, tx string, rightAfterBegin bool) bool {
	var isTx func(e ast.Expr) bool
	isTx = func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.Ident:
			return e.Name == tx
		case *ast.ParenExpr:
			return isTx(e.X)
		case *ast.UnaryExpr:
			return e.Op == token.AND && isTx(e.X)
		case *ast.CompositeLit:
			for _, el := range e.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					el = kv.Value
				}
				if isTx(el) {
					return true
				}
			}
		}
		return false
	}
	found := false
	for _, res := range r.Results {
		if isTx(res) {
			found = true
		}
	}
	if !found {
		return false
	}
	if rightAfterBegin {
		return true
	}
	last, ok := r.Results[len(r.Results)-1].(*ast.Ident)
	return len(r.Results) == 1 || (ok && last.Name == "nil")
}

// isErrNotNil reports whether cond is exactly `<errVar> != nil`.
func isErrNotNil(cond ast.Expr, errVar string) bool {
	be, ok := cond.(*ast.BinaryExpr)
	if !ok || be.Op != token.NEQ || errVar == "" || errVar == "_" {
		return false
	}
	x, ok := be.X.(*ast.Ident)
	y, ok2 := be.Y.(*ast.Ident)
	return ok && ok2 && x.Name == errVar && y.Name == "nil"
}

// unclosedReturns walks every statement after the Begin site and reports
// return statements (and falling off the end of the enclosing block) reached
// without the transaction having been closed.
func unclosedReturns(body *ast.BlockStmt, b beginSite) []exit {
	var out []exit
	// The statement right after Begin is usually the error check; returns
	// inside it are fine because no transaction was opened.
	// Only its body is skipped: an else branch runs with the transaction
	// open. Anything other than a plain `err != nil` is walked like any other
	// statement.
	var errCheck *ast.IfStmt
	if b.ifInit {
		errCheck = b.stmt.(*ast.IfStmt)
		if !isErrNotNil(errCheck.Cond, b.errVar) {
			// `if tx, err = db.Begin(); err != nil || other {`: the body can
			// run with tx open
			return []exit{{errCheck.Pos(), errCheck.Pos()}}
		}
	} else if b.index+1 < len(b.block.List) {
		if is, ok := b.block.List[b.index+1].(*ast.IfStmt); ok && is.Init == nil && isErrNotNil(is.Cond, b.errVar) {
			errCheck = is
		}
	}
	// walk returns true when control can fall off the end of the list with
	// tx still open.
	brk, cont := 0, 0
	labels := map[string]int{}
	// the statement right after Begin, where `return tx, err` passes
	// Begin's own result on
	var first ast.Stmt
	if !b.ifInit && b.index+1 < len(b.block.List) {
		first = b.block.List[b.index+1]
	}
	var walk func(list []ast.Stmt, closed bool) (fallsThroughOpen bool)
	walk = func(list []ast.Stmt, closed bool) bool {
		for _, s := range list {
			if is, ok := s.(*ast.IfStmt); ok && is == errCheck {
				if is.Else != nil {
					for _, nb := range childBlocks(is.Else) {
						walk(nb.List, false)
					}
				}
				continue
			}
			if closed {
				return false
			}
			if d, ok := s.(*ast.DeferStmt); ok && closesTx(d.Call, b.tx) {
				return false
			}
			if r, ok := s.(*ast.ReturnStmt); ok {
				if !closesTx(r, b.tx) && !handsOff(r, b.tx, s == first) {
					out = append(out, exit{r.Pos(), r.End()})
				}
				return false
			}
			if br, ok := s.(*ast.BranchStmt); ok {
				leaves := (br.Tok == token.CONTINUE && cont == 0) || (br.Tok == token.BREAK && brk == 0)
				if br.Label != nil {
					// goto, or a label outside the walked statements
					leaves = br.Tok == token.GOTO || labels[br.Label.Name] == 0
				}
				if leaves {
					out = append(out, exit{br.Pos(), br.Pos()})
				}
				return false
			}
			if ifs, ok := s.(*ast.IfStmt); ok && ifs.Init != nil && closesTx(ifs.Init, b.tx) {
				return false
			}
			if closingStmt(s, b.tx) {
				closed = true
				continue
			}
			db, dc := 0, 0
			inner := s
			if l, ok := inner.(*ast.LabeledStmt); ok {
				// a label entered with the transaction open: branching to
				// it stays inside what is being walked
				labels[l.Label.Name]++
				inner = l.Stmt
			}
			switch inner.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				db, dc = 1, 1
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				db = 1
			}
			brk, cont = brk+db, cont+dc
			for _, nb := range childBlocks(s) {
				walk(nb.List, false)
			}
			brk, cont = brk-db, cont-dc
			if l, ok := s.(*ast.LabeledStmt); ok {
				labels[l.Label.Name]--
			}
		}
		return !closed
	}
	// Statements after Begin in its own block (for the if-init form, from
	// the if itself, so its else branch is walked).
	from := b.index + 1
	if b.ifInit {
		from = b.index
	}
	open := walk(b.block.List[from:], false)
	block := b.block
	for i := len(b.up) - 1; open && i >= 0; i-- {
		if b.define || b.up[i].loop {
			out = append(out, exit{block.Rbrace, block.Rbrace})
			return out
		}
		block = b.up[i].block
		open = walk(block.List[b.up[i].index+1:], false)
	}
	if open && block == body {
		out = append(out, exit{body.Rbrace, body.Rbrace})
	}
	return out
}
