package lsp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A language server quotes the code in its diagnostics, so lsp_query refuses a
// file the read rules deny, by its own name or through a link.
func TestQueryToolHonorsReadDenyRules(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{})
	env.writeFile(t, "secrets/b.go", "package secrets\n\nvar y = undefinedIdent\n")
	env.writeFile(t, "open.go", "package main\n\nvar y = undefinedIdent\n")
	if err := os.Symlink(filepath.Join("secrets", "b.go"), filepath.Join(env.ws.WorktreeRoot, "link.go")); err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secrets/"}},
		WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := lsp.NewProvider(env.mgr, auth, nil).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	child := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		Authorizer: auth.NarrowChild(true, []string{"Read(open.go)"}),
	})
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		path    string
		refused bool
	}{
		{"allowed file", context.Background(), "open.go", false},
		{"denied file", context.Background(), "secrets/b.go", true},
		{"link to a denied file", context.Background(), "link.go", true},
		{"denied to the sub-agent only", child, "open.go", true},
	} {
		raw, err := json.Marshal(map[string]any{"action": "diagnostics", "path": tc.path})
		if err != nil {
			t.Fatal(err)
		}
		out, err := list[0].Execute(tc.ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		quoted := strings.Contains(out.Content, "undefinedIdent")
		if quoted == tc.refused || out.IsError != tc.refused {
			t.Errorf("%s: IsError = %v, output %q", tc.name, out.IsError, out.Content)
		}
	}
}
