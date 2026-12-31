package ui

import (
	"strings"
	"testing"
)

func TestQRCodeInTheTerminal(t *testing.T) {
	t.Parallel()
	code := [][]bool{{true, false, true}, {false, true, true}, {true, false, false}}
	got := NewStyles(false).QR(code, "  ")
	want := []string{"       ", "  ▀▄█  ", "  ▀    ", "       "}
	if len(got) != len(want) {
		t.Fatalf("%d lines: %q", len(got), got)
	}
	for i := range want {
		if line := "  \x1b[30;107m" + want[i] + "\x1b[0m"; got[i] != line {
			t.Errorf("line %d is %q, want %q", i, got[i], line)
		}
	}
	plain := NewStyles(true).QR(code, "")
	if strings.Contains(strings.Join(plain, ""), "\x1b") || plain[0] != "███████" || plain[1] != "██▄▀ ██" {
		t.Errorf("without colors: %q", plain)
	}
}
