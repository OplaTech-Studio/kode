package ui

import (
	"strings"
	"testing"
	"time"
)

func TestTheTerminalRingsForAUserWhoIsAway(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		off   bool
		since time.Duration // the last key
		rings bool
	}{
		{name: "away", since: awayAfter, rings: true},
		{name: "typing a moment ago", since: awayAfter / 2},
		{name: "turned off", off: true, since: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			r.scr.SetBell(!tc.off)
			r.ed.now = func() time.Time { return time.Now().Add(tc.since) }
			r.typeKeys(t, "x")
			r.settle(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
			}()
			r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			if got := strings.Contains(r.buf.String(), "\a"); got != tc.rings {
				t.Errorf("rings = %v, want %v", got, tc.rings)
			}
			r.typeKeys(t, "\x03")
			<-done
		})
	}
}
