package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestGitExcludeRulesReadsInfoExcludeAndGlobalExcludesFile(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	repo := filepath.Join(base, "repo")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	xdg := filepath.Join(base, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	write(filepath.Join(xdg, "git", "config"), "[core]\n\texcludesFile = /nonexistent/ignore\n")
	// ~/.gitconfig is read after the XDG file, so its value wins.
	write(filepath.Join(home, ".gitconfig"), "[user]\n\tname = x\n[core]\n\texcludesfile = \"~/my ignore\" # comment\n")
	write(filepath.Join(home, "my ignore"), "global-secret.txt\n")
	write(filepath.Join(repo, ".git", "info", "exclude"), "local-only.txt\n")

	global, local := config.GitExcludeRules(config.WorkspacePaths{UserHomeDir: home, ProjectRoot: repo})
	if global != "global-secret.txt\n" || local != "local-only.txt\n" {
		t.Fatalf("GitExcludeRules = (%q, %q), want (%q, %q)", global, local, "global-secret.txt\n", "local-only.txt\n")
	}

	// Without a configured value git falls back to $XDG_CONFIG_HOME/git/ignore.
	write(filepath.Join(xdg, "git", "config"), "")
	write(filepath.Join(xdg, "git", "ignore"), "xdg-default.txt\n")
	global, local = config.GitExcludeRules(config.WorkspacePaths{UserHomeDir: filepath.Join(base, "nohome")})
	if global != "xdg-default.txt\n" || local != "" {
		t.Fatalf("GitExcludeRules default = (%q, %q), want (%q, \"\")", global, local, "xdg-default.txt\n")
	}

	// Submodule with valid core.worktree back-pointer reads its module info/exclude.
	sub := filepath.Join(base, "parent", "libs", "sub")
	write(filepath.Join(base, "parent", ".git", "modules", "libs", "sub", "config"), "[core]\n\tworktree = ../../../../libs/sub\n")
	write(filepath.Join(base, "parent", ".git", "modules", "libs", "sub", "info", "exclude"), "sub-only.txt\n")
	write(filepath.Join(sub, ".git"), "gitdir: ../../.git/modules/libs/sub\n")
	_, local = config.GitExcludeRules(config.WorkspacePaths{ProjectRoot: sub, WorktreeRoot: sub})
	if local != "sub-only.txt\n" {
		t.Fatalf("submodule info/exclude = %q, want %q", local, "sub-only.txt\n")
	}

	// Untrusted .git file without a matching core.worktree back-pointer is ignored.
	evil := filepath.Join(base, "evil")
	write(filepath.Join(evil, ".git"), "gitdir: "+filepath.Join(base, "parent", ".git", "modules", "libs", "sub")+"\n")
	_, local = config.GitExcludeRules(config.WorkspacePaths{ProjectRoot: evil, WorktreeRoot: evil})
	if local != "" {
		t.Fatalf("untrusted .git file leaked info/exclude = %q", local)
	}

	// Bare repo + linked worktree reads <bare>/info/exclude.
	bare := filepath.Join(base, "bare.git")
	wt := filepath.Join(base, "wt")
	write(filepath.Join(bare, "info", "exclude"), "bare-only.txt\n")
	write(filepath.Join(bare, "worktrees", "wt", "commondir"), "../..\n")
	write(filepath.Join(bare, "worktrees", "wt", "gitdir"), filepath.Join(wt, ".git")+"\n")
	write(filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(bare, "worktrees", "wt")+"\n")
	_, local = config.GitExcludeRules(config.WorkspacePaths{ProjectRoot: base, WorktreeRoot: wt})
	if local != "bare-only.txt\n" {
		t.Fatalf("bare worktree info/exclude = %q, want %q", local, "bare-only.txt\n")
	}
}
