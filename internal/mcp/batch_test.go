package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// startStdioLookup is a session over a stdio server that wrap may change.
func startStdioLookup(t *testing.T, answer func(method string, id json.RawMessage) []string, wrap func(*fakePipeTransport) io.ReadWriteCloser) *mcp.Manager {
	t.Helper()
	env := newRedTeamEnv(t, "default")
	configureLookup(t, env, "srv")
	mgr := newManager(t, env, mcp.ManagerOptions{
		StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
			tr := newFakePipeTransport()
			go serveScripted(tr, answer)
			return wrap(tr), nil
		},
	})
	if err := mgr.DiscoverStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return mgr
}

func batchOf(msgs ...string) string { return "[" + strings.Join(msgs, ",") + "]" }

const progressNote = `{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`

// Protocol 2025-03-26, which kode asks for, lets a server send several messages
// in one array.
func TestReplyInABatchIsDelivered(t *testing.T) {
	t.Parallel()
	t.Run("stdio", func(t *testing.T) {
		t.Parallel()
		mgr := startStdioLookup(t, func(method string, id json.RawMessage) []string {
			switch method {
			case "initialize":
				return []string{rpcResult(id, initResult)}
			case "tools/list":
				return []string{rpcResult(id, lookupList)}
			case "tools/call":
				return []string{batchOf(progressNote, rpcResult(id, textResult))}
			}
			return nil
		}, func(tr *fakePipeTransport) io.ReadWriteCloser { return tr })
		wantFound(t, mgr)
	})
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "http", true: "http stream"}[stream], func(t *testing.T) {
			t.Parallel()
			mgr := startHTTPLookup(t, func(w http.ResponseWriter, _ *http.Request, msg httpMessage) bool {
				if msg.Method != "tools/call" {
					return false
				}
				batch := batchOf(progressNote, rpcResult(msg.ID, textResult))
				if stream {
					sendEvents(w, batch)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, batch)
				}
				return true
			})
			wantFound(t, mgr)
		})
	}
}

// failingWrites takes the frames of the handshake; after them every write
// fails while the read side stays open, like a server that closed its stdin.
type failingWrites struct {
	*fakePipeTransport
	left atomic.Int32
}

func (f *failingWrites) Write(p []byte) (int, error) {
	if f.left.Add(-1) < 0 {
		return 0, errors.New("write |1: broken pipe")
	}
	return f.fakePipeTransport.Write(p)
}

func TestFailedWriteFailsTheCallAtOnce(t *testing.T) {
	t.Parallel()
	mgr := startStdioLookup(t, func(method string, id json.RawMessage) []string {
		switch method {
		case "initialize":
			return []string{rpcResult(id, initResult)}
		case "tools/list":
			return []string{rpcResult(id, lookupList)}
		}
		return nil
	}, func(tr *fakePipeTransport) io.ReadWriteCloser {
		f := &failingWrites{fakePipeTransport: tr}
		f.left.Store(3) // initialize, initialized, tools/list
		return f
	})
	start := time.Now()
	content, isError := callLookup(t, mgr)
	if d := time.Since(start); !isError || d > 5*time.Second {
		t.Fatalf("the write failed at once, but the call returned after %s: %s", d.Round(time.Millisecond), content)
	}
}
