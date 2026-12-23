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
