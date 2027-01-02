//go:build integration

package sandbox_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// With the home as the directory of work, a command may read what a shell, a login or git runs
// by itself there and change none of it, by no name and with no directory above it.
func TestACommandInTheHomeChangesNothingThatRunsByItself(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".zshrc", ".config/fish/config.fish", ".config/app/a", "dotfiles/gitconfig", "notes/a.md", ".kode/tmp/x", "other/real", "dirs/v1/rc"} {
		if err := os.MkdirAll(filepath.Join(home, filepath.Dir(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte("as it was\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		".gitconfig": "dotfiles/gitconfig", ".zlogin": "dotfiles/notyet", ".profile": "dotfiles/chain", "dotfiles/chain": "../other/real",
		".xprofile": "dirs/cur/rc", "dirs/cur": "v1",
	} {
		if err := os.Symlink(target, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	policy := sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir: home, HomeDir: filepath.Join(home, ".kode"), WorktreeRoot: home, SandboxTmpDir: filepath.Join(home, ".kode", "tmp"),
	}, false)
	for command, runs := range map[string]bool{
		"cat .zshrc .gitconfig .config/fish/config.fish": true,
		"echo x > notes/a.md && echo x > .config/app/a":  true,
		"echo x >> .zshrc":                      false,
		"rm .zshrc":                             false,
		"mv notes/a.md .zshrc":                  false,
		"echo x > .zprofile":                    false,
		"echo x > .config/fish/config.fish":     false,
		"echo x > .config/fish/new.fish":        false,
		"mkdir -p .config/systemd/user":         false,
		"mv .config notes/c":                    false,
		"echo x > dotfiles/gitconfig":           false,
		"rm .gitconfig":                         false,
		"ln -sf notes/a.md .gitconfig":          false,
		"ln .zshrc notes/z && echo x > notes/z": false,
		// A link on the way leads elsewhere when another one takes its place.
		"rm dotfiles/chain":        false,
		"echo x > dotfiles/chain":  false,
		"echo x > dotfiles/notyet": false,
		"rm dirs/cur":              false,
		"mv dirs/cur dirs/old":     false,
		"echo x > dirs/v1/rc":      false,
	} {
		spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{
			Path: "zsh", Args: []string{"-f", "-c", command}, Dir: home, Env: []string{"PATH=/usr/bin:/bin"},
		}, policy)
		if err != nil {
			t.Fatal(err)
		}
		res, err := procgroup.Run(t.Context(), spec)
		if err != nil || (res.ExitCode == 0) != runs {
			t.Errorf("%s: exit %d, %v\n%s%s", command, res.ExitCode, err, res.Stdout, res.Stderr)
		}
	}
	for _, name := range []string{".zshrc", ".config/fish/config.fish", "dotfiles/gitconfig", ".gitconfig", ".profile", ".xprofile"} {
		if raw, err := os.ReadFile(filepath.Join(home, name)); err != nil || string(raw) != "as it was\n" {
			t.Errorf("%s has %q, %v", name, raw, err)
		}
	}
}
