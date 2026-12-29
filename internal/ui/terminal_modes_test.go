package ui

import (
	"strings"
	"testing"
)

// Between turns, too, ctrl+z gives the terminal to the shell as it was, and the box is
// back with its text afterwards.
func TestSuspendWithTheBoxOpen(t *testing.T) {
	t.Parallel()
	for name, fullscreen := range map[string]bool{"fullscreen": true, "classic": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 60, 16)
			if err := r.ed.SetFullscreen(r.ctx, fullscreen); err != nil {
				t.Fatal(err)
			}
			var atStop string
			r.scr.canStop = func() bool { return true }
			r.scr.stop = func() { atStop = r.buf.String(); r.tty.record("stopped") }
			ch := r.readLine()
			r.typeKeys(t, "half a ")
			r.settle(t)
			r.typeKeys(t, "\x1a")
			r.typeKeys(t, "message\r")
			wantLine(t, ch, "half a message")
			if got := r.tty.log(); !strings.Contains(got, "save,") || !strings.Contains(got, "stopped,back") {
				t.Errorf("the mode of the terminal: %q", got)
			}
			if on, off := strings.LastIndex(atStop, enableKeysANSI), strings.LastIndex(atStop, disableKeysANSI); off < on {
				t.Error("the shell gets the keys as only kode reads them")
			}
			if on, off := strings.LastIndex(atStop, enablePasteANSI), strings.LastIndex(atStop, disablePasteANSI); off < on {
				t.Error("pastes into the shell are still marked")
			}
			if after := r.buf.String()[len(atStop):]; !strings.Contains(after, "half a") {
				t.Errorf("the box is not back: %q", after)
			}
		})
	}
}

// Without a shell that could continue it kode goes on.
func TestSuspendNeedsAShell(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 60, 16)
	r.scr.canStop = func() bool { return false }
	r.scr.stop = func() { t.Error("stopped with no shell to continue kode") }
	ch := r.readLine()
	r.typeKeys(t, "a\x1a")
	r.waitScreen(t, "why nothing happens", shows(noShellNote))
	r.typeKeys(t, "b\r")
	wantLine(t, ch, "ab")
}
