package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

func TestOnboardingLineFrameFitsNarrowTerminals(t *testing.T) {
	t.Parallel()

	prompt := "  Base URL [https://api.openai.com/v1]: " // 40 columns
	typed := splitGraphemes("https://llm.corp.example/v1")
	for _, tc := range []struct {
		cols     int
		wantRows int
	}{
		{cols: 120, wantRows: 1},
		{cols: 53, wantRows: 1},
		{cols: 52, wantRows: 2},
		{cols: 40, wantRows: 2},
		{cols: 20, wantRows: 2},
		{cols: 3, wantRows: 2},
	} {
		lines, caret := onboardingLineFrame(prompt, typed, len(typed), false, tc.cols)
		if len(lines) != tc.wantRows {
			t.Errorf("%d cols: %d rows, want %d: %q", tc.cols, len(lines), tc.wantRows, lines)
		}
		for _, ln := range lines {
			if w := visibleWidth(ln); w > max(1, tc.cols-1) {
				t.Errorf("%d cols: row %q is %d wide and would wrap", tc.cols, ln, w)
			}
		}
		if last := visibleWidth(lines[len(lines)-1]); caret != last {
			t.Errorf("%d cols: caret at %d, want the end of %q", tc.cols, caret, lines[len(lines)-1])
		}
	}

	// The caret stays in view when it is inside text wider than the field.
	lines, caret := onboardingLineFrame("> ", typed, 3, false, 20)
	if got := []rune(stripSGR(lines[0])); caret >= len(got) || string(got[caret]) != "p" {
		t.Errorf("caret %d in %q, want it on the \"p\" after \"htt\"", caret, lines[0])
	}
}

// TestReadOnboardingLineDrawsEachRowOnceWhenNarrow types into the prompt with
// keys that each redraw it, on a terminal that wraps, and checks the prompt
// and the typed text each sit on one row at the end.
func TestReadOnboardingLineDrawsEachRowOnceWhenNarrow(t *testing.T) {
	t.Parallel()

	for _, cols := range []int{52, 40, 24} {
		term := newScrollTerm(cols, 30)
		// Each escape sequence and backspace is its own event and redraw.
		keys := "https://llm.corp.example/v1x\x7f\x1b[D\x1b[C\x1b[D\x1b[C\r"
		ed := NewEditor(EditorOptions{In: strings.NewReader(keys), Out: term, Styles: NewStyles(true), Terminal: screenTTY{cols, 30}})
		got, cancelled, err := ed.readOnboardingLine(context.Background(), func() string { return "  Base URL [https://api.openai.com/v1]: " }, false)
		if err != nil || cancelled || got != "https://llm.corp.example/v1" {
			t.Fatalf("%d cols: got %q, %v, %v", cols, got, cancelled, err)
		}
		var rows []string
		for _, r := range append(term.back, term.scr...) {
			if s := cellsText(r); s != "" {
				rows = append(rows, s)
			}
		}
		if n := countContaining(rows, "Base URL"); n != 1 {
			t.Errorf("%d cols: prompt on %d rows, want 1:\n%s", cols, n, strings.Join(rows, "\n"))
		}
		if n := countContaining(rows, "example/v1"); n != 1 {
			t.Errorf("%d cols: typed text repeated on %d rows:\n%s", cols, n, strings.Join(rows, "\n"))
		}
	}
}

func countContaining(rows []string, s string) int {
	n := 0
	for _, r := range rows {
		if strings.Contains(r, s) {
			n++
		}
	}
	return n
}

func TestOnboardingLineInFullscreenJumpsToBottomAndShowsTheCaret(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 14)
	writeLines(r.scr, 1, 60)
	r.scr.scrollBy(-30)

	done := make(chan string, 1)
	go func() {
		got, _, _ := r.ed.readOnboardingLine(r.ctx, func() string { return "  Base URL: " }, false)
		done <- got
	}()
	r.waitScreen(t, "the prompt", shows("Base URL:"))
	r.typeKeys(t, "abc")
	r.waitScreen(t, "the typed text", shows("Base URL: abc"))

	r.scr.mu.Lock()
	follow := r.scr.follow
	r.scr.renderLocked()
	cols, rows := r.scr.cols, r.scr.rows
	r.scr.mu.Unlock()
	if !follow {
		t.Error("view still scrolled up while the setup prompt is open")
	}
	o := newOracle(cols, rows)
	o.feed(r.buf.String())
	text := o.text()
	if !o.cursorOn || !strings.HasPrefix(text[o.r], "  Base URL: abc") || o.c != uniseg.StringWidth("  Base URL: abc") {
		t.Errorf("caret at row %d col %d (shown %v), want right after the typed text; screen:\n%s",
			o.r, o.c, o.cursorOn, strings.Join(text, "\n"))
	}
	for _, row := range text {
		if strings.HasPrefix(row, "> ") || row == ">" {
			t.Errorf("the input box is still drawn under the setup prompt:\n%s", strings.Join(text, "\n"))
			break
		}
	}

	r.typeKeys(t, "\r")
	select {
	case got := <-done:
		if got != "abc" {
			t.Errorf("read %q, want abc", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not return")
	}
}
