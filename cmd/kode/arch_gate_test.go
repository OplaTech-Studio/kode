package main

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

var (
	foundationPackages = map[string]bool{
		"config":     true,
		"logging":    true,
		"httpclient": true,
		"procgroup":  true,
		"sqlite":     true,
		"pathguard":  true,
		"crash":      true,
		"textutil":   true,
	}

	// allowedNestedInternalDirs are the only Go package directories below
	// internal/<pkg>/; a new nested package is added here first.
	allowedNestedInternalDirs = map[string]bool{
		"internal/llm/anthropic":      true,
		"internal/llm/bedrock":        true,
		"internal/llm/gemini":         true,
		"internal/llm/openai":         true,
		"internal/llm/responses":      true,
		"internal/llm/stream":         true,
		"internal/memory/remotesync":  true,
		"internal/memory/sqlitegraph": true,
	}

	// releasedMigrationSums pins the SHA-256 of every released state.db
	// migration (sqlite.Checksum, the value recorded in schema_migrations).
	// Editing a released migration breaks every existing state.db, so a
	// changed sum fails here; a new migration adds its own entry.
	releasedMigrationSums = map[int]string{
		1:  "4e228ff8cbef0f6130158afe7a4abd2503cdbf3a796600403f06f27193587700",
		2:  "9c71cabb639ae0b163139ae4d0f5da9774a0d5029bc1a613c6df4d45dc53093c",
		3:  "26b1d7a9df752fc4367f360ebde0259bfdfba36faa6d785535fae98ac9900e0f",
		4:  "9b8a31810a1d75d0428272f15b6c43e314130be808916b3eae4457967dd548eb",
		5:  "e1e7048bac309688d7f95d25917a2bf4f2d206e885ef126b172033f7439ce3f9",
		6:  "8c99e62b7e5fdd7fa3fdfc18c678c2408bda3d9c6c4a980e5244fd91c95a9960",
		7:  "1d4b7c7ecded8404bddbb7de1433d6d5dd1dd3bdda0e3874acdb739681ed8da5",
		8:  "0a68fbde738d921b0855e7337776b513e9acb826a6c59355a3f11005b0e27d3e",
		9:  "69a2a50850d1c83192a7d3f7d9cff5ed2d47e3efeeb249e8ece630e8e8f21918",
		10: "d0e8c5ee1f806997b5956075c53df77a579251507a7ad4c6b1b91a57c05b5be6",
		11: "fc0b47dd5df8a233589ba38005083ea135a6b8641c6afa03659964bb0f3448e5",
		12: "45d8c7f405b85e65c01dbdfd38b84153e98c8f53c3e3926d87241fde5e3a5a0f",
		13: "4f6f36899bc5b40c0af8d380029ae55a4c9e62d1d0028aa6845908591053f7eb",
		14: "0928a4bff057b16dbf0d78640688f683a4549d93ccd97585f644c1a7fa504fb7",
		15: "116237b63a4495731edb35292a3c67277c2bd3bfa80b9edde407ae4ff73c2a25",
		16: "83114c78f4cb444d7e293c1d666cbb4ba2ef71ef81c647a0b115b8502a84cd24",
		17: "a4c4da8342fca0f691baf3783e54371060c4b12f46a755cdf556290294213fc0",
		18: "0874e11716c86c1c03f87dc68c01c42eeb9fe17140f5772e6b68a3abe5308664",
	}

	// releasedFleetMigrationSums does the same for fleet.db.
	releasedFleetMigrationSums = map[int]string{
		1: "19ab81fe97191cfb901aa1440c3e3b3a3bf0a79e549f177bb632b21eb95c9a44",
	}

	// wallClockAllowedAgentFiles lists internal/agent files that may read the
	// wall clock because nothing they compute reaches the frozen prefix.
	wallClockAllowedAgentFiles = map[string]bool{}

	// emojiAllowlist holds the monochrome symbols kode prints on purpose. Of
	// these only the record dot is Extended_Pictographic today; the check and
	// cross marks are listed so a Unicode update cannot ban them.
	emojiAllowlist = map[rune]bool{
		0x2713: true, // check mark: tool and test success
		0x2717: true, // ballot x: failure
		0x23FA: true, // black circle for record: assistant and tool lines
	}
)

// execMainEnv makes the test binary run kode's main instead of the tests, so
// the startup gate can time a real process start.
const execMainEnv = "KODE_ARCH_GATE_EXEC_MAIN"

// testSubcommands lets a test run the test binary as a helper program:
// "<test binary> <name>" runs the registered function and exits. Checked
// before execMainEnv, so a helper started by kode (whose environment carries
// execMainEnv on) is not kode again.
var testSubcommands = map[string]func(){}

// subcommand is the helper program the test binary runs under a name, or nil.
// The gates' own commands are named here: any test file of the package can
// write the table, and one writing their names would replace the gate.
func subcommand(name string) func() {
	switch name {
	case ratchetSubcommand:
		return runRatchet
	case binaryBudgetSubcommand:
		return runBinaryBudget
	}
	return testSubcommands[name]
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		if run := subcommand(os.Args[1]); run != nil {
			run()
			os.Exit(0)
		}
		runHelper(os.Args[1], os.Args[2:])
	}
	if os.Getenv(execMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == sessionCommand {
		// A test started a real session process without meaning to. The tests
		// would run here, detached, and start the next one.
		_, _ = os.Stderr.WriteString("the test binary is not kode without " + execMainEnv + "\n")
		os.Exit(3)
	}
	forgetTerminal()
	if err := leaveKodesHome(); err != nil {
		_, _ = os.Stderr.WriteString("cannot prepare a home for the tests: " + err.Error() + "\n")
		os.Exit(3)
	}
	os.Exit(m.Run())
}

// forgetTerminal has the tests run as in a terminal of which nothing is known. In Ghostty or
// WezTerm kode writes more than elsewhere, and a test would hold that against it.
func forgetTerminal() {
	for _, name := range []string{"TERM_PROGRAM", "TMUX", "COLORTERM", "NO_COLOR", "WT_SESSION", "VTE_VERSION", "KONSOLE_VERSION", "KODE_IMAGES", "KODE_HYPERLINKS"} {
		_ = os.Unsetenv(name)
	}
	_ = os.Setenv("TERM", "xterm-256color")
}

// leaveKodesHome gives the tests a home of their own when their temporary directory lies
// below ~/.kode, as it does in kode's sandbox: all that they make would else be in the one
// place that kode keeps commands and files out of.
func leaveKodesHome() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	info, missing := os.Stat(filepath.Join(home, ".kode"))
	below := false
	if missing == nil {
		_, below = pathguard.BelowByIdentity(info, filepath.Join(tmp, "x"))
	}
	if !below {
		return nil
	}
	own := filepath.Join(tmp, "home-of-the-tests")
	if err := os.MkdirAll(own, 0o700); err != nil {
		return err
	}
	for name, dir := range map[string]string{"GOPATH": filepath.Join(home, "go"), "HOME": own} {
		if name == "HOME" || os.Getenv(name) == "" {
			if err := os.Setenv(name, dir); err != nil {
				return err
			}
		}
	}
	return nil
}

// archViolation records one static architecture or style gate breach.
type archViolation struct {
	Gate   string
	Path   string
	Line   int
	Detail string
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at %s: %v", root, err)
	}
	return root
}

// fileImports maps each import's local name to its path. Blank imports name
// nothing and are left out; dot imports are returned by path.
func fileImports(file *ast.File) (byName map[string]string, dots []string) {
	byName = make(map[string]string, len(file.Imports))
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
			name = path.Base(path.Dir(p)) // "math/rand/v2" is package rand
		}
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch name {
		case "_":
		case ".":
			dots = append(dots, p)
		default:
			byName[name] = p
		}
	}
	return byName, dots
}

// importedRef resolves pkg.Name through the file's imports, whatever the
// package was imported as.
func importedRef(expr ast.Expr, byName map[string]string) (pkgPath, name string, ok bool) {
	sel, isSel := expr.(*ast.SelectorExpr)
	if !isSel {
		return "", "", false
	}
	ident, isIdent := sel.X.(*ast.Ident)
	if !isIdent {
		return "", "", false
	}
	p, found := byName[ident.Name]
	if !found {
		return "", "", false
	}
	return p, sel.Sel.Name, true
}

const (
	pkgUnix = "golang.org/x/sys/unix"
	pkgSlog = "log/slog"
)

// terminalRefs are package members that reach the process's terminal: the
// standard streams themselves, a file built from a raw descriptor, and every
// logger or printer whose default output is stderr or stdout.
var terminalRefs = map[string]map[string]bool{
	"os":      {"Stdout": true, "Stderr": true, "Stdin": true, "NewFile": true},
	"syscall": {"Stdin": true, "Stdout": true, "Stderr": true},
	pkgUnix:   {"Stdin": true, "Stdout": true, "Stderr": true},
	"fmt":     {"Print": true, "Printf": true, "Println": true},
	"log": {
		"Print": true, "Printf": true, "Println": true, "Fatal": true, "Fatalf": true, "Fatalln": true,
		"Panic": true, "Panicf": true, "Panicln": true, "Default": true, "Writer": true, "Output": true, "SetOutput": true,
	},
	pkgSlog: {
		"Debug": true, "Info": true, "Warn": true, "Error": true, "Log": true, "LogAttrs": true,
		"DebugContext": true, "InfoContext": true, "WarnContext": true, "ErrorContext": true,
		"Default": true, "SetDefault": true, "With": true,
	},
	// Each of these builds a logger that writes to stderr or stdout, or opens
	// the standard streams by name.
	"go.uber.org/zap": {
		"NewProduction": true, "NewDevelopment": true, "NewExample": true,
		"NewProductionConfig": true, "NewDevelopmentConfig": true, "Config": true, "Open": true,
	},
}

// fdWriters write to the raw descriptor given as their first argument.
var fdWriters = map[string]bool{"Write": true, "Pwrite": true}

var rawSyscalls = map[string]bool{"Syscall": true, "Syscall6": true, "RawSyscall": true, "RawSyscall6": true}

// writesToStdFD reports a call that writes to descriptor 0, 1 or 2: a write
// function, or a raw system call that names a write by its SYS_ constant.
func writesToStdFD(call *ast.CallExpr, pkg, name string) bool {
	if pkg != "syscall" && pkg != pkgUnix {
		return false
	}
	switch {
	case fdWriters[name]:
		return len(call.Args) > 0 && isStdFDLiteral(call.Args[0])
	case rawSyscalls[name] && len(call.Args) > 1:
		number, ok := call.Args[0].(*ast.SelectorExpr)
		return ok && strings.HasPrefix(number.Sel.Name, "SYS_") && strings.Contains(number.Sel.Name, "WRITE") &&
			isStdFDLiteral(call.Args[1])
	}
	return false
}

// spelledString is the value of a string written in pieces: a literal, a sum of
// them, or a path joined from them.
func spelledString(e ast.Expr, byName map[string]string) (string, bool) {
	switch e := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil && e.Kind == token.STRING
	case *ast.BinaryExpr:
		x, okX := spelledString(e.X, byName)
		y, okY := spelledString(e.Y, byName)
		return x + y, e.Op == token.ADD && okX && okY
	case *ast.CallExpr:
		pkg, name, ok := importedRef(e.Fun, byName)
		if !ok || name != "Join" || pkg != "path" && pkg != "path/filepath" {
			return "", false
		}
		var parts []string
		for _, arg := range e.Args {
			part, ok := spelledString(arg, byName)
			if !ok {
				return "", false
			}
			parts = append(parts, part)
		}
		return path.Join(parts...), true
	}
	return "", false
}

// terminalPathAllowedFiles may spell a terminal device path: they classify
// paths found in shell commands, or deny them to a sandbox, and open nothing.
var terminalPathAllowedFiles = map[string]bool{
	"internal/agent/paths.go":            true,
	"internal/sandbox/landlock_linux.go": true,
	// They name the other end of a pseudo-terminal that kode has just made for a child.
	"internal/procgroup/terminal_darwin.go": true,
	"internal/procgroup/terminal_linux.go":  true,
}

func isTerminalDevicePath(p string) bool {
	switch p {
	case "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/fd/0", "/dev/fd/1", "/dev/fd/2":
		return true
	}
	return strings.HasPrefix(p, "/dev/tty") || strings.HasPrefix(p, "/dev/pts/")
}

func isStdFDLiteral(expr ast.Expr) bool {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
			continue
		case *ast.CallExpr: // int(1), uintptr(2)
			if len(e.Args) != 1 {
				return false
			}
			expr = e.Args[0]
			continue
		case *ast.BasicLit:
			if e.Kind != token.INT {
				return false
			}
			n, err := strconv.ParseInt(e.Value, 0, 64)
			return err == nil && n >= 0 && n <= 2
		}
		return false
	}
}

// checkNoDirectTerminalOutput rejects every way of reaching the terminal from
// internal packages outside internal/ui: the os/syscall/unix standard streams,
// os.NewFile, naming a terminal device, writing to descriptors 0-2, the
// package-level fmt, log and log/slog printers, and the print/println builtins.
// Imports are resolved by local name, and dot imports of these packages are
// rejected because they hide the package at the call site.
func checkNoDirectTerminalOutput(fset *token.FileSet, file *ast.File, relPath string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	if !strings.HasPrefix(slashPath, "internal/") || strings.HasPrefix(slashPath, "internal/ui/") ||
		strings.HasSuffix(slashPath, "_test.go") {
		return nil
	}

	byName, dots := fileImports(file)
	var violations []archViolation
	report := func(pos token.Pos, detail string) {
		violations = append(violations, archViolation{
			Gate:   "no-direct-terminal-io",
			Path:   slashPath,
			Line:   fset.Position(pos).Line,
			Detail: detail + " outside cmd/kode and internal/ui",
		})
	}
	for _, p := range dots {
		if terminalRefs[p] != nil {
			report(file.Package, "dot import of "+p+" hides terminal access")
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		// Wherever it is spelled, a constant or a variable reaches an open call.
		if e, ok := n.(ast.Expr); ok {
			if s, ok := spelledString(e, byName); ok && isTerminalDevicePath(s) && !terminalPathAllowedFiles[slashPath] {
				report(e.Pos(), "terminal device path "+strconv.Quote(s))
				return false
			}
		}
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if p, name, ok := importedRef(node, byName); ok && terminalRefs[p][name] {
				report(node.Pos(), "forbidden terminal access "+p+"."+name)
			}
		case *ast.CallExpr:
			if ident, ok := node.Fun.(*ast.Ident); ok && (ident.Name == "print" || ident.Name == "println") {
				report(node.Pos(), "builtin "+ident.Name+" writes to stderr")
				return true
			}
			p, name, ok := importedRef(node.Fun, byName)
			if !ok {
				return true
			}
			if writesToStdFD(node, p, name) {
				report(node.Pos(), p+"."+name+" to a standard descriptor")
			}
		}
		return true
	})
	return violations
}

// checkGoPackageLayout keeps the flat layout: Go files, tests included, live
// only in cmd/kode, internal/<pkg> or an approved nested package.
func checkGoPackageLayout(relPath string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	dir := path.Dir(slashPath)
	if dir == "cmd/kode" || allowedNestedInternalDirs[dir] {
		return nil
	}
	if strings.HasPrefix(dir, "internal/") && !strings.Contains(strings.TrimPrefix(dir, "internal/"), "/") {
		return nil
	}
	return []archViolation{{
		Gate:   "flat-internal-layout",
		Path:   slashPath,
		Line:   1,
		Detail: "Go file in " + dir + " breaks the flat cmd/kode + internal/<pkg> layout",
	}}
}

// checkLayerImports enforces foundation purity and prohibits any internal/
// package from importing cmd/.
func checkLayerImports(fset *token.FileSet, file *ast.File, relPath string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	if !strings.HasPrefix(slashPath, "internal/") || strings.HasSuffix(slashPath, "_test.go") {
		return nil
	}
	topPkg := strings.Split(strings.TrimPrefix(slashPath, "internal/"), "/")[0]

	var violations []archViolation
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		pos := fset.Position(imp.Pos())
		if strings.HasPrefix(importPath, "github.com/OplaTech-Studio/kode/cmd/") || importPath == "github.com/OplaTech-Studio/kode/cmd" {
			violations = append(violations, archViolation{
				Gate:   "no-internal-to-cmd-import",
				Path:   slashPath,
				Line:   pos.Line,
				Detail: "internal package must never import " + importPath,
			})
		}
		if foundationPackages[topPkg] && strings.HasPrefix(importPath, "github.com/OplaTech-Studio/kode/internal/") {
			violations = append(violations, archViolation{
				Gate:   "foundation-purity",
				Path:   slashPath,
				Line:   pos.Line,
				Detail: "foundation package internal/" + topPkg + " must not import " + importPath,
			})
		}
	}
	return violations
}

// prefixBuilderFunc is the function that captures the frozen session prefix;
// the wall-clock gate must see the file that declares it.
const prefixBuilderFunc = "CapturePrefixSnapshot"

var wallClockFuncs = map[string]bool{"Now": true, "Since": true, "Until": true}

// checkNoWallClockInFrozenPrefix keeps the wall clock out of internal/agent,
// the package that builds the frozen session prefix: a timestamp there would
// change the prefix and bust provider prompt caches. Calls and method values
// of time.Now, time.Since and time.Until are rejected under any import name,
// and a dot import of time is rejected outright. scanned reports whether the
// file was in scope.
func checkNoWallClockInFrozenPrefix(fset *token.FileSet, file *ast.File, relPath string) (violations []archViolation, scanned bool) {
	slashPath := filepath.ToSlash(relPath)
	if path.Dir(slashPath) != "internal/agent" || strings.HasSuffix(slashPath, "_test.go") ||
		wallClockAllowedAgentFiles[path.Base(slashPath)] {
		return nil, false
	}

	byName, dots := fileImports(file)
	report := func(pos token.Pos, detail string) {
		violations = append(violations, archViolation{
			Gate:   "prompt-cache-invariance",
			Path:   slashPath,
			Line:   fset.Position(pos).Line,
			Detail: detail + " is forbidden in the package that builds the frozen session prefix",
		})
	}
	if slices.Contains(dots, "time") {
		report(file.Package, "dot import of time")
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if p, name, ok := importedRef(sel, byName); ok && p == "time" && wallClockFuncs[name] {
				report(sel.Pos(), "time."+name)
			}
		}
		return true
	})
	return violations, true
}

func declaresFunc(file *ast.File, name string) bool {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
			return true
		}
	}
	return false
}

// isExtendedPictographic reports the Unicode Extended_Pictographic property.
// The standard library has no table for it and uniseg keeps its tables
// unexported, so it is read from uniseg's grapheme rules: after an
// Extended_Pictographic rune and a ZWJ, a rune joins the same cluster only when
// it is Extended_Pictographic itself (GB11) or an Extend, ZWJ or SpacingMark
// rune (GB9, GB9a); the second probe, after a letter, rules the latter out.
func isExtendedPictographic(r rune) bool {
	if r < 0xA9 { // the first Extended_Pictographic code point is U+00A9
		return false
	}
	zwj, s := string(rune(0x200D)), string(r)
	return uniseg.GraphemeClusterCount(string(rune(0x1F600))+zwj+s) == 1 &&
		uniseg.GraphemeClusterCount("a"+zwj+s) == 2
}

// isForbiddenEmoji reports whether r is an emoji: an Extended_Pictographic
// rune not on the allowlist, a regional indicator (flag halves), the emoji
// presentation selector, or the keycap combiner.
func isForbiddenEmoji(r rune) bool {
	switch {
	case emojiAllowlist[r]:
		return false
	case r == 0xFE0F || r == 0x20E3:
		return true
	case r >= 0x1F1E6 && r <= 0x1F1FF:
		return true
	}
	return isExtendedPictographic(r)
}

// checkNoEmojiInText reports every forbidden emoji rune in content.
func checkNoEmojiInText(relPath, content string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	var violations []archViolation
	line := 1
	for _, r := range content {
		if r == '\n' {
			line++
			continue
		}
		if isForbiddenEmoji(r) {
			violations = append(violations, archViolation{
				Gate:   "no-emoji",
				Path:   slashPath,
				Line:   line,
				Detail: "forbidden emoji/pictograph rune " + strconv.QuoteRuneToASCII(r),
			})
		}
	}
	return violations
}

// checkNoEscapedEmojiInGoLiterals decodes every string and rune literal of a
// non-test file and reports emoji that the source spells as escapes (raw emoji
// are already reported by checkNoEmojiInText). Test files are left out: they
// feed escaped emoji to the code that measures and sanitizes them.
func checkNoEscapedEmojiInGoLiterals(fset *token.FileSet, file *ast.File, relPath string) []archViolation {
	slashPath := filepath.ToSlash(relPath)
	if strings.HasSuffix(slashPath, "_test.go") {
		return nil
	}
	var violations []archViolation
	asRune := runeLiterals(file)
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok {
			return true
		}
		if r, ok := hexEmoji(lit); ok && (r >= emojiPlane || asRune[lit]) {
			violations = append(violations, archViolation{
				Gate: "no-emoji", Path: slashPath, Line: fset.Position(lit.Pos()).Line,
				Detail: "emoji code point " + strconv.QuoteRuneToASCII(r) + " as a hex number",
			})
		}
		if lit.Kind != token.STRING && lit.Kind != token.CHAR {
			return true
		}
		decoded, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		for _, r := range decoded {
			if isForbiddenEmoji(r) && !strings.ContainsRune(lit.Value, r) {
				violations = append(violations, archViolation{
					Gate:   "no-emoji",
					Path:   slashPath,
					Line:   fset.Position(lit.Pos()).Line,
					Detail: "escaped emoji/pictograph rune " + strconv.QuoteRuneToASCII(r) + " in literal",
				})
			}
		}
		return true
	})
	return violations
}

// checkMigrationSetIntegrity validates the state.db migration set with the
// runtime's own rules and pins every released migration's SQL to its golden
// SHA-256.
func checkMigrationSetIntegrity(migrations []sqlite.Migration, golden map[int]string) []archViolation {
	var violations []archViolation
	report := func(detail string) {
		violations = append(violations, archViolation{Gate: "sqlite-migrations", Path: "state.db", Detail: detail})
	}
	if err := sqlite.ValidateMigrations(migrations); err != nil {
		report(err.Error())
	}
	seen := make(map[int]bool, len(migrations))
	for _, m := range migrations {
		seen[m.Version] = true
		sum := sqlite.Checksum(m.SQL)
		want, released := golden[m.Version]
		switch {
		case !released:
			report("migration v" + strconv.Itoa(m.Version) + " (" + m.Name + ") has no golden checksum; add " +
				strconv.Itoa(m.Version) + `: "` + sum + `" to releasedMigrationSums`)
		case want != sum:
			report("released migration v" + strconv.Itoa(m.Version) + " (" + m.Name + ") was edited (sha256 " + sum +
				", released " + want + "); add a new version instead")
		}
	}
	for v := range golden {
		if !seen[v] {
			report("released migration v" + strconv.Itoa(v) + " was removed")
		}
	}
	return violations
}

// skipRepoDir reports directories the repository gates never scan: hidden
// directories (.git, .claude and similar tool state, but not the root .github,
// which is part of the project) and test fixtures.
func skipRepoDir(root, dir string) bool {
	if dir == root {
		return false
	}
	name := filepath.Base(dir)
	return strings.HasPrefix(name, ".") && dir != filepath.Join(root, ".github") || name == "testdata"
}

// isLocalOutput reports what the root's plans and bin hold besides code: local
// notes and build output, no part of the repository. A Go file there is code
// like any other, since ./... matches it.
func isLocalOutput(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	top, _, below := strings.Cut(filepath.ToSlash(rel), "/")
	return err == nil && below && (top == "plans" || top == "bin") && filepath.Ext(p) != ".go"
}

// repositoryScan is what the architecture gates found in one tree.
type repositoryScan struct {
	goroutines       goroutineScan
	violations       []archViolation
	wallClockScanned []string
	prefixBuilderIn  string
}

// add runs every gate that looks at one file.
func (s *repositoryScan) add(fset *token.FileSet, rel, file string, raw []byte) error {
	s.violations = append(s.violations, checkNoEmojiInFile(rel, raw)...)
	if filepath.Ext(rel) != ".go" {
		return nil
	}
	parsed, err := parser.ParseFile(fset, file, raw, parser.ParseComments)
	if err != nil {
		return err
	}
	s.violations = append(s.violations, checkNoEscapedEmojiInGoLiterals(fset, parsed, rel)...)
	s.violations = append(s.violations, checkGoPackageLayout(rel)...)
	s.violations = append(s.violations, checkBuildConstraints(fset, parsed, rel)...)
	s.violations = append(s.violations, checkNoCgo(fset, parsed, rel)...)
	s.violations = append(s.violations, checkNoDirectTerminalOutput(fset, parsed, rel)...)
	s.violations = append(s.violations, checkLayerImports(fset, parsed, rel)...)
	s.goroutines.add(fset, parsed, rel)
	wallClock, scanned := checkNoWallClockInFrozenPrefix(fset, parsed, rel)
	s.violations = append(s.violations, wallClock...)
	if scanned {
		s.wallClockScanned = append(s.wallClockScanned, filepath.ToSlash(rel))
		if declaresFunc(parsed, prefixBuilderFunc) {
			s.prefixBuilderIn = filepath.ToSlash(rel)
		}
	}
	return nil
}

// isRegularFile reports a file, or a link to one. A link to a directory or to
// nothing cannot be read, and reading a named pipe waits for a writer.
func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// scanRepository applies the file gates to everything under root.
func scanRepository(root string) (repositoryScan, error) {
	var scan repositoryScan
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipRepoDir(root, p) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isRegularFile(p) || isLocalOutput(root, p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return scan.add(fset, rel, p, raw)
	})
	scan.violations = append(scan.violations, scan.goroutines.unrecovered()...)
	return scan, err
}

func TestArchitectureGatesOnRepository(t *testing.T) {
	t.Parallel()

	scan, err := scanRepository(repoRootDir(t))
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	if scan.prefixBuilderIn == "" {
		t.Errorf("wall-clock gate scanned %v but none declares %s; the gate no longer covers the frozen prefix builder",
			scan.wallClockScanned, prefixBuilderFunc)
	}

	violations := append(scan.violations, checkMigrationSetIntegrity(allStateMigrations(), releasedMigrationSums)...)
	for _, v := range checkMigrationSetIntegrity(fleet.Migrations(), releasedFleetMigrationSums) {
		v.Path = "fleet.db"
		violations = append(violations, v)
	}

	for _, v := range violations {
		t.Errorf("[%s] %s:%d: %s", v.Gate, v.Path, v.Line, v.Detail)
	}
}

// A gate the walk no longer calls finds nothing, which looks like a clean tree.
func TestRepositoryScanRunsEveryFileGate(t *testing.T) {
	t.Parallel()

	rocket := string(rune(0x1F680))
	dir := t.TempDir()
	for name, content := range map[string]string{
		"notes.md":                "go " + rocket,
		"internal/p/escaped.go":   "package p\n\nvar a = \"\\U0001F680\"\n",
		"pkg/layout.go":           "package pkg\n",
		"internal/p/tag.go":       "//go:build ignore\n\npackage p\n",
		"internal/p/cgo.go":       "package p\n\nimport \"C\"\n",
		"internal/p/terminal.go":  "package p\n\nimport \"os\"\n\nvar _ = os.Stdout\n",
		"internal/p/started.go":   "package p\n\nfunc start() { go func() {}() }\n",
		"internal/crash/layer.go": "package crash\n\nimport _ \"github.com/OplaTech-Studio/kode/internal/ui\"\n",
		"internal/agent/clock.go": "package agent\n\nimport \"time\"\n\nvar now = time.Now\n",
		// A package under the root's local directories ships like any other;
		// the notes and build output beside it are no part of the repository.
		"plans/warm/warm.go": "package warm\n\nimport \"os\"\n\nvar _ = os.Stdout\n",
		"bin/warm/warm.go":   "package warm\n",
		"plans/notes.md":     "go " + rocket,
		"bin/kode":           "go " + rocket,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan, err := scanRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range scan.violations {
		got = append(got, v.Gate+" "+v.Path)
	}
	slices.Sort(got)
	want := []string{
		"build-tag internal/p/tag.go",
		"flat-internal-layout bin/warm/warm.go",
		"flat-internal-layout pkg/layout.go",
		"flat-internal-layout plans/warm/warm.go",
		"foundation-purity internal/crash/layer.go",
		"goroutine-recover internal/p/started.go",
		"no-cgo internal/p/cgo.go",
		"no-direct-terminal-io internal/p/terminal.go",
		"no-emoji internal/p/escaped.go",
		"no-emoji notes.md",
		"prompt-cache-invariance internal/agent/clock.go",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("violations = %q, want %q", got, want)
	}
}

// A link to a directory, a dangling link, a named pipe and a log are things a
// working tree picks up; none of them is a file of the repository to read.
func TestRepositoryWalksReadOnlyFilesOfTheRepository(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pkg := filepath.Join(dir, "internal", "p")
	if err := os.MkdirAll(pkg, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "a.go"), []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trace.log"), []byte(string(rune(0x1F680))), 0o600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"current": "internal", "result": "gone", "internal/p/gone.go": "gone.go.orig"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"pipe", "internal/p/pipe.go"} {
		if err := syscall.Mkfifo(filepath.Join(dir, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan, err := scanRepository(dir)
	if err != nil || len(scan.violations) != 0 {
		t.Fatalf("scanRepository = %v, violations %+v", err, scan.violations)
	}
	sources, err := readGoSources(dir, token.NewFileSet())
	if err != nil || len(sources) != 1 {
		t.Fatalf("readGoSources = %v, %d sources, want a.go alone", err, len(sources))
	}
}

// ordinaryFileAccess opens and writes without reaching the terminal.
const ordinaryFileAccess = `package tools
import (
	"os"
	"syscall"
	_ "log/slog"
)
func ok(fd int, b []byte) { f, _ := os.Open("notes.txt"); _ = f; _, _ = syscall.Write(fd, b); _, _ = syscall.Write(7, b) }
var sink, tmp = "/dev/" + "null", "/dev" + "/shm"
func raw(fd uintptr) { _, _, _ = syscall.Syscall(syscall.SYS_WRITE, fd, 0, 0) }
func query() { _, _, _ = syscall.Syscall(444, 0, 0, 1) }
`

// terminalCases each reach the terminal from a package that may not.
var terminalCases = []struct {
	name string
	src  string
}{
	{"os.Stderr", `import "os"
func leak() { _, _ = os.Stderr.WriteString("boom") }`},
	{"aliased os", `import xos "os"
func leak() { _, _ = xos.Stdout.WriteString("boom") }`},
	{"dot-imported os", `import . "os"
func leak() { _, _ = Stdout.WriteString("boom") }`},
	{"os.NewFile on fd 1", `import "os"
func leak() { _, _ = os.NewFile(1, "out").WriteString("boom") }`},
	{"os.NewFile method value", `import "os"
var mk = os.NewFile`},
	{"os.OpenFile of /dev/tty", `import "os"
func leak() { f, _ := os.OpenFile("/dev/tty", os.O_WRONLY, 0); _ = f }`},
	{"os.Open of /dev/stderr", `import "os"
func leak() { f, _ := os.Open("/dev/stderr"); _ = f }`},
	{"syscall.Write to fd 2", `import "syscall"
func leak() { _, _ = syscall.Write(2, []byte("boom")) }`},
	{"syscall.Stdout", `import "syscall"
var fd = syscall.Stdout`},
	{"unix.Write to fd 1", `import "golang.org/x/sys/unix"
func leak() { _, _ = unix.Write(int(1), []byte("boom")) }`},
	{"unix.Stderr", `import sys "golang.org/x/sys/unix"
var fd = sys.Stderr`},
	{"println builtin", `func leak() { println("boom") }`},
	{"print builtin", `func leak() { print("boom") }`},
	{"log.Default", `import "log"
func leak() { log.Default().Print("boom") }`},
	{"aliased log.Printf", `import stdlog "log"
func leak() { stdlog.Printf("boom") }`},
	{"a device path joined from parts", `import "path/filepath"
var tty = filepath.Join("/dev", "tty")`},
	{"a device path concatenated", `const errDevice = "/dev/" + "stderr"`},
	{"a raw system call on fd 2", `import "syscall"
func leak() { _, _, _ = syscall.Syscall(syscall.SYS_WRITE, 2, 0, 0) }`},
	{"a raw unix system call on fd 1", `import "golang.org/x/sys/unix"
func leak() { _, _, _ = unix.RawSyscall(unix.SYS_WRITE, 1, 0, 0) }`},
	{"slog package-level output", `import "log/slog"
func leak() { slog.Info("boom") }`},
	{"slog component logger on the default", `import "log/slog"
var log = slog.With("part", "x")`},
	{"zap production logger", `import "go.uber.org/zap"
func leak() { l, _ := zap.NewProduction(); l.Info("boom") }`},
	{"zap development logger", `import "go.uber.org/zap"
func leak() { l, _ := zap.NewDevelopment(); l.Info("boom") }`},
	{"zap example logger", `import "go.uber.org/zap"
func leak() { zap.NewExample().Info("boom") }`},
	{"zap production config", `import "go.uber.org/zap"
func leak() { _ = zap.NewProductionConfig() }`},
	{"zap development config", `import z "go.uber.org/zap"
func leak() { _ = z.NewDevelopmentConfig() }`},
	{"zap logger built from a config", `import "go.uber.org/zap"
func leak() { _, _ = zap.Config{OutputPaths: []string{"stderr"}}.Build() }`},
	{"zap sink opened by name", `import "go.uber.org/zap"
func leak() { _, _, _ = zap.Open("stderr") }`},
	{"aliased fmt.Println", `import f "fmt"
func leak() { f.Println("boom") }`},
}

// TestArchitectureGatesRejectViolations is the negative gate test suite: it feeds
// synthetic rule violations into each gate to prove that no gate silently passes
// broken code.
func TestArchitectureGatesRejectViolations(t *testing.T) {
	t.Parallel()

	parseFixture := func(t *testing.T, relPath, src string) (*token.FileSet, *ast.File) {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, relPath, src, 0)
		if err != nil {
			t.Fatalf("parse fixture %s: %v", relPath, err)
		}
		return fset, f
	}
	gates := func(vs []archViolation) []string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = v.Gate
		}
		return out
	}

	for _, tc := range terminalCases {
		t.Run("terminal gate rejects "+tc.name, func(t *testing.T) {
			t.Parallel()
			fset, f := parseFixture(t, "internal/tools/bad.go", "package tools\n"+tc.src+"\n")
			got := checkNoDirectTerminalOutput(fset, f, "internal/tools/bad.go")
			if len(got) == 0 || got[0].Gate != "no-direct-terminal-io" {
				t.Fatalf("expected no-direct-terminal-io violation, got %+v", got)
			}
		})
	}

	t.Run("terminal gate permits internal/ui, non-terminal files and blank imports", func(t *testing.T) {
		t.Parallel()
		fset, f := parseFixture(t, "internal/ui/ok.go", "package ui\nimport \"os\"\nvar _ = os.Stdout\n")
		if got := checkNoDirectTerminalOutput(fset, f, "internal/ui/ok.go"); len(got) != 0 {
			t.Fatalf("internal/ui should be allowed to reference os.Stdout, got %+v", got)
		}
		fset, f = parseFixture(t, "internal/tools/ok.go", ordinaryFileAccess)
		if got := checkNoDirectTerminalOutput(fset, f, "internal/tools/ok.go"); len(got) != 0 {
			t.Fatalf("ordinary file and fd access must pass, got %+v", got)
		}
	})

	t.Run("rejects foundation package importing higher-level internal package", func(t *testing.T) {
		t.Parallel()
		for _, rel := range []string{"internal/config/bad.go", "internal/crash/bad.go"} {
			fset, f := parseFixture(t, rel, "package x\nimport _ \"github.com/OplaTech-Studio/kode/internal/ui\"\n")
			got := checkLayerImports(fset, f, rel)
			if len(got) != 1 || got[0].Gate != "foundation-purity" {
				t.Fatalf("%s: expected foundation-purity violation, got %+v", rel, got)
			}
		}
	})

	t.Run("rejects internal package importing cmd/kode", func(t *testing.T) {
		t.Parallel()
		fset, f := parseFixture(t, "internal/slash/bad.go", "package slash\nimport _ \"github.com/OplaTech-Studio/kode/cmd/kode\"\n")
		got := checkLayerImports(fset, f, "internal/slash/bad.go")
		if len(got) != 1 || got[0].Gate != "no-internal-to-cmd-import" {
			t.Fatalf("expected no-internal-to-cmd-import violation, got %+v", got)
		}
	})

	t.Run("layout gate rejects nested, test-only and out-of-tree packages", func(t *testing.T) {
		t.Parallel()
		for _, rel := range []string{
			"internal/platform/sub/bad.go",
			"internal/platform/sub/bad_test.go",
			"internal/tools/mcp/client.go",
			"pkg/util/util.go",
			"cmd/other/main.go",
			"root.go",
		} {
			got := checkGoPackageLayout(rel)
			if len(got) != 1 || got[0].Gate != "flat-internal-layout" {
				t.Fatalf("%s: expected flat-internal-layout violation, got %+v", rel, got)
			}
		}
		for _, rel := range []string{"cmd/kode/main_test.go", "internal/agent/loop_test.go", "internal/llm/openai/stream.go"} {
			if got := checkGoPackageLayout(rel); len(got) != 0 {
				t.Fatalf("%s: expected no violation, got %+v", rel, got)
			}
		}
	})

	t.Run("repository walk skips hidden directories and fixtures", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{".claude", ".git", ".venv", "testdata", "internal/testdata"} {
			if !skipRepoDir("/repo", filepath.Join("/repo", name)) {
				t.Errorf("skipRepoDir(%q) = false, want true", name)
			}
		}
		for _, name := range []string{"", "internal", "docs", "application-config", "cmd", "plans", "bin", ".github"} {
			if skipRepoDir("/repo", filepath.Join("/repo", name)) {
				t.Errorf("skipRepoDir(%q) = true, want false", name)
			}
		}
	})

	wallClockCases := []struct {
		name string
		rel  string
		src  string
	}{
		{"time.Now in prompt.go", "internal/agent/prompt.go", `import "time"
func BuildPrefix() string { return time.Now().String() }`},
		{"aliased time", "internal/agent/prompt.go", `import clock "time"
func BuildPrefix() string { return clock.Now().String() }`},
		{"dot-imported time", "internal/agent/prompt.go", `import . "time"
func BuildPrefix() string { return Now().String() }`},
		{"time.Since in a helper file", "internal/agent/prompt_meta.go", `import "time"
var start time.Time
func age() string { return time.Since(start).String() }`},
		{"time.Until in another agent file", "internal/agent/loop.go", `import "time"
var deadline time.Time
func left() time.Duration { return time.Until(deadline) }`},
		{"time.Now method value", "internal/agent/helpers.go", `import "time"
var nowFn = time.Now`},
	}
	for _, tc := range wallClockCases {
		t.Run("wall-clock gate rejects "+tc.name, func(t *testing.T) {
			t.Parallel()
			fset, f := parseFixture(t, tc.rel, "package agent\n"+tc.src+"\n")
			got, scanned := checkNoWallClockInFrozenPrefix(fset, f, tc.rel)
			if !scanned || len(got) == 0 || got[0].Gate != "prompt-cache-invariance" {
				t.Fatalf("expected prompt-cache-invariance violation, got scanned=%v %+v", scanned, got)
			}
		})
	}

	t.Run("wall-clock gate scope and prefix builder detection", func(t *testing.T) {
		t.Parallel()
		fset, f := parseFixture(t, "internal/agent/prompt_test.go", "package agent\nimport \"time\"\nvar _ = time.Now\n")
		if got, scanned := checkNoWallClockInFrozenPrefix(fset, f, "internal/agent/prompt_test.go"); scanned || len(got) != 0 {
			t.Fatalf("test files are out of scope, got scanned=%v %+v", scanned, got)
		}
		fset, f = parseFixture(t, "internal/agent/x.go", "package agent\nimport \"time\"\nvar d = time.Second\nfunc CapturePrefixSnapshot() {}\n")
		got, scanned := checkNoWallClockInFrozenPrefix(fset, f, "internal/agent/x.go")
		if !scanned || len(got) != 0 || !declaresFunc(f, prefixBuilderFunc) {
			t.Fatalf("durations are allowed and the builder must be found, got scanned=%v %+v", scanned, got)
		}
	})

	t.Run("emoji gate rejects pictographs, flags, presentation selectors and escapes", func(t *testing.T) {
		t.Parallel()
		for _, r := range []rune{
			0x1F680,          // rocket
			0x2705,           // white heavy check mark
			0x2B50,           // white medium star
			0x231B,           // hourglass
			0x2764,           // heavy black heart
			0x1F1FB, 0x1F1F3, // regional indicators (a flag)
			0xFE0F, // emoji presentation selector
		} {
			got := checkNoEmojiInText("docs/bad.md", "x "+string(r))
			if len(got) != 1 || got[0].Gate != "no-emoji" {
				t.Fatalf("expected one no-emoji violation for %U, got %+v", r, got)
			}
		}
		got := checkNoEmojiInText("docs/bad.md", "a "+string(rune(0x1F680))+"\nb\nc "+string(rune(0x2B50)))
		if len(got) != 2 || got[0].Line != 1 || got[1].Line != 3 {
			t.Fatalf("expected every hit reported with its line, got %+v", got)
		}

		fset, f := parseFixture(t, "internal/ui/bad.go", "package ui\nvar a = \"launch \\U0001F680\"\nvar b = '\\u2b50'\nvar c = `\\U0001F680`\n")
		got = checkNoEscapedEmojiInGoLiterals(fset, f, "internal/ui/bad.go")
		if len(got) != 2 || got[0].Line != 2 || got[1].Line != 3 {
			t.Fatalf("expected escaped emoji in the interpreted string and rune literal only, got %+v", got)
		}
	})

	t.Run("emoji gate permits monochrome symbols kode prints", func(t *testing.T) {
		t.Parallel()
		sample := "x"
		for r := range emojiAllowlist {
			sample += string(r)
		}
		sample += string(rune(0x2713)) + string(rune(0x2717)) + string(rune(0x276F)) + string(rune(0x00B7)) + string(rune(0x2014))
		if got := checkNoEmojiInText("internal/ui/ok.go", sample); len(got) != 0 {
			t.Fatalf("monochrome symbols must be permitted, got %+v", got)
		}
	})

	validV1 := sqlite.Migration{Version: 1, Name: "a", SQL: "CREATE TABLE a (id INT);"}
	golden := map[int]string{1: sqlite.Checksum(validV1.SQL)}
	migrationCases := []struct {
		name   string
		set    []sqlite.Migration
		golden map[int]string
	}{
		{"duplicate version", []sqlite.Migration{validV1, {Version: 1, Name: "b", SQL: "CREATE TABLE b (id INT);"}}, golden},
		{"zero version", []sqlite.Migration{validV1, {Version: 0, Name: "z", SQL: "SELECT 1;"}}, golden},
		{"negative version", []sqlite.Migration{validV1, {Version: -1, Name: "z", SQL: "SELECT 1;"}}, golden},
		{"empty SQL", []sqlite.Migration{{Version: 1, Name: "a", SQL: "  "}}, map[int]string{1: sqlite.Checksum("  ")}},
		{"edited released migration", []sqlite.Migration{{Version: 1, Name: "a", SQL: "CREATE TABLE a (id INT, x TEXT);"}}, golden},
		{"migration without golden sum", []sqlite.Migration{validV1, {Version: 2, Name: "b", SQL: "SELECT 1;"}}, golden},
		{"removed released migration", nil, golden},
	}
	for _, tc := range migrationCases {
		t.Run("migration gate rejects "+tc.name, func(t *testing.T) {
			t.Parallel()
			got := checkMigrationSetIntegrity(tc.set, tc.golden)
			if len(got) == 0 || slices.ContainsFunc(gates(got), func(g string) bool { return g != "sqlite-migrations" }) {
				t.Fatalf("expected sqlite-migrations violations, got %+v", got)
			}
		})
	}
	t.Run("migration gate accepts the pinned set", func(t *testing.T) {
		t.Parallel()
		if got := checkMigrationSetIntegrity([]sqlite.Migration{validV1}, golden); len(got) != 0 {
			t.Fatalf("expected no violation, got %+v", got)
		}
	})
}

// maxPackageInitBytes is what one package of kode may allocate before main. The
// patterns of internal/memory alone once took 2 MB and half of the start.
const maxPackageInitBytes = 512 << 10

// TestPackagesInitializeLittle counts what the time of a start hides on a busy
// machine: regular expressions and tables that are made in every process, and
// that few of them use.
func TestPackagesInitializeLittle(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "--version")
	cmd.Env = append(os.Environ(), execMainEnv+"=1", "GORACE=atexit_sleep_ms=0", "GODEBUG=inittrace=1")
	var trace bytes.Buffer
	cmd.Stderr = &trace
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec kode --version = %v, %s", err, trace.String())
	}
	packages := regexp.MustCompile(`(?m)^init (\S+/kode/\S+) .* clock, (\d+) bytes`).FindAllStringSubmatch(trace.String(), -1)
	if len(packages) == 0 {
		t.Fatalf("no package of kode in the trace:\n%s", trace.String())
	}
	for _, p := range packages {
		if size, err := strconv.Atoi(p[2]); err != nil || size > maxPackageInitBytes {
			t.Errorf("%s allocates %s bytes before main, more than %d; make it on first use", p[1], p[2], maxPackageInitBytes)
		}
	}
}

// TestStartupLatencyAndLazyInitGate keeps startup lazy and fast. It checks
// that newApp opens neither state.db nor kode.log, then times two real paths:
// runApp in -p mode through config load, tool wiring and one model turn
// against a local SSE server, and a fresh process printing --version (process
// start plus every package's init). Both run in an already-warm test process
// with a warm file cache, so they are not cold-start numbers. The budget is
// compared with the fastest of the runs: noise from a loaded machine (a shared
// CI runner, -race) only ever adds time, while a real regression in startup
// raises every run, the fastest included. All runs and the median are logged.
func TestStartupLatencyAndLazyInitGate(t *testing.T) {
	// Not parallel: it measures wall-clock time, and competing with the other
	// tests of the package (the integration suite above all) for CPU would
	// time the scheduler instead of kode's startup.

	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"ok"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
			`data: [DONE]`,
		}
	})
	writeTestProviderConfig(t, homeDir, srv.URL)

	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	if _, err := os.Stat(inst.Workspace.StateDBPath); err == nil {
		t.Errorf("state.db was eagerly opened during startup")
	}
	if _, err := os.Stat(inst.Workspace.LogFilePath); err == nil {
		t.Errorf("kode.log was eagerly created during startup")
	}
	_ = inst.Close()

	median := func(ds []time.Duration) time.Duration {
		slices.Sort(ds)
		return ds[len(ds)/2]
	}

	// A busy machine gets more tries: none of them passes when kode is slow.
	const runs, tries = 5, 40
	more := func(took []time.Duration, budget time.Duration) bool {
		return len(took) < runs || len(took) < tries && slices.Min(took) > budget
	}
	var printRuns []time.Duration
	for more(printRuns, printPathBudget) {
		var out bytes.Buffer
		start := time.Now()
		err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi"},
			strings.NewReader(""), &out, &bytes.Buffer{})
		printRuns = append(printRuns, time.Since(start))
		if err != nil || strings.TrimSpace(out.String()) != "ok" {
			t.Fatalf("runApp -p = %v, output %q", err, out.String())
		}
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	// The first exec is not timed: macOS assesses a freshly linked binary on
	// its first launch, which takes most of a second and is not kode's cost.
	// Under -race the runtime sleeps 1 s at exit unless atexit_sleep_ms is 0.
	var execRuns []time.Duration
	for i := 0; more(execRuns, execVersionBudget); i++ {
		cmd := exec.CommandContext(t.Context(), self, "--version")
		cmd.Env = append(os.Environ(), execMainEnv+"=1", "GORACE=atexit_sleep_ms=0")
		start := time.Now()
		out, err := cmd.Output()
		if i > 0 {
			execRuns = append(execRuns, time.Since(start))
		}
		if err != nil || !strings.HasPrefix(string(out), "kode ") {
			t.Fatalf("exec kode --version = %v, output %q", err, out)
		}
	}

	printMin, execMin := slices.Min(printRuns), slices.Min(execRuns)
	t.Logf("runApp -p: %v (median %v); exec --version: %v (median %v)", printRuns, median(printRuns), execRuns, median(execRuns))
	if printMin > printPathBudget {
		t.Errorf("runApp -p fastest of %d runs = %v, exceeds the %v budget", len(printRuns), printMin, printPathBudget)
	}
	if execMin > execVersionBudget {
		t.Errorf("exec --version fastest of %d runs = %v, exceeds the %v budget", len(execRuns), execMin, execVersionBudget)
	}
}

const (
	printPathBudget   = 150 * time.Millisecond
	execVersionBudget = 150 * time.Millisecond
)
