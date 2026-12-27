package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A command that only reads runs without a question when all that it reads is in the
// workspace, also where one system takes a word for an option and another for a file.
func TestReadingCommandsStayInTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{}, true)
	outside := filepath.Join(filepath.Dir(f.worktree), "outside")
	for name, text := range map[string]string{
		filepath.Join(outside, "a.go"): "package outside\n", filepath.Join(f.worktree, "one.json"): "{}\n", filepath.Join(f.worktree, "two.json"): "{}\n",
	} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	asks := []string{
		"find -E " + outside + " -type f", "find -x -E ../outside -name '*.go'",
		"go doc -src " + outside + " Secret", "go doc ../outside", "go version -m " + outside + "/a.go",
		"diff o* linkdir*", "jq *.json", "UNIQ a.txt b.txt",
		"unset TMPDIR; cat ${TMPDIR:-/tmp}/x", "TMPDIR=/etc; cat ${TMPDIR:-/tmp}/passwd",
	}
	allowed := []string{"find . -type f", "go doc strings.Cut", "go version", "diff a.txt README.md", "grep --context=2 a a.txt", "wc -l *.json"}
	if runtime.GOOS == "darwin" {
		asks, allowed = append(asks, "grep --context x "+outside+"/a.go"), append(allowed, "find -E . -name a.txt")
	}
	for _, cmd := range asks {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q runs without a question", cmd)
		}
	}
	for _, cmd := range allowed {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
			t.Errorf("%q = %v (%s), want it allowed", cmd, plan.Decision, plan.Reason)
		}
	}
}
