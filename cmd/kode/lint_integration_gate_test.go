//go:build integration

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// lintModule runs the repository's linter and config over a throwaway module
// that has the repository's module path, and returns the report.
func lintModule(t *testing.T, files map[string]string) string {
	t.Helper()
	find := exec.CommandContext(t.Context(), "go", "tool", "-n", "golangci-lint")
	find.Dir = repoRootDir(t)
	bin, err := find.Output()
	if err != nil {
		t.Fatalf("locate golangci-lint: %v", err)
	}
	files[golangciConfigPath] = readRepoFile(t, golangciConfigPath)
	cmd := exec.CommandContext(t.Context(), strings.TrimSpace(string(bin)), "run", "--config", golangciConfigPath,
		"--allow-parallel-runners", "--max-issues-per-linter=0", "--max-same-issues=0", "./...")
	cmd.Dir = writeTree(t, files)
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	out, err := cmd.CombinedOutput()
	// Exit status 1 means findings; anything else is the linter not running.
	if exit := (*exec.ExitError)(nil); err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		t.Fatalf("golangci-lint: %v\n%s", err, out)
	}
	return string(out)
}

// reported says whether one finding line names both the file and the text.
func reported(report, file, text string) bool {
	for line := range strings.SplitSeq(report, "\n") {
		if strings.Contains(line, file+":") && strings.Contains(line, text) {
			return true
		}
	}
	return false
}

// An effect with an owning package is rejected everywhere else, under every
// name it goes by, cmd/kode included.
func TestLinterConfigRejectsEffectsOutsideTheirOwner(t *testing.T) {
	t.Parallel()
	report := lintModule(t, map[string]string{
		"go.mod": "module github.com/OplaTech-Studio/kode\n\ngo 1.26\n\n" +
			"require golang.org/x/sys v0.0.0\n\nreplace golang.org/x/sys => ./fakesys\n" +
			"require go.uber.org/zap v0.0.0\n\nreplace go.uber.org/zap => ./fakezap\n",
		"fakezap/go.mod": "module go.uber.org/zap\n\ngo 1.26\n",
		"fakezap/zap.go": "package zap\n\nfunc NewProduction() {}\n\nfunc NewDevelopment() {}\n\nfunc NewExample() {}\n\n" +
			"func NewProductionConfig() {}\n\nfunc NewDevelopmentConfig() {}\n\ntype Config struct{}\n\nfunc Open(...string) {}\n",
		"internal/textutil/loud.go": `package textutil

import (
	"log/slog"

	"go.uber.org/zap"
)

func init() {
	slog.With("part", "x").Info("boom")
	zap.NewProduction()
	zap.NewDevelopment()
	zap.NewExample()
	zap.NewProductionConfig()
	zap.NewDevelopmentConfig()
	_ = zap.Config{}
	zap.Open("stderr")
}
`,
		"fakesys/go.mod":             "module golang.org/x/sys\n\ngo 1.26\n",
		"fakesys/execabs/execabs.go": "package execabs\n\nfunc Command(name string) string { return name }\n",
		"cmd/kode/main.go":           "package main\n\nimport \"context\"\n\nfunc main() { use(context.Background()) }\n\nfunc use(context.Context) {}\n",
		"cmd/kode/effects.go": `package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
)

func init() {
	_ = os.Getenv("A")
	ctx := context.TODO()
	_ = exec.CommandContext(ctx, "git").Run()
	_ = http.DefaultClient
}
`,
		"internal/textutil/env.go": "package textutil\n\nimport \"os\"\n\nfunc init() {\n\t_ = os.ExpandEnv(\"$A\")\n\t_ = os.Setenv(\"A\", \"b\")\n}\n",
		"internal/crash/out.go": `package crash

import (
	"flag"
	"runtime/debug"
	"syscall"
)

func init() {
	debug.PrintStack()
	_, _ = flag.CommandLine.Output().Write(nil)
	_, _ = syscall.Write(2, nil)
}
`,
		"internal/textutil/client.go": `package textutil

import (
	"net/http"

	"golang.org/x/sys/execabs"
)

func init() {
	_ = &http.Client{}
	_ = execabs.Command("git")
}
`,
		"internal/httpclient/client.go": "package httpclient\n\nimport \"net/http\"\n\n" +
			"// New builds the shared client.\nfunc New() *http.Client { return &http.Client{Transport: &http.Transport{}} }\n",
	})

	for _, want := range []struct{ file, text string }{
		{"cmd/kode/effects.go", "`os.Getenv`"},
		{"cmd/kode/effects.go", "`context.TODO`"},
		{"cmd/kode/effects.go", "`exec.CommandContext`"},
		{"cmd/kode/effects.go", "`http.DefaultClient`"},
		{"internal/textutil/env.go", "`os.ExpandEnv`"},
		{"internal/textutil/env.go", "`os.Setenv`"},
		{"internal/crash/out.go", "`debug.PrintStack`"},
		{"internal/crash/out.go", "`syscall.Write`"},
		{"internal/crash/out.go", "import 'flag' is not allowed"},
		{"internal/textutil/client.go", "`http.Client`"},
		{"internal/textutil/client.go", "`execabs.Command`"},
		{"internal/textutil/loud.go", "`slog.With`"},
		{"internal/textutil/loud.go", "`zap.NewProduction`"},
		{"internal/textutil/loud.go", "`zap.NewDevelopment`"},
		{"internal/textutil/loud.go", "`zap.NewExample`"},
		{"internal/textutil/loud.go", "`zap.NewProductionConfig`"},
		{"internal/textutil/loud.go", "`zap.NewDevelopmentConfig`"},
		{"internal/textutil/loud.go", "`zap.Config`"},
		{"internal/textutil/loud.go", "`zap.Open`"},
	} {
		if !reported(report, want.file, want.text) {
			t.Errorf("%s: %s is not reported", want.file, want.text)
		}
	}
	for _, allowed := range []string{"cmd/kode/main.go", "internal/httpclient/client.go"} {
		if reported(report, allowed, "") {
			t.Errorf("%s is the owner of what it does, yet it is reported", allowed)
		}
	}
	if t.Failed() {
		t.Log(report)
	}
}

// Tests use the standard library and hand-written fakes: an assertion or mock
// library is one import away, already in the module's requirements.
func TestLinterConfigRejectsTestLibraries(t *testing.T) {
	t.Parallel()
	report := lintModule(t, map[string]string{
		"go.mod": "module github.com/OplaTech-Studio/kode\n\ngo 1.26\n\n" +
			"require github.com/stretchr/testify v0.0.0\n\nreplace github.com/stretchr/testify => ./faketestify\n",
		"faketestify/go.mod":           "module github.com/stretchr/testify\n\ngo 1.26\n",
		"faketestify/assert/assert.go": "package assert\n\nfunc True(bool) {}\n",
		"internal/textutil/t.go":       "package textutil\n",
		"internal/textutil/t_test.go": "package textutil\n\nimport (\n\t\"testing\"\n\n\t\"github.com/stretchr/testify/assert\"\n)\n\n" +
			"func TestA(t *testing.T) { assert.True(t != nil) }\n",
	})
	const want = "import 'github.com/stretchr/testify/assert' is not allowed from list 'stdlib_testing_only'"
	if !reported(report, "internal/textutil/t_test.go", want) {
		t.Errorf("the assertion library is not reported:\n%s", report)
	}
}

// What the product ships, a test may import: the rule is about testing
// libraries.
func TestLinterConfigAcceptsShippedLibrariesInTests(t *testing.T) {
	t.Parallel()
	report := lintModule(t, map[string]string{
		"go.mod": "module github.com/OplaTech-Studio/kode\n\ngo 1.26\n\n" +
			"require modernc.org/sqlite v0.0.0\n\nreplace modernc.org/sqlite => ./fakesqlite\n" +
			"require mvdan.cc/sh/v3 v3.0.0\n\nreplace mvdan.cc/sh/v3 => ./fakesh\n",
		"fakesqlite/go.mod":      "module modernc.org/sqlite\n\ngo 1.26\n",
		"fakesqlite/sqlite.go":   "package sqlite\n\nfunc Open() {}\n",
		"fakesh/go.mod":          "module mvdan.cc/sh/v3\n\ngo 1.26\n",
		"fakesh/interp/in.go":    "package interp\n\nfunc Run() {}\n",
		"internal/textutil/t.go": "package textutil\n",
		"internal/textutil/t_test.go": "package textutil\n\nimport (\n\t\"testing\"\n\n\t\"modernc.org/sqlite\"\n\t\"mvdan.cc/sh/v3/interp\"\n)\n\n" +
			"func TestA(*testing.T) { sqlite.Open(); interp.Run() }\n",
	})
	if reported(report, "internal/textutil/t_test.go", "stdlib_testing_only") {
		t.Errorf("a shipped library is refused:\n%s", report)
	}
}

// Exporting a function must not excuse a parameter nothing reads. The one
// result that interfaces force to be there, an error that is always nil, stays
// quiet on exported names only.
func TestLinterConfigChecksExportedParameters(t *testing.T) {
	t.Parallel()
	report := lintModule(t, map[string]string{
		"go.mod": "module github.com/OplaTech-Studio/kode\n\ngo 1.26\n",
		"internal/textutil/p.go": `package textutil

import "strings"

// ClipTo never reads its ellipsis.
func ClipTo(s string, n int, ellipsis string) string { return strings.TrimSpace(s[:n]) }

// Store has nothing that can fail.
type Store struct{ open bool }

// Close satisfies io.Closer.
func (s *Store) Close() error { s.open = false; return nil }

func drop(s *Store) error { s.open = false; return nil }

// Drop uses drop.
func Drop(s *Store) {
	if err := drop(s); err != nil {
		panic(err)
	}
}
`,
	})
	if !reported(report, "internal/textutil/p.go", "ClipTo - ellipsis is unused") {
		t.Errorf("the unused parameter of an exported function is not reported")
	}
	if reported(report, "internal/textutil/p.go", "Close - result") {
		t.Errorf("an interface method is reported")
	}
	if !reported(report, "internal/textutil/p.go", "drop - result 0 (error) is always nil") {
		t.Errorf("the exclusion also silences unexported functions")
	}
	if t.Failed() {
		t.Log(report)
	}
}
