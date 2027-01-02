package mcp_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// A server that was started again knows no session of before. The specification has it
// answer 404; servers made with the official SDKs answer 400 and say so in words.
func TestACallOutlivesTheRestartOfItsServer(t *testing.T) {
	t.Parallel()
	const sdk = `{"jsonrpc":"2.0","error":{"code":-32000,"message":"Bad Request: No valid session ID provided"},"id":null}`
	for name, tc := range map[string]struct {
		status   int
		body     string
		sessions int
		want     string
	}{
		"404":                     {http.StatusNotFound, "", 2, "found it"},
		"400 about the session":   {http.StatusBadRequest, sdk, 2, "found it"},
		"400 of a shop":           {http.StatusBadRequest, `{"error":"the card was charged, and the checkout session has expired"}`, 1, "the card was charged"},
		"400 for another reason":  {http.StatusBadRequest, `{"error":"text is missing"}`, 1, "text is missing"},
		"500 that names sessions": {http.StatusInternalServerError, "session store down", 1, "session store down"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			opened, current := 0, ""
			mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case msg.Method == "initialize":
					opened++
					current = fmt.Sprintf("session-%d", opened)
					w.Header().Set("Mcp-Session-Id", current)
				case r.Header.Get("Mcp-Session-Id") != current:
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return true
				}
				return false
			})
			mu.Lock()
			current = "another" // the server was started again
			mu.Unlock()
			if content, _ := callLookup(t, mgr); !strings.Contains(content, tc.want) {
				t.Errorf("call = %s, want %q in it", content, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if opened != tc.sessions {
				t.Errorf("%d sessions were opened, want %d", opened, tc.sessions)
			}
		})
	}
}

func TestAPromptOutlivesTheRestartOfItsServer(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	var restarted atomic.Bool
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		answers := map[string]string{
			"initialize":   `{"protocolVersion":"2025-03-26","capabilities":{"prompts":{}}}`,
			"prompts/list": `{"prompts":[{"name":"review"}]}`,
			"prompts/get":  `{"messages":[{"role":"user","content":{"type":"text","text":"look at it"}}]}`,
		}
		switch result, mine := answers[msg.Method]; {
		case msg.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", opened.Add(1)))
			_, _ = io.WriteString(w, rpcResult(msg.ID, result))
			return true
		case restarted.Load() && r.Header.Get("Mcp-Session-Id") == "session-1":
			w.WriteHeader(http.StatusNotFound)
			return true
		case mine:
			_, _ = io.WriteString(w, rpcResult(msg.ID, result))
			return true
		}
		return false
	})
	restarted.Store(true)
	if text, err := mgr.Prompt(t.Context(), "mcp__srv__review", ""); err != nil || !strings.Contains(text, "look at it") {
		t.Errorf("prompt = %q, %v", text, err)
	}
}

// A server that comes back with news about its tools, and then does not tell them, costs the
// user a call and not the whole session.
func TestAServerThatHangsAfterItsRestart(t *testing.T) {
	t.Parallel()
	var opened, listed atomic.Int32
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		switch {
		case msg.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", opened.Add(1)))
		case msg.Method == "tools/call" && opened.Load() == 1:
			w.WriteHeader(http.StatusNotFound)
			return true
		case msg.Method == "tools/list" && opened.Load() == 2:
			if listed.Add(1) == 1 {
				sendEvents(w, toolsMoved, rpcResult(msg.ID, lookupList))
			} else {
				<-r.Context().Done()
			}
			return true
		}
		return false
	})
	if content, isError := callLookup(t, mgr); !isError || !strings.Contains(content, `"srv" is unavailable`) || listed.Load() != 2 {
		t.Errorf("call = %s after %d lists", content, listed.Load())
	}
}
