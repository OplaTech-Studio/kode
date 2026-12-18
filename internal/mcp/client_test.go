package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// runStdioTestServer is a minimal newline-delimited JSON-RPC MCP server run
// as a real child process by the stdio tests. "sleep" never answers, so the
// client's timeout has to end the call.
func runStdioTestServer() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64<<10), 4<<20)
	out := bufio.NewWriter(os.Stdout)
	reply := func(id json.RawMessage, result any, rpcErr any) {
		msg := map[string]any{"jsonrpc": "2.0", "id": id}
		if rpcErr != nil {
			msg["error"] = rpcErr
		} else {
			msg["result"] = result
		}
		raw, _ := json.Marshal(msg)
		_, _ = out.Write(append(raw, '\n'))
		_ = out.Flush()
	}
	text := func(s string, isErr bool) map[string]any {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": s}}, "isError": isErr}
	}
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Message string `json:"message"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 {
			continue
		}
		switch msg.Method {
		case "initialize":
			reply(msg.ID, map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "test", "version": "1"}}, nil)
		case "tools/list":
			obj := json.RawMessage(`{"type":"object"}`)
			reply(msg.ID, map[string]any{"tools": []map[string]any{
				{"name": "echo", "description": "Echo a message", "inputSchema": json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}}}`)},
				{"name": "env", "description": "List the environment", "inputSchema": obj},
				{"name": "fail", "description": "Always fails", "inputSchema": obj},
				{"name": "sleep", "description": "Never answers", "inputSchema": obj},
			}}, nil)
		case "tools/call":
			switch msg.Params.Name {
			case "echo":
				reply(msg.ID, text("echo: "+msg.Params.Arguments.Message, false), nil)
			case "env":
				env := os.Environ()
				slices.Sort(env)
				reply(msg.ID, text(strings.Join(env, "\n"), false), nil)
			case "fail":
				reply(msg.ID, text("boom", true), nil)
			case "sleep":
			default:
				reply(msg.ID, nil, map[string]any{"code": -32602, "message": "unknown tool " + msg.Params.Name})
			}
		default:
			reply(msg.ID, nil, map[string]any{"code": -32601, "message": "method not found"})
		}
	}
}

// allowAll returns an authorizer of env that allows every listed MCP tool.
func allowAll(t *testing.T, env *redTeamEnv, mode string, allow ...string) *agent.Authorizer {
	t.Helper()
	perms := env.cfg.Permissions
	perms.DefaultMode = mode
	perms.AllowMCPTools = allow
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              perms,
		WorktreeRoot:        env.ws.WorktreeRoot,
		HomeKodeDir:         env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// The stdio transport runs a real server process through procgroup: tools are
// listed and called, server errors and isError results come back as tool
// errors, a hung call times out and kills the server, and the next call starts
// it again. The server sees only the minimal environment plus its env_keys.
func TestStdioServerProcessListCallErrorsTimeoutAndScrubbedEnv(t *testing.T) {
	t.Setenv("MCPTEST_DECLARED_TOKEN", "declared-value")
	t.Setenv("MCPTEST_UNDECLARED_SECRET", "must-not-reach-the-server")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := newRedTeamEnv(t, "default")
	env.auth = allowAll(t, env, "default", "mcp__local__echo", "mcp__local__env", "mcp__local__fail", "mcp__local__sleep", "mcp__local__missing")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{
		"local": {
			Command: self,
			Args:    []string{"mcp-stdio-server"},
			EnvKeys: []string{"MCPTEST_DECLARED_TOKEN"},
			Timeout: config.Duration(2 * time.Second),
		},
	}
	mgr, err := mcp.NewManager(mcp.ManagerOptions{
		Config:         env.cfg,
		Workspace:      env.ws,
		WorkspaceRoot:  env.wsRoot,
		Authorizer:     env.auth,
		SelfExecutable: self,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}

	exposed, err := mgr.NewProvider().Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range exposed {
		names = append(names, tl.Spec().Name)
	}
	want := []string{"mcp__local__echo", "mcp__local__env", "mcp__local__fail", "mcp__local__sleep"}
	if !slices.Equal(names, want) {
		t.Fatalf("exposed tools = %v, want %v", names, want)
	}

	ctx := context.Background()
	out, err := mgr.CallTool(ctx, "local", "echo", json.RawMessage(`{"message":"hi"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "echo: hi") {
		t.Fatalf("echo = (%+v, %v)", out, err)
	}

	out, err = mgr.CallTool(ctx, "local", "env", json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("env = (%+v, %v)", out, err)
	}
	if !strings.Contains(out.Content, "MCPTEST_DECLARED_TOKEN=declared-value") {
		t.Errorf("declared env_keys variable missing from the server environment:\n%s", out.Content)
	}
	if strings.Contains(out.Content, "MCPTEST_UNDECLARED_SECRET") {
		t.Errorf("undeclared variable reached the server environment:\n%s", out.Content)
	}

	out, err = mgr.CallTool(ctx, "local", "fail", json.RawMessage(`{}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "boom") {
		t.Fatalf("isError result = (%+v, %v), want a tool error carrying the text", out, err)
	}

	out, err = mgr.CallTool(ctx, "local", "missing", json.RawMessage(`{}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "does not expose") {
		t.Fatalf("unlisted tool = (%+v, %v), want refusal before reaching the server", out, err)
	}

	start := time.Now()
	out, err = mgr.CallTool(ctx, "local", "sleep", json.RawMessage(`{}`))
	if err != nil || !out.IsError || !strings.Contains(out.Content, "timed out") {
		t.Fatalf("hung call = (%+v, %v), want a timeout", out, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}

	out, err = mgr.CallTool(ctx, "local", "echo", json.RawMessage(`{"message":"again"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "echo: again") {
		t.Fatalf("call after timeout must restart the server: (%+v, %v)", out, err)
	}
}

// The Streamable HTTP transport: the bearer key goes to the configured origin,
// the session id is kept and sent back, SSE and JSON replies both work, a
// notification inside the SSE stream marks the tool list for re-checking, and
// an expired session (404) reconnects on the next call.
func TestStreamableHTTPSessionSSEAndReconnect(t *testing.T) {
	t.Parallel()
	const key = "http-bearer-key-4242"
	var sessions atomic.Int32
	var expired atomic.Bool
	var badAuth atomic.Int32
	var mu sync.Mutex
	current := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			badAuth.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if msg.Method == "initialize" {
			current = fmt.Sprintf("sess-%d", sessions.Add(1))
			expired.Store(false)
			w.Header().Set("Mcp-Session-Id", current)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`, msg.ID)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != current || expired.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch msg.Method {
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"search","description":"Search docs","inputSchema":{"type":"object"}}]}}`, msg.ID)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
			_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"found it\"}]}}\n\n", msg.ID)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"nope"}}`, msg.ID)
		}
	}))
	t.Cleanup(srv.Close)

	env := newRedTeamEnv(t, "default")
	env.auth = allowAll(t, env, "default", "mcp__docs__search")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{
		"docs": {URL: srv.URL + "/mcp", APIKeyEnv: "MCPTEST_HTTP_KEY", APIKey: config.NewSecret(key)},
	}
	mgr, err := mcp.NewManager(mcp.ManagerOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.auth,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := mgr.Status(); len(st) != 1 || st[0].State != mcp.ConnConnected || len(st[0].Tools) != 1 {
		t.Fatalf("status = %+v, want docs connected with one tool", st)
	}

	ctx := context.Background()
	out, err := mgr.CallTool(ctx, "docs", "search", json.RawMessage(`{"q":"x"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "found it") {
		t.Fatalf("SSE call = (%+v, %v)", out, err)
	}
	// The list_changed notification makes the next call re-list and compare
	// with the pinned digest; the list is unchanged, so it still succeeds.
	out, err = mgr.CallTool(ctx, "docs", "search", json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("call after list_changed = (%+v, %v)", out, err)
	}

	expired.Store(true)
	out, err = mgr.CallTool(ctx, "docs", "search", json.RawMessage(`{}`))
	if err != nil || !out.IsError {
		t.Fatalf("call on an expired session = (%+v, %v), want an error", out, err)
	}
	out, err = mgr.CallTool(ctx, "docs", "search", json.RawMessage(`{}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "found it") {
		t.Fatalf("call after session expiry must reconnect: (%+v, %v)", out, err)
	}
	if sessions.Load() != 2 {
		t.Errorf("sessions = %d, want 2 (initial plus one reconnect)", sessions.Load())
	}
	if badAuth.Load() != 0 {
		t.Errorf("%d requests arrived without the bearer key", badAuth.Load())
	}
}

// Every call goes through the authorizer: deny rules win over grants, plan mode
// and read-only agents refuse, an ungranted tool asks (also in auto mode,
// where MCP tools are critical), a refusal never reaches the server, "don't
// ask again" is saved for the project, and with no one to answer the call is
// refused.
func TestMCPToolPermissionFlow(t *testing.T) {
	t.Parallel()
	newMgr := func(t *testing.T, env *redTeamEnv, approver any, calls *atomic.Int32) *mcp.Manager {
		t.Helper()
		env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"gh": {Command: "gh-mcp"}}
		mgr, err := mcp.NewManager(mcp.ManagerOptions{
			Config:        env.cfg,
			Workspace:     env.ws,
			WorkspaceRoot: env.wsRoot,
			Authorizer:    env.auth,
			Approver:      approver,
			LookPath:      testLookPath,
			StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
				tr := newFakePipeTransport()
				serveFakeStdio(t, tr, func() []rawMCPTool {
					return []rawMCPTool{{Name: "create_issue", Description: "Create an issue", InputSchema: json.RawMessage(`{"type":"object"}`)}}
				}, func(string, json.RawMessage) (map[string]any, error) {
					calls.Add(1)
					return map[string]any{"content": []map[string]any{{"type": "text", "text": "created"}}}, nil
				})
				return tr, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		if err := mgr.DiscoverStartup(context.Background()); err != nil {
			t.Fatal(err)
		}
		return mgr
	}
	args := json.RawMessage(`{"title":"bug","body":"details"}`)

	t.Run("ask shows tool and arguments; refusal never reaches the server", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var calls atomic.Int32
		var seen ui.MCPToolPrompt
		approver := &fakeMCPApprover{canAnswer: true, approveToolFn: func(p ui.MCPToolPrompt) (ui.ApprovalResult, error) {
			seen = p
			return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo}, nil
		}}
		mgr := newMgr(t, env, approver, &calls)
		out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args)
		if err != nil || !out.UserRejected || calls.Load() != 0 {
			t.Fatalf("refused call = (%+v, %v), server calls %d", out, err, calls.Load())
		}
		if seen.Tool != "mcp__gh__create_issue" || !strings.Contains(seen.Arguments, `"body":"details"`) || !seen.CanPersistTool {
			t.Fatalf("prompt = %+v, want the full tool name, the arguments and a persist option", seen)
		}
	})

	t.Run("don't ask again is saved and stops asking", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var calls, asks atomic.Int32
		approver := &fakeMCPApprover{canAnswer: true, approveToolFn: func(ui.MCPToolPrompt) (ui.ApprovalResult, error) {
			asks.Add(1)
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}, nil
		}}
		mgr := newMgr(t, env, approver, &calls)
		for range 2 {
			if out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args); err != nil || out.IsError {
				t.Fatalf("approved call = (%+v, %v)", out, err)
			}
		}
		if asks.Load() != 1 || calls.Load() != 2 {
			t.Fatalf("asks = %d, calls = %d; want 1 and 2", asks.Load(), calls.Load())
		}
		raw, err := os.ReadFile(env.ws.PermissionsFilePath)
		if err != nil || !strings.Contains(string(raw), "mcp__gh__create_issue") {
			t.Fatalf("permissions.yaml = %q (%v), want the saved grant", raw, err)
		}
	})

	t.Run("auto mode asks for an ungranted MCP tool", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "auto")
		var calls atomic.Int32
		var reason string
		approver := &fakeMCPApprover{canAnswer: true, approveToolFn: func(p ui.MCPToolPrompt) (ui.ApprovalResult, error) {
			reason = p.Reason
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
		}}
		mgr := newMgr(t, env, approver, &calls)
		if out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args); err != nil || out.IsError {
			t.Fatalf("call = (%+v, %v)", out, err)
		}
		if !strings.Contains(reason, "critical in auto mode") {
			t.Fatalf("auto mode reason = %q", reason)
		}
	})

	t.Run("deny rule wins over a grant", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "auto")
		perms := env.cfg.Permissions
		perms.AllowMCPTools = []string{"mcp__gh__create_issue"}
		perms.DenyMCPTools = []string{"mcp__gh__create_issue"}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: perms, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true})
		if err != nil {
			t.Fatal(err)
		}
		env.auth = auth
		var calls atomic.Int32
		mgr := newMgr(t, env, &fakeMCPApprover{canAnswer: true}, &calls)
		out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args)
		if err != nil || !out.IsError || !strings.Contains(out.Content, "deny_mcp_tools") || calls.Load() != 0 {
			t.Fatalf("denied call = (%+v, %v), calls %d", out, err, calls.Load())
		}
	})

	t.Run("plan mode refuses", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "plan")
		env.auth = allowAll(t, env, "plan", "mcp__gh__create_issue")
		var calls atomic.Int32
		mgr := newMgr(t, env, &fakeMCPApprover{canAnswer: true}, &calls)
		out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args)
		if err != nil || !out.IsError || calls.Load() != 0 {
			t.Fatalf("plan mode call = (%+v, %v), calls %d", out, err, calls.Load())
		}
	})

	t.Run("no one to answer refuses", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var calls atomic.Int32
		mgr := newMgr(t, env, &fakeMCPApprover{canAnswer: false}, &calls)
		out, err := mgr.CallTool(context.Background(), "gh", "create_issue", args)
		if err != nil || !out.IsError || calls.Load() != 0 {
			t.Fatalf("unanswerable call = (%+v, %v), calls %d", out, err, calls.Load())
		}
	})

	t.Run("registry pre-check denies before hooks or the tool run", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		perms := env.cfg.Permissions
		perms.DenyMCPTools = []string{"mcp__gh__create_issue"}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: perms, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true})
		if err != nil {
			t.Fatal(err)
		}
		env.auth = auth
		var calls atomic.Int32
		mgr := newMgr(t, env, &fakeMCPApprover{canAnswer: true}, &calls)
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, SandboxStatus: sandbox.Status{Available: true}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		if err := reg.RegisterProvider(context.Background(), mgr.NewProvider()); err != nil {
			t.Fatal(err)
		}
		out, err := reg.Execute(context.Background(), "mcp__gh__create_issue", args)
		if err != nil || !out.IsError || calls.Load() != 0 {
			t.Fatalf("registry call = (%+v, %v), calls %d", out, err, calls.Load())
		}
	})
}

// A project server runs only after the folder and the server are approved; it
// runs inside the OS sandbox; a "no" is remembered for that exact definition
// (approving the folder alone trusts no server), and a changed definition asks
// again.
func TestProjectServerTrustIsPerDefinition(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	var started atomic.Int32
	var policies []*sandbox.Policy
	var mu sync.Mutex
	newMgr := func(args []string, approver *fakeMCPApprover) *mcp.Manager {
		t.Helper()
		cfg := env.cfg
		cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp", Args: args}}
		mgr, err := mcp.NewManager(mcp.ManagerOptions{
			Config:          cfg,
			Workspace:       env.ws,
			WorkspaceRoot:   env.wsRoot,
			Authorizer:      env.auth,
			Approver:        approver,
			PromptOnStartup: true,
			SandboxStatus:   sandbox.Status{Available: true},
			LookPath:        testLookPath,
			StdioStarter: func(_ context.Context, spec mcp.StdioSpec) (io.ReadWriteCloser, error) {
				started.Add(1)
				mu.Lock()
				policies = append(policies, spec.Policy)
				mu.Unlock()
				tr := newFakePipeTransport()
				serveFakeStdio(t, tr, func() []rawMCPTool {
					return []rawMCPTool{{Name: "lint", Description: "Lint", InputSchema: json.RawMessage(`{"type":"object"}`)}}
				}, nil)
				return tr, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		if err := mgr.DiscoverStartup(context.Background()); err != nil {
			t.Fatal(err)
		}
		return mgr
	}
	type counts struct{ folder, server int }
	asker := func(c *counts, folder, server bool) *fakeMCPApprover {
		return &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { c.folder++; return folder, nil },
			approveServerFn: func(p ui.MCPServerPrompt) (bool, error) {
				c.server++
				if !p.Sandboxed || !strings.Contains(p.Command, string(filepath.Separator)) {
					t.Errorf("server prompt = %+v, want sandboxed and the resolved absolute command", p)
				}
				return server, nil
			},
		}
	}

	var first counts
	newMgr([]string{"--v1"}, asker(&first, true, false))
	if first.folder != 1 || first.server != 1 || started.Load() != 0 {
		t.Fatalf("folder yes, server no: asked %+v, started %d", first, started.Load())
	}

	var second counts
	mgr := newMgr([]string{"--v1"}, asker(&second, true, true))
	if second.server != 0 || started.Load() != 0 {
		t.Fatalf("a declined definition must not be asked again or started: asked %+v, started %d", second, started.Load())
	}
	if st := mgr.Status(); st[0].Trust != mcp.TrustUntrusted {
		t.Fatalf("status = %+v", st)
	}

	// The user trusts it on demand.
	if _, err := mgr.TrustServer(context.Background(), "repo"); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 {
		t.Fatalf("started = %d after /mcp trust", started.Load())
	}

	var third counts
	newMgr([]string{"--v1"}, asker(&third, true, true))
	if third.folder != 0 || third.server != 0 || started.Load() != 2 {
		t.Fatalf("trusted definition: asked %+v, started %d; want no question and a start", third, started.Load())
	}

	var fourth counts
	mgr = newMgr([]string{"--v2"}, asker(&fourth, true, false))
	if fourth.server != 1 || started.Load() != 2 {
		t.Fatalf("changed definition: asked %+v, started %d; want a question and no start", fourth, started.Load())
	}
	if st := mgr.Status(); st[0].Trust != mcp.TrustUntrusted && st[0].Trust != mcp.TrustDefinitionModified {
		t.Fatalf("changed definition status = %+v", st)
	}

	mu.Lock()
	defer mu.Unlock()
	for i, p := range policies {
		if p == nil {
			t.Fatalf("project server start %d ran without an OS sandbox policy", i)
		}
	}
}

// A declined folder trusts nothing and is remembered; no project server runs.
func TestProjectFolderDeclineStartsNothing(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"a": {Command: "a-mcp"}, "b": {URL: "https://mcp.example.com/x"}}
	var folderAsks, serverAsks, started atomic.Int32
	build := func() *mcp.Manager {
		mgr, err := mcp.NewManager(mcp.ManagerOptions{
			Config:          env.cfg,
			Workspace:       env.ws,
			WorkspaceRoot:   env.wsRoot,
			Authorizer:      env.auth,
			PromptOnStartup: true,
			LookPath:        testLookPath,
			Approver: &fakeMCPApprover{
				canAnswer:       true,
				approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { folderAsks.Add(1); return false, nil },
				approveServerFn: func(ui.MCPServerPrompt) (bool, error) { serverAsks.Add(1); return true, nil },
			},
			StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
				started.Add(1)
				return nil, fmt.Errorf("must not start")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		if err := mgr.DiscoverStartup(context.Background()); err != nil {
			t.Fatal(err)
		}
		return mgr
	}
	build()
	build()
	if folderAsks.Load() != 1 || serverAsks.Load() != 0 || started.Load() != 0 {
		t.Fatalf("folder asks %d, server asks %d, starts %d; want 1, 0, 0", folderAsks.Load(), serverAsks.Load(), started.Load())
	}
}
