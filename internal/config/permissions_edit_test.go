package config_test

import (
	"os"
	"path/filepath"
	"reflect"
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

func TestNormalizeRulePrefix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ raw, want string }{
		{"  go   test ./...  ", "go test ./..."},
		{"rm\t-rf", "rm -rf"},
		{strings.Repeat("x", 256), strings.Repeat("x", 256)},
	} {
		got, err := config.NormalizeRulePrefix(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeRulePrefix(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, tc := range []struct{ name, raw, wantErr string }{
		{"empty", "", "must not be empty"},
		{"only spaces", " \t ", "must not be empty"},
		{"over the byte limit", strings.Repeat("x", 257), "longer than 256 bytes"},
		{"terminal escape", "make\x1b[31m", "control characters"},
		{"zero width space", "go\u200btest", "control characters"},
	} {
		got, err := config.NormalizeRulePrefix(tc.raw)
		if err == nil || got != "" || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: NormalizeRulePrefix(%q) = (%q, %v), want an error containing %q",
				tc.name, tc.raw, got, err, tc.wantErr)
		}
	}
}

func TestEditCommandRuleLists(t *testing.T) {
	t.Parallel()

	p := config.PermissionsConfig{
		AllowCommands: []string{"go test", "make"},
		AskCommands:   []string{"git push"},
		DenyCommands:  []string{"go   test"},
	}
	callerSlice := p.AllowCommands

	// Removing a rule the list does not hold fails and changes nothing.
	if err := p.EditRule(config.RuleAsk, "", "go test"); err == nil || !strings.Contains(err.Error(), `"go test" is not in the ask list`) {
		t.Fatalf("EditRule(ask, \"\", go test) = %v, want a not-in-list error", err)
	}
	if !slices.Equal(p.AllowCommands, []string{"go test", "make"}) || !slices.Equal(p.AskCommands, []string{"git push"}) {
		t.Fatalf("rules changed after a refused removal: %+v", p)
	}

	// A move matches the prefix however it is spaced and leaves an entry the
	// target list already has alone.
	if err := p.EditRule(config.RuleAllow, config.RuleDeny, "go test"); err != nil {
		t.Fatalf("EditRule move: %v", err)
	}
	if !slices.Equal(p.AllowCommands, []string{"make"}) {
		t.Errorf("allow = %v, want [make]", p.AllowCommands)
	}
	if !slices.Equal(p.DenyCommands, []string{"go   test"}) {
		t.Errorf("deny = %v, want the entry it already had and no duplicate", p.DenyCommands)
	}
	if !slices.Equal(callerSlice, []string{"go test", "make"}) {
		t.Errorf("EditRule wrote into the caller's slice: %v", callerSlice)
	}

	// Adding a rule that is already listed is a no-op; a new one is appended.
	if err := p.EditRule("", config.RuleDeny, "go test"); err != nil {
		t.Fatalf("EditRule add existing: %v", err)
	}
	if !slices.Equal(p.DenyCommands, []string{"go   test"}) {
		t.Errorf("deny after adding an existing rule = %v", p.DenyCommands)
	}
	if err := p.EditRule("", config.RuleDeny, "rm -rf"); err != nil {
		t.Fatalf("EditRule add: %v", err)
	}
	if !slices.Equal(p.DenyCommands, []string{"go   test", "rm -rf"}) {
		t.Errorf("deny after adding = %v", p.DenyCommands)
	}
	if err := p.EditRule(config.RuleAsk, "", "git push"); err != nil {
		t.Fatalf("EditRule remove last: %v", err)
	}
	if len(p.AskCommands) != 0 {
		t.Errorf("ask after removing its only rule = %v", p.AskCommands)
	}

	if p.List(config.RuleAllow) != &p.AllowCommands || p.List(config.RuleAsk) != &p.AskCommands || p.List(config.RuleDeny) != &p.DenyCommands {
		t.Error("List does not point at the rule lists")
	}
}

func TestNormalizeDomainEdgeCases(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"Example.COM":     "example.com",
		"a_b.example.com": "a_b.example.com",
	} {
		got, err := config.NormalizeDomain(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeDomain(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	for _, tc := range []struct{ name, raw, wantErr string }{
		{"over the byte limit", strings.Repeat("a", 254), "longer than 253 bytes"},
		{"label over 63 bytes", "a." + strings.Repeat("b", 64) + ".com", "invalid domain"},
		{"empty label", "a..b", "invalid domain"},
		{"label starts with a dash", "bad.-example.com", "invalid domain label"},
		{"label ends with a dash", "example.com-", "invalid domain label"},
		{"character outside a host", "bad!.example.com", "invalid character in domain"},
	} {
		got, err := config.NormalizeDomain(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: NormalizeDomain(%q) = (%q, %v), want an error containing %q",
				tc.name, tc.raw, got, err, tc.wantErr)
		}
	}
}

// permissionsFile writes content to a fresh permissions.yaml.
func permissionsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// wantUntouched fails unless path still holds content.
func wantUntouched(t *testing.T, path, content string) {
	t.Helper()
	if got := readFile(t, path); got != content {
		t.Errorf("%s = %q, want it untouched (%q)", path, got, content)
	}
}

// wantErrorContaining fails unless err is non-nil and names want.
func wantErrorContaining(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want one containing %q", err, want)
	}
}

func TestLoadProjectPermissionsHasNoRules(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, path := range []string{"", "  ", filepath.Join(dir, "missing.yaml")} {
		got, err := config.LoadProjectPermissions(path)
		if err != nil || !reflect.DeepEqual(got, config.PermissionsConfig{}) {
			t.Errorf("LoadProjectPermissions(%q) = (%+v, %v), want no rules and no error", path, got, err)
		}
	}
	got, err := config.LoadProjectPermissions(permissionsFile(t, "  \n\n"))
	if err != nil || !reflect.DeepEqual(got, config.PermissionsConfig{}) {
		t.Errorf("LoadProjectPermissions(whitespace only) = (%+v, %v), want no rules", got, err)
	}
	if _, err := config.LoadProjectPermissions(t.TempDir()); err == nil || !strings.Contains(err.Error(), "read permissions file") {
		t.Errorf("LoadProjectPermissions(directory) = %v, want a read error", err)
	}
}

func TestLoadProjectPermissionsCanonicalizesRules(t *testing.T) {
	t.Parallel()

	path := permissionsFile(t, "ask_commands:\n  - git push\nallow_domains:\n  - Docs.Example.COM.\ndeny_domains:\n  - Ads.Example.com\nallow_mcp_tools:\n  - \" mcp__git__commit \"\ndeny_mcp_tools:\n  - mcp__git__push\n")
	got, err := config.LoadProjectPermissions(path)
	if err != nil {
		t.Fatalf("LoadProjectPermissions: %v", err)
	}
	if !slices.Equal(got.AskCommands, []string{"git push"}) ||
		!slices.Equal(got.AllowDomains, []string{"docs.example.com"}) ||
		!slices.Equal(got.DenyDomains, []string{"ads.example.com"}) ||
		!slices.Equal(got.AllowMCPTools, []string{"mcp__git__commit"}) ||
		!slices.Equal(got.DenyMCPTools, []string{"mcp__git__push"}) {
		t.Errorf("rules = %+v", got)
	}
}

func TestLoadProjectPermissionsRejectsBadEntries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, file, wantErr string }{
		{"allow domain", "allow_domains:\n  - \"bad host\"\n", "allow_domains[0]: domain must not contain whitespace or control characters"},
		{"deny domain", "deny_domains:\n  - \"a..b\"\n", "deny_domains[0]: invalid domain"},
		{"allow MCP tool", "allow_mcp_tools:\n  - \"git commit\"\n", "allow_mcp_tools[0]: MCP tool name"},
		{"deny MCP tool", "deny_mcp_tools:\n  - \"mcp__srv\"\n", "deny_mcp_tools[0]: MCP tool name"},
	} {
		if _, err := config.LoadProjectPermissions(permissionsFile(t, tc.file)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: LoadProjectPermissions = %v, want an error containing %q", tc.name, err, tc.wantErr)
		}
	}
}

// EditPermissionRules writes every prefix or none: a prefix that is not listed
// leaves the file as it was.
func TestEditPermissionRulesWritesAllOrNothing(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "projects", "p", "permissions.yaml")
	if err := config.EditPermissionRules(path, config.SourceProject, "", config.RuleDeny, []string{"rm -rf", "mkfs"}); err != nil {
		t.Fatalf("EditPermissionRules add: %v", err)
	}
	before := readFile(t, path)
	if got, err := config.LoadProjectPermissions(path); err != nil || !slices.Equal(got.DenyCommands, []string{"rm -rf", "mkfs"}) {
		t.Fatalf("after add = (%+v, %v)", got, err)
	}

	err := config.EditPermissionRules(path, config.SourceProject, config.RuleDeny, config.RuleAsk, []string{"rm -rf", "nope"})
	wantErrorContaining(t, err, `"nope" is not in deny_commands of `+path)
	wantUntouched(t, path, before)

	err = config.EditPermissionRules("  ", config.SourceProject, "", config.RuleDeny, []string{"x"})
	wantErrorContaining(t, err, "no file to save project rules in")
}

// A list key with nothing after it is an empty list, and a rule added there is
// written as a block list, not "[]".
func TestAddingARuleToAnEmptyListKey(t *testing.T) {
	t.Parallel()

	global := writeConfig(t, "# mine\nlog:\n  level: warn\npermissions:\n  deny_commands:\n")
	if err := config.EditPermissionRule(global, config.SourceGlobal, "", config.RuleDeny, "rm -rf"); err != nil {
		t.Fatalf("EditPermissionRule global: %v", err)
	}
	mustContain(t, []byte(readFile(t, global)), "# mine", "log:\n  level: warn", "deny_commands:\n    - rm -rf")

	project := permissionsFile(t, "allow_commands: # approved by hand\n")
	if err := config.EditPermissionRule(project, config.SourceProject, "", config.RuleAllow, "go test"); err != nil {
		t.Fatalf("EditPermissionRule project: %v", err)
	}
	mustContain(t, []byte(readFile(t, project)), "# approved by hand", "allow_commands: # approved by hand\n  - go test")
}

func TestProjectPermissionsFileRefusesUnsafeTargets(t *testing.T) {
	t.Parallel()

	t.Run("a dangling symlink is refused and nothing is created", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		link := filepath.Join(dir, "permissions.yaml")
		if err := os.Symlink(filepath.Join(dir, "gone.yaml"), link); err != nil {
			t.Fatal(err)
		}
		wantErrorContaining(t, config.EditPermissionRule(link, config.SourceProject, "", config.RuleDeny, "x"), "resolve "+link)
		if _, err := os.Lstat(filepath.Join(dir, "gone.yaml")); !os.IsNotExist(err) {
			t.Errorf("the target of the dangling link was created: %v", err)
		}
	})

	t.Run("a permissions.yaml that is a directory is refused", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "permissions.yaml")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		wantErrorContaining(t, config.EditPermissionRule(path, config.SourceProject, "", config.RuleDeny, "x"), "read permissions file")
	})

	t.Run("a parent that is a file is refused", func(t *testing.T) {
		t.Parallel()
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantErrorContaining(t, config.EditPermissionRule(filepath.Join(file, "permissions.yaml"), config.SourceProject, "", config.RuleDeny, "x"), "create directory")
	})
}

func TestProjectPermissionsFileLeavesUnreadableContentAlone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, src       string
		from, to        config.RuleList
		prefix, wantErr string
	}{
		{"broken YAML", "allow_commands: [rm -rf\n", "", config.RuleDeny, "x", "cannot be used:\n  line 1"},
		{"top level is not a mapping", "- rm -rf\n", "", config.RuleDeny, "x", "top level is not a mapping"},
		{"removing from a list that is not a list", "allow_commands: go test\n", config.RuleAllow, "", "go test", "allow_commands is not a list"},
		{"adding to a list that is not a list", "deny_commands: none\n", "", config.RuleDeny, "x", "deny_commands is not a list"},
	} {
		path := permissionsFile(t, tc.src)
		err := config.EditPermissionRule(path, config.SourceProject, tc.from, tc.to, tc.prefix)
		wantErrorContaining(t, err, tc.wantErr)
		wantUntouched(t, path, tc.src)
	}
}

// A file that already holds an entry the reader rejects is not rewritten, so an
// edit never buries a mistake the user has to fix by hand.
func TestProjectPermissionsFileStopsOnAnExistingBadEntry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ src, wantErr string }{
		{"allow_domains:\n  - \"bad host\"\n", "allow_domains[0]"},
		{"allow_mcp_tools:\n  - \"not a tool\"\n", "allow_mcp_tools[0]"},
	} {
		path := permissionsFile(t, tc.src)
		err := config.EditPermissionRule(path, config.SourceProject, "", config.RuleDeny, "rm -rf")
		wantErrorContaining(t, err, tc.wantErr)
		wantUntouched(t, path, tc.src)
	}
}

// The lock sits next to permissions.yaml while the write goes to the file a
// symlink points at; a directory kode cannot write into fails the write.
func TestProjectPermissionsFileFailsWhenItsTargetDirectoryIsReadOnly(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir()) // the error names the real path
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root, "dotfiles")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	const src = "# grants\nallow_commands:\n  - cargo test\n"
	realPath := filepath.Join(locked, "permissions.yaml")
	if err := os.WriteFile(realPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "permissions.yaml")
	if err := os.Symlink(realPath, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	wantErrorContaining(t, config.EditPermissionRule(link, config.SourceProject, "", config.RuleDeny, "rm -rf"), "write "+realPath)
	wantUntouched(t, realPath, src)
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("permissions.yaml is no longer a symlink: %v", err)
	}
}

func TestDomainRuleListsAndEditing(t *testing.T) {
	t.Parallel()

	p := config.PermissionsConfig{
		AllowDomains: []string{"docs.example.com"},
		DenyDomains:  []string{"legacy host"},
	}
	if p.DomainList(config.RuleAllow) != &p.AllowDomains || p.DomainList(config.RuleDeny) != &p.DenyDomains {
		t.Error("DomainList does not point at the domain lists")
	}
	if err := p.EditDomain("", config.RuleAllow, "https://docs.example.com"); err == nil || !strings.Contains(err.Error(), "bare host") {
		t.Errorf("EditDomain(bad domain) = %v, want a format error", err)
	}
	if err := p.EditDomain(config.RuleAsk, "", "docs.example.com"); err == nil || !strings.Contains(err.Error(), `unsupported domain rule list "ask"`) {
		t.Errorf("EditDomain(ask, \"\") = %v, want an unsupported list error", err)
	}
	if err := (&config.PermissionsConfig{}).EditDomain("", config.RuleAsk, "docs.example.com"); err == nil || !strings.Contains(err.Error(), `unsupported domain rule list "ask"`) {
		t.Errorf("EditDomain(\"\", ask) = %v, want an unsupported list error", err)
	}
	if err := p.EditDomain(config.RuleAllow, "", "ads.example.com"); err == nil || !strings.Contains(err.Error(), `"ads.example.com" is not in the allow domain list`) {
		t.Errorf("EditDomain(missing) = %v, want a not-in-list error", err)
	}
	if !slices.Equal(p.AllowDomains, []string{"docs.example.com"}) {
		t.Errorf("allow domains changed after a refused edit: %v", p.AllowDomains)
	}

	// A move canonicalizes the name; adding one already listed changes nothing,
	// and an entry the reader would reject does not stop an edit.
	if err := p.EditDomain(config.RuleAllow, config.RuleDeny, " DOCS.Example.com. "); err != nil {
		t.Fatalf("EditDomain move: %v", err)
	}
	if len(p.AllowDomains) != 0 || !slices.Equal(p.DenyDomains, []string{"legacy host", "docs.example.com"}) {
		t.Errorf("after move: allow %v, deny %v", p.AllowDomains, p.DenyDomains)
	}
	if err := p.EditDomain("", config.RuleDeny, "docs.example.com"); err != nil {
		t.Fatalf("EditDomain add existing: %v", err)
	}
	if !slices.Equal(p.DenyDomains, []string{"legacy host", "docs.example.com"}) {
		t.Errorf("deny after adding an existing domain = %v", p.DenyDomains)
	}
	if err := p.EditDomain("", config.RuleAllow, "pkg.go.dev"); err != nil {
		t.Fatalf("EditDomain add: %v", err)
	}
	if !slices.Equal(p.AllowDomains, []string{"pkg.go.dev"}) {
		t.Errorf("allow after add = %v", p.AllowDomains)
	}
}

func TestEditDomainRuleFileRefusals(t *testing.T) {
	t.Parallel()

	existing := filepath.Join(t.TempDir(), "permissions.yaml")
	const src = "allow_commands:\n  - cargo test\n"
	if err := os.WriteFile(existing, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditDomainRule(existing, config.SourceProject, "", config.RuleAllow, "https://example.com"); err == nil || !strings.Contains(err.Error(), "bare host") {
		t.Errorf("EditDomainRule(bad domain) = %v, want a format error", err)
	}
	if err := config.EditDomainRule("  ", config.SourceProject, "", config.RuleAllow, "docs.example.com"); err == nil || !strings.Contains(err.Error(), "no file to save project domain rules in") {
		t.Errorf("EditDomainRule(no path) = %v, want a no-file error", err)
	}
	if err := config.EditDomainRule(existing, config.SourceRepo, "", config.RuleAllow, "docs.example.com"); err == nil || !strings.Contains(err.Error(), "repo domain rules cannot be edited") {
		t.Errorf("EditDomainRule(repo) = %v, want a read-only error", err)
	}
	if err := config.EditDomainRule(existing, config.SourceProject, config.RuleAsk, "", "docs.example.com"); err == nil || !strings.Contains(err.Error(), `unsupported domain rule list "ask"`) {
		t.Errorf("EditDomainRule(from ask) = %v, want an unsupported list error", err)
	}
	listed := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(listed, []byte("allow_domains:\n  - docs.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditDomainRule(listed, config.SourceProject, config.RuleAllow, config.RuleAsk, "docs.example.com"); err == nil || !strings.Contains(err.Error(), `unsupported domain rule list "ask"`) {
		t.Errorf("EditDomainRule(to ask) = %v, want an unsupported list error", err)
	}
	if err := config.EditDomainRule(existing, config.SourceProject, config.RuleAllow, "", "docs.example.com"); err == nil || !strings.Contains(err.Error(), `"docs.example.com" is not in allow_domains of `+existing) {
		t.Errorf("EditDomainRule(missing domain) = %v, want a not-in-list error", err)
	}
	if raw, _ := os.ReadFile(existing); string(raw) != src {
		t.Errorf("file = %q, want it untouched", raw)
	}

	missing := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.EditDomainRule(missing, config.SourceGlobal, "", config.RuleDeny, "ads.example.com"); err == nil || !strings.Contains(err.Error(), missing+" does not exist; /setup creates it") {
		t.Errorf("EditDomainRule(missing config.yaml) = %v, want a does-not-exist error", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("config.yaml was created: %v", err)
	}
}

func TestEditDomainRuleKeepsCommentsAndLists(t *testing.T) {
	t.Parallel()

	// A list that is not a list, on both sides of a move.
	scalarAllow := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(scalarAllow, []byte("allow_domains: docs.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditDomainRule(scalarAllow, config.SourceProject, config.RuleAllow, "", "docs.example.com"); err == nil || !strings.Contains(err.Error(), "allow_domains is not a list") {
		t.Errorf("EditDomainRule(from a scalar list) = %v, want a not-a-list error", err)
	}
	scalarDeny := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(scalarDeny, []byte("deny_domains: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditDomainRule(scalarDeny, config.SourceProject, "", config.RuleDeny, "ads.example.com"); err == nil || !strings.Contains(err.Error(), "deny_domains is not a list") {
		t.Errorf("EditDomainRule(to a scalar list) = %v, want a not-a-list error", err)
	}

	project := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := config.EditDomainRule(project, config.SourceProject, "", config.RuleDeny, "docs.example.com"); err != nil {
		t.Fatalf("EditDomainRule add: %v", err)
	}
	if err := config.EditDomainRule(project, config.SourceProject, "", config.RuleDeny, "DOCS.Example.com."); err != nil {
		t.Fatalf("EditDomainRule add again: %v", err)
	}
	raw, _ := os.ReadFile(project)
	if n := strings.Count(string(raw), "docs.example.com"); n != 1 {
		t.Errorf("deny_domains holds the domain %d times:\n%s", n, raw)
	}

	global := writeConfig(t, "# mine\npermissions:\n  # never reached\n  deny_domains:\n    - ads.example.com\n")
	if err := config.EditDomainRule(global, config.SourceGlobal, "", config.RuleAllow, "Docs.Example.com."); err != nil {
		t.Fatalf("EditDomainRule global: %v", err)
	}
	raw, _ = os.ReadFile(global)
	mustContain(t, raw, "# mine", "# never reached", "deny_domains:\n    - ads.example.com", "allow_domains:\n    - docs.example.com")
	cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithEnvLookup(noEnv))
	if err != nil || !slices.Equal(cfg.Permissions.AllowDomains, []string{"docs.example.com"}) {
		t.Fatalf("Load after edit = (%+v, %v)", cfg.Permissions, err)
	}
}

func TestMCPToolRuleListsAndEditing(t *testing.T) {
	t.Parallel()

	p := config.PermissionsConfig{
		AllowMCPTools: []string{"legacy entry", "mcp__git__commit"},
		DenyMCPTools:  []string{"mcp__git__push"},
	}
	if p.MCPToolList(config.RuleAllow) != &p.AllowMCPTools || p.MCPToolList(config.RuleDeny) != &p.DenyMCPTools {
		t.Error("MCPToolList does not point at the MCP tool lists")
	}
	if err := p.EditMCPTool("", config.RuleAllow, "git__commit"); err == nil || !strings.Contains(err.Error(), `must start with "mcp__"`) {
		t.Errorf("EditMCPTool(bad name) = %v, want a format error", err)
	}
	if err := p.EditMCPTool(config.RuleAsk, "", "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `unsupported MCP tool rule list "ask"`) {
		t.Errorf("EditMCPTool(ask, \"\") = %v, want an unsupported list error", err)
	}
	if err := (&config.PermissionsConfig{}).EditMCPTool("", config.RuleAsk, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `unsupported MCP tool rule list "ask"`) {
		t.Errorf("EditMCPTool(\"\", ask) = %v, want an unsupported list error", err)
	}
	if err := p.EditMCPTool(config.RuleDeny, "", "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `"mcp__git__commit" is not in the deny MCP tool list`) {
		t.Errorf("EditMCPTool(missing) = %v, want a not-in-list error", err)
	}
	if !slices.Equal(p.AllowMCPTools, []string{"legacy entry", "mcp__git__commit"}) || !slices.Equal(p.DenyMCPTools, []string{"mcp__git__push"}) {
		t.Fatalf("rules changed after refused edits: %+v", p)
	}

	// A move drops the tool from one list and appends it to the other, leaving
	// an entry the reader would reject where it is.
	if err := p.EditMCPTool(config.RuleAllow, config.RuleDeny, " mcp__git__commit "); err != nil {
		t.Fatalf("EditMCPTool move: %v", err)
	}
	if !slices.Equal(p.AllowMCPTools, []string{"legacy entry"}) || !slices.Equal(p.DenyMCPTools, []string{"mcp__git__push", "mcp__git__commit"}) {
		t.Errorf("after move: allow %v, deny %v", p.AllowMCPTools, p.DenyMCPTools)
	}

	if err := p.EditMCPTool("", config.RuleDeny, "mcp__git__commit"); err != nil {
		t.Fatalf("EditMCPTool add existing: %v", err)
	}
	if !slices.Equal(p.DenyMCPTools, []string{"mcp__git__push", "mcp__git__commit"}) {
		t.Errorf("deny after adding an existing tool = %v", p.DenyMCPTools)
	}
	if err := p.EditMCPTool("", config.RuleAllow, "mcp__git__status"); err != nil {
		t.Fatalf("EditMCPTool add: %v", err)
	}
	if !slices.Equal(p.AllowMCPTools, []string{"legacy entry", "mcp__git__status"}) {
		t.Errorf("allow after add = %v", p.AllowMCPTools)
	}
}

func TestEditMCPToolRuleFileRefusals(t *testing.T) {
	t.Parallel()

	existing := filepath.Join(t.TempDir(), "permissions.yaml")
	const src = "allow_commands:\n  - cargo test\n"
	if err := os.WriteFile(existing, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditMCPToolRule(existing, config.SourceProject, "", config.RuleAllow, "git__commit"); err == nil || !strings.Contains(err.Error(), `must start with "mcp__"`) {
		t.Errorf("EditMCPToolRule(bad name) = %v, want a format error", err)
	}
	if err := config.EditMCPToolRule("  ", config.SourceProject, "", config.RuleAllow, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), "no file to save project MCP tool rules in") {
		t.Errorf("EditMCPToolRule(no path) = %v, want a no-file error", err)
	}
	if err := config.EditMCPToolRule(existing, config.SourceRepo, "", config.RuleAllow, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), "repo MCP tool rules cannot be edited") {
		t.Errorf("EditMCPToolRule(repo) = %v, want a read-only error", err)
	}
	if err := config.EditMCPToolRule(existing, config.SourceProject, config.RuleAsk, "", "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `unsupported MCP tool rule list "ask"`) {
		t.Errorf("EditMCPToolRule(from ask) = %v, want an unsupported list error", err)
	}
	if err := config.EditMCPToolRule(existing, config.SourceProject, config.RuleAllow, "", "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `"mcp__git__commit" is not in allow_mcp_tools of `+existing) {
		t.Errorf("EditMCPToolRule(missing tool) = %v, want a not-in-list error", err)
	}
	if raw, _ := os.ReadFile(existing); string(raw) != src {
		t.Errorf("file = %q, want it untouched", raw)
	}

	listed := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(listed, []byte("allow_mcp_tools:\n  - mcp__git__commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditMCPToolRule(listed, config.SourceProject, config.RuleAllow, config.RuleAsk, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), `unsupported MCP tool rule list "ask"`) {
		t.Errorf("EditMCPToolRule(to ask) = %v, want an unsupported list error", err)
	}

	scalarAllow := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(scalarAllow, []byte("allow_mcp_tools: yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditMCPToolRule(scalarAllow, config.SourceProject, config.RuleAllow, "", "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), "allow_mcp_tools is not a list") {
		t.Errorf("EditMCPToolRule(from a scalar list) = %v, want a not-a-list error", err)
	}
	scalarDeny := filepath.Join(t.TempDir(), "permissions.yaml")
	if err := os.WriteFile(scalarDeny, []byte("deny_mcp_tools: nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditMCPToolRule(scalarDeny, config.SourceProject, "", config.RuleDeny, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), "deny_mcp_tools is not a list") {
		t.Errorf("EditMCPToolRule(to a scalar list) = %v, want a not-a-list error", err)
	}

	missing := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.EditMCPToolRule(missing, config.SourceGlobal, "", config.RuleAllow, "mcp__git__commit"); err == nil || !strings.Contains(err.Error(), missing+" does not exist; /setup creates it") {
		t.Errorf("EditMCPToolRule(missing config.yaml) = %v, want a does-not-exist error", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("config.yaml was created: %v", err)
	}
}

func TestEditMCPToolRuleKeepsCommentsAndDeduplicates(t *testing.T) {
	t.Parallel()

	project := filepath.Join(t.TempDir(), "permissions.yaml")
	const src = "# grants\nallow_mcp_tools:\n  - mcp__git__commit\n"
	if err := os.WriteFile(project, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.EditMCPToolRule(project, config.SourceProject, "", config.RuleAllow, " mcp__git__commit "); err != nil {
		t.Fatalf("EditMCPToolRule add existing: %v", err)
	}
	raw, _ := os.ReadFile(project)
	if strings.Count(string(raw), "mcp__git__commit") != 1 {
		t.Errorf("allow_mcp_tools holds the tool more than once:\n%s", raw)
	}
	mustContain(t, raw, "# grants")

	// Removing the only tool leaves an empty list that is still valid YAML.
	if err := config.EditMCPToolRule(project, config.SourceProject, config.RuleAllow, "", "mcp__git__commit"); err != nil {
		t.Fatalf("EditMCPToolRule remove: %v", err)
	}
	raw, _ = os.ReadFile(project)
	mustContain(t, raw, "# grants", "allow_mcp_tools: []")

	if err := config.EditMCPToolRule(project, config.SourceProject, "", config.RuleDeny, "mcp__git__push"); err != nil {
		t.Fatalf("EditMCPToolRule add deny: %v", err)
	}
	if err := config.EditMCPToolRule(project, config.SourceProject, config.RuleDeny, config.RuleAllow, " mcp__git__push "); err != nil {
		t.Fatalf("EditMCPToolRule move: %v", err)
	}
	loaded, err := config.LoadProjectPermissions(project)
	if err != nil || !slices.Equal(loaded.AllowMCPTools, []string{"mcp__git__push"}) || len(loaded.DenyMCPTools) != 0 {
		t.Fatalf("after move = (%+v, %v)", loaded, err)
	}

	global := writeConfig(t, "# mine\npermissions:\n  # blocked tools\n  deny_mcp_tools:\n    - mcp__git__push\n")
	if err := config.EditMCPToolRule(global, config.SourceGlobal, "", config.RuleAllow, "mcp__git__commit"); err != nil {
		t.Fatalf("EditMCPToolRule global: %v", err)
	}
	raw, _ = os.ReadFile(global)
	mustContain(t, raw, "# mine", "# blocked tools", "deny_mcp_tools:\n    - mcp__git__push", "allow_mcp_tools:\n    - mcp__git__commit")
	cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithEnvLookup(noEnv))
	if err != nil || !slices.Equal(cfg.Permissions.AllowMCPTools, []string{"mcp__git__commit"}) {
		t.Fatalf("Load after edit = (%+v, %v)", cfg.Permissions, err)
	}
}
