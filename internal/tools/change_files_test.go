package tools_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// changeXtoY is the change of every named file from "x\n" to "y\n".
func changeXtoY(rels ...string) []tools.FileChange {
	var out []tools.FileChange
	for _, rel := range rels {
		out = append(out, tools.FileChange{Path: rel, Old: "x\n", New: "y\n"})
	}
	return out
}

func TestChangeFilesIsOneAskedChange(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "default")
	root := env.ws.WorktreeRoot
	for _, rel := range []string{"a", "d/b", "c"} {
		writeWorktreeFile(t, root, rel, "x\n")
	}
	var asked []ui.EditPrompt
	var meanwhile func()
	res := ui.ApprovalResult{Choice: ui.ChoiceNo, Feedback: "not c"}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onEdit: func(p ui.EditPrompt) (ui.ApprovalResult, error) {
			asked = append(asked, p)
			if meanwhile != nil {
				meanwhile()
			}
			return res, nil
		}}
	})
	var told []string
	ctx := tools.WithAgentContext(t.Context(), tools.AgentContext{OnFileChange: func(path string) { told = append(told, path) }})
	change := func() tools.CallOutput {
		out, err := reg.ChangeFiles(ctx, "lsp_edit", "a", changeXtoY("a", "d/b", "c"))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	untouched := treeOf(t, root)
	execToolOK(t, reg, "read_file", map[string]any{"path": "a"})

	if out := change(); !out.UserRejected || !strings.Contains(out.Content, "feedback: not c") {
		t.Errorf("a refused change: %+v", out)
	}
	res = ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}
	meanwhile = func() { writeWorktreeFile(t, root, "c", "saved meanwhile\n") }
	if out := change(); !out.IsError || !strings.Contains(out.Content, "c changed meanwhile, so nothing was written") {
		t.Errorf("a file saved under the dialog: %+v", out)
	}
	writeWorktreeFile(t, root, "c", "x\n")
	if got := treeOf(t, root); !maps.Equal(got, untouched) {
		t.Errorf("the tree is %q, want it untouched", got)
	}
	if len(told) != 0 {
		t.Errorf("reported as changed: %q, want nothing yet", told)
	}
	meanwhile = nil
	if out := change(); out.IsError || !strings.HasPrefix(out.Content, "updated 3 files:\na (+1 -1)\nd/b (+1 -1)\nc (+1 -1)\n") {
		t.Errorf("an approved change: %+v", out)
	}
	if got, want := treeOf(t, root), map[string]string{"a": "600 y\n", "d/b": "600 y\n", "c": "600 y\n"}; !maps.Equal(got, want) || !slices.Equal(told, []string{"a", "d/b", "c"}) {
		t.Errorf("the tree is %q with %q reported, want %q", got, told, want)
	}

	if len(asked) != 3 {
		t.Fatalf("asked %d times, want once for each call", len(asked))
	}
	want := []ui.FileDiff{{Path: "d/b", OldContent: "x\n", NewContent: "y\n"}, {Path: "c", OldContent: "x\n", NewContent: "y\n"}}
	if p := asked[0]; p.Path != "a" || p.OldContent != "x\n" || p.NewContent != "y\n" || !slices.Equal(p.Also, want) {
		t.Errorf("asked about %+v", p)
	}
}

// The agent has seen the new content of the file it named, not of the others.
func TestChangeFilesAndWhatTheAgentHasRead(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	for _, rel := range []string{"a", "b", "c"} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, rel, "x\n")
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
	execToolOK(t, reg, "read_file", map[string]any{"path": "b"})
	if out, err := reg.ChangeFiles(t.Context(), "lsp_edit", "a", changeXtoY("a", "b", "c")); err != nil || out.IsError {
		t.Fatalf("%+v, %v", out, err)
	}
	for rel, refused := range map[string]bool{"a": false, "b": true, "c": true} {
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": rel, "content": "z\n"}))
		if err != nil || out.IsError != refused {
			t.Errorf("write_file %s without another read: refused %v, want %v (%s, %v)", rel, out.IsError, refused, out.Content, err)
		}
	}
}

func TestChangeFilesIsUndoneByRewind(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	for _, rel := range []string{"a", "d/b"} {
		writeWorktreeFile(t, root, rel, "x\n")
	}
	before := treeOf(t, root)
	reg.BeginTurn("s", 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
	if out, err := reg.ChangeFiles(t.Context(), "lsp_edit", "a", changeXtoY("a", "d/b")); err != nil || out.IsError {
		t.Fatalf("%+v, %v", out, err)
	}
	reg.EndTurn()
	plan, err := reg.PlanRestore("s", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ExecuteRestore(t.Context(), plan, true); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, root); !maps.Equal(got, before) {
		t.Errorf("after a rewind the tree is %q, want %q", got, before)
	}
}

func TestChangeFilesPutsBackWhatItWroteWhenOneFileFails(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	for _, rel := range []string{"a", "locked/b"} {
		writeWorktreeFile(t, root, rel, "x\n")
	}
	before := treeOf(t, root)
	locked := filepath.Join(root, "locked")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	reg.BeginTurn("s", 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
	out, err := reg.ChangeFiles(t.Context(), "lsp_edit", "a", changeXtoY("a", "locked/b"))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "locked/b: ") || !strings.Contains(out.Content, "nothing was changed") {
		t.Errorf("%+v, %v", out, err)
	}
	if got := treeOf(t, root); !maps.Equal(got, before) {
		t.Errorf("the tree is %q, want %q", got, before)
	}
	// The agent's read of the first file still holds.
	execToolOK(t, reg, "edit_file", map[string]any{"path": "a", "old_text": "x", "new_text": "z"})
}

func TestChangeFilesRunsTheEditHooks(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "format", Glob: "*.go", Command: []string{"format", "{file}"}}}
	root := env.ws.WorktreeRoot
	var formatted []string
	var fail error
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			file := spec.Args[0]
			if !filepath.IsAbs(file) {
				file = filepath.Join(root, file)
			}
			formatted = append(formatted, filepath.Base(file))
			if fail != nil {
				return procgroup.Result{}, fail
			}
			b, err := os.ReadFile(file)
			if err != nil {
				return procgroup.Result{}, err
			}
			return procgroup.Result{}, os.WriteFile(file, append(b, "// formatted\n"...), 0o600)
		}
	})
	for _, rel := range []string{"a.go", "b.go", "c.txt"} {
		writeWorktreeFile(t, root, rel, "x\n")
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
	out, err := reg.ChangeFiles(t.Context(), "lsp_edit", "a.go", changeXtoY("a.go", "b.go", "c.txt"))
	if err != nil || !strings.Contains(out.Content, "a.go (+2 -1), reformatted by format\nb.go (+2 -1), reformatted by format\nc.txt (+1 -1)\n") {
		t.Errorf("%+v, %v", out, err)
	}
	if !slices.Equal(formatted, []string{"a.go", "b.go"}) {
		t.Errorf("formatted %q", formatted)
	}
	// What the formatter left is what the agent has read.
	execToolOK(t, reg, "edit_file", map[string]any{"path": "a.go", "old_text": "y", "new_text": "z"})

	// Ctrl+C during a formatter ends the call, with every file changed.
	for _, rel := range []string{"a.go", "b.go"} {
		writeWorktreeFile(t, root, rel, "x\n")
	}
	execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
	ctx, cancel := context.WithCancel(t.Context())
	fail = context.Canceled
	cancelled := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			cancel()
			return procgroup.Result{}, fail
		}
	})
	if _, err := cancelled.ChangeFiles(ctx, "lsp_edit", "a.go", changeXtoY("a.go", "b.go")); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled call returned %v", err)
	}
	if got := treeOf(t, root); got["a.go"] != "600 y\n" || got["b.go"] != "600 y\n" {
		t.Errorf("a cancelled call left %q, want both files changed", got)
	}
}

func TestChangeFilesRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, named string
		changes           []tools.FileChange
		want              string
	}{
		{"plan mode", "plan", "a", changeXtoY("a"), "plan/read-only"},
		{"an unread file", "acceptEdits", "b", changeXtoY("b"), "read the file with read_file"},
		{"a named file that does not exist", "acceptEdits", "none", changeXtoY("a"), "read the file with read_file"},
		{"a file outside", "acceptEdits", "a", changeXtoY("a", "../x"), "escapes workspace root"},
		{"a file the rules hide", "acceptEdits", "a", changeXtoY("a", "secret/k"), "it would change secret/k: "},
		{"a link", "acceptEdits", "a", changeXtoY("a", "link"), "symbolic link"},
		{"one file twice", "acceptEdits", "a", changeXtoY("a", "d/../a"), "it would change a twice"},
		{"a file that does not exist", "acceptEdits", "a", changeXtoY("a", "none"), "none changed meanwhile"},
		{"no change", "acceptEdits", "a", nil, "nothing to change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: tc.mode, DenyPaths: []string{"secret/"}})
			root := env.ws.WorktreeRoot
			for _, rel := range []string{"a", "b", "secret/k"} {
				writeWorktreeFile(t, root, rel, "x\n")
			}
			if err := os.Symlink("b", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			execToolOK(t, reg, "read_file", map[string]any{"path": "a"})
			out, err := reg.ChangeFiles(t.Context(), "lsp_edit", tc.named, tc.changes)
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Errorf("%+v, %v; want %q", out, err, tc.want)
			}
			for _, rel := range []string{"a", "b", "secret/k"} {
				if b, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(b) != "x\n" {
					t.Errorf("%s = %q, %v", rel, b, err)
				}
			}
		})
	}
}
