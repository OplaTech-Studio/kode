package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// present lists which of names there are in dir.
func present(dir string, names ...string) string {
	var found []string
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			found = append(found, n)
		}
	}
	return strings.Join(found, " ")
}

// Where the sandbox lets no command create anything directly in the root of the project,
// what an allowed command makes there by name is there when it starts.
func TestACommandMakesWhatItNamesInAClosedRoot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		gap, command string
		exit         int
		during       string // what is there while the command runs
		after        string
	}{
		"a folder and a file":         {"closed", "mkdir -p out && go version > log.txt", 0, "log.txt out", "log.txt out"},
		"behind what may fail":        {"closed", "go version && echo x > log.txt", 1, "", ""},
		"a failed command":            {"closed", "go version > log.txt", 1, "log.txt", "log.txt"},
		"a system without the gap":    {"", "mkdir -p out && go version > log.txt", 0, "", ""},
		"a file that is there stays":  {"closed", "go version > old.txt", 1, "old.txt", "old.txt"},
		"a command that is not asked": {"closed", "ls", 0, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "auto")
			root := env.ws.WorktreeRoot
			if strings.Contains(tc.command, "old.txt") {
				writeWorktreeFile(t, root, "old.txt", "")
			}
			during := "not run"
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return tc.gap }}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					during = present(root, "log.txt", "old.txt", "out")
					return procgroup.Result{ExitCode: tc.exit}, nil
				}
			})
			ctx := agent.WithDeliveredRules(t.Context(), agent.NewDeliveredRules())
			args, err := json.Marshal(map[string]any{"command": tc.command})
			if err != nil {
				t.Fatal(err)
			}
			for i, told := range []bool{tc.gap != "", false} {
				out, err := reg.Execute(ctx, "bash", args)
				if err != nil {
					t.Fatal(err)
				}
				if after := present(root, "log.txt", "old.txt", "out"); during != tc.during || after != tc.after {
					t.Errorf("%s: %q was there while it ran and %q afterwards, want %q and %q\n%s", tc.command, during, after, tc.during, tc.after, out.Content)
				}
				if got := strings.Contains(out.Content, "directly in the root of the project"); got != told {
					t.Errorf("run %d is told about the root: %v, want %v", i+1, got, told)
				}
			}
		})
	}
}
