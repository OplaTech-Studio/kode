package tools_test

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A file that a command has shown is read, unless it changed meanwhile.
func TestAFileShownByACommandMayBeEdited(t *testing.T) {
	const text = "package a\n\nvar one = 1\n"
	for _, tc := range []struct {
		name, command string
		file          string // sub/a.go when empty
		prints        string // the text of the file when empty
		changes       bool   // another program writes the file while the command runs
		refused       bool
	}{
		{name: "sed", command: "sed -n '1,3p' sub/a.go"},
		{name: "cat after a cd", command: "cd sub && cat a.go && go version"},
		{name: "a loop over a pattern", command: `for f in sub/a*.go; do echo "== $f"; cat -n "$f"; done`, prints: "== sub/a.go\n     1\tpackage a\n     2\t\n     3\tvar one = 1\n"},
		{name: "a pattern", command: "cat sub/a*"},
		{name: "a pattern with its whole path", command: "cat ROOT/sub/a*.go"},
		{name: "a long loop", command: `for f in sub/a*.go; do cat "$f"; done`, prints: strings.Repeat("other\n", 900) + "package a\n\nvar one = 1\n"},
		{name: "a name with brackets", command: "cat 'app/[id]/page.go'", file: "app/[id]/page.go"},
		{name: "a loop over the other file", command: `for f in sub/b*.go; do cat "$f"; done`, refused: true},
		{name: "only counted", command: "grep -c one sub/a.go", refused: true},
		{name: "changed meanwhile", command: "cat sub/a.go", changes: true, refused: true},
		{name: "another file", command: "cat sub/b.go", refused: true},
		{name: "grep with the number of the line", command: "grep -n one sub/a.go", prints: "3:var one = 1\n"},
		{name: "only the other file", command: "cat sub/b.go sub/a.go | head -2", prints: "package a\n", refused: true},
		{name: "a part of a line", command: "sed -n '1,3p' sub/a.go", prints: "one = 1\n", refused: true},
		{name: "nothing found", command: "grep -n two sub/a.go; echo done", prints: "done\n", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
			name := cmp.Or(tc.file, "sub/a.go")
			file := filepath.Join(env.ws.WorktreeRoot, name)
			write := func(path, s string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(file, text)
			write(filepath.Join(env.ws.WorktreeRoot, "sub", "b.go"), text)
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
				o.SubdirRules = func(_ context.Context, dir string) string { return "rules of " + dir }
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					if tc.changes {
						write(file, text+"var two = 2\n")
					}
					return procgroup.Result{Stdout: []byte(cmp.Or(tc.prints, text))}, nil
				}
			})

			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": strings.ReplaceAll(tc.command, "ROOT", env.ws.WorktreeRoot)}))
			if err != nil || out.IsError {
				t.Fatalf("bash: %+v %v", out, err)
			}
			if tc.name == "sed" && !strings.Contains(out.Content, "rules of sub") {
				t.Errorf("the rules of the directory are missing: %q", out.Content)
			}
			out, err = reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{
				"path": name, "old_text": "var one = 1", "new_text": "var one = 11",
			}))
			if err != nil || out.IsError != tc.refused {
				t.Errorf("edit refused = %v, want %v: %+v %v", out.IsError, tc.refused, out, err)
			}
		})
	}
}

// A file that the agent knew stays known when its own command rewrites it; what
// another program changes meanwhile, or changed before, is to be read again.
func TestAFileRewrittenByAnOwnCommandStaysKnown(t *testing.T) {
	const text = "package a\n\nvar one = 1\n"
	for _, tc := range []struct {
		name, command string
		changedBefore bool
		later         time.Duration // when the file changes, after the start
		refused       bool
	}{
		{name: "sed", command: "sed -i '' 's/two/2/' sub/a.go"},
		{name: "perl", command: "perl -0pi -e 's/two/2/' sub/a.go"},
		{name: "options of sed in one word", command: "sed -Ei 's/two/2/' sub/a.go"},
		{name: "a copy", command: "cp sub/b.go sub/a.go"},
		{name: "one that looks for it", command: "ls sub/a.go | grep a", refused: true},
		{name: "a formatter, then the tests", command: "gofmt -w sub/a.go && go test ./sub"},
		{name: "a script", command: "python3 - <<'EOF'\np=open('a.go').read()\nopen('a.go','w').write(p)\nEOF"},
		{name: "a redirection", command: "echo '// end' >> sub/a.go"},
		{name: "the user saves it while the tests run", command: "gofmt -w sub/a.go && go test ./sub", later: 10 * time.Second, refused: true},
		{name: "a command that only reads", command: "go vet sub/a.go 2>&1", refused: true},
		{name: "another file", command: "gofmt -w sub/b.go", refused: true},
		{name: "changed by somebody before", command: "gofmt -w sub/a.go", changedBefore: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
			file := filepath.Join(env.ws.WorktreeRoot, "sub", "a.go")
			write := func(s string) {
				t.Helper()
				if err := os.WriteFile(file, []byte(s), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			write(text)
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					write(text + "var two = 2\n")
					at := time.Now().Add(tc.later)
					return procgroup.Result{}, os.Chtimes(file, at, at)
				}
			})
			if out := readFile(t, reg, map[string]any{"path": "sub/a.go"}); out.IsError {
				t.Fatalf("read_file: %+v", out)
			}
			if tc.changedBefore {
				write(text + "var three = 3\n")
			}
			if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command})); err != nil || out.IsError {
				t.Fatalf("bash: %+v %v", out, err)
			}
			out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": "sub/a.go", "content": "package a\n"}))
			if err != nil || out.IsError != tc.refused {
				t.Errorf("write refused = %v, want %v: %+v %v", out.IsError, tc.refused, out, err)
			}
		})
	}
}

// What a tool prints about a place that the sandbox closes does not say what to do.
func TestClosedPlacesAreExplained(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, gap, want string
		exit                    int
		command                 string
	}{
		{"a sandbox in the sandbox", "sandbox-exec: sandbox_apply: Operation not permitted\n", "", "--disable-sandbox", 1, "go version"},
		{"LibreOffice", "", "", "LibreOffice", 1, "soffice --headless --convert-to pdf a.docx"},
		{"a file that LibreOffice cannot convert", "Error: /w/a.docx was not converted to zzz: no output filter\n", "", "", 1, "soffice --headless --convert-to zzz a.docx"},
		{"no LibreOffice", "sh: soffice: command not found\n", "", "", 127, "soffice --version"},
		{"LibreOffice that worked", "", "", "", 0, "soffice --version"},
		{"the closed root behind a pipe", "npm error Error: EACCES: permission denied, mkdir 'ROOT/deps'\n", "no mounts", "write_file first", 0, "go version 2>&1 | tail"},
		{"another directory behind a pipe", "npm error Error: EACCES: permission denied, mkdir 'ROOT/a/deps'\n", "no mounts", "", 0, "go version 2>&1 | tail"},
		{"the closed root of the project", "mkdir: cannot create directory 'dist2': Permission denied\n", "no mounts", "write_file first", 1, "go version"},
		{"an open root", "mkdir: cannot create directory 'src/x': Permission denied\n", "", "", 1, "go version"},
		{"another error", "main.go:3: undefined: x\n", "no mounts", "", 1, "go version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return tc.gap }}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{ExitCode: tc.exit, Stderr: []byte(strings.ReplaceAll(tc.stderr, "ROOT", env.ws.WorktreeRoot))}, nil
				}
			})
			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command}))
			if err != nil || !strings.Contains(out.Content, tc.want) || tc.want == "" && strings.Contains(out.Content, "[") {
				t.Errorf("%+v %v", out, err)
			}
		})
	}
}
