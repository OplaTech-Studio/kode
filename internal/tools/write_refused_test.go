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

// "~" is the home of the user in every tool, as in a shell. A file for it that was put into
// a directory called ~ would be told as done, and nobody would find it.
func TestTheHomeSignIsTheHome(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.ws.UserHomeDir = t.TempDir()
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Workspace = env.ws })
	for _, path := range []string{"~/Documents/a.txt", env.ws.UserHomeDir + "/a.txt", "../a.txt"} {
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{"path": path, "content": "x"}))
		if err != nil {
			t.Fatal(err)
		}
		if !out.IsError || !strings.HasPrefix(out.Content, path+" is outside the project") || !strings.Contains(out.Content, "! cp report.pdf ~/Documents/") {
			t.Errorf("writing %s says %q", path, out.Content)
		}
	}
	if names, err := filepath.Glob(filepath.Join(env.ws.WorktreeRoot, "~*")); err != nil || len(names) > 0 {
		t.Errorf("the project has %v (%v)", names, err)
	}
	// A project below the home is reached that way, too.
	env.ws.UserHomeDir = filepath.Dir(env.ws.WorktreeRoot)
	reg = newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Workspace = env.ws })
	execToolOK(t, reg, "write_file", map[string]any{"path": "~/" + filepath.Base(env.ws.WorktreeRoot) + "/b.txt", "content": "x"})
	if _, err := os.Stat(filepath.Join(env.ws.WorktreeRoot, "b.txt")); err != nil {
		t.Error(err)
	}
}
