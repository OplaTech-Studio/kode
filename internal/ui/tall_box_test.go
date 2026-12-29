package ui

import (
	"fmt"
	"strings"
	"testing"
)

// A message with more lines than the window shows the ones around the cursor, whichever
// way it goes, and the end of the box again once the cursor is there.
func TestABoxTallerThanTheWindowFollowsTheCursor(t *testing.T) {
	t.Parallel()
	const lines = 40
	r := newFullscreenRig(t, 60, 16)
	r.readLine()
	r.waitPrompt(t)
	for i := range lines {
		r.typeKeys(t, fmt.Sprintf("line %02d.", i+1))
		if i < lines-1 {
			r.typeKeys(t, "\x1b\r")
		}
	}
	end := r.waitScreen(t, "the last line", shows("line 40."))
	cursorOn := func(want string) {
		t.Helper()
		r.waitScreen(t, "the cursor on "+want, func([]string) bool {
			r.scr.mu.Lock()
			r.scr.renderLocked()
			r.scr.mu.Unlock()
			o := newOracle(60, 16)
			o.feed(r.buf.String())
			return o.cursorOn && strings.Contains(o.text()[o.r], want)
		})
	}
	for i := lines - 1; i > 0; i-- {
		r.typeKeys(t, "\x1b[A")
		cursorOn(fmt.Sprintf("line %02d.", i))
	}
	r.typeKeys(t, "X")
	cursorOn("X")
	for i := 2; i <= lines; i++ {
		r.typeKeys(t, "\x1b[B")
		cursorOn(fmt.Sprintf("line %02d.", i))
	}
	r.waitScreen(t, "the end of the box", func(rows []string) bool {
		return strings.Join(rows, "\n") == strings.Join(end, "\n")
	})
}
