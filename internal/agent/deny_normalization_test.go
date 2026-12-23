package agent_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// An accented name has a composed and a decomposed spelling that look the same
// and, on macOS, open the same file, so a rule typed in one covers the other.
func TestReadRuleCoversBothSpellingsOfAName(t *testing.T) {
	t.Parallel()
	const composed, decomposed = "b\u00ed-m\u1eadt", "bi\u0301-ma\u0323\u0302t"
	for _, tc := range []struct{ rule, path string }{
		{composed + "/", decomposed + "/k.txt"},
		{decomposed + "/", composed + "/k.txt"},
		{"**/" + composed, "a/" + decomposed + "/k.txt"},
		{"Read(" + composed + "/)", decomposed + "/k.txt"},
	} {
		root := t.TempDir()
		perms := config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{tc.rule}}
		if strings.HasPrefix(tc.rule, "Read(") {
			perms = config.PermissionsConfig{DefaultMode: "auto", DenyCommands: []string{tc.rule}}
		}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell:        "zsh",
			Config:       perms,
			WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if dec, _ := auth.CheckRead(tc.path); dec != agent.DecisionDeny {
			t.Errorf("rule %+q does not cover %+q", tc.rule, tc.path)
		}
	}
}
