package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const projectMCPJSON = ".mcp.json"

// A session without an MCP manager asks it nothing and gets an inert answer.
func TestNilManagerAnswersEveryQuestion(t *testing.T) {
	t.Parallel()
	var mgr *mcp.Manager
	ctx := t.Context()
	if err := mgr.DiscoverStartup(ctx); err != nil {
		t.Errorf("DiscoverStartup = %v, want nil", err)
	}
	if err := mgr.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
	if err := mgr.RefreshFrozenTools(nil); err != nil {
		t.Errorf("RefreshFrozenTools = %v, want nil", err)
	}
	if got := mgr.Status(); got != nil {
		t.Errorf("Status = %+v, want nothing", got)
	}
	if got := mgr.Notices(); got != nil {
		t.Errorf("Notices = %q, want nothing", got)
	}
	cases := []struct {
		name string
		run  func() error
	}{
		{"Reconnect", func() error { _, err := mgr.Reconnect(ctx, "srv"); return err }},
		{"SetEnabled", func() error { _, err := mgr.SetEnabled(ctx, "srv", true); return err }},
		{"TrustServer", func() error { _, err := mgr.TrustServer(ctx, "srv"); return err }},
		{"UntrustServer", func() error { _, err := mgr.UntrustServer("srv"); return err }},
		{"ServerTools", func() error { _, _, err := mgr.ServerTools(ctx, "srv"); return err }},
	}
	for _, tc := range cases {
		if err := tc.run(); err == nil || !strings.Contains(err.Error(), "MCP manager is not initialized") {
			t.Errorf("%s = %v, want the manager-not-initialized error", tc.name, err)
		}
	}
}

// The session's own truncator cuts a long tool result; the inner one is only
// the fallback for callers that have none.
func TestToolResultIsCutByTheSessionsTruncator(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	body := strings.Repeat("a line of the build log\n", 200)
	quoted, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	result := `{"content":[{"type":"text","text":` + string(quoted) + `}]}`
	mgr := newManager(t, env, mcp.ManagerOptions{
		Truncator: tools.NewTruncator(tools.TruncatorOptions{MaxBytes: 400, MaxLines: 20}),
		StdioStarter: lookupServer(func(method string, id json.RawMessage) []string {
			if method != "tools/call" {
				return nil
			}
			return []string{rpcResult(id, result)}
		}),
	})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, err := mgr.CallTool(context.Background(), "srv", "lookup", json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("call = %+v, %v", out, err)
	}
	if len(out.Content) > 2<<10 || !strings.Contains(out.Content, "[output truncated:") {
		t.Fatalf("the result was not cut by the session's truncator (%d bytes):\n%s", len(out.Content), out.Content)
	}
}

// A workspace whose directory is gone is reported at once, not as a session
// with no MCP servers.
func TestMissingWorktreeIsReported(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	ws := env.ws
	ws.WorktreeRoot = filepath.Join(t.TempDir(), "gone")
	cfg := env.cfg
	cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
	if _, err := mcp.NewManager(mcp.ManagerOptions{Config: cfg, Workspace: ws, LookPath: testLookPath}); err == nil || !strings.Contains(err.Error(), "mcp:") {
		t.Fatalf("NewManager = %v, want the missing workspace reported", err)
	}
}

// symlinkProjectMCPJSON puts a link at the project's .mcp.json.
func symlinkProjectMCPJSON(t *testing.T, env *redTeamEnv, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(env.repoDir, projectMCPJSON)); err != nil {
		t.Fatal(err)
	}
}

// A project .mcp.json that cannot be read safely defines no server, and says
// what was wrong with it.
func TestProjectMCPJSONThatCannotBeReadIsIgnored(t *testing.T) {
	t.Parallel()
	const validJSON = `{"mcpServers":{"extra":{"command":"fake"}}}`
	cases := []struct {
		name  string
		place func(t *testing.T, env *redTeamEnv)
		want  string
	}{
		{"a link out of the worktree", func(t *testing.T, env *redTeamEnv) {
			target := filepath.Join(t.TempDir(), "outside.json")
			if err := os.WriteFile(target, []byte(validJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkProjectMCPJSON(t, env, target)
		}, "escapes workspace confinement"},
		{"a link into the git metadata", func(t *testing.T, env *redTeamEnv) {
			symlinkProjectMCPJSON(t, env, filepath.Join(env.repoDir, ".git", "config"))
		}, "escapes workspace confinement"},
		{"a link that points at itself", func(t *testing.T, env *redTeamEnv) {
			symlinkProjectMCPJSON(t, env, projectMCPJSON)
		}, "locate .mcp.json"},
		{"a link to nothing", func(t *testing.T, env *redTeamEnv) {
			symlinkProjectMCPJSON(t, env, "gone.json")
		}, "no such file or directory"},
		{"a directory", func(t *testing.T, env *redTeamEnv) {
			if err := os.Mkdir(filepath.Join(env.repoDir, projectMCPJSON), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "is not a regular file"},
		{"more than 1 MiB", func(t *testing.T, env *redTeamEnv) {
			big := append([]byte(validJSON), bytes.Repeat([]byte(" "), 1<<20)...)
			if err := os.WriteFile(filepath.Join(env.repoDir, projectMCPJSON), big, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "exceeds 1 MiB limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			tc.place(t, env)
			mgr := newManager(t, env, mcp.ManagerOptions{})
			if got := mgr.Status(); len(got) != 0 {
				t.Fatalf("servers = %+v, want none from an unreadable .mcp.json", got)
			}
			if !slices.ContainsFunc(mgr.Notices(), func(n string) bool {
				return strings.Contains(n, "project .mcp.json ignored") && strings.Contains(n, tc.want)
			}) {
				t.Fatalf("notices = %q, want the reason %q", mgr.Notices(), tc.want)
			}
		})
	}
}

// A project .mcp.json server whose name is taken already is left out; the one
// that was there goes on being used.
func TestProjectMCPJSONNamesakeIsIgnored(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"docs": {Command: "from-yaml"}}
	doc := `{"mcpServers":{"DOCS":{"command":"from-json"},"extra":{"command":"other"}}}`
	if err := os.WriteFile(filepath.Join(env.repoDir, projectMCPJSON), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := newManager(t, env, mcp.ManagerOptions{})
	var got []string
	for _, st := range mgr.Status() {
		got = append(got, st.Name+" "+st.Endpoint)
	}
	if want := []string{"docs from-yaml", "extra other"}; !slices.Equal(got, want) {
		t.Fatalf("servers = %q, want %q", got, want)
	}
	if !slices.ContainsFunc(mgr.Notices(), func(n string) bool {
		return strings.Contains(n, `project (.mcp.json) MCP server "DOCS" ignored: shadowed by project (.kode.yaml) MCP server "docs"`)
	}) {
		t.Fatalf("notices = %q, want the shadowed name reported", mgr.Notices())
	}
}

// A server switched off keeps that through a restart, whichever trust file
// holds the toggle, and no process is started for it.
func TestDisabledServersStayOffAcrossSessions(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"global-srv": {Command: "fake"}}
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"project-srv": {Command: "fake"}}
	off := false
	if err := config.SaveMCPTrust(config.GlobalMCPTrustPath(env.ws), config.MCPTrustFile{
		Servers: map[string]config.MCPServerTrust{"global-srv": {Trusted: true, Enabled: &off}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMCPTrust(config.MCPTrustPath(env.ws), config.MCPTrustFile{
		Servers: map[string]config.MCPServerTrust{"project-srv": {Trusted: false, Enabled: &off}},
	}); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: countingStarter(t, &starts)})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := starts.Load(); n != 0 {
		t.Fatalf("the disabled servers started %d time(s)", n)
	}
	status := mgr.Status()
	if len(status) != 2 {
		t.Fatalf("status = %+v, want both servers", status)
	}
	for _, st := range status {
		if st.Enabled || st.State != mcp.ConnDisabled {
			t.Errorf("server %s = %+v, want it off and disabled", st.Name, st)
		}
	}
}

// Status names what a server needs to authenticate without showing the value.
func TestStatusShowsHowAServerAuthenticates(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{
		"unset": {URL: "https://mcp.example.com/a", APIKeyEnv: "MCP_TOKEN"},
		"set":   {URL: "https://mcp.example.com/b", APIKeyEnv: "MCP_TOKEN", APIKey: config.NewSecret("a-real-token")},
		"local": {Command: "fake", EnvKeys: []string{"A_TOKEN", "B_TOKEN"}},
	}
	mgr := newManager(t, env, mcp.ManagerOptions{})
	want := map[string]string{
		"unset": "MCP_TOKEN (unset)",
		"set":   "MCP_TOKEN (set)",
		"local": "env_keys=A_TOKEN,B_TOKEN",
	}
	status := mgr.Status()
	if len(status) != len(want) {
		t.Fatalf("status = %+v, want %d servers", status, len(want))
	}
	for _, st := range status {
		if st.AuthSummary != want[st.Name] {
			t.Errorf("server %s shows auth %q, want %q", st.Name, st.AuthSummary, want[st.Name])
		}
		if strings.Contains(st.AuthSummary, "a-real-token") {
			t.Errorf("server %s shows its credential: %q", st.Name, st.AuthSummary)
		}
	}
}

// A server whose process is gone reads as disconnected, still trusted, before
// anything tried to call it again.
func TestGoneServerIsShownDisconnected(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	transport := &watchedTransport{fakePipeTransport: newFakePipeTransport()}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		serveFakeStdio(t, transport.fakePipeTransport, func() []rawMCPTool {
			return []rawMCPTool{{Name: "lookup", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		}, nil)
		return transport, nil
	}})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := mgr.Status()[0]; st.State != mcp.ConnConnected {
		t.Fatalf("status = %+v, want it connected", st)
	}
	if err := transport.serverW.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); mgr.Status()[0].State == mcp.ConnConnected && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	st := mgr.Status()[0]
	if st.State != mcp.ConnDisconnected || !st.Enabled || st.Trust != mcp.TrustTrusted {
		t.Fatalf("status = %+v, want it disconnected and still trusted", st)
	}
}

// A startup already cancelled starts no server and says so.
func TestDiscoverStartupStopsOnACancelledContext(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var starts atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: countingStarter(t, &starts)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mgr.DiscoverStartup(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("DiscoverStartup = %v, want context.Canceled", err)
	}
	if n := starts.Load(); n != 0 {
		t.Fatalf("a cancelled startup started %d server(s)", n)
	}
}

// A project server is skipped, and nothing is started, when nobody can be
// asked about it.
func TestProjectServerIsSkippedWhenNobodyCanAnswer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		approver any
	}{
		{"no approver", nil},
		{"an approver that cannot answer", &fakeMCPApprover{canAnswer: false}},
		{"an approver for other questions", &hookConfirmApprover{interactive: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp"}}
			var starts atomic.Int32
			mgr := newManager(t, env, mcp.ManagerOptions{
				PromptOnStartup: true,
				Approver:        tc.approver,
				StdioStarter:    countingStarter(t, &starts),
			})
			if err := mgr.DiscoverStartup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if n := starts.Load(); n != 0 {
				t.Fatalf("the project server started %d time(s)", n)
			}
			if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted {
				t.Errorf("status = %+v, want it untrusted", st)
			}
			if !slices.ContainsFunc(mgr.Notices(), func(n string) bool {
				return strings.Contains(n, `project MCP server "repo"`) && strings.Contains(n, "run /mcp trust repo")
			}) {
				t.Errorf("notices = %q, want the skipped server named", mgr.Notices())
			}
		})
	}
}

// A trust question the user cancels stops the startup with its error, and the
// project server is never started.
func TestCancelledTrustQuestionStopsStartup(t *testing.T) {
	t.Parallel()
	boom := errors.New("dialog cancelled")
	cases := []struct {
		name     string
		approver *fakeMCPApprover
	}{
		{"the folder question", &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return false, boom },
		}},
		{"the server question", &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil },
			approveServerFn: func(ui.MCPServerPrompt) (bool, error) { return false, boom },
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp"}}
			var starts atomic.Int32
			mgr := newManager(t, env, mcp.ManagerOptions{
				PromptOnStartup: true,
				Approver:        tc.approver,
				StdioStarter:    countingStarter(t, &starts),
			})
			if err := mgr.DiscoverStartup(context.Background()); !errors.Is(err, boom) {
				t.Fatalf("DiscoverStartup = %v, want the cancelled dialog", err)
			}
			if n := starts.Load(); n != 0 {
				t.Fatalf("the project server started %d time(s)", n)
			}
		})
	}
}

// Every /mcp action on a name that is not configured says so and leaves the
// configured servers alone.
func TestUnknownServerName(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	ctx := t.Context()
	actions := []struct {
		name string
		run  func() error
	}{
		{"set enabled", func() error { _, err := mgr.SetEnabled(ctx, "nope", true); return err }},
		{"trust", func() error { _, err := mgr.TrustServer(ctx, "nope"); return err }},
		{"untrust", func() error { _, err := mgr.UntrustServer("nope"); return err }},
		{"list tools", func() error { _, _, err := mgr.ServerTools(ctx, "nope"); return err }},
		{"reconnect", func() error { _, err := mgr.Reconnect(ctx, "nope"); return err }},
	}
	for _, a := range actions {
		if err := a.run(); err == nil || !strings.Contains(err.Error(), `unknown MCP server "nope"`) {
			t.Errorf("%s = %v, want the unknown-server error", a.name, err)
		}
	}
	if st := mgr.Status(); len(st) != 1 || st[0].Name != "srv" {
		t.Errorf("status = %+v, want srv alone", st)
	}
}

// /mcp trust says it needs a terminal when nobody can answer.
func TestTrustServerNeedsATerminal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		approver any
	}{
		{"no approver", nil},
		{"an approver that cannot answer", &fakeMCPApprover{canAnswer: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": {Command: "repo-mcp"}}
			mgr := newManager(t, env, mcp.ManagerOptions{Approver: tc.approver})
			if out, err := mgr.TrustServer(context.Background(), "repo"); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
				t.Fatalf("TrustServer = %q, %v; want the terminal error", out, err)
			}
			if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted {
				t.Errorf("status = %+v, want it untrusted", st)
			}
		})
	}
}

// /mcp trust on a server that is trusted already asks nothing and says so.
func TestTrustServerOnATrustedServer(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var asked atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{Approver: &fakeMCPApprover{
		canAnswer:       true,
		approveServerFn: func(ui.MCPServerPrompt) (bool, error) { asked.Add(1); return false, nil },
	}})
	out, err := mgr.TrustServer(context.Background(), "srv")
	if err != nil || out != "MCP server srv is already trusted" {
		t.Fatalf("TrustServer = %q, %v; want it to say it is trusted already", out, err)
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("the trusted server was put to the user %d time(s)", n)
	}
}

// trustProjectServer asks to trust the project server repo, with the folder
// and server questions answered by folder and server.
func trustProjectServer(t *testing.T, env *redTeamEnv, disabled bool, starter mcp.StdioStarter, folder, server func() (bool, error)) (*mcp.Manager, string, error) {
	t.Helper()
	off := false
	srv := config.MCPServerConfig{Command: "repo-mcp"}
	if disabled {
		srv.Enabled = &off
	}
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"repo": srv}
	env.auth = allowAll(t, env, "default", "mcp__repo__lookup")
	mgr := newManager(t, env, mcp.ManagerOptions{
		Approver: &fakeMCPApprover{
			canAnswer:       true,
			approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return folder() },
			approveServerFn: func(ui.MCPServerPrompt) (bool, error) { return server() },
		},
		StdioStarter: starter,
	})
	out, err := mgr.TrustServer(context.Background(), "repo")
	return mgr, out, err
}

// A project server that is not approved is left untrusted, no process is
// started and nothing is recorded.
func TestTrustServerRefusals(t *testing.T) {
	t.Parallel()
	boom := errors.New("dialog cancelled")
	yes := func() (bool, error) { return true, nil }
	cases := []struct {
		name    string
		folder  func() (bool, error)
		server  func() (bool, error)
		want    string
		wantErr error
	}{
		{"folder dialog cancelled", func() (bool, error) { return false, boom }, yes, "", boom},
		{"folder trust declined", func() (bool, error) { return false, nil }, yes, "project MCP folder trust declined", nil},
		{"server dialog cancelled", yes, func() (bool, error) { return false, boom }, "", boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			var starts atomic.Int32
			mgr, out, err := trustProjectServer(t, env, false, countingStarter(t, &starts), tc.folder, tc.server)
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("TrustServer = %q, %v; want %v", out, err, tc.wantErr)
			}
			if tc.wantErr == nil && (err != nil || out != tc.want) {
				t.Fatalf("TrustServer = %q, %v; want %q", out, err, tc.want)
			}
			if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted || starts.Load() != 0 {
				t.Fatalf("status = %+v, started %d time(s); want it still untrusted", st, starts.Load())
			}
			if saved := projectTrust(t, env); len(saved) != 0 {
				t.Fatalf("saved trust = %+v, want nothing recorded", saved)
			}
		})
	}
}

// A trusted project server is recorded and connected; one that will not start
// is reported but keeps the trust the user gave.
func TestTrustServerGrants(t *testing.T) {
	t.Parallel()
	yes := func() (bool, error) { return true, nil }
	t.Run("switched off", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var starts atomic.Int32
		mgr, out, err := trustProjectServer(t, env, true, countingStarter(t, &starts), yes, yes)
		want := "✓ trusted MCP server repo (currently disabled; run /mcp enable repo)"
		if err != nil || out != want {
			t.Fatalf("TrustServer = %q, %v; want %q", out, err, want)
		}
		if st := mgr.Status()[0]; st.Enabled || st.State != mcp.ConnDisabled || starts.Load() != 0 {
			t.Fatalf("status = %+v, started %d time(s); want it trusted but still off", st, starts.Load())
		}
		if rec := projectTrust(t, env)["repo"]; !rec.Trusted {
			t.Fatalf("saved trust = %+v, want it recorded", rec)
		}
	})
	t.Run("connected", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var starts atomic.Int32
		mgr, out, err := trustProjectServer(t, env, false, countingStarter(t, &starts), yes, yes)
		want := "✓ trusted and connected MCP server repo (1 tool(s); run /clear to refresh session tool specs)"
		if err != nil || out != want {
			t.Fatalf("TrustServer = %q, %v; want %q", out, err, want)
		}
		if st := mgr.Status()[0]; st.State != mcp.ConnConnected || len(st.Tools) != 1 || starts.Load() != 1 {
			t.Fatalf("status = %+v, started %d time(s); want it connected once with its tool", st, starts.Load())
		}
	})
	t.Run("will not start", func(t *testing.T) {
		t.Parallel()
		env := newRedTeamEnv(t, "default")
		var starts atomic.Int32
		mgr, out, err := trustProjectServer(t, env, false, func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
			starts.Add(1)
			return nil, errors.New("no such binary")
		}, yes, yes)
		if err == nil || !strings.Contains(err.Error(), "trusted MCP server repo, but connection failed: no such binary") {
			t.Fatalf("TrustServer = %q, %v; want the failed connection as an error", out, err)
		}
		st := mgr.Status()[0]
		if !st.Enabled || st.Trust != mcp.TrustTrusted || !strings.Contains(st.Error, "no such binary") || starts.Load() != 1 {
			t.Fatalf("status = %+v, started %d time(s); want the trust kept and the failure shown", st, starts.Load())
		}
		if rec := projectTrust(t, env)["repo"]; !rec.Trusted {
			t.Fatalf("saved trust = %+v, want it recorded", rec)
		}
	})
}

// projectTrust is what the project trust file records.
func projectTrust(t *testing.T, env *redTeamEnv) map[string]config.MCPServerTrust {
	t.Helper()
	tf, err := config.LoadMCPTrust(config.MCPTrustPath(env.ws))
	if err != nil {
		t.Fatal(err)
	}
	return tf.Servers
}

// A revocation that cannot be written is still a revocation: the error names
// the failure and the server answers nothing afterwards.
func TestUntrustServerThatCannotSave(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		block func(env *redTeamEnv) error
	}{
		{"the trust file cannot be written", func(env *redTeamEnv) error {
			return os.MkdirAll(config.GlobalMCPTrustPath(env.ws)+".lock", 0o700)
		}},
		{"the sign-in tokens cannot be deleted", func(env *redTeamEnv) error {
			dir := filepath.Dir(config.MCPTokensPath(config.GlobalMCPTrustPath(env.ws), "srv"))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			return os.MkdirAll(filepath.Join(dir, "srv.yaml.lock"), 0o700)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
			if err := tc.block(env); err != nil {
				t.Fatal(err)
			}
			if err := mgr.DiscoverStartup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if out, err := mgr.UntrustServer("srv"); err == nil {
				t.Fatalf("UntrustServer = %q, want the failed removal as an error", out)
			}
			if content, isError := callLookup(t, mgr); !isError {
				t.Fatalf("the revoked server still answers: %s", content)
			}
			if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted || st.State == mcp.ConnConnected {
				t.Fatalf("status = %+v, want it revoked and disconnected", st)
			}
		})
	}
}

// /mcp reconnect refuses a server that may not run, and a name nobody knows.
func TestReconnectRefusesAServerThatMayNotRun(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	ctx := t.Context()
	if _, err := mgr.SetEnabled(ctx, "srv", false); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Reconnect(ctx, "srv"); err == nil || !strings.Contains(err.Error(), `MCP server "srv" is disabled; run /mcp enable srv first`) {
		t.Fatalf("reconnect of a disabled server = %v", err)
	}
	if _, err := mgr.SetEnabled(ctx, "srv", true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.UntrustServer("srv"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Reconnect(ctx, "srv"); err == nil || !strings.Contains(err.Error(), `MCP server "srv" is untrusted; run /mcp trust srv first`) {
		t.Fatalf("reconnect of an untrusted server = %v", err)
	}
}

// /mcp reconnect in a session with no MCP servers says so.
func TestReconnectWithNoServersConfigured(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	mgr := newManager(t, env, mcp.ManagerOptions{})
	out, err := mgr.Reconnect(t.Context(), "")
	if err != nil || out != "no MCP servers configured" {
		t.Fatalf("Reconnect = %q, %v; want no servers configured", out, err)
	}
}

// /mcp reconnect srv starts the server again and reports what it found.
func TestReconnectAServer(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var starts atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: countingStarter(t, &starts)})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	out, err := mgr.Reconnect(context.Background(), "srv")
	want := "✓ reconnected MCP server srv (1 tool(s); changes to tool specs apply after /clear or next session)"
	if err != nil || out != want {
		t.Fatalf("Reconnect = %q, %v; want %q", out, err, want)
	}
	if n := starts.Load(); n != 2 {
		t.Fatalf("the server started %d time(s), want a second process", n)
	}
	if content, isError := callLookup(t, mgr); isError {
		t.Fatalf("the reconnected server does not answer: %s", content)
	}
}

// /mcp reconnect brings back every enabled, trusted server, names the ones
// that would not start and leaves the ones that are switched off alone.
func TestReconnectEveryEnabledServer(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "a", "b", "c")
	serve := lookupStarter(t)
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(ctx context.Context, spec mcp.StdioSpec) (io.ReadWriteCloser, error) {
		if spec.Server == "b" {
			return nil, errors.New("b will not start")
		}
		return serve(ctx, spec)
	}})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetEnabled(context.Background(), "c", false); err != nil {
		t.Fatal(err)
	}
	out, err := mgr.Reconnect(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "reconnected 1 MCP server(s) (changes to tool specs apply after /clear or next session)") ||
		!strings.Contains(out, "\n  [warn] b: b will not start") || strings.Contains(out, "c:") {
		t.Fatalf("Reconnect = %q, want a with b's failure and c left out", out)
	}
	wantStates := map[string]mcp.ConnState{"a": mcp.ConnConnected, "b": mcp.ConnError, "c": mcp.ConnDisabled}
	for _, st := range mgr.Status() {
		if st.State != wantStates[st.Name] {
			t.Errorf("server %s = %+v, want state %s", st.Name, st, wantStates[st.Name])
		}
	}
}

// A refresh of the frozen tools follows the servers that are trusted now, and
// the registry of a new session replaces exactly the MCP tools.
func TestRefreshFrozenToolsFollowsTheServers(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	ctx := t.Context()
	if err := mgr.DiscoverStartup(ctx); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(nil)
	if err := mgr.RefreshFrozenTools(reg); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get("mcp__srv__lookup"); !ok {
		t.Fatal("the trusted server's tool is not in the registry after a refresh")
	}

	if _, err := mgr.SetEnabled(ctx, "srv", false); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RefreshFrozenTools(reg); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get("mcp__srv__lookup"); ok {
		t.Fatal("a switched-off server's tool is still in the registry")
	}

	if _, err := mgr.SetEnabled(ctx, "srv", true); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RefreshFrozenTools(nil); err != nil {
		t.Fatal(err)
	}
	frozen, err := mgr.NewProvider().Tools(ctx)
	if err != nil || len(frozen) != 1 || frozen[0].Spec().Name != "mcp__srv__lookup" {
		t.Fatalf("frozen tools = %+v, %v; want the re-enabled server's tool", frozen, err)
	}
}

// Every credential a server is configured with is hidden from what the server
// sends back; a value too short to be one is not mistaken for it.
func TestServerCredentialsAreScrubbed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		values map[string]config.Secret
		reply  string
		want   string
		hidden []string
	}{
		{
			"the longest value wins",
			map[string]config.Secret{"A": config.NewSecret("abcd"), "B": config.NewSecret("abcdef")},
			"token abcdef and abcd here",
			"token [REDACTED] and [REDACTED] here",
			[]string{"abcd", "abcdef"},
		},
		{
			"values of the same length",
			map[string]config.Secret{"A": config.NewSecret("aaaa"), "B": config.NewSecret("bbbb")},
			"aaaa then bbbb",
			"[REDACTED] then [REDACTED]",
			[]string{"aaaa", "bbbb"},
		},
		{
			"a value too short to hide",
			map[string]config.Secret{"A": config.NewSecret(" ab ")},
			"the ab config",
			"the ab config",
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			srv := env.cfg.MCP.Servers["srv"]
			srv.Env = tc.values
			env.cfg.MCP.Servers["srv"] = srv
			var told []string
			mgr := newManager(t, env, mcp.ManagerOptions{
				OnSecret: func(secrets ...config.Secret) {
					for _, s := range secrets {
						told = append(told, s.Value())
					}
				},
				StdioStarter: lookupServer(func(method string, id json.RawMessage) []string {
					if method != "tools/call" {
						return nil
					}
					return []string{rpcFailure(id, tc.reply)}
				}),
			})
			if err := mgr.DiscoverStartup(context.Background()); err != nil {
				t.Fatal(err)
			}
			slices.Sort(told)
			if want := slices.Sorted(slices.Values(tc.hidden)); !slices.Equal(told, want) {
				t.Errorf("reported secrets = %q, want %q", told, want)
			}
			out, err := mgr.CallTool(context.Background(), "srv", "lookup", json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("result = %q, want it to hold %q", out.Content, tc.want)
			}
		})
	}
}
