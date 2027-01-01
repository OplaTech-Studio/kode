package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A server that gets more tools once it is used starts with the few of before each time. Who
// has approved both lists is not asked again for either, and is for any other.
func TestAServerThatGrowsInUseIsApprovedOnce(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	var more atomic.Value
	more.Store(toolList(plainTool("lookup"), plainTool("extra")))
	start := func(ctx context.Context, spec mcp.StdioSpec) (io.ReadWriteCloser, error) {
		var used atomic.Bool
		return lookupServer(func(method string, id json.RawMessage) []string {
			switch {
			case method == "tools/list" && used.Load():
				return []string{rpcResult(id, more.Load().(string))}
			case method == "tools/call" && !used.Swap(true):
				return []string{toolsMoved, rpcResult(id, textResult)}
			}
			return nil
		})(ctx, spec)
	}
	asked := 0
	yes := &fakeMCPApprover{canAnswer: true, approveServerFn: func(ui.MCPServerPrompt) (bool, error) { asked++; return true, nil }}
	session := func() *mcp.Manager {
		mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: start, Approver: yes})
		if err := mgr.DiscoverStartup(t.Context()); err != nil {
			t.Fatal(err)
		}
		return mgr
	}
	mgr := session()
	wantFound(t, mgr)
	if content, isError := callLookup(t, mgr); !isError || !strings.Contains(content, "modified since trust") {
		t.Fatalf("a list that nobody has approved: %s", content)
	}
	if _, err := mgr.TrustServer(t.Context(), "srv"); err != nil {
		t.Fatal(err)
	}
	for range 3 { // with the few, then with all
		wantFound(t, mgr)
	}
	later := session()
	for range 3 {
		wantFound(t, later)
	}
	if asked != 1 {
		t.Errorf("the user was asked %d times, want once", asked)
	}
	more.Store(toolList(plainTool("lookup"), plainTool("extra"), plainTool("third")))
	last := session()
	wantFound(t, last)
	if content, isError := callLookup(t, last); !isError || !strings.Contains(content, "modified since trust") {
		t.Errorf("a third list: %s", content)
	}
}
