package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const goroutineGate = "goroutine-recover"

// goroutineScan finds goroutines that do not defer crash.Recover. A fault in one of them ends
// kode with the terminal in raw mode, and the shell of the user is of no use after that. A
// function that is started by its name may be in another file, so it is judged at the end.
type goroutineScan struct {
	started  []startedByName
	recovers map[string]bool // functions by package and name, true when all of that name do
	found    []archViolation
}

type startedByName struct {
	fn string
	archViolation
}

// The lowest packages import no other, crash neither. Those who hand them a function to call
// see to it themselves.
var withoutCrash = []string{"internal/config", "internal/logging", "internal/httpclient", "internal/procgroup", "internal/sqlite", "internal/pathguard", "internal/crash", "internal/textutil"}

func (s *goroutineScan) add(fset *token.FileSet, f *ast.File, rel string) {
	dir := filepath.ToSlash(filepath.Dir(rel))
	if strings.HasSuffix(rel, "_test.go") || slices.Contains(withoutCrash, dir) {
		return
	}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
			name := dir + " " + fn.Name.Name
			before, known := s.recovers[name]
			if s.recovers == nil {
				s.recovers = map[string]bool{}
			}
			s.recovers[name] = defersRecover(fn.Body) && (before || !known)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		started := startedFunc(n)
		if started == nil {
			return true
		}
		v := archViolation{Gate: goroutineGate, Path: filepath.ToSlash(rel), Line: fset.Position(n.Pos()).Line, Detail: "a goroutine without \"defer crash.Recover()\": a fault in it leaves the terminal of the user broken"}
		if lit, ok := started.(*ast.FuncLit); ok {
			if defersRecover(lit.Body) {
				return true
			}
			if started = onlyCall(lit.Body); started == nil {
				s.found = append(s.found, v)
				return true
			}
		}
		s.started = append(s.started, startedByName{dir + " " + lastNameOf(started), v})
		return true
	})
}

// unrecovered are the goroutines that defer nothing, once all files were added.
func (s *goroutineScan) unrecovered() []archViolation {
	out := s.found
	for _, c := range s.started {
		if !s.recovers[c.fn] {
			out = append(out, c.archViolation)
		}
	}
	return out
}

// startedFunc is what n runs beside its caller: go f(), or f given to the Go of a WaitGroup.
func startedFunc(n ast.Node) ast.Expr {
	switch n := n.(type) {
	case *ast.GoStmt:
		return n.Call.Fun
	case *ast.CallExpr:
		if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Go" && len(n.Args) == 1 {
			return n.Args[0]
		}
	}
	return nil
}

func defersRecover(body *ast.BlockStmt) bool {
	return slices.ContainsFunc(body.List, func(st ast.Stmt) bool {
		d, ok := st.(*ast.DeferStmt)
		if !ok {
			return false
		}
		sel, ok := d.Call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Recover" {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "crash"
	})
}

// onlyCall is the function that body calls when it does nothing else.
func onlyCall(body *ast.BlockStmt) ast.Expr {
	if len(body.List) != 1 {
		return nil
	}
	if st, ok := body.List[0].(*ast.ExprStmt); ok {
		if call, ok := st.X.(*ast.CallExpr); ok {
			return call.Fun
		}
	}
	return nil
}

func lastNameOf(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func TestGoroutineGateRejectsThoseWithoutRecover(t *testing.T) {
	t.Parallel()
	const helpers = "\nfunc loop() { defer crash.Recover() }\nfunc bare() {}\nfunc (a *T) twice() { defer crash.Recover() }\nfunc (b *U) twice() {}\n"
	for src, bad := range map[string]bool{
		"go func() { defer crash.Recover(); work() }()":          false,
		"go func() { defer wg.Done(); defer crash.Recover() }()": false,
		"wg.Go(func() { defer crash.Recover(); work() })":        false,
		"go loop()":                         false,
		"go s.loop()":                       false,
		"go func() { s.loop() }()":          false,
		"wg.Go(loop)":                       false,
		"go func() { work() }()":            true,
		"go func() { recover(); work() }()": true,
		"go func() { defer other.Recover(); work() }()":              true,
		"go func() { func() { defer crash.Recover() }(); work() }()": true,
		"wg.Go(func() { a(); b() })":                                 true,
		"go bare()":                                                  true,
		"go elsewhere.Loop()":                                        true,
		"go s.twice()":                                               true,
		"go func(f func()) { f() }(work)":                            true,
	} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x.go", "package p\nfunc start() { "+src+" }"+helpers, 0)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		for rel, counts := range map[string]bool{"internal/ui/x.go": true, "internal/ui/x_test.go": false, "internal/procgroup/x.go": false} {
			var s goroutineScan
			s.add(fset, f, rel)
			if got := len(s.unrecovered()) > 0; got != (bad && counts) {
				t.Errorf("%s in %s: found %v", src, rel, got)
			}
		}
	}
}
