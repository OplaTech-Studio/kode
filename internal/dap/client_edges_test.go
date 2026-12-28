package dap_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/dap"
)

func newDAPClientLink(t *testing.T, spec dap.AdapterSpec) (*dap.Client, *fakeDAPPeer) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	cl := dap.NewClient(clientConn, spec, nil)
	peer := &fakeDAPPeer{conn: serverConn, reader: bufio.NewReader(serverConn)}
	t.Cleanup(func() {
		_ = cl.Close()
		_ = serverConn.Close()
	})
	return cl, peer
}

func dapClientEdgeHandler(peer *fakeDAPPeer, seen chan json.RawMessage) func(string, json.RawMessage) {
	return func(cmd string, args json.RawMessage) {
		seq := peer.lastReqSeq()
		switch cmd {
		case "initialize":
			seen <- args
			peer.replyOK(seq, cmd, map[string]any{"supportsConfigurationDoneRequest": true})
		case "setBreakpoints":
			seen <- args
			peer.replyOK(seq, cmd, map[string]any{"breakpoints": []map[string]any{}})
		case "fail-empty":
			peer.replyFail(seq, cmd, "")
		case "fail-format":
			peer.sendJSON(map[string]any{
				"seq": peer.seq.Add(1), "type": "response", "request_seq": seq, "command": cmd,
				"success": false, "body": map[string]any{"error": map[string]any{}},
			})
		case "bad-body":
			peer.replyOK(seq, cmd, "not an object")
		case "launch-fail":
			peer.replyFail(seq, cmd, "cannot launch")
		default:
			peer.replyOK(seq, cmd, map[string]any{})
		}
	}
}

func TestDAPClientCallsUseDefaultsAndReportBadAnswers(t *testing.T) {
	t.Parallel()

	cl, peer := newDAPClientLink(t, dap.AdapterSpec{})
	seen := make(chan json.RawMessage, 4)
	go peer.serve(dapClientEdgeHandler(peer, seen))

	if err := cl.Initialize(t.Context(), ""); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	var initArgs map[string]any
	if err := json.Unmarshal(<-seen, &initArgs); err != nil {
		t.Fatal(err)
	}
	if initArgs["adapterID"] != "dlv" {
		t.Errorf("default adapterID = %v, want dlv", initArgs["adapterID"])
	}

	bps, err := cl.SetBreakpoints(t.Context(), "/work/a.go", nil)
	if err != nil || bps == nil {
		t.Errorf("SetBreakpoints(nil) = %v, %v", bps, err)
	}
	var bpArgs map[string]json.RawMessage
	if err := json.Unmarshal(<-seen, &bpArgs); err != nil {
		t.Fatal(err)
	}
	if string(bpArgs["breakpoints"]) != "[]" {
		t.Errorf("nil breakpoints were sent as %s, want []", bpArgs["breakpoints"])
	}

	if err := cl.Call(t.Context(), "fail-empty", nil, nil); err == nil || err.Error() != "dap fail-empty failed" {
		t.Errorf("failure without message = %v, want the bare failure text", err)
	}
	if err := cl.Call(t.Context(), "fail-format", nil, nil); err == nil || err.Error() != "dap fail-format failed" {
		t.Errorf("failure with empty error body = %v", err)
	}
	var out struct{ Value string }
	if err := cl.Call(t.Context(), "bad-body", nil, &out); err == nil || !strings.Contains(err.Error(), "decode bad-body body") {
		t.Errorf("Call with a non-object body = %v, want a decode error", err)
	}
	if err := cl.Step(t.Context(), "sideways", 1); err == nil || !strings.Contains(err.Error(), "unknown step kind") {
		t.Errorf("Step with an unknown kind = %v", err)
	}
}

func TestDAPClientEventsSurviveBadFramesAndWaitersStop(t *testing.T) {
	t.Parallel()

	cl, peer := newDAPClientLink(t, dap.AdapterSpec{})
	seen := make(chan json.RawMessage, 4)
	go peer.serve(dapClientEdgeHandler(peer, seen))

	peer.sendRawFrame([]byte("not json"))
	peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 7})
	st, err := cl.WaitStateSince(t.Context(), 0)
	if err != nil || !st.Paused || st.ThreadID != 7 {
		t.Fatalf("WaitStateSince after stopped = %+v, %v", st, err)
	}
	peer.event("continued", map[string]any{})
	peer.event("terminated", map[string]any{})
	st, err = cl.WaitStateSince(t.Context(), st.Seq)
	if err != nil || !st.Terminated || st.Paused {
		t.Errorf("state after continued and terminated = %+v, %v", st, err)
	}
	again, err := cl.WaitStateSince(t.Context(), st.Seq)
	if err != nil || again.Terminated != st.Terminated {
		t.Errorf("WaitStateSince on a terminated state = %+v, %v; want it returned at once", again, err)
	}

	launchCh, cleanup, err := cl.AsyncCall(t.Context(), "launch-fail", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.WaitInitialized(t.Context(), launchCh); err == nil || !strings.Contains(err.Error(), "cannot launch") {
		t.Errorf("WaitInitialized with a failing launch = %v", err)
	}
	cleanup()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cl.WaitInitialized(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("WaitInitialized with canceled ctx = %v", err)
	}
}

func TestDAPClientRefusesFramesItCannotEncode(t *testing.T) {
	t.Parallel()

	cl, peer := newDAPClientLink(t, dap.AdapterSpec{})
	go peer.serve(func(cmd string, _ json.RawMessage) { peer.replyOK(peer.lastReqSeq(), cmd, nil) })
	if _, _, err := cl.AsyncCall(t.Context(), "bad", func() {}); err == nil || !strings.Contains(err.Error(), "marshal dap message") {
		t.Errorf("AsyncCall with an unencodable argument = %v", err)
	}
	if _, _, err := cl.AsyncCall(t.Context(), "huge", strings.Repeat("x", 9<<20)); err == nil || !strings.Contains(err.Error(), "exceeds 4 MiB") {
		t.Errorf("AsyncCall with a 9 MiB frame = %v", err)
	}
	if err := cl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := cl.WaitInitialized(t.Context(), nil); err == nil {
		t.Error("WaitInitialized on a closed client returned no error")
	}
	if _, _, err := cl.AsyncCall(t.Context(), "after-close", nil); err == nil {
		t.Error("AsyncCall on a closed client returned no error")
	}
}

func writeMalformedDAPFrame(conn net.Conn, bad string) {
	go func() {
		_, _ = io.WriteString(conn, bad)
		_ = conn.Close()
	}()
}

func TestMalformedDAPFramesEndTheClient(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"header line too long":      "X-Pad: " + strings.Repeat("a", 5000) + "\r\n\r\n",
		"header line over buffer":   strings.Repeat("a", 33*1024) + "\r\n",
		"bad content length":        "Content-Length: nope\r\n\r\n",
		"missing content length":    "X-Other: 1\r\n\r\n",
		"headers without end":       strings.Repeat("Content-Length: 2\r\n", 200),
		"payload cut before length": "Content-Length: 50\r\n\r\n{}",
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clientConn, serverConn := net.Pipe()
			cl := dap.NewClient(clientConn, dap.AdapterSpec{}, nil)
			t.Cleanup(func() { _ = cl.Close() })
			writeMalformedDAPFrame(serverConn, bad)
			select {
			case <-cl.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("client kept waiting after a malformed frame")
			}
		})
	}
}

// A blank line between frames is allowed and the frame after it is read.
func TestDAPClientSkipsBlankLinesBeforeHeaders(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	cl := dap.NewClient(clientConn, dap.AdapterSpec{}, nil)
	t.Cleanup(func() {
		_ = cl.Close()
		_ = serverConn.Close()
	})
	event := []byte(`{"seq":1,"type":"event","event":"stopped","body":{"reason":"breakpoint","threadId":3}}`)
	payload := fmt.Sprintf("\r\nContent-Length: %d\r\n\r\n%s", len(event), event)
	go func() { _, _ = io.WriteString(serverConn, payload) }()
	st, err := cl.WaitStateSince(t.Context(), 0)
	if err != nil || !st.Paused || st.ThreadID != 3 {
		t.Errorf("state after a frame with a leading blank line = %+v, %v", st, err)
	}
}
