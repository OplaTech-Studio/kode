package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestEditPermissionRuleKeepsASymlinkedConfigAndItsComments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles", "kode.yaml")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	src := "# kode\nui:\n  tui: classic\n\npermissions:\n  # never run these\n  deny_commands: # line\n    - rm -rf\n"
	if err := os.WriteFile(real, []byte(src), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	if err := config.EditPermissionRule(link, config.SourceGlobal, config.RuleDeny, config.RuleAsk, "rm  -rf"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.yaml is no longer a symlink: %v", err)
	}
	raw, _ := os.ReadFile(real)
	for _, want := range []string{"# kode", "# never run these", "deny_commands: []", "ask_commands:", "- rm -rf"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("config = %q, missing %q", raw, want)
		}
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, want the file's own 0640", fi.Mode().Perm())
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(link))
	if err != nil || len(cfg.Permissions.DenyCommands) != 0 || !slices.Equal(cfg.Permissions.AskCommands, []string{"rm -rf"}) {
		t.Fatalf("Load after edit = (%+v, %v)", cfg.Permissions, err)
	}

	missing := filepath.Join(dir, "none.yaml")
	if err := config.EditPermissionRule(missing, config.SourceGlobal, "", config.RuleDeny, "x"); err == nil {
		t.Fatal("a missing config.yaml must not be created")
	}
}

func TestProjectPermissionsFileIsCreatedAndReadStrictly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "projects", "p", "permissions.yaml")
	if err := config.EditPermissionRules(path, config.SourceProject, "", config.RuleAllow, []string{"go test", "go vet"}); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadProjectPermissions(path)
	if err != nil || !slices.Equal(got.AllowCommands, []string{"go test", "go vet"}) {
		t.Fatalf("LoadProjectPermissions = (%+v, %v)", got, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
	if err := config.EditPermissionRule(path, config.SourceRepo, "", config.RuleDeny, "x"); err == nil {
		t.Fatal("repository rules must not be written")
	}
	if err := os.WriteFile(path, []byte("default_mode: auto\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadProjectPermissions(path); err == nil {
		t.Fatal("permissions.yaml must not set anything but the rule lists")
	}
}
