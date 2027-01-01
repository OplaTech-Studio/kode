package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
)

type httpMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// httpLookupTimeout is how long the server of startHTTPLookup may take.
const httpLookupTimeout = 2 * time.Second

// startHTTPLookup is a session over an HTTP server with the tool lookup that is
// well-behaved except where handle answers a message itself and reports true.
func startHTTPLookup(t *testing.T, handle func(http.ResponseWriter, *http.Request, httpMessage) bool) *mcp.Manager {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read to the end, so the server notices a client that drops the stream.
		raw, err := io.ReadAll(r.Body)
		var msg httpMessage
		if err != nil || json.Unmarshal(raw, &msg) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if handle(w, r, msg) {
			return
		}
		result, known := map[string]string{"initialize": initResult, "tools/list": lookupList, "tools/call": textResult}[msg.Method]
		if !known {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, rpcResult(msg.ID, result))
	}))
	t.Cleanup(srv.Close)
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{URL: srv.URL + "/mcp", Timeout: config.Duration(httpLookupTimeout)}
	mgr := newManager(t, env, mcp.ManagerOptions{})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return mgr
}

// sendEvents writes data as events of a stream and flushes them.
func sendEvents(w http.ResponseWriter, data ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, d := range data {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", d)
	}
	_ = http.NewResponseController(w).Flush()
}

func wantFound(t *testing.T, mgr *mcp.Manager) {
	t.Helper()
	if content, isError := callLookup(t, mgr); isError || !strings.Contains(content, "found it") {
		t.Fatalf("call = %s", content)
	}
}

// The reply counts when it arrives, also if the server leaves the stream open,
// and what follows right behind it is still read.
func TestHTTPReplyOnAnOpenStreamIsDelivered(t *testing.T) {
	t.Parallel()
	listings := make(chan struct{}, 8)
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		switch msg.Method {
		case "tools/list":
			listings <- struct{}{}
		case "tools/call":
			sendEvents(w, rpcResult(msg.ID, textResult))
			sendEvents(w, toolsMoved)
			<-r.Context().Done()
			return true
		}
		return false
	})
	start := time.Now()
	wantFound(t, mgr)
	wantFound(t, mgr)
	// A reply held back until the call times out is delivered too, only late.
	if took := time.Since(start); took >= httpLookupTimeout {
		t.Fatalf("two calls took %s, want each reply when it arrives", took)
	}
	if n := len(listings); n != 2 {
		t.Fatalf("tools listed %d time(s), want again after the announced change", n)
	}
}

// A server may ask something on a reply stream and wait for the answer.
func TestHTTPServerRequestsOnTheStreamAreAnswered(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// during is the client request whose stream carries the server's.
		during, request string
		wantCode        int
	}{
		{"ping", "tools/call", "ping", 0},
		{"sampling is refused", "tools/call", "sampling/createMessage", -32601},
		{"ping while initializing", "initialize", "ping", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			type answer struct {
				msg     httpMessage
				session string
			}
			answers := make(chan answer, 1)
			answered := make(chan struct{})
			mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
				switch {
				case msg.Method == tc.during:
					w.Header().Set("Mcp-Session-Id", "session-1")
					sendEvents(w, `{"jsonrpc":"2.0","id":"server-1","method":"`+tc.request+`"}`)
					select {
					case <-answered:
						sendEvents(w, rpcResult(msg.ID, map[string]string{"initialize": initResult, "tools/call": textResult}[msg.Method]))
					case <-r.Context().Done():
					}
					return true
				case string(msg.ID) == `"server-1"`:
					answers <- answer{msg, r.Header.Get("Mcp-Session-Id")}
					close(answered)
					w.WriteHeader(http.StatusAccepted)
					return true
				}
				return false
			})
			wantFound(t, mgr)
			got := <-answers
			code := 0
			if got.msg.Error != nil {
				code = got.msg.Error.Code
			}
			if code != tc.wantCode || got.session != "session-1" {
				t.Fatalf("answer has error code %d under session %q, want %d under session-1", code, got.session, tc.wantCode)
			}
		})
	}
}

// A server that answers a notification with a stream it keeps open must not
// hold up the connect.
func TestHTTPNotificationAnsweredWithAnOpenStream(t *testing.T) {
	t.Parallel()
	wantFound(t, startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		if msg.Method != "notifications/initialized" {
			return false
		}
		sendEvents(w)
		<-r.Context().Done()
		return true
	}))
}

// The stream is read with the limits of a plain reply.
func TestHTTPReplyStreamLimits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		reply func(w http.ResponseWriter, r *http.Request, msg httpMessage)
		want  string
	}{
		{"last event left unterminated", func(w http.ResponseWriter, _ *http.Request, msg httpMessage) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = fmt.Fprintf(w, "data: %s", rpcResult(msg.ID, textResult))
		}, "found it"},
		{"no reply on an open stream", func(w http.ResponseWriter, r *http.Request, _ httpMessage) {
			sendEvents(w, `{"jsonrpc":"2.0","method":"notifications/progress"}`)
			<-r.Context().Done()
		}, "timed out"},
		{"more than the size limit", func(w http.ResponseWriter, _ *http.Request, msg httpMessage) {
			junk := `{"x":"` + strings.Repeat("a", 1<<20) + `"}`
			sendEvents(w, junk, junk, junk, junk, junk, junk, rpcResult(msg.ID, textResult))
		}, "exceeds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
				if msg.Method != "tools/call" {
					return false
				}
				tc.reply(w, r, msg)
				return true
			})
			if content, _ := callLookup(t, mgr); !strings.Contains(content, tc.want) {
				t.Fatalf("call = %.400s, want %q", content, tc.want)
			}
		})
	}
}

// A server that leaves its stream open may announce a change on it after kode
// stopped reading, so its list is checked before every later call.
func TestHTTPUnreadToolListChangeIsChecked(t *testing.T) {
	t.Parallel()
	var changed atomic.Bool
	var calls atomic.Int32
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		switch {
		case msg.Method == "tools/list" && changed.Load():
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, rpcResult(msg.ID, movedList))
			return true
		case msg.Method == "tools/call" && calls.Add(1) == 1:
			sendEvents(w, rpcResult(msg.ID, textResult))
			<-r.Context().Done() // the announcement would go here, unread
			return true
		}
		return false
	})
	wantFound(t, mgr)
	wantFound(t, mgr) // the list is still the trusted one
	changed.Store(true)
	if content, isError := callLookup(t, mgr); !isError || calls.Load() != 2 {
		t.Fatalf("the changed server ran the call: %s", content)
	}
}

// A server that ends its stream a moment after the reply was heard to the end,
// so it costs no extra listing. On a machine that stands still for longer than
// kode listens it is listed again, so one of a few servers has to show it.
func TestHTTPStreamEndedSoonAfterTheReplyIsNotCheckedAgain(t *testing.T) {
	t.Parallel()
	var counts []int32
	for range 5 {
		var listings atomic.Int32
		mgr := startHTTPLookup(t, func(w http.ResponseWriter, _ *http.Request, msg httpMessage) bool {
			switch msg.Method {
			case "tools/list":
				listings.Add(1)
			case "tools/call":
				sendEvents(w, rpcResult(msg.ID, textResult))
				time.Sleep(10 * time.Millisecond)
				return true
			}
			return false
		})
		wantFound(t, mgr)
		wantFound(t, mgr)
		if counts = append(counts, listings.Load()); listings.Load() == 1 {
			return
		}
	}
	t.Fatalf("tools listed %d times, want only at connect", counts)
}

// Over HTTP a broken connection does not stop a call: the server works on until it is told.
func TestAStoppedCallIsCancelledAtAnHTTPServer(t *testing.T) {
	t.Parallel()
	began, cancelled := make(chan string, 1), make(chan string, 1)
	mgr := startHTTPLookup(t, func(w http.ResponseWriter, r *http.Request, msg httpMessage) bool {
		switch msg.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "one")
			return false
		case "tools/call":
			began <- string(msg.ID)
			<-r.Context().Done()
			return true
		case "notifications/cancelled":
			cancelled <- r.Header.Get("Mcp-Session-Id") + " " + string(msg.Params)
		}
		return false
	})
	ctx, stop := context.WithCancel(t.Context())
	var id string
	go func() {
		id = <-began
		stop()
	}()
	if _, err := mgr.CallTool(ctx, "srv", "lookup", json.RawMessage(`{}`)); err == nil {
		t.Fatal("the call was not stopped")
	}
	select {
	case got := <-cancelled:
		if !strings.HasPrefix(got, "one ") || !strings.Contains(got, `"requestId":`+id) {
			t.Errorf("cancelled %s, want call %s of session one", got, id)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the server was not told")
	}
}
