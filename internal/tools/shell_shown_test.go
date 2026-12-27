package tools_test

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		prints        string // the text of the file when empty
		changes       bool   // another program writes the file while the command runs
		refused       bool
	}{
		{name: "sed", command: "sed -n '1,3p' sub/a.go"},
		{name: "cat after a cd", command: "cd sub && cat a.go && go version"},
		{name: "only counted", command: "grep -c one sub/a.go", refused: true},
		{name: "changed meanwhile", command: "cat sub/a.go", changes: true, refused: true},
		{name: "another file", command: "cat sub/b.go", refused: true},
		{name: "grep with the number of the line", command: "grep -n one sub/a.go", prints: "3:var one = 1\n"},
		{name: "nothing found", command: "grep -n two sub/a.go; echo done", prints: "done\n", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
			file := filepath.Join(env.ws.WorktreeRoot, "sub", "a.go")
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

			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command}))
			if err != nil || out.IsError {
				t.Fatalf("bash: %+v %v", out, err)
			}
			if tc.name == "sed" && !strings.Contains(out.Content, "rules of sub") {
				t.Errorf("the rules of the directory are missing: %q", out.Content)
			}
			out, err = reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{
				"path": "sub/a.go", "old_text": "var one = 1", "new_text": "var one = 11",
			}))
			if err != nil || out.IsError != tc.refused {
				t.Errorf("edit refused = %v, want %v: %+v %v", out.IsError, tc.refused, out, err)
			}
		})
	}
}

// What a tool prints about a place that the sandbox closes does not say what to do.
func TestClosedPlacesAreExplained(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, gap, want string
	}{
		{"a sandbox in the sandbox", "sandbox-exec: sandbox_apply: Operation not permitted\n", "", "--disable-sandbox"},
		{"the closed root of the project", "mkdir: cannot create directory 'dist2': Permission denied\n", "no mounts", "write_file first"},
		{"an open root", "mkdir: cannot create directory 'src/x': Permission denied\n", "", ""},
		{"another error", "main.go:3: undefined: x\n", "no mounts", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return tc.gap }}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					return procgroup.Result{ExitCode: 1, Stderr: []byte(tc.stderr)}, nil
				}
			})
			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "go version"}))
			if err != nil || !strings.Contains(out.Content, tc.want) || tc.want == "" && strings.Contains(out.Content, "[") {
				t.Errorf("%+v %v", out, err)
			}
		})
	}
}
