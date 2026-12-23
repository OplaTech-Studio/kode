package ui

import (
	"slices"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestStreamKeepsCRLFAndHiddenRunesApartAcrossChunks(t *testing.T) {
	t.Parallel()

	const src = "a\r\nb\u2764\ufe0f\U000e0100\r\n\rc\r"
	for cut := range len(src) + 1 {
		var u utf8StreamSanitizer
		if got, want := u.Feed(src[:cut], false)+u.Feed(src[cut:], false)+u.Feed("", true), "a\nb\u2764\ufe0f\\ue0100\n\\x0dc\\x0d"; got != want {
			t.Errorf("cut at %d: %q, want %q", cut, got, want)
		}
	}
	buf := &syncBuf{}
	s := NewRenderer(buf, NewStyles(true)).BeginStream()
	_ = s.WriteReasoning("first line\r")
	_ = s.WriteReasoning("\nsecond line\r\n")
	_ = s.WriteText("answer\r\n")
	_ = s.Finish()
	if got := buf.String(); got != "first line\nsecond line\n\nanswer\n" {
		t.Errorf("reasoning with CRLF line breaks is printed as %q", got)
	}
}

func TestRowsWithTabsFitTheirWidth(t *testing.T) {
	t.Parallel()

	for _, line := range []string{strings.Repeat("\tcol", 12), strings.Repeat("a\t", 40), "\t\t\t\t" + strings.Repeat("x", 90)} {
		for _, row := range wrapPlainLine(line, 40, 0) {
			if w := uniseg.StringWidth(row); strings.Contains(row, "\t") || w > 40 {
				t.Errorf("%q: a row of 40 columns takes %d: %q", line, w, row)
			}
		}
	}
}

func TestLongWordWrapsAtItsWidth(t *testing.T) {
	t.Parallel()

	word := strings.Repeat("漢字é", 50)
	if rows := wrapPlainLine(word, 20, 0); strings.Join(rows, "") != word || slices.ContainsFunc(rows, func(r string) bool { return uniseg.StringWidth(r) > 20 }) {
		t.Errorf("wide characters wrap as %q", rows)
	}
}
