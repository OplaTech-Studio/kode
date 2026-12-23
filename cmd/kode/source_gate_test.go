package main

import (
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// Source gates: what the files of the repository themselves may not do, so
// that every file stays in front of the linters.

// lintedTags are the constraints lint and deadcode build under: darwin and
// linux, with and without cgo (the cgo builds that need another platform's C
// compiler run on that platform in CI). A file behind any other tag ships or runs
// without either of them ever reading it.
var lintedTags = map[string]bool{"cgo": true, "darwin": true, "linux": true}

// hiddenTags lists the tags of a constraint that could keep a file from the
// linters. The integration tag is set by them, so a test may require it, but
// nothing may be built only without it.
func hiddenTags(expr constraint.Expr, isTest, negated bool) []string {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		if lintedTags[e.Tag] || e.Tag == "integration" && isTest && !negated {
			return nil
		}
		return []string{e.Tag}
	case *constraint.NotExpr:
		return hiddenTags(e.X, isTest, true)
	case *constraint.AndExpr:
		return append(hiddenTags(e.X, isTest, negated), hiddenTags(e.Y, isTest, negated)...)
	case *constraint.OrExpr:
		return append(hiddenTags(e.X, isTest, negated), hiddenTags(e.Y, isTest, negated)...)
	}
	return []string{expr.String()}
}

// compiles reports whether go build takes a file of this name whose header
// lines are header, for one platform.
func compiles(goos, arch string, cgo bool, tags []string, name, header string) bool {
	ctx := build.Context{GOOS: goos, GOARCH: arch, Compiler: "gc", CgoEnabled: cgo, BuildTags: tags,
		OpenFile: func(string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(header + "\n\npackage p\n")), nil
		}}
	ok, err := ctx.MatchFile(".", name)
	return err == nil && ok
}

// builtByName reports whether a file's name alone lets it compile on both
// architectures of darwin, or on both of linux.
func builtByName(name string) bool {
	on := func(goos string) bool {
		return compiles(goos, "amd64", true, nil, name, "") && compiles(goos, "arm64", true, nil, name, "")
	}
	return on("darwin") || on("linux")
}

// compiledOnce reports whether darwin or linux compiles the file, its name and
// constraint lines taken together, with cgo set as given.
func compiledOnce(file *ast.File, name string, cgo bool) bool {
	var lines []string
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, c := range group.List {
			if constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text) {
				lines = append(lines, c.Text)
			}
		}
	}
	header := strings.Join(lines, "\n")
	for _, goos := range []string{"darwin", "linux"} {
		for _, tags := range [][]string{nil, {"integration"}} {
			if compiles(goos, "amd64", cgo, tags, name, header) {
				return true
			}
		}
	}
	return false
}

// checkBuildConstraints rejects a constraint line or a file name that hides a
// file from lint and deadcode, and a test file that nothing compiles.
func checkBuildConstraints(fset *token.FileSet, file *ast.File, relPath string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	name, isTest := path.Base(slashPath), strings.HasSuffix(slashPath, "_test.go")
	var violations []archViolation
	report := func(line int, detail string) {
		violations = append(violations, archViolation{Gate: "build-tag", Path: slashPath, Line: line, Detail: detail})
	}
	if !builtByName(name) {
		report(1, "the file name compiles on neither darwin nor linux as a whole, so no linter reads it there")
	}
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, c := range group.List {
			if !constraint.IsGoBuild(c.Text) && !constraint.IsPlusBuild(c.Text) {
				continue
			}
			line := fset.PositionFor(c.Pos(), false).Line
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				report(line, "unreadable constraint: "+err.Error())
				continue
			}
			if tags := hiddenTags(expr, isTest, false); len(tags) > 0 {
				report(line, "tag "+strings.Join(tags, ", ")+" hides the file from lint and deadcode: "+
					"only cgo, darwin and linux are allowed, and integration, never negated, in tests")
			}
		}
	}
	if isTest && len(violations) == 0 && !compiledOnce(file, name, true) && !compiledOnce(file, name, false) {
		report(1, "compiles on neither darwin nor linux, so no test in it ever runs")
	}
	return violations
}

// parseGateFixture parses one in-memory file for a gate that reads comments.
func parseGateFixture(t *testing.T, rel, src string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse fixture %s: %v", rel, err)
	}
	return fset, f
}

func TestBuildConstraintsKeepEveryFileLinted(t *testing.T) {
	t.Parallel()

	const goBuild = "//go:build "
	for _, tc := range []struct {
		rel, line string
		ok        bool
	}{
		{"internal/p/a.go", goBuild + "!integration", false},
		{"internal/p/a_test.go", goBuild + "!integration", false},
		{"internal/p/a.go", goBuild + "integration", false},
		{"internal/p/a_test.go", goBuild + "!(integration && darwin)", false},
		{"internal/p/a_test.go", goBuild + "!race", false},
		{"internal/p/a.go", goBuild + "ignore", false},
		{"internal/p/a.go", goBuild + "windows", false},
		{"internal/p/a.go", "// +build ignore", false},
		{"internal/p/a.go", goBuild + "&&", false},
		{"internal/p/a_windows.go", "", false},
		{"internal/p/a_arm64.go", "", false},
		{"internal/p/a_js_wasm_test.go", "", false},
		{"internal/p/_a.go", "", false},
		{"internal/p/a.go", goBuild + "cgo", true},
		{"internal/p/a.go", goBuild + "!cgo", true},
		{"internal/p/a.go", goBuild + "darwin || linux", true},
		{"internal/p/a.go", goBuild + "!darwin && !linux", true},
		{"internal/p/a_test.go", goBuild + "integration && darwin", true},
		{"internal/p/a_linux.go", "", true},
		{"internal/p/a_linux_test.go", "", true},
		{"internal/p/linux.go", "", true},
		{"internal/p/a.go", "// The files of this package build everywhere.", true},
		// A test file that nothing compiles is a test switched off.
		{"internal/p/a_test.go", goBuild + "!darwin && !linux", false},
		{"internal/p/a_test.go", goBuild + "darwin && linux", false},
		{"internal/p/a_test.go", goBuild + "integration && !darwin && !linux", false},
		{"internal/p/a_darwin_test.go", goBuild + "linux", false},
		{"internal/p/a_test.go", goBuild + "!cgo", true},
		{"internal/p/a_test.go", goBuild + "darwin || linux", true},
		{"internal/p/a_linux_test.go", goBuild + "integration && !cgo", true},
	} {
		t.Run(tc.rel+" "+tc.line, func(t *testing.T) {
			t.Parallel()
			fset, f := parseGateFixture(t, tc.rel, tc.line+"\n\npackage p\n")
			got := checkBuildConstraints(fset, f, tc.rel)
			if (len(got) == 0) != tc.ok || len(got) > 0 && got[0].Gate != "build-tag" {
				t.Fatalf("violations = %+v, want allowed = %v", got, tc.ok)
			}
		})
	}
}

func TestTerminalDevicePathIsRejectedWhereverItIsSpelled(t *testing.T) {
	t.Parallel()

	const rel = "internal/tools/bad.go"
	for name, src := range map[string]string{
		"constant": "import \"os\"\nconst ttyPath = \"/dev/tty\"\nfunc leak() { _, _ = os.OpenFile(ttyPath, os.O_WRONLY, 0) }",
		"variable": "var errPath = \"/dev/stderr\"",
		"map key":  "var ports = map[string]bool{\"/dev/pts/0\": true}",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fset, f := parseGateFixture(t, rel, "package tools\n"+src+"\n")
			if got := checkNoDirectTerminalOutput(fset, f, rel); len(got) != 1 || got[0].Gate != "no-direct-terminal-io" {
				t.Fatalf("violations = %+v, want one", got)
			}
		})
	}
	t.Run("the file that classifies paths in shell commands", func(t *testing.T) {
		t.Parallel()
		fset, f := parseGateFixture(t, "internal/agent/paths.go", "package agent\nvar device = map[string]bool{\"/dev/tty\": true}\n")
		if got := checkNoDirectTerminalOutput(fset, f, "internal/agent/paths.go"); len(got) != 0 {
			t.Fatalf("violations = %+v, want none", got)
		}
	})
}

// A cgo preamble is C: it can write to the terminal or start a process where
// no Go rule looks.
func TestCgoIsRejected(t *testing.T) {
	t.Parallel()

	for _, rel := range []string{"internal/p/a.go", "internal/p/a_test.go", "cmd/kode/b.go"} {
		fset, f := parseGateFixture(t, rel, "package p\n\n// #include <unistd.h>\nimport \"C\"\n")
		if got := checkNoCgo(fset, f, rel); len(got) != 1 || got[0].Gate != "no-cgo" || got[0].Line != 4 {
			t.Errorf("%s: violations = %+v, want no-cgo on line 4", rel, got)
		}
	}
	fset, f := parseGateFixture(t, "internal/p/a.go", "package p\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n")
	if got := checkNoCgo(fset, f, "internal/p/a.go"); len(got) != 0 {
		t.Errorf("violations = %+v, want none", got)
	}
}

// checkNoCgo rejects import "C" in any file of this repository; kode needs cgo
// only through its dependencies.
func checkNoCgo(fset *token.FileSet, file *ast.File, rel string) []archViolation {
	var violations []archViolation
	for _, spec := range file.Imports {
		if spec.Path.Value == `"C"` {
			violations = append(violations, archViolation{
				Gate: "no-cgo", Path: filepath.ToSlash(rel), Line: fset.Position(spec.Pos()).Line,
				Detail: "a cgo preamble is C code that no Go rule reads",
			})
		}
	}
	return violations
}
