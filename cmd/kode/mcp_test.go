package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const mcpEchoServerSubcommand = "kode-test-mcp-echo-server"

func init() { testSubcommands[mcpEchoServerSubcommand] = runMCPEchoServer }

// runMCPEchoServer is a one-tool stdio MCP server; with an argument it first
// writes that file, so a test can tell whether it was ever started.
func runMCPEchoServer() {
	if len(os.Args) > 2 {
		_ = os.WriteFile(os.Args[2], []byte("started"), 0o600)
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 {
			continue
		}
		var result string
		switch msg.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-03-26","capabilities":{}}`
		case "tools/list":
			result = `{"tools":[{"name":"echo","description":"Echo","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = `{"content":[{"type":"text","text":"echoed"}]}`
		default:
			result = `{}`
		}
		_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", msg.ID, result)
	}
}

// The app connects a global MCP server at session start, puts its tool in the
// frozen prefix, denies an ungranted call in -p mode with a notice, and never
// starts the repository's untrusted .mcp.json server.
func TestAppWiresMCPServersIntoToolsPrefixAndHeadlessApproval(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	cfgPath := filepath.Join(homeDir, "config.yaml")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	withMCP := fmt.Sprintf("%s\nmcp:\n  servers:\n    echo:\n      command: %q\n      args: [%q]\n", raw, self, mcpEchoServerSubcommand)
	if err := os.WriteFile(cfgPath, []byte(withMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "project-server-started")
	projectJSON := fmt.Sprintf(`{"mcpServers":{"repo":{"command":%q,"args":[%q,%q]}}}`, self, mcpEchoServerSubcommand, marker)
	if err := os.WriteFile(filepath.Join(repoDir, ".mcp.json"), []byte(projectJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	instance, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	var stderr bytes.Buffer
	if err := instance.attachTools(context.Background(), &headlessApprover{w: &stderr}, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}

	if _, ok := instance.Tools.Get("mcp__echo__echo"); !ok {
		t.Fatal("global MCP tool mcp__echo__echo is not registered")
	}
	sess, _, err := instance.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(sess.Prefix().Tools, func(s llm.ToolSpec) bool { return s.Name == "mcp__echo__echo" }) {
		t.Fatal("mcp__echo__echo is missing from the frozen prefix")
	}

	out, err := instance.Tools.Execute(context.Background(), "mcp__echo__echo", []byte(`{}`))
	if err != nil || !out.IsError || !out.UserRejected {
		t.Fatalf("headless ungranted MCP call = (%+v, %v), want a rejection", out, err)
	}
	if !strings.Contains(stderr.String(), "denied MCP tool mcp__echo__echo") {
		t.Errorf("headless notice missing:\n%s", stderr.String())
	}

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the untrusted project .mcp.json server was started")
	}
	if st := instance.MCP.Status(); len(st) != 2 {
		t.Fatalf("status = %+v, want the global and the project server", st)
	}
}

// With every tool family wired (core, code index, memory, artifacts, browser,
// LSP, debugger, skills and an MCP server), two sessions of the same project
// capture byte-identical frozen prefixes with the tools sorted by name.
func TestFrozenPrefixIsDeterministicWithAllToolFamilies(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	cfgPath := filepath.Join(homeDir, "config.yaml")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	withMCP := fmt.Sprintf("%s\nmcp:\n  servers:\n    echo:\n      command: %q\n      args: [%q]\n", raw, self, mcpEchoServerSubcommand)
	if err := os.WriteFile(cfgPath, []byte(withMCP), 0o600); err != nil {
		t.Fatal(err)
	}

	capture := func() ([]byte, []string) {
		t.Helper()
		instance, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
		if err != nil {
			t.Fatalf("newApp: %v", err)
		}
		defer func() { _ = instance.Close() }()
		if err := instance.attachTools(context.Background(), &headlessApprover{w: io.Discard}, nil); err != nil {
			t.Fatalf("attachTools: %v", err)
		}
		sess, _, err := instance.newAgentLoop(nil, agent.TurnHooks{})
		if err != nil {
			t.Fatal(err)
		}
		prefix := sess.Prefix()
		encoded, err := json.Marshal(prefix)
		if err != nil {
			t.Fatalf("marshal prefix: %v", err)
		}
		names := make([]string, 0, len(prefix.Tools))
		for _, s := range prefix.Tools {
			names = append(names, s.Name)
		}
		return encoded, names
	}

	first, names := capture()
	second, _ := capture()
	if !bytes.Equal(first, second) {
		t.Fatal("two sessions of the same project captured different frozen prefixes")
	}
	if !slices.IsSorted(names) {
		t.Fatalf("prefix tools are not sorted by name: %v", names)
	}
	if len(names) != 35 {
		t.Fatalf("prefix has %d tools, want 35 (32 registry tools, task, explore_codebase and 1 MCP; headless omits artifact_write and plan_submit): %v", len(names), names)
	}
	for _, want := range []string{"bash", "browser_open", "debug_start", "mcp__echo__echo", "skill"} {
		if !slices.Contains(names, want) {
			t.Fatalf("prefix is missing %s: %v", want, names)
		}
	}
}
