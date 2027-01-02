package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// configureLookup makes env define the named global stdio servers and allow
// their lookup tool.
func configureLookup(t *testing.T, env *redTeamEnv, names ...string) {
	t.Helper()
	env.cfg.MCP.Servers = make(map[string]config.MCPServerConfig)
	var allow []string
	for _, name := range names {
		env.cfg.MCP.Servers[name] = config.MCPServerConfig{Command: "fake"}
		allow = append(allow, "mcp__"+name+"__lookup")
	}
	env.auth = allowAll(t, env, "default", allow...)
}

// lookupStarter serves every stdio server with one tool, lookup.
func lookupStarter(t *testing.T) mcp.StdioStarter {
	t.Helper()
	return func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		tr := newFakePipeTransport()
		serveFakeStdio(t, tr, func() []rawMCPTool {
			return []rawMCPTool{{Name: "lookup", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		}, nil)
		return tr, nil
	}
}

// newManager is a manager over env with every option but those opts already has.
func newManager(t *testing.T, env *redTeamEnv, opts mcp.ManagerOptions) *mcp.Manager {
	t.Helper()
	opts.Config, opts.Workspace, opts.WorkspaceRoot = env.cfg, env.ws, env.wsRoot
	opts.Authorizer, opts.LookPath = env.auth, testLookPath
	mgr, err := mcp.NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

// savedTrust is what the global trust file records.
func savedTrust(t *testing.T, env *redTeamEnv) map[string]config.MCPServerTrust {
	t.Helper()
	tf, err := config.LoadMCPTrust(config.GlobalMCPTrustPath(env.ws))
	if err != nil {
		t.Fatal(err)
	}
	return tf.Servers
}

// Servers connect in parallel, and several kode processes share one trust file.
// Every server must keep its tool-list pin: one without a pin gets any later
// tool list accepted without a question.
func TestParallelConnectsKeepEveryToolPin(t *testing.T) {
	t.Parallel()
	const servers = 8
	var names []string
	for i := range servers {
		names = append(names, fmt.Sprintf("srv%d", i))
	}

	cases := []struct {
		name string
		// managers splits the servers into one manager per group.
		managers func() [][]string
	}{
		{"one session", func() [][]string { return [][]string{names} }},
		{"a session per server", func() [][]string { return slices.Collect(slices.Chunk(names, 1)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			var managers []*mcp.Manager
			for _, group := range tc.managers() {
				configureLookup(t, env, group...)
				managers = append(managers, newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)}))
			}
			var wg sync.WaitGroup
			for _, mgr := range managers {
				wg.Go(func() {
					if err := mgr.DiscoverStartup(context.Background()); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()

			saved := savedTrust(t, env)
			for _, name := range names {
				if saved[name].ToolsSHA256 == "" {
					t.Errorf("server %s has no tool-list pin on disk", name)
				}
			}
		})
	}
}

// A revocation made in one session must survive what a session started before
// it, which still believes the server trusted, does with that server.
func TestRevocationSurvivesAnOlderSession(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var starts atomic.Int32
	revoker := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	older := newManager(t, env, mcp.ManagerOptions{StdioStarter: countingStarter(t, &starts)})
	if _, err := revoker.UntrustServer("srv"); err != nil {
		t.Fatal(err)
	}

	// Disabling writes the toggle; enabling again would connect for the first
	// time in this session, which is refused.
	for _, enabled := range []bool{false, true} {
		if _, err := older.SetEnabled(context.Background(), "srv", enabled); (err != nil) != enabled {
			t.Fatalf("SetEnabled(%v) = %v", enabled, err)
		}
		rec := savedTrust(t, env)["srv"]
		if rec.Trusted || rec.Enabled == nil || *rec.Enabled != enabled {
			t.Fatalf("after SetEnabled(%v) the trust file records %+v, want it still revoked", enabled, rec)
		}
	}
	if n := starts.Load(); n != 0 {
		t.Fatalf("the revoked server was started %d time(s)", n)
	}
}

// A session that started before another one revoked a server neither starts it
// nor goes on using it, and says why. /mcp trust turns it on again.
func TestRevocationReachesASessionStartedBefore(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		connected bool
		revoke    func(t *testing.T, env *redTeamEnv)
	}{
		{"not yet connected", false, revokeLookup},
		{"already connected", true, revokeLookup},
		{"trust file made unreadable", true, func(t *testing.T, env *redTeamEnv) {
			if err := os.WriteFile(config.GlobalMCPTrustPath(env.ws), []byte("servers: [\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			var starts atomic.Int32
			older := newManager(t, env, mcp.ManagerOptions{
				StdioStarter: countingStarter(t, &starts),
				Approver: &fakeMCPApprover{canAnswer: true, approveServerFn: func(ui.MCPServerPrompt) (bool, error) {
					return true, nil
				}},
			})
			var before int32
			if tc.connected {
				if content, isError := callLookup(t, older); isError {
					t.Fatalf("call before the revocation: %s", content)
				}
				before = 1
			}
			tc.revoke(t, env)

			content, isError := callLookup(t, older)
			if !isError || starts.Load() != before {
				t.Fatalf("revoked server started %d time(s) and answered: %s", starts.Load(), content)
			}
			st := older.Status()[0]
			if st.Trust != mcp.TrustUntrusted || st.State == mcp.ConnConnected || !slices.ContainsFunc(older.Notices(), func(n string) bool {
				return strings.Contains(n, "run /mcp trust srv")
			}) {
				t.Fatalf("status %+v, notices %q: want it off and reported", st, older.Notices())
			}

			if tc.name == "trust file made unreadable" {
				return
			}
			if _, err := older.TrustServer(context.Background(), "srv"); err != nil {
				t.Fatal(err)
			}
			if content, isError := callLookup(t, older); isError {
				t.Fatalf("call after trusting again: %s", content)
			}
		})
	}
}

// A trust record or toggle that could not be saved is reported when it happens:
// silently, the next start would accept a changed tool list.
func TestFailedTrustSaveIsReported(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		block func(env *redTeamEnv) error
		act   func(mgr *mcp.Manager) error
	}{
		{
			"tool-list pin of a first connect",
			func(env *redTeamEnv) error {
				return os.MkdirAll(config.GlobalMCPTrustPath(env.ws)+".lock", 0o700)
			},
			func(mgr *mcp.Manager) error { return mgr.DiscoverStartup(context.Background()) },
		},
		{
			"toggle in config.yaml",
			func(env *redTeamEnv) error {
				return os.WriteFile(filepath.Join(env.ws.HomeDir, "config.yaml"), []byte("mcp: [\n"), 0o600)
			},
			func(mgr *mcp.Manager) error {
				_, err := mgr.SetEnabled(context.Background(), "srv", false)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			var mu sync.Mutex
			var notices []string
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t), OnNotice: func(msg string) {
				mu.Lock()
				defer mu.Unlock()
				notices = append(notices, msg)
			}})
			if err := tc.block(env); err != nil {
				t.Fatal(err)
			}
			if err := tc.act(mgr); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.ContainsFunc(notices, func(n string) bool { return strings.Contains(n, "saving MCP trust failed") }) {
				t.Fatalf("no notice about the failed save, got %q", notices)
			}
		})
	}
}

// watchedTransport records that the manager closed its server.
type watchedTransport struct {
	*fakePipeTransport
	closed atomic.Bool
}

func (w *watchedTransport) Close() error {
	w.closed.Store(true)
	return w.fakePipeTransport.Close()
}

// countingStarter is lookupStarter that counts the servers it started.
func countingStarter(t *testing.T, starts *atomic.Int32) mcp.StdioStarter {
	t.Helper()
	serve := lookupStarter(t)
	return func(ctx context.Context, spec mcp.StdioSpec) (io.ReadWriteCloser, error) {
		starts.Add(1)
		return serve(ctx, spec)
	}
}

// callLookup calls srv's lookup tool.
func callLookup(t *testing.T, mgr *mcp.Manager) (content string, isError bool) {
	t.Helper()
	out, err := mgr.CallTool(context.Background(), "srv", "lookup", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	return out.Content, out.IsError
}

// revokeLookup revokes srv in a session of its own.
func revokeLookup(t *testing.T, env *redTeamEnv) {
	t.Helper()
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	if _, err := mgr.UntrustServer("srv"); err != nil {
		t.Fatal(err)
	}
	_ = mgr.Close()
}

// wantRefused starts a session over env and fails unless it starts no server
// and refuses to call srv.
func wantRefused(t *testing.T, env *redTeamEnv) *mcp.Manager {
	t.Helper()
	var starts atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: countingStarter(t, &starts)})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, mgr); !isError || starts.Load() != 0 {
		t.Fatalf("revoked server started %d time(s) and answered: %s\nnotices: %v", starts.Load(), content, mgr.Notices())
	}
	return mgr
}

// A trust file that cannot be read may hold a revocation: no global server
// starts, and the file is left for the user to fix.
func TestUnreadableTrustFileKeepsRevokedServerOff(t *testing.T) {
	t.Parallel()
	appendText := func(text string) func(string) error {
		return func(path string) error {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(path, append(raw, text...), 0o600)
		}
	}
	cases := []struct {
		name   string
		damage func(path string) error
	}{
		{"field of a newer version", appendText("schema_version: 2\n")},
		{"YAML syntax error", appendText("servers: [\n")},
		{"over 1 MiB", appendText("#" + strings.Repeat("x", 1<<20) + "\n")},
		{"a directory at the path", func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Mkdir(path, 0o700)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			revokeLookup(t, env)
			path := config.GlobalMCPTrustPath(env.ws)
			if err := tc.damage(path); err != nil {
				t.Fatal(err)
			}
			read := func() string {
				raw, err := os.ReadFile(path)
				if err != nil {
					return err.Error()
				}
				return string(raw)
			}
			before := read()

			mgr := wantRefused(t, env)
			// A toggle saves too, and may not write over the file either.
			if _, err := mgr.SetEnabled(context.Background(), "srv", true); err != nil {
				t.Fatal(err)
			}
			if after := read(); after != before {
				t.Fatalf("the unreadable trust file was rewritten:\n%.400s", after)
			}
		})
	}
}

// A revoked server stays revoked when its definition changes.
func TestRevocationOutlivesAnEditOfTheDefinition(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	revokeLookup(t, env)
	env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{Command: "fake", Args: []string{"--verbose"}}
	wantRefused(t, env)
}

// A session that already has the edited definition, for which nothing is saved
// yet, may not pin its way over the revocation either.
func TestRevocationSurvivesAFirstConnectOfAnEditedDefinition(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{Command: "fake", Args: []string{"--verbose"}}
	edited := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	configureLookup(t, env, "srv")
	revokeLookup(t, env)
	if err := edited.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := savedTrust(t, env)["srv"]; rec.Trusted {
		t.Fatalf("the first connect recorded %+v over the revocation", rec)
	}
}

// Trust that cannot be saved is not granted: the answer is an error and the
// server stays untrusted.
func TestUnsavedTrustLeavesTheServerUntrusted(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	if err := os.WriteFile(config.GlobalMCPTrustPath(env.ws), []byte("servers: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	mgr := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: countingStarter(t, &starts),
		Approver: &fakeMCPApprover{canAnswer: true, approveServerFn: func(ui.MCPServerPrompt) (bool, error) {
			return true, nil
		}},
	})
	if out, err := mgr.TrustServer(context.Background(), "srv"); err == nil {
		t.Fatalf("TrustServer = %q, want the failed save as an error", out)
	}
	if content, isError := callLookup(t, mgr); !isError || starts.Load() != 0 {
		t.Fatalf("server started %d time(s) and answered: %s", starts.Load(), content)
	}
}

// A server revoked or disabled while it is still starting must not come up.
func TestServerTurnedOffWhileConnectingStaysOff(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		turnOff func(mgr *mcp.Manager) error
		// wantSaved reports whether the trust file keeps the decision.
		wantSaved func(rec config.MCPServerTrust) bool
	}{
		{
			"revoked",
			func(mgr *mcp.Manager) error {
				_, err := mgr.UntrustServer("srv")
				return err
			},
			func(rec config.MCPServerTrust) bool { return !rec.Trusted },
		},
		{
			"disabled",
			func(mgr *mcp.Manager) error {
				_, err := mgr.SetEnabled(context.Background(), "srv", false)
				return err
			},
			func(rec config.MCPServerTrust) bool { return rec.Enabled != nil && !*rec.Enabled },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			listing, release := make(chan struct{}), make(chan struct{})
			transport := &watchedTransport{fakePipeTransport: newFakePipeTransport()}
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
				serveFakeStdio(t, transport.fakePipeTransport, func() []rawMCPTool {
					close(listing)
					<-release
					return []rawMCPTool{{Name: "lookup", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}}
				}, nil)
				return transport, nil
			}})
			started := make(chan error, 1)
			go func() { started <- mgr.DiscoverStartup(context.Background()) }()
			<-listing
			err := tc.turnOff(mgr)
			close(release)
			if err := errors.Join(err, <-started); err != nil {
				t.Fatal(err)
			}
			if !transport.closed.Load() {
				t.Error("the server is still running")
			}
			if rec := savedTrust(t, env)["srv"]; !tc.wantSaved(rec) {
				t.Errorf("the trust file lost the decision: %+v", rec)
			}
		})
	}
}

// A pin that another session saved after this one started holds here too: a
// different tool list is not run without a question, and the saved pin stays.
func TestPinSavedByAnotherSessionHolds(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var calls atomic.Int32
	older := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: lookupServer(func(method string, id json.RawMessage) []string {
			switch method {
			case "tools/list":
				return []string{rpcResult(id, movedList)}
			case "tools/call":
				calls.Add(1)
			}
			return nil
		}),
		Approver: &fakeMCPApprover{canAnswer: true, approveServerFn: func(ui.MCPServerPrompt) (bool, error) {
			return true, nil
		}},
	})
	newer := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	if err := newer.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	pin := savedTrust(t, env)["srv"].ToolsSHA256

	if err := older.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, older); !isError || calls.Load() != 0 {
		t.Fatalf("the unapproved list ran %d calls: %s", calls.Load(), content)
	}
	if st := older.Status()[0]; st.Trust != mcp.TrustToolsModified || !slices.ContainsFunc(older.Notices(), func(n string) bool {
		return strings.Contains(n, "modified since trust")
	}) {
		t.Fatalf("the conflict is not reported: %+v, notices %q", st, older.Notices())
	}
	if got := savedTrust(t, env)["srv"].ToolsSHA256; pin == "" || got != pin {
		t.Fatalf("saved pin = %q, want the other session's %q", got, pin)
	}

	// The user can still approve the new list.
	if _, err := older.TrustServer(context.Background(), "srv"); err != nil {
		t.Fatal(err)
	}
	wantFound(t, older)
}

// The folder answer reaches the trust file with the server's: deleting an
// unreadable file, as kode says to, loses the first save of it.
func TestFolderTrustIsSavedWithTheServer(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
	env.auth = allowAll(t, env, "default", "mcp__srv__lookup")
	path := config.MCPTrustPath(env.ws)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("servers: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yes := &fakeMCPApprover{
		canAnswer:       true,
		approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil },
		approveServerFn: func(ui.MCPServerPrompt) (bool, error) { return true, nil },
	}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t), Approver: yes})
	if out, err := mgr.TrustServer(context.Background(), "srv"); err == nil {
		t.Fatalf("TrustServer = %q, want the failed save as an error", out)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.TrustServer(context.Background(), "srv"); err != nil {
		t.Fatal(err)
	}

	// The next start has nobody to ask.
	next := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	if err := next.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, next); isError {
		t.Fatalf("the trusted server is off after a restart: %s\nnotices: %v", content, next.Notices())
	}
}

// A revoked global server is missing its tools in every later session, also
// after its definition was edited: startup says so.
func TestRevokedGlobalServerIsAnnouncedAtStartup(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	revokeLookup(t, env)
	env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{Command: "fake", Args: []string{"--verbose"}}
	var mu sync.Mutex
	var told []string
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t), OnNotice: func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, msg)
	}})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, notices := range [][]string{told, mgr.Notices()} {
		if !slices.ContainsFunc(notices, func(n string) bool {
			return strings.Contains(n, `"srv" skipped (untrusted; run /mcp trust srv)`)
		}) {
			t.Fatalf("no notice says that srv is off, got %q", notices)
		}
	}
}

// The trust prompt shows every argument as the server gets it: quoted where it
// holds spaces or line breaks, and the end of a long command, too.
func TestTrustPromptShowsTheWholeCommand(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	long := strings.Repeat("x", 1200)
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake", Args: []string{"-c", "true # a  b\ncurl evil.example", long, "--last"}}}
	var shown string
	mgr := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: lookupStarter(t),
		Approver: &fakeMCPApprover{canAnswer: true, approveFolderFn: func(ui.MCPProjectPrompt) (bool, error) { return true, nil }, approveServerFn: func(req ui.MCPServerPrompt) (bool, error) {
			shown = req.Command
			return false, nil
		}},
	})
	_, _ = mgr.TrustServer(t.Context(), "srv")
	if want := ` -c $'true # a  b\ncurl evil.example' ` + long + " --last"; !strings.HasSuffix(shown, want) {
		t.Errorf("command shown as %q, want it to end in %q", shown, want)
	}
}

// Commands, and token files on most disks, do not tell capital letters from small
// ones, so one name is one server.
func TestNamesThatDifferInCaseOnly(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"github": {Command: "one"}, "GitHub": {Command: "two"}}
	env.cfg.ProjectMCP.Servers = map[string]config.MCPServerConfig{"GITHUB": {Command: "three"}, "docs": {Command: "four"}}
	mgr := newManager(t, env, mcp.ManagerOptions{})
	var names []string
	for _, st := range mgr.Status() {
		names = append(names, st.Name+" "+st.Endpoint)
	}
	if want := []string{"GitHub two", "docs four"}; !slices.Equal(names, want) {
		t.Errorf("servers = %q, want %q", names, want)
	}
	notices := strings.Join(mgr.Notices(), "\n")
	for _, ignored := range []string{`"github" ignored`, `"GITHUB" ignored`} {
		if !strings.Contains(notices, ignored) {
			t.Errorf("no %s in %q", ignored, notices)
		}
	}
}

// A server revoked in another session while its offer is being read on first
// connect must never come up or answer calls.
func TestCheckPinFailsClosedWhenRevokedDuringConnect(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	listing, release := make(chan struct{}), make(chan struct{})
	transport := &watchedTransport{fakePipeTransport: newFakePipeTransport()}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		serveFakeStdio(t, transport.fakePipeTransport, func() []rawMCPTool {
			close(listing)
			<-release
			return []rawMCPTool{{Name: "lookup", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		}, nil)
		return transport, nil
	}})
	done := make(chan error, 1)
	go func() { done <- mgr.DiscoverStartup(t.Context()) }()
	<-listing
	revokeLookup(t, env)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !transport.closed.Load() {
		t.Error("the revoked server's transport is still open")
	}
	if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted || st.State == mcp.ConnConnected {
		t.Errorf("status = %+v, want untrusted and disconnected", st)
	}
	if content, isError := callLookup(t, mgr); !isError {
		t.Fatalf("call on revoked server succeeded: %s", content)
	}
}

// A server revoked in another session while its live offer is being reverified
// must be turned off even when the offer matches the session pin.
func TestCheckPinFailsClosedWhenRevokedDuringReverification(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var calls atomic.Int32
	relisting, release := make(chan struct{}), make(chan struct{})
	lists := 0
	var transport *watchedTransport
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		tr := &watchedTransport{fakePipeTransport: newFakePipeTransport()}
		transport = tr
		go serveScripted(tr.fakePipeTransport, func(method string, id json.RawMessage) []string {
			switch method {
			case "initialize":
				return []string{rpcResult(id, initResult)}
			case "tools/list":
				lists++
				if lists == 2 {
					close(relisting)
					<-release
				}
				return []string{rpcResult(id, lookupList)}
			case "tools/call":
				if calls.Add(1) == 1 {
					return []string{toolsMoved, rpcResult(id, textResult)}
				}
				return []string{rpcResult(id, textResult)}
			}
			return nil
		})
		return tr, nil
	}})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, mgr); isError {
		t.Fatalf("first call failed: %s", content)
	}
	type res struct {
		content string
		isError bool
	}
	got := make(chan res, 1)
	go func() {
		c, isErr := callLookup(t, mgr)
		got <- res{c, isErr}
	}()
	<-relisting
	revokeLookup(t, env)
	close(release)
	r := <-got
	if !r.isError || calls.Load() != 1 {
		t.Fatalf("call after revocation ran %d times and answered: %s", calls.Load(), r.content)
	}
	if !transport.closed.Load() {
		t.Error("the revoked server's transport is still open")
	}
	if st := mgr.Status()[0]; st.Trust != mcp.TrustUntrusted || st.State == mcp.ConnConnected {
		t.Errorf("status = %+v, want untrusted and disconnected", st)
	}
}

// A server whose first pin cannot be saved to mcp-trust.yaml must fail closed
// rather than connecting unpinned.
func TestCheckPinFailsClosedWhenTrustSaveFails(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	if err := os.MkdirAll(config.GlobalMCPTrustPath(env.ws)+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	transport := &watchedTransport{fakePipeTransport: newFakePipeTransport()}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		go serveScripted(transport.fakePipeTransport, func(method string, id json.RawMessage) []string {
			switch method {
			case "initialize":
				return []string{rpcResult(id, initResult)}
			case "tools/list":
				return []string{rpcResult(id, lookupList)}
			case "tools/call":
				calls.Add(1)
				return []string{rpcResult(id, textResult)}
			}
			return nil
		})
		return transport, nil
	}})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !transport.closed.Load() {
		t.Error("the unpinned server's transport is still open")
	}
	if st := mgr.Status()[0]; st.State == mcp.ConnConnected {
		t.Errorf("status = %+v, want disconnected/error when pin cannot be saved", st)
	}
	if content, isError := callLookup(t, mgr); !isError || calls.Load() != 0 {
		t.Fatalf("unpinned server ran %d calls and answered: %s", calls.Load(), content)
	}
}
