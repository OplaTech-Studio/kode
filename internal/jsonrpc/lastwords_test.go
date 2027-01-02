package jsonrpc

import (
	"strings"
	"testing"
)

func TestLastWordsScrubsBeforeTailCut(t *testing.T) {
	t.Parallel()
	const secret = "stderr-SECRET-headA-tailB-9191"
	scrub := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }

	t.Run("single write straddling tail cut", func(t *testing.T) {
		t.Parallel()
		w := LastWords{Scrub: scrub}
		payload := []byte(secret + strings.Repeat("z", lastWordsBytes-len("tailB-9191")))
		if n, err := w.Write(payload); err != nil || n != len(payload) {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(payload))
		}
		got := w.Line()
		for _, frag := range []string{"stderr-SECRET", "headA", "tailB", "9191"} {
			if strings.Contains(got, frag) {
				t.Errorf("Line leaked secret fragment %q in %q", frag, got)
			}
		}
	})

	t.Run("split writes across chunk boundary", func(t *testing.T) {
		t.Parallel()
		w := LastWords{Scrub: scrub}
		half := len("stderr-SECRET-headA-")
		first := []byte("prefix " + secret[:half])
		if n, err := w.Write(first); err != nil || n != len(first) {
			t.Fatalf("Write(first) = %d, %v; want %d, nil", n, err, len(first))
		}
		second := []byte(secret[half:] + strings.Repeat("z", lastWordsBytes-len("tailB-9191")))
		if n, err := w.Write(second); err != nil || n != len(second) {
			t.Fatalf("Write(second) = %d, %v; want %d, nil", n, err, len(second))
		}
		got := w.Line()
		for _, frag := range []string{"stderr-SECRET", "headA", "tailB", "9191"} {
			if strings.Contains(got, frag) {
				t.Errorf("Line leaked split secret fragment %q in %q", frag, got)
			}
		}
	})
}
