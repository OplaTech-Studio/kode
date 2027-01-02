package mcp

import (
	"strings"
	"testing"
)

func TestStdioLastWordsScrubsSecretsBeforeClipping(t *testing.T) {
	t.Parallel()
	const secret = "stderr-SECRET-left-right-4242"
	p := &stdioProcTransport{exitCode: 2}
	_, _ = p.said.Write([]byte(strings.Repeat("e", 100) + secret + "\n"))
	c := &stdioClient{
		transport: p,
		scrub:     func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") },
	}
	got := c.whyEnded()
	for _, frag := range []string{"stderr-SECRET", "left", "right"} {
		if strings.Contains(got, frag) {
			t.Errorf("whyEnded leaked stderr secret fragment %q in %q", frag, got)
		}
	}
}
