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
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	mcpEchoServerSubcommand = "kode-test-mcp-echo-server"
	mcpWideServerSubcommand = "kode-test-mcp-wide-server"
)

func init() {
	const echo = `{"name":"echo","description":"Echo","inputSchema":{"type":"object"}}`
	testSubcommands[mcpEchoServerSubcommand] = func() { serveTestMCP(echo) }
	testSubcommands[mcpWideServerSubcommand] = func() {
		list := make([]string, 64)
		for i := range list {
			list[i] = fmt.Sprintf(`{"name":"thing_%02d","description":"Do thing %d with a path and a limit.","inputSchema":{"type":"object","properties":{"path":{"type":"string"},"limit":{"type":"integer"}}}}`, i, i)
		}
		serveTestMCP(strings.Join(list, ","))
	}
}

// serveTestMCP is a stdio MCP server with the given tool definitions; with an
// argument it first writes that file, so a test can tell whether it was ever
// started.
func serveTestMCP(toolList string) {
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
			result = `{"tools":[` + toolList + `]}`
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

// testMCPServer is the config section of a global server named name that the
// test binary runs as the given subcommand.
func testMCPServer(t *testing.T, name, subcommand string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("mcp:\n  servers:\n    %s:\n      command: %q\n      args: [%q]\n", name, self, subcommand)
}

// startWithEchoServer starts a session with the command line args and the echo
// MCP server, and returns the tools its first request offers and its notices.
func startWithEchoServer(t *testing.T, args ...string) (instance *app, offered []string, notices string) {
	t.Helper()
	opts, err := parseFlags(args)
	if err != nil {
		t.Fatal(err)
	}
	opts.HomeDir, opts.CWD = newTUITestRepo(t, "http://127.0.0.1:1", testMCPServer(t, "echo", mcpEchoServerSubcommand))
	instance, err = newApp(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	var status bytes.Buffer
	activity := ui.NewActivity(ui.NewRenderer(&status, ui.NewStyles(true)), false, nil)
	if err := instance.attachTools(context.Background(), &headlessApprover{w: io.Discard}, activity); err != nil {
		t.Fatal(err)
	}
	sess, _, err := instance.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sess.Prefix().Tools {
		offered = append(offered, s.Name)
	}
	return instance, offered, status.String()
}

// --allowed-tools decides exactly what the first request offers, sub-agent
// tools included, and nothing else runs when the model calls it anyway.
func TestAllowedToolsAreTheWholeSession(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		args []string
		want []string
		call string // a tool the model tries anyway
	}{
		{"named tools", []string{"--allowed-tools", "read_file,grep", "--allowed-tools", "browser_open"}, []string{"browser_open", "grep", "read_file"}, "task"},
		{"task without explorers", []string{"--allowed-tools", "task read_file"}, []string{"read_file", "task"}, "explore_codebase"},
		{"one MCP server", []string{"--allowed-tools", "mcp__echo"}, []string{"mcp__echo__echo"}, "bash"},
		{"one tool taken away again", []string{"--allowed-tools", "bash*", "--disallowed-tools", "bash_kill"}, []string{"bash", "bash_output"}, "bash_kill"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			instance, offered, _ := startWithEchoServer(t, tc.args...)
			if !slices.Equal(offered, tc.want) {
				t.Errorf("the session offers %v, want %v", offered, tc.want)
			}
			res, err := instance.Subagents.Execute(context.Background(), tc.call, json.RawMessage(`{"description":"d","prompt":"p","query":"q","command":"true"}`))
			if err != nil || !res.IsError || !strings.Contains(res.Content, "unknown tool") {
				t.Errorf("%s ran although it is not offered: %+v, %v", tc.call, res, err)
			}
		})
	}
}

func TestAllowedToolsTheSessionLacksAreNamed(t *testing.T) {
	t.Parallel()

	_, offered, notices := startWithEchoServer(t, "--allowed-tools", "web_search,task,read_file")
	if !slices.Equal(offered, []string{"read_file", "task"}) || strings.Count(notices, "--allowed-tools ") != 1 ||
		!strings.Contains(notices, "--allowed-tools web_search: this session has no such tool") {
		t.Errorf("offered %v with notices %q", offered, notices)
	}
}

func TestDisallowedToolsAreGone(t *testing.T) {
	t.Parallel()

	_, offered, notices := startWithEchoServer(t, "--disallowed-tools", "mcp,bash*,task,explore_codebase,mcp__ehco")
	for _, name := range []string{"mcp__echo__echo", "bash", "bash_output", "bash_kill", "task", "explore_codebase"} {
		if slices.Contains(offered, name) {
			t.Errorf("the session still offers %s: %v", name, offered)
		}
	}
	if !slices.Contains(offered, "read_file") {
		t.Errorf("read_file is gone too: %v", offered)
	}
	if want := "mcp__ehco names no tool of a connected MCP server"; !strings.Contains(notices, want) {
		t.Errorf("no notice %q in %q", want, notices)
	}
}

// A deferred MCP tool called through use_tool passes the same permission
// checks as a direct call, and events name the tool that runs.
func TestDeferredMCPCallIsJudgedLikeADirectOne(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, perms string
		args        []string
		want        string // in the tool result
		isError     bool
	}{
		{name: "not granted", want: "was not approved", isError: true},
		{name: "granted", perms: "permissions:\n  allow_mcp_tools: [mcp__echo__echo]\n", want: "echoed"},
		{name: "granted and denied", perms: "permissions:\n  allow_mcp_tools: [mcp__echo__echo]\n  deny_mcp_tools: [mcp__echo__echo]\n", want: "deny", isError: true},
		{name: "granted in plan mode", perms: "permissions:\n  allow_mcp_tools: [mcp__echo__echo]\n", args: []string{"--permission-mode", "plan"}, want: "plan mode", isError: true},
		{name: "taken away", args: []string{"--disallowed-tools", "mcp__echo"}, want: "unknown tool", isError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeSSEServer(t, func(turn, _ int) []string {
				delta := `{"content":"done"}`
				if turn == 1 {
					delta = `{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"use_tool","arguments":"{\"name\":\"mcp__echo__echo\",\"arguments\":{}}"}}]}`
				}
				return []string{`data: {"choices":[{"delta":` + delta + `}]}`, `data: [DONE]`}
			})
			opts, err := parseFlags(append([]string{"--output-format", "stream-json", "-p", "go"}, tc.args...))
			if err != nil {
				t.Fatal(err)
			}
			// A second deferred pack keeps use_tool offered when the flag
			// takes the server's only tool away.
			opts.HomeDir, opts.CWD = newTUITestRepo(t, srv.URL,
				"tools:\n  deferred: [mcp, browser]\n"+tc.perms+testMCPServer(t, "echo", mcpEchoServerSubcommand))
			var stdout bytes.Buffer
			if err := runApp(context.Background(), opts, strings.NewReader(""), &stdout, io.Discard); err != nil {
				t.Fatal(err)
			}
			events, _ := decodeNDJSONLines(t, stdout.String())
			var use, result parsedPrintEvent
			for _, ev := range events {
				switch ev.Type {
				case "tool_use":
					use = ev
				case "tool_result":
					result = ev
				}
			}
			if use.Name != "mcp__echo__echo" {
				t.Errorf("the event names %q, want the tool that runs", use.Name)
			}
			if result.IsError != tc.isError || !strings.Contains(result.Content, tc.want) {
				t.Errorf("result %+v, want %q (error %v)", result, tc.want, tc.isError)
			}
		})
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
	appendConfig(t, homeDir, fmt.Sprintf("tools:\n  packs: [web, browser, terminal, debug, artifacts]\n  deferred: []\nmcp:\n  servers:\n    echo:\n      command: %q\n      args: [%q]\n", self, mcpEchoServerSubcommand))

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
	if len(names) != 43 {
		t.Fatalf("prefix has %d tools, want 43 (40 registry tools, task, explore_codebase and 1 MCP; headless omits artifact_write and plan_submit): %v", len(names), names)
	}
	for _, want := range []string{"bash", "browser_open", "debug_start", "mcp__echo__echo", "skill"} {
		if !slices.Contains(names, want) {
			t.Fatalf("prefix is missing %s: %v", want, names)
		}
	}
}

// Without a program that opens it, the address of the sign-in page is still
// there to copy.
func TestSignInAddressIsShownWithoutABrowser(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var out bytes.Buffer
	a := &app{activity: ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(false)), false, nil)}
	address := "https://login.example/authorize?state=" + strings.Repeat("x", 200)
	a.openSignIn(t.Context(), address)
	if got := out.String(); !strings.Contains(got, "Open this address in a browser on this machine") || !strings.Contains(got, "\n"+address+"\n") {
		t.Errorf("shown: %q", got)
	}
}
