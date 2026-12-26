package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// TestAGrantThatCannotBeSavedSaysSo: "don't ask again" holds for the session
// even when permissions.yaml cannot be written, and the user hears that the
// question will come again.
func TestAGrantThatCannotBeSavedSaysSo(t *testing.T) {
	t.Parallel()
	const said = "allowed for this session only, as it could not be saved"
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
			var out bytes.Buffer
			g := (&app{Authorizer: auth, activity: ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)}).approvalGrants()
			g.grantShell(t.Context(), ui.ShellPrompt{CanPersistPrefix: true, PersistPrefixes: []string{"make check"}})
			g.grantWeb(t.Context(), ui.WebPrompt{Domain: "docs.example.com"})
			g.grantMCP(t.Context(), ui.MCPToolPrompt{Tool: "mcp__docs__search"})
			want := 0
			if tc.blocked {
				want = 3
			}
			if got := strings.Count(out.String(), said); got != want {
				t.Errorf("the user was told %d times, want %d:\n%s", got, want, out.String())
			}
			if plan := auth.EvaluateShell("make check"); plan.Decision != agent.DecisionAllow {
				t.Errorf("the grant is not in force: %+v", plan)
			}
		})
	}
}
