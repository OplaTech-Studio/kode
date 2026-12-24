package memory_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A sub-agent's rules can be narrower than the session's; they also decide
// which directory rule files reach it.
func TestSubdirRulesFollowTheCallingAgentsReadRules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "AGENTS.md"), []byte("layer boundary"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto"},
		WorktreeRoot: dir, HomeKodeDir: filepath.Join(dir, "home"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tracker, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{
		Workspace:     config.WorkspacePaths{WorktreeRoot: dir, HomeDir: filepath.Join(dir, "home")},
		WorkspaceRoot: root,
		Authorizer:    auth,
	})
	if err != nil {
		t.Fatal(err)
	}
	child := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		Authorizer: auth.NarrowChild(true, []string{"Read(pkg/AGENTS.md)"}),
	})
	if got := tracker.LoadOnce(child, "pkg"); got != "" {
		t.Errorf("sub-agent received a rule file it may not read: %q", got)
	}
	if got := tracker.LoadOnce(context.Background(), "pkg"); !strings.Contains(got, "layer boundary") {
		t.Errorf("main agent received %q", got)
	}
}
