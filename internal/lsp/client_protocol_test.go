package lsp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/lsp"
)

// rawLink is a Client talking to a server the test drives frame by frame.
type rawLink struct {
	c      *lsp.Client
	srvW   *io.PipeWriter
	frames chan map[string]json.RawMessage
}

func newRawLink(t *testing.T) *rawLink {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	c := lsp.NewClient(&pipeTransport{r: s2cR, w: c2sW, closeFn: func() error {
		_ = c2sW.Close()
		_ = s2cR.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		return nil
	}})
	link := &rawLink{c: c, srvW: s2cW, frames: make(chan map[string]json.RawMessage, 32)}
	go func() {
		br := bufio.NewReader(c2sR)
		for {
			payload, err := readRawFrame(br)
			if err != nil {
				close(link.frames)
				return
			}
			var msg map[string]json.RawMessage
			if json.Unmarshal(payload, &msg) != nil {
				continue
			}
			link.frames <- msg
		}
	}()
	t.Cleanup(func() { _ = c.Close() })
	return link
}

func readRawFrame(r *bufio.Reader) ([]byte, error) {
	n := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if after, ok := strings.CutPrefix(strings.ToLower(trimmed), "content-length:"); ok {
			v, err := strconv.Atoi(strings.TrimSpace(after))
			if err != nil {
				return nil, err
			}
			n = v
		}
	}
	if n < 0 {
		return nil, fmt.Errorf("no content length")
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(r, buf)
	return buf, err
}

func (l *rawLink) writeFrame(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(l.srvW, "Content-Length: %d\r\n\r\n", len(raw)); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := l.srvW.Write(raw); err != nil {
		t.Fatalf("write payload: %v", err)
	}
}

// A server answer to a call goes back as the call's result or its error, and a
// broken answer is reported without taking the client down.
func TestClientCallsReportResultsErrorsAndBadAnswers(t *testing.T) {
	t.Parallel()

	link := newRawLink(t)
	call := func(method string, out any) error {
		errCh := make(chan error, 1)
		go func() { errCh <- link.c.Call(t.Context(), method, nil, out) }()
		req := <-link.frames
		id := req["id"]
		link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": map[string]string{"ok": "yes"}})
		return <-errCh
	}

	var got map[string]string
	if err := call("test/ok", &got); err != nil || got["ok"] != "yes" {
		t.Errorf("Call result = %v, %v; want ok yes", got, err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- link.c.Call(t.Context(), "test/error", nil, nil) }()
	req := <-link.frames
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req["id"]), "error": map[string]any{"code": -32001, "message": "boom"}})
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "lsp rpc error -32001: boom") {
		t.Errorf("Call error = %v, want the server's code and message", err)
	}

	errCh = make(chan error, 1)
	go func() { errCh <- link.c.Call(t.Context(), "test/decode", nil, &got) }()
	req = <-link.frames
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req["id"]), "result": "not an object"})
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "decode test/decode result") {
		t.Errorf("Call with bad result = %v, want a decode error", err)
	}

	// Answers for requests never asked, with a numeric or a string id, change nothing.
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 9999, "result": nil})
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": "str-id", "result": nil})
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{"uri": ""}})
	link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": "not-an-object"})
	if _, err := fmt.Fprint(link.srvW, "Content-Length: 2\r\n\r\n{}"); err != nil { // an empty envelope
		t.Fatal(err)
	}
	if err := call("test/after-bad-frames", &got); err != nil {
		t.Errorf("Call after bad frames = %v", err)
	}
}

// A request sent by the server is answered at once: configuration with empty
// entries, capability registration with null, and anything else with an error.
func TestClientAnswersServerRequests(t *testing.T) {
	t.Parallel()

	link := newRawLink(t)
	for _, tc := range []struct {
		method string
		params any
		want   string
	}{
		{"workspace/configuration", map[string]any{"items": []any{map[string]any{"section": "gopls"}}}, "result"},
		{"client/registerCapability", map[string]any{}, "result"},
		{"custom/unknown", map[string]any{}, "error"},
	} {
		link.writeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 11, "method": tc.method, "params": tc.params})
		reply := <-link.frames
		if _, ok := reply[tc.want]; !ok {
			t.Errorf("%s reply = %v, want %s", tc.method, reply, tc.want)
		}
		if tc.want == "error" && !strings.Contains(string(reply["error"]), "method not supported by kode client") {
			t.Errorf("unknown method reply = %s", reply["error"])
		}
	}
}

// A client that cannot encode a frame says so instead of writing something
// broken to the server.
func TestClientRefusesFramesItCannotEncode(t *testing.T) {
	t.Parallel()

	link := newRawLink(t)
	if err := link.c.Notify(t.Context(), "test/bad", func() {}); err == nil || !strings.Contains(err.Error(), "marshal lsp json-rpc") {
		t.Errorf("Notify with an unencodable value = %v", err)
	}
	huge := strings.Repeat("x", 9<<20)
	if err := link.c.Notify(t.Context(), "test/huge", huge); err == nil || !strings.Contains(err.Error(), "exceeds 8 MiB") {
		t.Errorf("Notify with a 9 MiB frame = %v", err)
	}
}

// A stream that breaks the frame rules ends the client instead of leaving the
// caller waiting on a server that cannot answer.
func TestMalformedLSPFramesEndTheClient(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"header line too long":    "X-Pad: " + strings.Repeat("a", 5000) + "\r\n\r\n",
		"header line over buffer": strings.Repeat("a", 33*1024) + "\r\n",
		"bad content length":      "Content-Length: nope\r\n\r\n",
		"negative length":         "Content-Length: -1\r\n\r\n",
		"huge length":             "Content-Length: 999999999\r\n\r\n",
		"missing length":          "X-Other: 1\r\n\r\n",
		"short payload":           "Content-Length: 50\r\n\r\n{}",
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c2sR, c2sW := io.Pipe()
			s2cR, s2cW := io.Pipe()
			c := lsp.NewClient(&pipeTransport{r: s2cR, w: c2sW, closeFn: func() error {
				_ = c2sW.Close()
				_ = s2cR.Close()
				_ = c2sR.Close()
				return nil
			}})
			t.Cleanup(func() { _ = c.Close() })
			go func() {
				_, _ = io.WriteString(s2cW, bad)
				_ = s2cW.Close()
			}()
			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("client kept waiting after a malformed frame")
			}
		})
	}
}

// A call on a client whose connection is closed fails at once.
func TestCallOnClosedClientFails(t *testing.T) {
	t.Parallel()

	link := newRawLink(t)
	if err := link.c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := link.c.Call(t.Context(), "test/closed", nil, nil); err == nil {
		t.Error("Call on a closed client returned no error")
	}
}

// Diagnostics without a version wait for a second set; those that came just before the end of the
// wait were thrown away with it.
func TestErrorsThatCameCountAtTheEndOfTheWait(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{unversioned: true, publishDelay: 300 * time.Millisecond}, diagWait: 500 * time.Millisecond})
	if out := env.postEdit(t, t.Context(), "main.go", "package main\n\nvar x = undefinedIdent\n"); !strings.Contains(out, "undefined: undefinedIdent") {
		t.Fatalf("edit output = %q, want the error", out)
	}
}
