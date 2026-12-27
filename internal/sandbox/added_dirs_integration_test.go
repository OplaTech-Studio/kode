//go:build integration

package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// A command writes in an added directory as in the worktree: not in what makes
// git run code, and not in what a link there leads to.
func TestSandboxedCommandInAnAddedDirectory(t *testing.T) {
	t.Parallel()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"repo/src", "lib/src", "lib/.git/hooks", "lib/.git/objects", "other/src", "home/.kode", "tmp"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"lib/.git/config", "lib/.git/HEAD", "lib/f"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../other", filepath.Join(base, "lib", "out")); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir: filepath.Join(base, "home"), HomeDir: filepath.Join(base, "home", ".kode"),
		WorktreeRoot: filepath.Join(base, "repo"), SandboxTmpDir: filepath.Join(base, "tmp"),
	}, false)
	policy.AddedDirs = []string{filepath.Join(base, "lib")}

	for cmd, allowed := range map[string]bool{
		"echo new > ../lib/src/a":           true,
		"echo new > ../lib/f":               true,
		"echo new > ../lib/.git/objects/x":  true,
		"echo new > ../lib/.git/config":     false,
		"echo new > ../lib/.git/hooks/post": false,
		"mv ../lib/.git ../lib/src/git":     false,
		"echo new > ../lib/out/src/a":       false,
		"echo new > ../other/src/a":         false,
		"mv ../lib ../lib2":                 false,
	} {
		spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{
			Path: "sh", Args: []string{"-c", cmd}, Dir: filepath.Join(base, "repo"), Env: []string{"PATH=/usr/bin:/bin"},
		}, policy)
		if err != nil {
			t.Fatal(err)
		}
		res, err := procgroup.Run(context.Background(), spec)
		if err != nil || (res.ExitCode == 0) != allowed {
			t.Errorf("%s: exit %d, %v (%s); want it allowed: %v", cmd, res.ExitCode, err, res.Stderr, allowed)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(base, "other", "src")); err != nil || len(entries) > 0 {
		t.Errorf("the directory outside holds %v, %v", entries, err)
	}
}
