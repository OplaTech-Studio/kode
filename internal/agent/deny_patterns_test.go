package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func denyAuthorizer(t *testing.T, root string, perms config.PermissionsConfig) *agent.Authorizer {
	t.Helper()
	perms.DefaultMode = "auto"
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:  "zsh",
		Config: perms, WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// Read rules take the glob spellings people write, and a name with brackets
// stays a name beside a wildcard.
func TestReadRulesTakeBracesNegatedClassesAndBracketedNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ rule, denied, allowed string }{
		{"*.{pem,key}", "certs/a.pem", "certs/a.txt"},
		{"*.{pem,key}", "a.key", "a.keys"},
		{"{secrets,private}/", "private/db.txt", "public/db.txt"},
		{"conf/{dev,{qa,prod}}.env", "conf/prod.env", "conf/local.env"},
		{"[!a]*.pem", "b.pem", "a.pem"},
		{"pages/[id].*", "pages/[id].tsx", "pages/index.tsx"},
		{"app/[slug]/**", "app/[slug]/page.tsx", "app/blog/page.tsx"},
		// Braces that list nothing are part of a name.
		{"tpl/{name}.py", "tpl/{name}.py", "tpl/name.py"},
	} {
		for _, perms := range []config.PermissionsConfig{
			{DenyPaths: []string{tc.rule}},
			{DenyCommands: []string{"Read(" + tc.rule + ")"}},
		} {
			auth := denyAuthorizer(t, t.TempDir(), perms)
			if dec, _ := auth.CheckRead(tc.denied); dec != agent.DecisionDeny {
				t.Errorf("rules %v %v do not deny %q", perms.DenyPaths, perms.DenyCommands, tc.denied)
			}
			if dec, reason := auth.CheckRead(tc.allowed); dec == agent.DecisionDeny {
				t.Errorf("rules %v %v deny %q: %s", perms.DenyPaths, perms.DenyCommands, tc.allowed, reason)
			}
			if warnings := auth.RuleWarnings(); len(warnings) != 0 {
				t.Errorf("rules %v %v warn: %q", perms.DenyPaths, perms.DenyCommands, warnings)
			}
		}
	}
}

func TestReadRulesWrittenFromTheHomeDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "work", "repo")
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, perms := range []config.PermissionsConfig{
		{DenyPaths: []string{"~/work/repo/secrets/", "~/.aws"}},
		{DenyPaths: []string{"$HOME/work/repo/secrets/**", "${HOME}/.aws/"}},
		{DenyCommands: []string{"Read(~/work/repo/secrets/**)", "Read(~/.aws/**)"}},
	} {
		auth := denyAuthorizer(t, root, perms)
		for _, target := range []string{"secrets/db.txt", filepath.Join(home, ".aws", "credentials")} {
			if dec, _ := auth.CheckRead(target); dec != agent.DecisionDeny {
				t.Errorf("rules %v %v do not deny %q", perms.DenyPaths, perms.DenyCommands, target)
			}
		}
		if dec, reason := auth.CheckRead("docs/readme.md"); dec == agent.DecisionDeny {
			t.Errorf("rules %v %v deny docs/readme.md: %s", perms.DenyPaths, perms.DenyCommands, reason)
		}
		if warnings := auth.RuleWarnings(); len(warnings) != 0 {
			t.Errorf("rules %v %v warn: %q", perms.DenyPaths, perms.DenyCommands, warnings)
		}
	}
}

// A rule that covers nothing it seems to name is reported, since its owner
// believes the files are protected.
func TestRuleWarningsNameRulesThatCannotCoverWhatTheyName(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	broken := []string{"secrets/[a", root, root + "/", base + "/**", "/"}
	auth := denyAuthorizer(t, root, config.PermissionsConfig{
		DenyPaths:    append([]string{"secrets/", "/etc/hosts", "*.pem", root + "/secrets", root + "/**"}, broken...),
		DenyCommands: []string{"Read(keys/[b)", "rm -rf /"},
	})
	got := auth.RuleWarnings()
	warnings := strings.Join(got, "\n")
	if len(got) != len(broken)+1 {
		t.Errorf("%d warnings, want %d:\n%s", len(got), len(broken)+1, warnings)
	}
	for _, rule := range append(broken, "keys/[b") {
		if !strings.Contains(warnings, `"`+rule+`"`) {
			t.Errorf("no warning names %q:\n%s", rule, warnings)
		}
	}
}

// One rule of a repository cannot expand into patterns without end.
func TestReadRuleWithTooManyBracesIsReported(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("{a,b}", 30)
	auth := denyAuthorizer(t, t.TempDir(), config.PermissionsConfig{DenyPaths: []string{rule}})
	if dec, _ := auth.CheckRead(strings.Repeat("a", 30)); dec == agent.DecisionDeny {
		t.Error("the rule was expanded")
	}
	if warnings := auth.RuleWarnings(); len(warnings) != 1 {
		t.Errorf("warnings = %q", warnings)
	}
}
