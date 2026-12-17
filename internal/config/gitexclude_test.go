package config_test

import (
	"os"
	"path/filepath"
	"slices"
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

	got := config.GitExcludeRules(config.WorkspacePaths{UserHomeDir: home, ProjectRoot: repo})
	want := []string{"global-secret.txt\n", "local-only.txt\n"}
	if !slices.Equal(got, want) {
		t.Fatalf("GitExcludeRules = %q, want %q", got, want)
	}

	// Without a configured value git falls back to $XDG_CONFIG_HOME/git/ignore.
	write(filepath.Join(xdg, "git", "config"), "")
	write(filepath.Join(xdg, "git", "ignore"), "xdg-default.txt\n")
	got = config.GitExcludeRules(config.WorkspacePaths{UserHomeDir: filepath.Join(base, "nohome")})
	if !slices.Equal(got, []string{"xdg-default.txt\n"}) {
		t.Fatalf("GitExcludeRules default = %q, want the XDG ignore file", got)
	}
}
