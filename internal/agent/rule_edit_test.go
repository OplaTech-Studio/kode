package agent_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// ruleAuthorizer builds an Authorizer the way kode does: config.yaml rules,
// then the repository's .kode.yaml rules and --allow appended to them.
func ruleAuthorizer(t *testing.T) (auth *agent.Authorizer, globalPath, permFile string) {
	t.Helper()
	dir := t.TempDir()
	globalPath = filepath.Join(dir, "config.yaml")
	permFile = filepath.Join(dir, "projects", "p", "permissions.yaml")
	global := "# my settings\npermissions:\n  # commands I trust\n  allow_commands:\n    - go test # fast\n  deny_commands:\n    - rm -rf\n"
	if err := os.WriteFile(globalPath, []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(permFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(permFile, []byte("# grants\nallow_commands:\n  - cargo test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := config.PermissionsConfig{AskCommands: []string{"git push"}}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh",
		Config: config.PermissionsConfig{
			DefaultMode:   "default",
			AllowCommands: []string{"go test", "make"},
			AskCommands:   []string{"git push"},
			DenyCommands:  []string{"rm -rf"},
		},
		WorktreeRoot:        dir,
		PermissionsFilePath: permFile,
		SandboxAvailable:    true,
		GlobalConfigPath:    globalPath,
		RepoRules:           repo,
		SessionAllow:        []string{"make"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth, globalPath, permFile
}

func ruleStrings(rules []config.PermissionRule) []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = string(r.Source) + "/" + string(r.List) + "/" + r.Prefix
	}
	return out
}

func TestRulesListEverySourceSeparately(t *testing.T) {
	t.Parallel()
	auth, _, _ := ruleAuthorizer(t)
	want := []string{
		"global/allow/go test", "global/deny/rm -rf",
		"project/allow/cargo test",
		"repo/ask/git push",
		"session/allow/make",
	}
	if got := ruleStrings(auth.Rules()); !slices.Equal(got, want) {
		t.Fatalf("Rules = %q, want %q", got, want)
	}
}

func TestEditRuleSavesWithCommentsAndAppliesAtOnce(t *testing.T) {
	t.Parallel()
	auth, globalPath, permFile := ruleAuthorizer(t)

	// Add a project deny rule: denied at once, saved next to the grants.
	if err := auth.EditRule(config.SourceProject, "", config.RuleDeny, "terraform  apply"); err != nil {
		t.Fatal(err)
	}
	if p := auth.EvaluateShell("terraform apply -auto-approve"); p.Decision != agent.DecisionDeny {
		t.Fatalf("new deny rule not applied: %+v", p)
	}
	raw, _ := os.ReadFile(permFile)
	if !strings.Contains(string(raw), "# grants") || !strings.Contains(string(raw), "- terraform apply") {
		t.Fatalf("permissions.yaml = %q, want the comment kept and the rule added", raw)
	}

	// Move the global allow rule to ask: it asks now; the comments stay.
	if err := auth.EditRule(config.SourceGlobal, config.RuleAllow, config.RuleAsk, "go test"); err != nil {
		t.Fatal(err)
	}
	if p := auth.EvaluateShell("go test ./..."); p.Decision != agent.DecisionAsk {
		t.Fatalf("moved rule not applied: %+v", p)
	}
	raw, _ = os.ReadFile(globalPath)
	for _, want := range []string{"# my settings", "# commands I trust", "ask_commands:", "- go test"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("config.yaml = %q, missing %q", raw, want)
		}
	}
	if cfg, err := config.Load(config.WithGlobalConfigPath(globalPath)); err != nil ||
		len(cfg.Permissions.AllowCommands) != 0 || !slices.Equal(cfg.Permissions.AskCommands, []string{"go test"}) {
		t.Fatalf("config.yaml after move = (%+v, %v)", cfg.Permissions, err)
	}

	// Remove the session-only --allow rule: no file is touched.
	if err := auth.EditRule(config.SourceSession, config.RuleAllow, "", "make"); err != nil {
		t.Fatal(err)
	}
	if p := auth.EvaluateShell("make build"); p.Decision == agent.DecisionAllow && len(p.DirectArgv) > 0 {
		t.Fatalf("removed session rule still allows: %+v", p)
	}
	want := []string{"global/ask/go test", "global/deny/rm -rf", "project/allow/cargo test", "project/deny/terraform apply", "repo/ask/git push"}
	if got := ruleStrings(auth.Rules()); !slices.Equal(got, want) {
		t.Fatalf("Rules = %q, want %q", got, want)
	}

	// The next session reads the saved project rules.
	next, err := agent.NewAuthorizer(agent.AuthorizerOptions{Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default"}, PermissionsFilePath: permFile, SandboxAvailable: true})
	if err != nil {
		t.Fatal(err)
	}
	if p := next.EvaluateShell("terraform apply"); p.Decision != agent.DecisionDeny {
		t.Fatalf("saved deny rule not loaded: %+v", p)
	}
}

func TestEditRuleRefusesWhatItMustNotChange(t *testing.T) {
	t.Parallel()
	auth, _, _ := ruleAuthorizer(t)
	cases := []struct {
		name string
		edit func() error
	}{
		{"repository rules are read-only", func() error {
			return auth.EditRule(config.SourceRepo, config.RuleAsk, "", "git push")
		}},
		{"allowing a shell would allow anything", func() error {
			return auth.EditRule(config.SourceProject, "", config.RuleAllow, "bash")
		}},
		{"control characters", func() error {
			return auth.EditRule(config.SourceProject, "", config.RuleDeny, "rm\x1b[2J")
		}},
		{"removing a rule that is not there", func() error {
			return auth.EditRule(config.SourceProject, config.RuleAllow, "", "npm test")
		}},
		{"a sub-agent", func() error {
			return auth.NarrowChild(false, nil).EditRule(config.SourceProject, "", config.RuleDeny, "x")
		}},
	}
	for _, tc := range cases {
		if err := tc.edit(); err == nil {
			t.Errorf("%s: want an error", tc.name)
		}
	}
	if got := len(auth.Rules()); got != 5 {
		t.Fatalf("rules changed by refused edits: %q", ruleStrings(auth.Rules()))
	}
}

func TestSetModeSwitchesTheSharedSession(t *testing.T) {
	t.Parallel()
	auth, _, _ := ruleAuthorizer(t)
	child := auth.NarrowChild(false, nil)
	if err := auth.SetMode(agent.ModeAuto); err != nil || child.Mode() != agent.ModeAuto {
		t.Fatalf("SetMode = %v, child mode %s", err, child.Mode())
	}
	if err := child.SetMode(agent.ModePlan); err == nil {
		t.Fatal("a sub-agent must not switch the mode")
	}
	if err := auth.SetMode("yolo"); err == nil {
		t.Fatal("an unknown mode must be refused")
	}
}

func TestWebDomainPermissionsAskInAutoModeAndPersistAcrossSessions(t *testing.T) {
	t.Parallel()
	auth, globalPath, permFile := ruleAuthorizer(t)

	// Even in auto mode, network access is critical and asks for ungranted domains.
	if err := auth.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	if dec, _ := auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionAsk {
		t.Fatalf("auto mode without grant = %s, want ask", dec)
	}

	// Read-only sub-agents cannot reach the network or persist domain grants.
	ro := auth.NarrowChild(true, nil)
	if dec, _ := ro.EvaluateDomain("docs.example.com"); dec != agent.DecisionDeny {
		t.Fatalf("read-only sub-agent = %s, want deny", dec)
	}
	if err := ro.PersistWebDomain("docs.example.com"); err == nil {
		t.Fatal("read-only sub-agent persisted a domain grant")
	}

	// Persisting a domain allows it immediately across the session (including trailing FQDN dot).
	if err := auth.PersistWebDomain("Docs.Example.com."); err != nil {
		t.Fatalf("PersistWebDomain: %v", err)
	}
	if dec, _ := auth.EvaluateDomain("docs.example.com."); dec != agent.DecisionAllow {
		t.Fatalf("after PersistWebDomain = %s, want allow", dec)
	}

	// Deny always wins over allow.
	if err := auth.EditDomain(config.SourceGlobal, "", config.RuleDeny, "docs.example.com"); err != nil {
		t.Fatalf("EditDomain global deny: %v", err)
	}
	if dec, _ := auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionDeny {
		t.Fatalf("deny must override allow, got %s", dec)
	}

	// Removing the global deny restores the project allow; reloading from disk keeps both files valid.
	if err := auth.EditDomain(config.SourceGlobal, config.RuleDeny, "", "docs.example.com"); err != nil {
		t.Fatalf("EditDomain remove global deny: %v", err)
	}
	if dec, _ := auth.EvaluateDomain("docs.example.com"); dec != agent.DecisionAllow {
		t.Fatalf("after removing global deny = %s, want allow", dec)
	}
	if _, err := config.Load(config.WithGlobalConfigPath(globalPath)); err != nil {
		t.Fatalf("config.yaml invalid after domain edits: %v", err)
	}
	reloaded, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:               "zsh",
		Config:              config.PermissionsConfig{DefaultMode: "default"},
		PermissionsFilePath: permFile,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatalf("reload Authorizer: %v", err)
	}
	if dec, _ := reloaded.EvaluateDomain("docs.example.com"); dec != agent.DecisionAllow {
		t.Fatalf("reloaded Authorizer = %s, want allow", dec)
	}
}
