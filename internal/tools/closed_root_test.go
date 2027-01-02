package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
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

// writeInto writes into the files of root, and a file into its directories.
func writeInto(t *testing.T, root string, names []string) {
	t.Helper()
	for _, name := range names {
		if info, err := os.Stat(filepath.Join(root, name)); err == nil && info.IsDir() {
			name = filepath.Join(name, "x")
		}
		writeWorktreeFile(t, root, name, "x")
	}
}

// npm, Go and venv make folders and files directly in the root, which took a model three
// calls of other tools for each new project. They find these there, and what they have not
// used is gone afterwards.
func TestAnInstallFindsItsPlaceInAClosedRoot(t *testing.T) {
	t.Parallel()
	const modules, lock = "node_modules", "package-lock.json"
	for name, tc := range map[string]struct {
		before, command string
		during          string
	}{
		"npm":                       {"package.json", "npm install left-pad", modules + " " + lock},
		"npm without a project":     {"", "npm install left-pad", ""},
		"npm for the whole machine": {"package.json", "npm install -g left-pad", ""},
		"npm in another folder":     {"package.json", "cd web && npm install", ""},
		"Go":                        {"go.mod", "go get github.com/google/uuid", "go.sum"},
		"a virtual environment":     {"", "python3 -m venv --system-site-packages ve && ve/bin/pip list", "ve"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "auto")
			root := env.ws.WorktreeRoot
			if tc.before != "" {
				writeWorktreeFile(t, root, tc.before, "{}")
			}
			names, during, works := []string{modules, lock, "go.sum", "ve"}, "not run", false
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return "closed" }}
				o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
					return ui.ApprovalResult{Approved: true}, nil
				}}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					if during = present(root, names...); works {
						writeInto(t, root, strings.Fields(during))
					}
					return procgroup.Result{}, nil
				}
			})
			for _, works = range []bool{false, true} {
				if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command})); err != nil || out.IsError {
					t.Fatalf("%+v, %v", out, err)
				}
				after := ""
				if works {
					after = tc.during
				}
				if got := present(root, names...); during != tc.during || got != after {
					t.Errorf("it found %q and left %q (it worked: %v), want %q and %q", during, got, works, tc.during, after)
				}
			}
		})
	}
}

// The command may write to what kode makes for it, so nothing is made that the rules keep from it.
func TestNothingThatIsDeniedIsMadeInAClosedRoot(t *testing.T) {
	t.Parallel()
	names := []string{"node_modules", "package-lock.json", "go.sum", "out", ".git"}
	for name, tc := range map[string]struct{ rule, command, during string }{
		"a file":                {"Read(go.sum)", "go mod tidy", ""},
		"a file by its pattern": {"Read(*.sum)", "go get example.com/a", ""},
		"a folder":              {"Read(node_modules/**)", "npm install left-pad", "package-lock.json"},
		"the data of git":       {"Read(x)", "python3 -m venv .git", ""},
		"the same in capitals":  {"Read(x)", "python3 -m venv .GIT", ""},
		"what is in a folder":   {"Read(node_modules/*)", "npm install left-pad", "package-lock.json"},
		"a file in a folder":    {"Read(out/secret.env)", "mkdir -p out && touch out/x", ""},
		"a file anywhere":       {"Read(**/.env)", "mkdir -p out && touch out/x", "out"},
		"what is not denied":    {"Read(x)", "go mod tidy", "go.sum"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "auto")
			if err := env.authorizer.EditRule(config.SourceSession, "", config.RuleDeny, tc.rule); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{"go.mod", "package.json"} {
				writeWorktreeFile(t, env.ws.WorktreeRoot, file, "{}")
			}
			during := "not run"
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.SandboxStatus = sandbox.Status{Available: true, Backend: "landlock", Gap: func(context.Context) string { return "closed" }}
				o.Approver = &fakeApprover{interactive: true, onShell: func(ui.ShellPrompt) (ui.ApprovalResult, error) {
					return ui.ApprovalResult{Approved: true}, nil
				}}
				o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					during = strings.ToLower(present(env.ws.WorktreeRoot, names...))
					if entries, _ := filepath.Glob(filepath.Join(env.ws.WorktreeRoot, ".[gG][iI][tT]")); len(entries) > 0 {
						during += " git"
					}
					return procgroup.Result{}, nil
				}
			})
			if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command})); err != nil || during != tc.during {
				t.Errorf("made for it: %q, want %q (%q, %v)", during, tc.during, out.Content, err)
			}
		})
	}
}
