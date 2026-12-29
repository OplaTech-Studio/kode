package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Whoever closes a file or a folder finds it as it was, and reads which one it is and how
// to open it, not the name of a temporary file.
func TestAClosedFileStaysAndTheReasonIsPlain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		closed string
		mode   os.FileMode
		want   string
	}{
		"the file":   {"app/a.py", 0o444, "app/a.py is read-only (-r--r--r--), so it is left as it is. If the user wants it changed all the same: chmod u+w app/a.py"},
		"the folder": {"app", 0o555, "app/a.py was not written: its folder app is read-only (-r-xr-xr-x). To open it: chmod u+w app"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
			root := env.ws.WorktreeRoot
			writeWorktreeFile(t, root, "app/a.py", "x = 1\n")
			if err := os.Chmod(filepath.Join(root, tc.closed), tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "app"), 0o755) })
			execToolOK(t, reg, "read_file", map[string]any{"path": "app/a.py"})
			out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{"path": "app/a.py", "old_text": "x = 1", "new_text": "x = 2"}))
			if err != nil {
				t.Fatal(err)
			}
			if !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Errorf("the edit says %q", out.Content)
			}
			if got, _ := os.ReadFile(filepath.Join(root, "app/a.py")); string(got) != "x = 1\n" {
				t.Errorf("the file is now %q", got)
			}
		})
	}
}
