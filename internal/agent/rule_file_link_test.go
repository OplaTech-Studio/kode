package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A committed link posing as AGENTS.md must not carry a denied file into the
// system prompt; a link to a file the rules allow still works.
func TestRootRulesLinkToADeniedFileStaysOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		target string
		loaded bool
	}{
		{filepath.Join("secrets", "key.txt"), false},
		{filepath.Join("docs", "rules.md"), true},
	} {
		root := t.TempDir()
		for _, dir := range []string{"secrets", "docs"} {
			if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, tc.target), []byte("zebra-material"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tc.target, filepath.Join(root, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell:        "zsh",
			Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secrets/"}},
			WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{WorktreeRoot: root, ReadRules: auth})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(snap.SystemMessage.Content, "zebra-material"); got != tc.loaded {
			t.Errorf("AGENTS.md -> %s: in the prompt = %v, want %v", tc.target, got, tc.loaded)
		}
	}
}
