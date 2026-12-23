package dap_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

// An adapter that goes away while kode waits for the next stop ends the
// session: the call reports it, and no session is left behind.
func TestDAPAdapterLostWhileRunningEndsTheSession(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		seq := peer.lastReqSeq()
		switch cmd {
		case "launch":
			peer.event("initialized", map[string]any{})
			peer.replyOK(seq, cmd, map[string]any{})
		case "configurationDone":
			peer.replyOK(seq, cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
		case "continue":
			peer.replyOK(seq, cmd, map[string]any{})
			_ = peer.conn.Close()
		default:
			peer.defaultHandle(cmd)
		}
	}
	mgr := env.newManager(t, "")
	reg := env.newRegistry(t, mgr)
	start, err := reg.Execute(context.Background(), "debug_start", json.RawMessage(`{"test":"."}`))
	if err != nil || start.IsError {
		t.Fatalf("debug_start = (%+v, %v)", start, err)
	}
	out, err := reg.Execute(context.Background(), "debug_continue", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(out.Content, "debug session ended") {
		t.Fatalf("debug_continue = (%+v, %v), want the ended session reported", out, err)
	}
	if mgr.Status().Active {
		t.Fatalf("status = %+v, want no session left", mgr.Status())
	}
}
