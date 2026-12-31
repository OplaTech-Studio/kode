package ui

import (
	"strings"
	"testing"
	"time"
)

// sizedTTY is a terminal of so many columns, which fails when it is asked once panics is set.
type sizedTTY struct {
	cols   int
	panics bool
}

func (z *sizedTTY) IsTerminal() bool         { return true }
func (z *sizedTTY) MakeRaw() (func(), error) { return func() { /* it was never raw */ }, nil }
func (z *sizedTTY) FlushInput() int          { return 0 }
func (z *sizedTTY) Size() (int, int, error) {
	if z.panics {
		panic("a fault while the first frame is drawn")
	}
	return z.cols, 24, nil
}

// A fault while a frame is drawn gets out, and does not wait for the lock of the frame.
func TestAFaultInTheFirstFrameGetsOut(t *testing.T) {
	t.Parallel()
	tty := &sizedTTY{cols: 80}
	ed := NewEditor(EditorOptions{In: strings.NewReader("hi\r"), Out: &syncBuf{}, Styles: NewStyles(true), Terminal: tty})
	tty.panics = true
	died := make(chan any, 1)
	go func() {
		defer func() { died <- recover() }()
		_, _ = ed.ReadLine(t.Context(), "> ")
	}()
	select {
	case p := <-died:
		if p == nil {
			t.Error("there was no fault, so this shows nothing")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("kode hangs")
	}
}
