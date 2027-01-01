package slash_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

func TestProjectSkillsInAWorktreeOfKode(t *testing.T) {
	home := t.TempDir()
	tree := filepath.Join(home, ".kode", "worktrees", "p", "w1")
	dir := filepath.Join(tree, ".kode", "skills", "mine")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\ndescription: d\n---\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(tree)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	ws := config.WorkspacePaths{UserHomeDir: home, HomeDir: filepath.Join(home, ".kode"), CWD: tree, WorktreeRoot: tree}
	c, err := slash.LoadSkillsCatalog(slash.SkillsOptions{Config: config.DefaultConfig(), Workspace: ws, WorkspaceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Dirs()) != 1 {
		t.Error("the files of a project skill are closed in a worktree of kode:", c.Notices())
	}
}
