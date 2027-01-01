package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func lookupResult(t *testing.T, mgr *mcp.Manager) tools.CallOutput {
	t.Helper()
	out, err := mgr.CallTool(context.Background(), "srv", "lookup", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A tool may work for minutes: a start that takes as long is broken, a call is not. Who
// has set a time for a server means it for both.
func TestAToolGetsMoreTimeThanAStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		timeout, works time.Duration
		took           time.Duration
		want           string
	}{
		"it works for two minutes": {0, 2 * time.Minute, 2 * time.Minute, "found it"},
		"it never ends":            {0, time.Hour, 5 * time.Minute, "timed out after 5m0s"},
		"the user has set a time":  {time.Minute, time.Hour, time.Minute, "timed out after 1m0s; a longer timeout for srv can be set in ~/.kode/config.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{Command: "fake", Timeout: config.Duration(tc.timeout)}
			synctest.Test(t, func(t *testing.T) {
				t.Cleanup(func() { time.Sleep(tc.works) }) // the server has to have ended too
				mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupServer(replyTo("tools/call", func(id json.RawMessage) string {
					time.Sleep(tc.works)
					return rpcResult(id, textResult)
				}))})
				if err := mgr.DiscoverStartup(t.Context()); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				out := lookupResult(t, mgr)
				if took := time.Since(start); took != tc.took || !strings.Contains(out.Content, tc.want) {
					t.Errorf("after %v: %s, want %q after %v", took, out.Content, tc.want, tc.took)
				}
				if out.IsError && !strings.Contains(out.Summary, tc.want) {
					t.Errorf("shown to the user: %q, want %q in it", out.Summary, tc.want)
				}
			})
		})
	}
}
