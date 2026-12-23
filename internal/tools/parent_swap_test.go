package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A command left running can turn a directory into a link to .git while the
// person reads the dialog. The change lands where they approved it, or nowhere.
func TestDirectorySwappedDuringApprovalDoesNotRedirectTheChange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"write_file", map[string]any{"path": "d/new", "content": "#!/bin/sh\n"}},
		{"write_file", map[string]any{"path": "d/f", "content": "#!/bin/sh\n"}},
		{"edit_file", map[string]any{"path": "d/f", "old_text": "a", "new_text": "b"}},
		{"delete_file", map[string]any{"path": "d/f"}},
		{"move_file", map[string]any{"path": "d/f", "new_path": "x"}},
		{"move_file", map[string]any{"path": "g", "new_path": "d/new"}},
	} {
		t.Run(tc.tool+" "+tc.args["path"].(string), func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "default")
			root := env.ws.WorktreeRoot
			hooks := filepath.Join(root, ".git", "hooks")
			writeWorktreeFile(t, root, "d/f", "a")
			writeWorktreeFile(t, root, "g", "a")
			writeWorktreeFile(t, root, ".git/hooks/f", "a")
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Approver = &fakeApprover{interactive: true, onEdit: func(ui.EditPrompt) (ui.ApprovalResult, error) {
					if err := os.Rename(filepath.Join(root, "d"), filepath.Join(root, "moved")); err != nil {
						t.Error(err)
					}
					// A relative link stays inside the workspace, so *os.Root follows it.
					if err := os.Symlink(".git/hooks", filepath.Join(root, "d")); err != nil {
						t.Error(err)
					}
					return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
				}}
			})
			execToolOK(t, reg, "read_file", map[string]any{"path": "d/f"})
			out, err := reg.Execute(context.Background(), tc.tool, mustJSON(t, tc.args))
			if err != nil || !out.IsError || !strings.Contains(out.Content, ".git metadata") {
				t.Errorf("%+v, %v; want the change refused", out, err)
			}
			entries, err := os.ReadDir(hooks)
			if err != nil || len(entries) != 1 {
				t.Errorf("hooks hold %v (err %v), want the one file from before", entries, err)
			}
			if got, _ := os.ReadFile(filepath.Join(hooks, "f")); string(got) != "a" {
				t.Errorf("the hook became %q", got)
			}
			if tree := treeOf(t, root); len(tree) != 3 { // d, g and moved/f
				t.Errorf("the tree is %q", tree)
			}
		})
	}
}
