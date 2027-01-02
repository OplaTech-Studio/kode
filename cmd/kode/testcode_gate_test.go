package main

import (
	"go/ast"
	"go/build/constraint"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Test code is held to rules of its own: a skip needs a reason on record, a
// unit test runs no outside program, and a deleted test is named.

const (
	ruleTestSkip           = "test-skip"
	ruleTestExternalBinary = "test-external-binary"
	ruleExitBeforeTests    = "exit-before-tests"
)

var skipMethods = map[string]bool{"Skip": true, "Skipf": true, "SkipNow": true}

// programArgument is the argument of each os/exec function that names a program.
var programArgument = map[string]int{"Command": 0, "CommandContext": 1, "LookPath": 0}

// procgroupStarts are the functions that start the program a procgroup.Spec names.
var procgroupStarts = map[string]bool{"Run": true, "RunAttached": true, "Start": true, "StartBackground": true}

const procgroupPath = "github.com/OplaTech-Studio/kode/internal/procgroup"

// onlyEver reports a name whose every assigned value matches, through a few
// other names. A name nothing here assigns, such as a parameter, does not.
func onlyEver(id *ast.Ident, values namedValues, depth int, match func(ast.Expr, int) bool) bool {
	all := values[id.Name]
	return depth < 3 && len(all) > 0 && !slices.ContainsFunc(all, func(v ast.Expr) bool { return !match(v, depth+1) })
}

// isSelf reports the test binary's own path: os.Args[0], what os.Executable
// returns, or a name that only ever holds one of those.
func isSelf(e ast.Expr, byName map[string]string, values namedValues, depth int) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return onlyEver(e, values, depth, func(v ast.Expr, d int) bool { return isSelf(v, byName, values, d) })
	case *ast.IndexExpr:
		pkg, name, ok := importedRef(e.X, byName)
		at, _ := e.Index.(*ast.BasicLit)
		return ok && pkg == "os" && name == "Args" && at != nil && at.Value == "0"
	case *ast.CallExpr:
		pkg, name, ok := importedRef(e.Fun, byName)
		return ok && pkg == "os" && name == "Executable"
	}
	return false
}

// literalPath is the Path a Spec or Cmd literal sets, or nil.
func literalPath(lit *ast.CompositeLit) ast.Expr {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Path" {
				return kv.Value
			}
		}
	}
	return nil
}

// specRunsSelf reports a procgroup.Spec written here whose Path is the test
// binary. One that arrives from elsewhere may name anything.
func specRunsSelf(e ast.Expr, byName map[string]string, values namedValues, depth int) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return onlyEver(e, values, depth, func(v ast.Expr, d int) bool { return specRunsSelf(v, byName, values, d) })
	case *ast.CompositeLit:
		path := literalPath(e)
		return path != nil && isSelf(path, byName, values, depth)
	}
	return false
}

// runsOutsideProgram reports a call that runs or looks up anything but the test
// binary, directly or through internal/procgroup. Known ceilings: a Path set on
// a Spec after its literal, a start function held in a name, and what the code
// under test starts are not seen.
func runsOutsideProgram(call *ast.CallExpr, byName map[string]string, values namedValues, dir string) bool {
	pkg, name, ok := importedRef(call.Fun, byName)
	if id, own := call.Fun.(*ast.Ident); own && dir == "internal/procgroup" {
		pkg, name, ok = procgroupPath, id.Name, true
	}
	switch {
	case !ok:
	case pkg == procgroupPath && procgroupStarts[name]:
		return len(call.Args) > 1 && !specRunsSelf(call.Args[1], byName, values, 0)
	case pkg == "os/exec" || pkg == "golang.org/x/sys/execabs":
		i, named := programArgument[name]
		return named && len(call.Args) > i && !isSelf(call.Args[i], byName, values, 0)
	}
	return false
}

// programRuns marks where a file runs a program other than its own binary.
func programRuns(s qualitySource, byName map[string]string) map[ast.Node]bool {
	found := map[ast.Node]bool{}
	for _, d := range s.file.Decls {
		values := valuesIn(s.file, d)
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				found[n] = runsOutsideProgram(n, byName, values, s.dir())
			case *ast.CompositeLit:
				pkg, name, ok := importedRef(n.Type, byName)
				path := literalPath(n)
				found[n] = ok && pkg == "os/exec" && name == "Cmd" && path != nil && !isSelf(path, byName, values, 0)
			}
			return true
		})
	}
	return found
}

// requiresTag reports whether a constraint can only hold with the tag set.
func requiresTag(expr constraint.Expr, tag string) bool {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return e.Tag == tag
	case *constraint.AndExpr:
		return requiresTag(e.X, tag) || requiresTag(e.Y, tag)
	case *constraint.OrExpr:
		return requiresTag(e.X, tag) && requiresTag(e.Y, tag)
	}
	return false
}

// integrationOnly reports a file that only the integration run compiles.
func integrationOnly(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, c := range group.List {
			if expr, err := constraint.Parse(c.Text); err == nil && requiresTag(expr, "integration") {
				return true
			}
		}
	}
	return false
}

// checkTestCode counts skips in test files, whether called or taken as a
// value, and the programs other than itself a test without the integration tag
// runs.
func checkTestCode(fset *token.FileSet, s qualitySource) []qualityFinding {
	if !s.isTest() {
		return nil
	}
	byName, _ := fileImports(s.file)
	var runs map[ast.Node]bool
	if !integrationOnly(s.file) {
		runs = programRuns(s, byName)
	}
	return countByFunc(fset, s, func(n ast.Node) string {
		if sel, ok := n.(*ast.SelectorExpr); ok && skipMethods[sel.Sel.Name] {
			return ruleTestSkip
		}
		if runs[n] {
			return ruleTestExternalBinary
		}
		return ""
	})
}

// runsAsTest reports a Test, Fuzz or Benchmark function: os.Exit(0) panics
// while testing runs one.
func runsAsTest(fd *ast.FuncDecl) bool {
	name := fd.Name.Name
	return fd.Recv == nil && name != "TestMain" &&
		(strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Benchmark"))
}

// mentions reports a node that names the identifier.
func mentions(node ast.Node, name string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		found = found || ok && id.Name == name
		return !found
	})
	return found
}

// ignoresM reports a TestMain that never uses its testing.M, so runs nothing.
func ignoresM(fd *ast.FuncDecl) bool {
	params := fd.Type.Params.List
	return len(params) != 1 || len(params[0].Names) != 1 || !mentions(fd.Body, params[0].Names[0].Name)
}

// testingM is the name of the *testing.M a function is given, or "".
func testingM(fd *ast.FuncDecl, byName map[string]string) string {
	for _, field := range fd.Type.Params.List {
		star, ok := field.Type.(*ast.StarExpr)
		if !ok || len(field.Names) == 0 {
			continue
		}
		if pkg, name, ok := importedRef(star.X, byName); ok && pkg == "testing" && name == "M" {
			return field.Names[0].Name
		}
	}
	return ""
}

// alwaysUses reports a statement that uses m whichever way it goes.
func alwaysUses(s ast.Stmt, m string) bool {
	switch s := s.(type) {
	case *ast.ExprStmt, *ast.AssignStmt, *ast.DeclStmt, *ast.DeferStmt, *ast.ReturnStmt:
		return mentions(s, m)
	case *ast.IfStmt:
		return s.Init != nil && mentions(s.Init, m) || mentions(s.Cond, m)
	case *ast.SwitchStmt:
		return s.Init != nil && mentions(s.Init, m) || s.Tag != nil && mentions(s.Tag, m)
	}
	return false
}

// beforeRun holds the returns and calls that can be reached before m was used:
// each list of statements up to the first one that always uses it. Function
// literals are left out, since they run when they are called.
func beforeRun(body *ast.BlockStmt, m string) map[ast.Node]bool {
	found := map[ast.Node]bool{}
	var walk func([]ast.Stmt)
	walk = func(list []ast.Stmt) {
		for _, s := range list {
			if alwaysUses(s, m) {
				return
			}
			ast.Inspect(s, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.BlockStmt:
					walk(n.List)
					return false
				case *ast.CaseClause:
					walk(n.Body)
					return false
				case *ast.CommClause:
					walk(n.Body)
					return false
				case *ast.ReturnStmt, *ast.CallExpr:
					found[n] = true
				}
				return true
			})
		}
	}
	walk(body.List)
	return found
}

// exitStatus is the status an os.Exit or syscall.Exit call ends with.
func exitStatus(call *ast.CallExpr, byName map[string]string) (ast.Expr, bool) {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || name != "Exit" || pkg != "os" && pkg != "syscall" || len(call.Args) != 1 {
		return nil, false
	}
	return call.Args[0], true
}

// writtenAsFailure reports a status written as a number that is not zero.
func writtenAsFailure(e ast.Expr) bool {
	if negated, ok := e.(*ast.UnaryExpr); ok && negated.Op == token.SUB {
		e = negated.X
	}
	_, literal := e.(*ast.BasicLit)
	return literal && !isNumber(e, 0)
}

// zeroStatus reports a status written as zero, or a name whose last assignment
// is zero or that is never assigned.
func zeroStatus(e ast.Expr, values namedValues) bool {
	if id, ok := ast.Unparen(e).(*ast.Ident); ok {
		assigned := values[id.Name]
		return len(assigned) == 0 || isNumber(assigned[len(assigned)-1], 0)
	}
	return isNumber(e, 0)
}

// fromRun reports a status that m has a say in: an expression that names it,
// or a name that is at some point assigned one.
func fromRun(e ast.Expr, m string, values namedValues, seen map[string]bool) bool {
	if mentions(e, m) {
		return true
	}
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok || seen[id.Name] {
		return false
	}
	seen[id.Name] = true
	return slices.ContainsFunc(values[id.Name], func(v ast.Expr) bool { return fromRun(v, m, values, seen) })
}

// markUnrunEnds marks how a function given the testing.M can report success
// whatever the tests do: a return before they ran that is not written as a
// failure, and an exit with a status that is zero or, once they ran, is not
// theirs. Known ceiling: before the tests, a status computed by a call passes,
// since the helper processes a test binary serves end that way.
func markUnrunEnds(found map[ast.Node]bool, file *ast.File, fd *ast.FuncDecl, m string, byName map[string]string) {
	early, values := beforeRun(fd.Body, m), valuesIn(file, fd)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ReturnStmt:
			found[n] = early[n] && !slices.ContainsFunc(n.Results, writtenAsFailure)
		case *ast.CallExpr:
			status, ok := exitStatus(n, byName)
			found[n] = ok && !writtenAsFailure(status) &&
				(zeroStatus(status, values) || !early[n] && !fromRun(status, m, values, map[string]bool{}))
		}
		return true
	})
}

// exitsAsSuccess reports an exit with status 0, and at start, where no status
// has a reason to be computed, any exit not written as a failure.
func exitsAsSuccess(call *ast.CallExpr, byName map[string]string, atStart bool) bool {
	status, ok := exitStatus(call, byName)
	return ok && !writtenAsFailure(status) && (atStart || isNumber(status, 0))
}

// exitsBeforeTests marks what can end a test binary with status 0 before or
// around its tests: in an init or a package variable of any file, in TestMain
// or a helper of a test file, and a TestMain that never uses its testing.M.
// Known ceiling: a shipped function that an init calls is not followed.
func exitsBeforeTests(s qualitySource, byName map[string]string) map[ast.Node]bool {
	found := map[ast.Node]bool{}
	for _, d := range s.file.Decls {
		fd, isFunc := d.(*ast.FuncDecl)
		atStart := !isFunc || fd.Recv == nil && fd.Name.Name == "init"
		m := ""
		if isFunc && s.isTest() {
			m = testingM(fd, byName)
		}
		if !atStart && (!s.isTest() || runsAsTest(fd) && m == "") {
			continue
		}
		if isFunc && s.isTest() && fd.Name.Name == "TestMain" && ignoresM(fd) {
			found[fd] = true
		}
		if m != "" && fd.Body != nil {
			markUnrunEnds(found, s.file, fd, m, byName)
			continue
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && exitsAsSuccess(call, byName, atStart) {
				found[call] = true
			}
			return true
		})
	}
	return found
}

func checkExitBeforeTests(fset *token.FileSet, s qualitySource) []qualityFinding {
	byName, _ := fileImports(s.file)
	exits := exitsBeforeTests(s, byName)
	if len(exits) == 0 {
		return nil
	}
	return countByFunc(fset, s, func(n ast.Node) string {
		if exits[n] {
			return ruleExitBeforeTests
		}
		return ""
	})
}

// readTestNames lists every Test and Fuzz function under root that darwin or
// linux compiles, as "dir Name", so that moving one between the files of a
// package is no change. make test runs with cgo, so a test that only a build
// without it compiles says so: putting one behind !cgo is no longer the same
// test.
func readTestNames(root string) ([]string, error) {
	sources, err := readGoSources(root, nil)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range sources {
		if !s.isTest() {
			continue
		}
		how, file := "", path.Base(s.rel)
		if !compiledOnce(s.file, file, true) {
			if !compiledOnce(s.file, file, false) {
				continue
			}
			how = " (without cgo)"
		}
		for _, d := range s.file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name == "TestMain" {
				continue
			}
			if name := fd.Name.Name; strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") {
				names = append(names, s.dir()+" "+name+how)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func TestSkippedTestsAndOutsideProgramsAreCounted(t *testing.T) {
	t.Parallel()

	const rel = "internal/p/p_test.go"
	const head = "package p\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\n"
	const spawn = "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n\n\t\"github.com/OplaTech-Studio/kode/internal/procgroup\"\n)\n\n"
	for _, tc := range []struct {
		name, src string
		skips     []string
		programs  []string
	}{
		{"skip", head + "func TestA(t *testing.T) { t.Skip(\"flaky\") }\n", []string{"internal/p:TestA"}, nil},
		{"skip with a format", head + "func helper(t *testing.T) { t.Skipf(\"%s\", \"x\") }\n", []string{"internal/p:helper"}, nil},
		{"benchmark skip", head + "func BenchmarkA(b *testing.B) { b.SkipNow() }\n", []string{"internal/p:BenchmarkA"}, nil},
		{"skip as a value", head + "func TestA(t *testing.T) { skip := t.Skip; skip() }\n", []string{"internal/p:TestA"}, nil},
		{"the walk's skip is not a test skip", head + "var stop = filepath.SkipDir\n", nil, nil},
		{"command", head + "func TestA(t *testing.T) { _ = exec.Command(\"git\") }\n", nil, []string{"internal/p:TestA"}},
		{"command with a context", head + "func TestA(t *testing.T) { _ = exec.CommandContext(t.Context(), \"git\", \"-v\") }\n",
			nil, []string{"internal/p:TestA"}},
		{"looked up on PATH", head + "func TestA(t *testing.T) { _, _ = exec.LookPath(\"sh\") }\n", nil, []string{"internal/p:TestA"}},
		{"the test binary itself", head + "func TestA(t *testing.T) { _ = exec.Command(os.Args[0]) }\n", nil, nil},
		{"a program named by a constant", head + "const tool = \"git\"\n\nfunc TestA(t *testing.T) { _ = exec.Command(tool) }\n",
			nil, []string{"internal/p:TestA"}},
		{"a program named by a variable", head + "func TestA(t *testing.T) {\n\ttool := \"git\"\n\t_, _ = exec.LookPath(tool)\n}\n",
			nil, []string{"internal/p:TestA"}},
		{"a command written as a literal", head + "func TestA(t *testing.T) { _ = (&exec.Cmd{Path: \"/bin/sh\"}).Run() }\n",
			nil, []string{"internal/p:TestA"}},
		{"through procgroup", spawn + "func TestA(t *testing.T) { _, _ = procgroup.Run(t.Context(), procgroup.Spec{Path: \"git\"}) }\n",
			nil, []string{"internal/p:TestA"}},
		{"through procgroup with a spec in a variable", spawn + "func TestA(t *testing.T) {\n\tspec := procgroup.Spec{Path: \"sh\"}\n" +
			"\t_, _ = procgroup.Start(t.Context(), spec)\n}\n", nil, []string{"internal/p:TestA"}},
		{"through procgroup, the test binary", spawn + "func TestA(t *testing.T) {\n\t_, _ = procgroup.Run(t.Context(), procgroup.Spec{Path: os.Args[0]})\n}\n", nil, nil},
		{"a table of programs", head + "func TestA(t *testing.T) {\n\tfor _, tc := range []struct{ name string }{{\"git\"}, {\"zsh\"}} {\n" +
			"\t\t_ = exec.CommandContext(t.Context(), tc.name, \"--version\").Run()\n\t}\n}\n", nil, []string{"internal/p:TestA"}},
		{"a program from argv", head + "func TestA(t *testing.T) {\n\targv := []string{\"git\", \"-v\"}\n\t_ = exec.Command(argv[0], argv[1:]...)\n}\n",
			nil, []string{"internal/p:TestA"}},
		{"programs ranged over", head + "func TestA(t *testing.T) {\n\tfor _, tool := range []string{\"git\"} {\n\t\t_, _ = exec.LookPath(tool)\n\t}\n}\n",
			nil, []string{"internal/p:TestA"}},
		{"a helper given the program", head + "func start(tool string) { _ = exec.Command(tool) }\n", nil, []string{"internal/p:start"}},
		{"the binary's own path", head + "func TestA(t *testing.T) {\n\tself, err := os.Executable()\n\tif err == nil {\n\t\t_ = exec.Command(self)\n\t}\n}\n", nil, nil},
		{"the binary's path under another name", head + "func TestA(t *testing.T) {\n\tfirst := os.Args[0]\n\tagain := first\n\t_ = exec.Command(again)\n}\n", nil, nil},
		{"the binary, or else another program", head + "func TestA(t *testing.T) {\n\ttool := os.Args[0]\n\tif t.Name() == \"\" {\n\t\ttool = \"git\"\n\t}\n" +
			"\t_ = exec.Command(tool)\n}\n", nil, []string{"internal/p:TestA"}},
		{"another argument of this process", head + "func TestA(t *testing.T) { _ = exec.Command(os.Args[1]) }\n", nil, []string{"internal/p:TestA"}},
		{"a spec handed on", spawn + "func start(t *testing.T, spec procgroup.Spec) { _, _ = procgroup.Run(t.Context(), spec) }\n", nil, []string{"internal/p:start"}},
		{"a command literal of the binary", head + "func TestA(t *testing.T) { _ = (&exec.Cmd{Path: os.Args[0]}).Run() }\n", nil, nil},
		{"a spec that is never run", spawn + "func TestA(t *testing.T) { _ = procgroup.Spec{Path: \"go\"} }\n", nil, nil},
		{"an integration test", "//go:build integration && darwin\n\n" + head + "func TestA(t *testing.T) { _ = exec.Command(\"git\") }\n",
			nil, nil},
		{"a test built without the tag too", "//go:build integration || darwin\n\n" + head + "func TestA(t *testing.T) { _ = exec.Command(\"git\") }\n",
			nil, []string{"internal/p:TestA"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{rel: tc.src})
			if keys := findingKeys(got, ruleTestSkip); !slices.Equal(keys, tc.skips) {
				t.Errorf("skips = %q, want %q", keys, tc.skips)
			}
			if keys := findingKeys(got, ruleTestExternalBinary); !slices.Equal(keys, tc.programs) {
				t.Errorf("outside programs = %q, want %q", keys, tc.programs)
			}
		})
	}
}

// Code that runs before or around the tests can end the binary with status 0,
// and go test then reports ok for tests that failed or never ran.
func TestExitsThatPassForSuccessAreCounted(t *testing.T) {
	t.Parallel()

	const head = "package p\n\nimport (\n\t\"os\"\n\t\"syscall\"\n\t\"testing\"\n)\n\nvar _ testing.T\nvar _ = syscall.Getpid\n\n"
	const main = "func TestMain(m *testing.M) "
	for _, tc := range []struct {
		name, rel, src string
		want           []string
	}{
		{"result dropped", "internal/p/a_test.go", main + "{\n\t_ = m.Run()\n\tos.Exit(0)\n}", []string{"internal/p:TestMain"}},
		{"tests never run", "internal/p/a_test.go", main + "{}", []string{"internal/p:TestMain"}},
		{"init", "internal/p/a_test.go", "func init() {\n\tif os.Args[0] != \"\" {\n\t\tos.Exit(0)\n\t}\n}", []string{"internal/p:init"}},
		{"init through syscall", "internal/p/a_test.go", "func init() { syscall.Exit(0) }", []string{"internal/p:init"}},
		{"init with a variable", "internal/p/a_test.go", "var code int\n\nfunc init() { os.Exit(code) }", []string{"internal/p:init"}},
		{"init of shipped code", "internal/p/a.go", "func init() { os.Exit(0) }", []string{"internal/p:init"}},
		{"package variable", "internal/p/a_test.go", "var _ = func() int { os.Exit(0); return 0 }()", []string{"internal/p:(package scope)"}},
		{"a helper", "internal/p/a_test.go", "func leave() { os.Exit(0) }", []string{"internal/p:leave"}},
		{"init that fails the run", "internal/p/a_test.go", "func init() { os.Exit(2) }", nil},
		{"status of the run", "internal/p/a_test.go", main + "{ os.Exit(m.Run()) }", nil},
		{"run handed on", "internal/p/a_test.go", main + "{ os.Exit(run(m)) }\n\nfunc run(m *testing.M) int { return m.Run() }", nil},
		{"helper status in a variable", "internal/p/a_test.go", main + "{\n\tif code := len(os.Args); code > 1 {\n\t\tos.Exit(code)\n\t}\n\tm.Run()\n}", nil},
		// A return before the tests, or a status they had no say in, passes too.
		{"returns before the run", "internal/p/a_test.go", main + "{\n\tif len(os.Args) > 1 {\n\t\treturn\n\t}\n\tos.Exit(m.Run())\n}",
			[]string{"internal/p:TestMain"}},
		{"runs on one branch only", "internal/p/a_test.go",
			main + "{\n\tif len(os.Args) > 1 {\n\t\tm.Run()\n\t}\n\tif len(os.Args) > 2 {\n\t\treturn\n\t}\n\tm.Run()\n}", []string{"internal/p:TestMain"}},
		{"a status set before the run", "internal/p/a_test.go", main + "{\n\tcode := 0\n\tm.Run()\n\tos.Exit(code)\n}", []string{"internal/p:TestMain"}},
		{"a status from elsewhere after the run", "internal/p/a_test.go", main + "{\n\tm.Run()\n\tos.Exit(len(os.Args) - 1)\n}",
			[]string{"internal/p:TestMain"}},
		{"the run's status overwritten", "internal/p/a_test.go", main + "{\n\tcode := m.Run()\n\tcode = 0\n\tos.Exit(code)\n}",
			[]string{"internal/p:TestMain"}},
		{"a status never set", "internal/p/a_test.go", main + "{\n\tvar code int\n\tif len(os.Args) > 1 {\n\t\tos.Exit(code)\n\t}\n\tm.Run()\n}",
			[]string{"internal/p:TestMain"}},
		{"a helper that returns before the run", "internal/p/a_test.go",
			main + "{ os.Exit(run(m)) }\n\nfunc run(m *testing.M) int {\n\tif len(os.Args) > 1 {\n\t\treturn 0\n\t}\n\treturn m.Run()\n}",
			[]string{"internal/p:run"}},
		{"a helper that fails before the run", "internal/p/a_test.go",
			main + "{ os.Exit(run(m)) }\n\nfunc run(m *testing.M) int {\n\tif len(os.Args) > 1 {\n\t\treturn 2\n\t}\n\treturn m.Run()\n}", nil},
		{"the run's status, then a failure of its own", "internal/p/a_test.go",
			main + "{\n\tcode := m.Run()\n\tif code == 0 && len(os.Args) > 9 {\n\t\tcode = 1\n\t}\n\tos.Exit(code)\n}", nil},
		{"the run's status, passed on", "internal/p/a_test.go", main + "{\n\tcode := m.Run()\n\tstatus := code\n\tos.Exit(status)\n}", nil},
		{"deferred exit with the run's status", "internal/p/a_test.go",
			main + "{\n\tcode := 0\n\tdefer func() { os.Exit(code) }()\n\tcode = m.Run()\n}", nil},
		{"left to testing", "internal/p/a_test.go", main + "{\n\tm.Run()\n\tif len(os.Args) > 1 {\n\t\treturn\n\t}\n}", nil},
		{"the run in an if header", "internal/p/a_test.go", main + "{\n\tif code := m.Run(); code != 0 {\n\t\tos.Exit(code)\n\t}\n}", nil},
		{"a setup that fails", "internal/p/a_test.go", main + "{\n\tif len(os.Args) > 1 {\n\t\tos.Exit(-1)\n\t}\n\tos.Exit(m.Run())\n}", nil},
		// testing panics on os.Exit(0) while a test runs.
		{"inside a test", "internal/p/a_test.go", "func TestHelperProcess(t *testing.T) { os.Exit(0) }", nil},
		{"shipped code after start", "internal/p/a.go", "func stop() { os.Exit(0) }", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := measureFixtures(t, map[string]string{tc.rel: head + tc.src + "\n"})
			if keys := findingKeys(got, ruleExitBeforeTests); !slices.Equal(keys, tc.want) {
				t.Fatalf("%s = %q, want %q", ruleExitBeforeTests, keys, tc.want)
			}
		})
	}
}

func TestTestNamesFollowThePackageNotTheFile(t *testing.T) {
	t.Parallel()

	tree := func(files map[string]string) []string {
		dir := t.TempDir()
		for name, src := range files {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		names, err := readTestNames(dir)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	const tests = "package p\n\nfunc TestMain() {}\nfunc TestA() {}\nfunc FuzzB() {}\nfunc helper() {}\n"
	before := tree(map[string]string{"internal/p/a_test.go": tests, "internal/p/a.go": "package p\n\nfunc TestLike() {}\n"})
	if want := []string{"internal/p FuzzB", "internal/p TestA"}; !slices.Equal(before, want) {
		t.Fatalf("names = %q, want %q", before, want)
	}
	if moved := tree(map[string]string{"internal/p/b_test.go": tests}); !slices.Equal(moved, before) {
		t.Fatalf("moving a test to another file changed the names: %q", moved)
	}
	// What go test would not compile is no test, and make test runs with cgo.
	switched := tree(map[string]string{
		"internal/p/never_test.go": "//go:build darwin && linux\n\npackage p\n\nfunc TestA() {}\n",
		"internal/p/pure_test.go":  "//go:build !cgo\n\npackage p\n\nfunc FuzzB() {}\n",
	})
	if want := []string{"internal/p FuzzB (without cgo)"}; !slices.Equal(switched, want) {
		t.Fatalf("names = %q, want %q", switched, want)
	}
}
