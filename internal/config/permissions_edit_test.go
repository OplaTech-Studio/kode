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
	realPath := filepath.Join(dir, "dotfiles", "kode.yaml")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o700); err != nil {
		t.Fatal(err)
	}
	src := "# kode\nui:\n  tui: classic\n\npermissions:\n  # never run these\n  deny_commands: # line\n    - rm -rf\n"
	if err := os.WriteFile(realPath, []byte(src), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(realPath, link); err != nil {
		t.Fatal(err)
	}

	if err := config.EditPermissionRule(link, config.SourceGlobal, config.RuleDeny, config.RuleAsk, "rm  -rf"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.yaml is no longer a symlink: %v", err)
	}
	raw, _ := os.ReadFile(realPath)
	for _, want := range []string{"# kode", "# never run these", "deny_commands: []", "ask_commands:", "- rm -rf"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("config = %q, missing %q", raw, want)
		}
	}
	if fi, _ := os.Stat(realPath); fi.Mode().Perm() != 0o640 {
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

func TestNormalizeAndEditDomainRules(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"Docs.Example.COM.":      "docs.example.com",
		"  pkg.go.dev  ":         "pkg.go.dev",
		"[::1]":                  "::1",
		"[::ffff:93.184.216.34]": "93.184.216.34",
		"127.0.0.1":              "127.0.0.1",
	} {
		got, err := config.NormalizeDomain(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeDomain(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	for _, bad := range []string{
		"",
		"   ",
		"*",
		"*.example.com",
		"https://example.com",
		"example.com/path",
		"example.com:443",
		"user@example.com",
		"fe80::1%lo0",
		"evil\x1b.com",
		"-bad.example.com",
	} {
		if got, err := config.NormalizeDomain(bad); err == nil {
			t.Errorf("NormalizeDomain(%q) = %q, want error", bad, got)
		}
	}

	dir := t.TempDir()
	permPath := filepath.Join(dir, "projects", "p", "permissions.yaml")
	if err := config.EditDomainRule(permPath, config.SourceProject, "", config.RuleAllow, "Docs.Example.COM."); err != nil {
		t.Fatalf("EditDomainRule add: %v", err)
	}
	loaded, err := config.LoadProjectPermissions(permPath)
	if err != nil || !slices.Equal(loaded.AllowDomains, []string{"docs.example.com"}) {
		t.Fatalf("LoadProjectPermissions = (%+v, %v)", loaded, err)
	}
	if err := config.EditDomainRule(permPath, config.SourceProject, config.RuleAllow, config.RuleDeny, "docs.example.com"); err != nil {
		t.Fatalf("EditDomainRule move: %v", err)
	}
	loaded, err = config.LoadProjectPermissions(permPath)
	if err != nil || len(loaded.AllowDomains) != 0 || !slices.Equal(loaded.DenyDomains, []string{"docs.example.com"}) {
		t.Fatalf("after move = (%+v, %v)", loaded, err)
	}
	if err := config.EditDomainRule(permPath, config.SourceProject, config.RuleDeny, "", "docs.example.com"); err != nil {
		t.Fatalf("EditDomainRule remove: %v", err)
	}
	loaded, err = config.LoadProjectPermissions(permPath)
	if err != nil || len(loaded.DenyDomains) != 0 {
		t.Fatalf("after remove = (%+v, %v)", loaded, err)
	}
}

// Adding a rule to a one-line list keeps the comment on that line.
func TestAddingARuleKeepsTheCommentOfAFlowList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	in := "permissions:\n  deny_commands: [mkfs] # required by the security team\n  ask_commands: [git push]\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditPermissionRule(path, config.SourceGlobal, "", config.RuleDeny, "reboot"); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "# required by the security team") {
		t.Errorf("comment lost:\n%s", out)
	}
}
