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

// runsNamedProgram reports a call that runs or looks up a program by a literal
// name. Known ceiling: a name held in a variable, or handed to internal/procgroup
// in a Spec, is not seen.
func runsNamedProgram(call *ast.CallExpr, byName map[string]string) bool {
	pkg, name, ok := importedRef(call.Fun, byName)
	i, named := programArgument[name]
	if !ok || !named || pkg != "os/exec" && pkg != "golang.org/x/sys/execabs" || len(call.Args) <= i {
		return false
	}
	lit, ok := call.Args[i].(*ast.BasicLit)
	return ok && lit.Kind == token.STRING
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
// value, and the outside programs a test without the integration tag runs.
func checkTestCode(fset *token.FileSet, s qualitySource) []qualityFinding {
	if !s.isTest() {
		return nil
	}
	byName, _ := fileImports(s.file)
	unit := !integrationOnly(s.file)
	return countByFunc(fset, s, func(n ast.Node) string {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if skipMethods[n.Sel.Name] {
				return ruleTestSkip
			}
		case *ast.CallExpr:
			if unit && runsNamedProgram(n, byName) {
				return ruleTestExternalBinary
			}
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

// ignoresM reports a TestMain that never uses its testing.M, so runs nothing.
func ignoresM(fd *ast.FuncDecl) bool {
	params := fd.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		return true
	}
	used := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		used = used || ok && id.Name == params[0].Names[0].Name
		return !used
	})
	return !used
}

// exitsAsSuccess reports an exit with status 0, and at start, where no status
// has a reason to be computed, any exit not written as a failure.
func exitsAsSuccess(call *ast.CallExpr, byName map[string]string, atStart bool) bool {
	pkg, name, ok := importedRef(call.Fun, byName)
	if !ok || name != "Exit" || pkg != "os" && pkg != "syscall" || len(call.Args) != 1 {
		return false
	}
	if lit, ok := call.Args[0].(*ast.BasicLit); ok {
		return lit.Value == "0"
	}
	return atStart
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
		if !atStart && (!s.isTest() || runsAsTest(fd)) {
			continue
		}
		if isFunc && s.isTest() && fd.Name.Name == "TestMain" && ignoresM(fd) {
			found[fd] = true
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
	sources, err := readGoSources(root, token.NewFileSet())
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
