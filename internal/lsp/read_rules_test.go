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

// definition, references, and implementation must omit locations in denied
// files (including via symlinks), and hover must fail closed when definition
// fails with an RPC error instead of leaking documentation from a hidden file.
func TestLocationsAndHoverHonorReadDenyRules(t *testing.T) {
	t.Parallel()
	var root string
	fake := fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/definition": answers(&root, `[
			{"uri":"ROOT/secrets/b.go","range":`+rangeAt("1", "4")+`},
			{"uri":"ROOT/link.go","range":`+rangeAt("2", "1")+`}
		]`),
		"textDocument/references": answers(&root, `[
			{"uri":"ROOT/open.go","range":`+rangeAt("2", "4")+`},
			{"uri":"ROOT/secrets/b.go","range":`+rangeAt("4", "9")+`}
		]`),
		"textDocument/implementation": answers(&root, `[
			{"uri":"ROOT/secrets/b.go","range":`+rangeAt("3", "0")+`}
		]`),
	}}
	env := newLSPTestEnv(t, lspEnvOptions{fake: fake})
	root = env.ws.WorktreeRoot
	env.writeFile(t, "secrets/b.go", "package secrets\n\nvar k = 1\n")
	env.writeFile(t, "open.go", "package main\n\nvar x = 1\n")
	if err := os.Symlink(filepath.Join("secrets", "b.go"), filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secrets/"}},
		WorktreeRoot: root, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := lsp.NewProvider(env.mgr, auth, nil).Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		action string
		want   string
	}{
		{"definition", "no locations found"},
		{"references", "(1 results):\n  open.go:3:5"},
		{"implementation", "no locations found"},
	} {
		out, err := list[0].Execute(t.Context(), json.RawMessage(`{"action":"`+tc.action+`","path":"open.go","line":3,"column":5}`))
		if err != nil {
			t.Fatal(err)
		}
		if out.IsError || !strings.Contains(out.Content, tc.want) || strings.Contains(out.Content, "secrets") || strings.Contains(out.Content, "link.go") {
			t.Errorf("%s: IsError=%v output=%q, want %q without secrets", tc.action, out.IsError, out.Content, tc.want)
		}
	}

	// Hover when definition returns an RPC error must fail closed instead of
	// returning hover text that may come from a denied file.
	hoverEnv := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{replies: map[string]func(json.RawMessage) any{
		"textDocument/definition": func(json.RawMessage) any { return os.ErrPermission },
		"textDocument/hover":      answers(&root, `{"contents":"const Secret = \"hunter2\""}`),
	}}})
	hoverEnv.writeFile(t, "open.go", "package main\n\nvar x = 1\n")
	hoverAuth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secrets/"}},
		WorktreeRoot: hoverEnv.ws.WorktreeRoot, HomeKodeDir: hoverEnv.ws.HomeDir, SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hoverTools, err := lsp.NewProvider(hoverEnv.mgr, hoverAuth, nil).Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out, err := hoverTools[0].Execute(t.Context(), json.RawMessage(`{"action":"hover","path":"open.go","line":3,"column":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if !out.IsError || strings.Contains(out.Content, "hunter2") {
		t.Fatalf("hover on definition RPC error leaked or succeeded: IsError=%v, output=%q", out.IsError, out.Content)
	}
}
