package agent_test

import (
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A rule that matches a directory covers its files inside the workspace, and
// outside it only when the rule names an absolute path: the names of the
// directories above a file elsewhere are not the rule's business.
func TestDirectoryRulesStopAtTheWorkspaceRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, tc := range []struct {
		rule, path string
		denied     bool
	}{
		{".*", "/home/u/.kode/projects/x/tmp/logs/a.log", false},
		{"**/.*", "/home/u/.kode/projects/x/tmp/logs/a.log", false},
		{".*", "../sibling/a.txt", false},
		{".*", ".cache/a", true},
		{".*", filepath.Join(root, ".ssh", "key"), true},
		{".*", "/home/u/.netrc", true},
		{"/srv/*/private", "/srv/a/private/b/key", true},
	} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell:        "zsh",
			Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{tc.rule}},
			WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		dec, _ := auth.CheckRead(tc.path)
		if got := dec == agent.DecisionDeny; got != tc.denied {
			t.Errorf("rule %q, path %q: denied = %v, want %v", tc.rule, tc.path, got, tc.denied)
		}
	}
}
