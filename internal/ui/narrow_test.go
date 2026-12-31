package ui

import (
	"context"
	"strings"
	"testing"
	"time"
)

// No row is wider than the window, and one that is too narrow says so.
func TestANarrowWindow(t *testing.T) {
	t.Parallel()
	for _, cols := range []int{40, 20, 19, 12, 5} {
		out := &syncBuf{}
		ed := NewEditor(EditorOptions{In: strings.NewReader("hi there\r"), Out: out, Styles: NewStyles(true), Terminal: &sizedTTY{cols: cols}})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		line, err := ed.ReadLine(ctx, "> ")
		cancel()
		if err != nil || line != "hi there" {
			t.Errorf("%d columns: %q, %v", cols, line, err)
		}
		shown := stripSGR(out.String())
		for _, row := range strings.FieldsFunc(shown, func(r rune) bool { return r == '\n' || r == '\r' }) {
			if w := visibleWidth(row); w > cols && !strings.Contains(row, "hi there") {
				t.Errorf("%d columns: a row of %d: %q", cols, w, row)
			}
		}
		if says := strings.Contains(strings.Join(strings.Fields(shown), ""), "Widenthiswindow"); says != (cols < minTermWidth) {
			t.Errorf("%d columns: it says that this is too narrow: %v\n%s", cols, says, shown)
		}
	}
}

func TestANarrowWindowInFullscreen(t *testing.T) {
	t.Parallel()
	out, tty := &syncBuf{}, &sizedTTY{cols: 12}
	s := NewScreen(out, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	_, _ = s.Write([]byte("a line of the conversation that is longer than that\r\n"))
	s.paintNow()
	if got := stripSGR(out.String()); !strings.Contains(got, "Widen this") || strings.Contains(got, "a line of the") {
		t.Errorf("12 columns: %q", got)
	}
	tty.cols = 60
	s.resized()
	if got := stripSGR(out.String()); !strings.Contains(got, "a line of the conversation") {
		t.Errorf("once it is wider: %q", got)
	}
}
