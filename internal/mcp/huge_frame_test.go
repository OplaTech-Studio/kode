package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// answerTwoCalls is a server with the tools big and small. It answers once both are
// called, and first the one whose answer is too long.
func answerTwoCalls(from io.Reader, to io.Writer) {
	dec := json.NewDecoder(from)
	reply := func(id json.RawMessage, result any) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		_, _ = to.Write(append(raw, '\n'))
	}
	says := func(text string) any {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	}
	schema := json.RawMessage(`{"type":"object"}`)
	asked := map[string]json.RawMessage{}
	for {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := dec.Decode(&msg); err != nil {
			return
		}
		switch msg.Method {
		case "initialize":
			reply(msg.ID, map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1.0"}})
		case "tools/list":
			reply(msg.ID, map[string]any{"tools": []map[string]any{{"name": "big", "inputSchema": schema}, {"name": "small", "inputSchema": schema}}})
		case "tools/call":
			if asked[msg.Params.Name] = msg.ID; len(asked) == 2 {
				reply(asked["big"], says(strings.Repeat("x", 5<<20)))
				reply(asked["small"], says("small ok"))
			}
		}
	}
}

// Two calls of one server are under way. An answer that is too long ends its own call
// and leaves the other one alone, whose answer comes after it.
func TestAHugeAnswerEndsOnlyItsOwnCall(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
	env.auth = allowAll(t, env, "default", "mcp__srv__big", "mcp__srv__small")
	starter := func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
		tr := newFakePipeTransport()
		go answerTwoCalls(tr.serverR, tr.serverW)
		return tr, nil
	}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: starter})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var big tools.CallOutput
	wg.Go(func() { big, _ = mgr.CallTool(context.Background(), "srv", "big", json.RawMessage(`{}`)) })
	small, err := mgr.CallTool(context.Background(), "srv", "small", json.RawMessage(`{}`))
	wg.Wait()
	if err != nil || small.IsError || !strings.Contains(small.Content, "small ok") {
		t.Errorf("the small call: %+v, %v", small, err)
	}
	if !big.IsError || !strings.Contains(big.Content, "exceeds 4 MiB") {
		t.Errorf("the big call: %+v", big)
	}
}
