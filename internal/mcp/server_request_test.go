package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// A server that asks something while a call is open gets its answer: this one
// replies to the call only after the reply to its ping.
func TestStdioServerRequestsAreAnswered(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	mgr := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
			tr := newFakePipeTransport()
			go servePingingStdio(tr)
			return tr, nil
		},
	})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if content, isError := callLookup(t, mgr); isError || !strings.Contains(content, "pong received") {
		t.Fatalf("call = %q, want the result sent after the ping was answered", content)
	}
}

func servePingingStdio(tr *fakePipeTransport) {
	dec := json.NewDecoder(tr.serverR)
	send := func(line string) { _, _ = io.WriteString(tr.serverW, line+"\n") }
	var call string
	for {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
		}
		if err := dec.Decode(&msg); err != nil {
			return
		}
		switch {
		case msg.Method == "initialize":
			send(rpcResult(msg.ID, initResult))
		case msg.Method == "tools/list":
			send(rpcResult(msg.ID, lookupList))
		case msg.Method == "tools/call":
			call = string(msg.ID)
			send(`{"jsonrpc":"2.0","id":"server-1","method":"ping"}`)
		case msg.Method == "" && string(msg.ID) == `"server-1"` && msg.Result != nil:
			send(rpcResult(json.RawMessage(call), `{"content":[{"type":"text","text":"pong received"}]}`))
		}
	}
}

// A stream that ends without the reply to the call is an error that says so,
// not an empty result.
func TestHTTPStreamThatEndsWithoutTheReplyFails(t *testing.T) {
	t.Parallel()
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, _ *http.Request, msg httpMessage) bool {
		if msg.Method != "tools/call" {
			return false
		}
		sendEvents(w, `{"jsonrpc":"2.0","method":"notifications/progress"}`)
		return true
	})
	if content, isError := callLookup(t, mgr); !isError || !strings.Contains(content, "without matching JSON-RPC response") {
		t.Fatalf("call = %q (error %v), want the missing reply reported", content, isError)
	}
}
