package mcp

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/jsonrpc"
)

func TestStdioLastWordsScrubsSecretsBeforeClipping(t *testing.T) {
	t.Parallel()
	const secret = "stderr-SECRET-left-right-4242"
	scrub := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }
	p := &stdioProcTransport{exitCode: 2, said: jsonrpc.LastWords{Scrub: scrub}}
	msg := []byte(strings.Repeat("e", 100) + secret + "\n")
	if n, err := p.said.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	c := &stdioClient{
		transport: p,
		scrub:     scrub,
	}
	got := c.whyEnded()
	for _, frag := range []string{"stderr-SECRET", "left", "right"} {
		if strings.Contains(got, frag) {
			t.Errorf("whyEnded leaked stderr secret fragment %q in %q", frag, got)
		}
	}
}

func TestStdioLastWordsScrubsBeforeTailCut(t *testing.T) {
	t.Parallel()
	const secret = "tail-SECRET-headA-tailB-9191"
	scrub := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }
	p := &stdioProcTransport{exitCode: 2, said: jsonrpc.LastWords{Scrub: scrub}}
	// Put secret straddling the 4 KiB TailUTF8 cut of jsonrpc.LastWords.
	payload := []byte(secret + strings.Repeat("z", (4<<10)-len("tailB-9191")))
	if n, err := p.said.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	c := &stdioClient{
		transport: p,
		scrub:     scrub,
	}
	got := c.whyEnded()
	for _, frag := range []string{"tail-SECRET", "headA", "tailB", "9191"} {
		if strings.Contains(got, frag) {
			t.Errorf("whyEnded leaked secret tail fragment %q in %q", frag, got)
		}
	}
}
