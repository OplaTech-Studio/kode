package ui

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// marginTTY keeps a margin of two columns like OSTerminal.
type marginTTY struct {
	*resizableTTY
	on atomic.Bool
}

func (t *marginTTY) setIndent(on bool) { t.on.Store(on) }

func (t *marginTTY) indent() int {
	if t.on.Load() {
		return indentCols
	}
	return 0
}

func (t *marginTTY) Size() (cols, rows int, err error) {
	cols, rows, err = t.resizableTTY.Size()
	return cols - 2*t.indent(), rows, err
}

func TestFullscreenKeepsAMarginOnBothSides(t *testing.T) {
	t.Parallel()
	const cols, rows = 60, 14
	pr, pw := io.Pipe()
	buf, tty := &syncBuf{}, &marginTTY{resizableTTY: newResizableTTY(cols, rows)}
	scr := NewScreen(buf, tty, NewStyles(true))
	copied := make(chan string, 1)
	scr.SetClipboard(func(text string) error { copied <- text; return nil })
	ed := NewEditor(EditorOptions{In: pr, Out: scr, Styles: NewStyles(true), Terminal: tty, Screen: scr})
	ctx, cancel := context.WithCancel(t.Context())
	if err := ed.SetFullscreen(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = ed.SetFullscreen(ctx, false)
		_ = pw.Close()
	})
	r := &fullscreenRig{ed: ed, scr: scr, buf: buf, tty: tty.resizableTTY, in: pw, ctx: ctx}
	writeLines(scr, 1, 30)
	_, _ = io.WriteString(scr, "\n"+strings.Repeat("wide ", 30)+"\nlast line\n")
	read := make(chan string, 1)
	go func() {
		line, _ := ed.ReadLine(ctx, "> ")
		read <- line
	}()

	r.waitScreen(t, "the input box", shows("\n  ──"))
	got := emulate(buf.String(), cols, rows) // the whole terminal, the margin too
	for i, row := range got {
		if text := []rune(row); strings.TrimSpace(string(text[:min(len(text), indentCols)])) != "" || len(text) > cols-indentCols {
			t.Errorf("row %d reaches into the margin: %q", i, row)
		}
	}
	at := slices.IndexFunc(got, func(row string) bool { return strings.HasPrefix(row, "  last line") })
	if at < 0 {
		t.Fatalf("the conversation is not two columns in:\n%s", strings.Join(got, "\n"))
	}

	// "last" is under the columns 3 to 6 of the terminal.
	y := itoa(at + 1)
	r.typeKeys(t, "\x1b[<0;3;"+y+"M\x1b[<32;6;"+y+"M\x1b[<0;6;"+y+"m")
	select {
	case text := <-copied:
		if text != "last" {
			t.Errorf("dragging over %q copied %q", "last", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was copied")
	}

	resume := scr.pause()
	if w, _, _ := tty.Size(); w != cols {
		t.Errorf("another program gets %d columns, want all %d", w, cols)
	}
	resume()
	if w, _, _ := tty.Size(); w == cols {
		t.Error("the margin is gone after it")
	}
	r.typeKeys(t, "hi\r")
	if line := <-read; line != "hi" {
		t.Errorf("read %q", line)
	}
}
