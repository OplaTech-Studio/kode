package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// TestAGrantSaysWhatItMeans: "don't ask again" names what is not asked any more. It holds
// for the session even when permissions.yaml cannot be written, and the user hears that the
// question will come again.
func TestAGrantSaysWhatItMeans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		blocked bool
	}{{"it can be saved", false}, {"it cannot", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := filepath.Join(dir, "state")
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default"}, WorktreeRoot: dir,
				HomeKodeDir: filepath.Join(dir, ".kode"), PermissionsFilePath: filepath.Join(state, "permissions.yaml"),
				SandboxAvailable: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.blocked { // a file where the directory of the rules should be
				if err := os.WriteFile(state, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			g := (&app{Authorizer: auth}).approvalGrants()
			for what, notice := range map[string]string{
				"`make check` commands, alone or inside a longer one": g.grantShell(t.Context(), ui.ShellPrompt{CanPersistPrefix: true, PersistPrefixes: []string{"make check"}}),
				"docs.example.com":  g.grantWeb(t.Context(), ui.WebPrompt{Domain: "docs.example.com"}),
				"mcp__docs__search": g.grantMCP(t.Context(), ui.MCPToolPrompt{Tool: "mcp__docs__search"}),
			} {
				want := "kode does not ask again in this project for " + what + " · /permissions takes it back"
				if tc.blocked {
					want = "allowed for this session only, as it could not be saved"
				}
				if !strings.Contains(notice, want) {
					t.Errorf("the user is told %q, want %q", notice, want)
				}
			}
			if plan := auth.EvaluateShell("make check"); plan.Decision != agent.DecisionAllow {
				t.Errorf("the grant is not in force: %+v", plan)
			}
		})
	}
}

// A yes for the session to run outside the sandbox is no rule, and nothing is saved.
func TestAGrantToRunOutsideTheSandbox(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rules := filepath.Join(dir, "state", "permissions.yaml")
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "default"}, WorktreeRoot: dir,
		HomeKodeDir: filepath.Join(dir, ".kode"), PermissionsFilePath: rules, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := ui.ShellPrompt{Outside: true, CanPersistPrefix: true, PersistPrefixes: []string{"kubectl get"}, GrantScope: "`kubectl get` commands outside the sandbox in this session"}
	if got, want := (&app{Authorizer: auth}).approvalGrants().grantShell(t.Context(), req), "kode does not ask again for "+req.GrantScope+" · /permissions takes it back"; got != want {
		t.Errorf("the user is told %q, want %q", got, want)
	}
	if plan := auth.EvaluateShell("kubectl get pods"); plan.Decision != agent.DecisionAsk {
		t.Errorf("it became a rule: %+v", plan)
	}
	if _, agreed := auth.Outside("kubectl get pods"); !agreed {
		t.Error("it is not in force")
	}
	if _, err := os.Stat(rules); err == nil {
		t.Error("it is written down")
	}
}
