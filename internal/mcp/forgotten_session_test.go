package mcp_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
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
