package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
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
	revoker := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	older := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t)})
	if _, err := revoker.UntrustServer("srv"); err != nil {
		t.Fatal(err)
	}

	// Disabling writes the toggle; enabling again connects for the first time
	// in this session, which would pin the tool list and record it as trusted.
	for _, enabled := range []bool{false, true} {
		if _, err := older.SetEnabled(context.Background(), "srv", enabled); err != nil {
			t.Fatal(err)
		}
		rec := savedTrust(t, env)["srv"]
		if rec.Trusted || rec.Enabled == nil || *rec.Enabled != enabled {
			t.Fatalf("after SetEnabled(%v) the trust file records %+v, want it still revoked", enabled, rec)
		}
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
