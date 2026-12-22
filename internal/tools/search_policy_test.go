package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// searchEnv is a workspace for grep and glob with the given read rules.
type searchEnv struct {
	*testSuiteEnv
	reg *tools.Registry
}

func newSearchEnv(t *testing.T, denyPaths, denyCommands []string) searchEnv {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Permissions.DenyPaths = denyPaths
	env.cfg.Permissions.DenyCommands = denyCommands
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              env.cfg.Permissions,
		WorktreeRoot:        env.ws.WorktreeRoot,
		HomeKodeDir:         env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.authorizer = auth
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    auth,
		ReadTracker:   env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return searchEnv{testSuiteEnv: env, reg: reg}
}

func (e searchEnv) write(t *testing.T, rel, content string) {
	t.Helper()
	p := filepath.Join(e.ws.WorktreeRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e searchEnv) link(t *testing.T, target, rel string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(e.ws.WorktreeRoot, rel)); err != nil {
		t.Fatal(err)
	}
}

func (e searchEnv) run(ctx context.Context, t *testing.T, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	out, err := e.reg.Execute(ctx, name, mustJSON(t, args))
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return out
}

func TestSearchToolsHonorReadDenyRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		denyPaths    []string
		denyCommands []string
		tool         string
		args         map[string]any
		hidden       []string // must not appear in the result
		shown        string   // must appear in the result
	}{
		{
			name: "grep over the workspace", denyPaths: []string{".env", "secrets/"},
			tool: "grep", args: map[string]any{"pattern": "TOKEN"},
			hidden: []string{"tok-env", "tok-db", ".env:", "db.txt"}, shown: "tok-visible",
		},
		{
			name: "glob over the workspace", denyPaths: []string{".env", "secrets/"},
			tool: "glob", args: map[string]any{"pattern": "**/*"},
			hidden: []string{".env", "db.txt", "link.txt"}, shown: "ok.txt",
		},
		{
			name: "grep a link to a denied file", denyPaths: []string{".env"},
			tool: "grep", args: map[string]any{"pattern": "TOKEN", "path": "link.txt"},
			hidden: []string{"tok-env"},
		},
		{
			name: "grep a linked directory with a file rule", denyPaths: []string{"secrets/db.txt"},
			tool: "grep", args: map[string]any{"pattern": "TOKEN", "path": "linkdir"},
			hidden: []string{"tok-db"},
		},
		{
			name: "grep a linked directory with a directory rule", denyPaths: []string{"secrets/"},
			tool: "grep", args: map[string]any{"pattern": "TOKEN", "path": "linkdir"},
			hidden: []string{"tok-db"},
		},
		{
			name: "glob a linked directory with a directory rule", denyPaths: []string{"secrets/"},
			tool: "glob", args: map[string]any{"pattern": "*", "path": "linkdir"},
			hidden: []string{"db.txt"},
		},
		{
			name: "grep with a read deny command rule", denyCommands: []string{"Read(.env)"},
			tool: "grep", args: map[string]any{"pattern": "TOKEN"},
			hidden: []string{"tok-env"}, shown: "tok-visible",
		},
		{
			name: "search says how many paths the rules left out", denyPaths: []string{".env", "secrets/"},
			tool: "grep", args: map[string]any{"pattern": "nowhere-to-be-found"},
			hidden: []string{".env", "secrets"}, shown: "left out by deny rules: 4 paths",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newSearchEnv(t, tc.denyPaths, tc.denyCommands)
			env.write(t, ".env", "TOKEN=tok-env\n")
			env.write(t, "secrets/db.txt", "TOKEN=tok-db\n")
			env.write(t, "ok.txt", "TOKEN=tok-visible\n")
			env.link(t, ".env", "link.txt")
			env.link(t, "secrets", "linkdir")

			out := env.run(context.Background(), t, tc.tool, tc.args)
			for _, h := range tc.hidden {
				if strings.Contains(out.Content, h) {
					t.Errorf("result shows %q:\n%s", h, out.Content)
				}
			}
			if !strings.Contains(out.Content, tc.shown) {
				t.Errorf("result lacks %q:\n%s", tc.shown, out.Content)
			}
		})
	}
}

// A sub-agent's narrower rules apply to its own searches.
func TestSearchToolsHonorTheCallingAgentsRules(t *testing.T) {
	t.Parallel()
	env := newSearchEnv(t, nil, nil)
	env.write(t, "notes.txt", "TOKEN=tok-notes\n")
	child := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		Authorizer: env.authorizer.NarrowChild(true, []string{"Read(notes.txt)"}),
	})

	if out := env.run(context.Background(), t, "grep", map[string]any{"pattern": "TOKEN"}); !strings.Contains(out.Content, "tok-notes") {
		t.Fatalf("control: the session's own search must find the file:\n%s", out.Content)
	}
	if out := env.run(child, t, "grep", map[string]any{"pattern": "TOKEN"}); strings.Contains(out.Content, "tok-notes") {
		t.Errorf("sub-agent grep returned a file its rules deny:\n%s", out.Content)
	}
	if out := env.run(child, t, "glob", map[string]any{"pattern": "*.txt"}); strings.Contains(out.Content, "notes.txt") {
		t.Errorf("sub-agent glob listed a file its rules deny:\n%s", out.Content)
	}
}
