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
			r.scr.SetNotices(true, false)
			r.ed.now = func() time.Time { return time.Now().Add(tc.since) }
			r.typeKeys(t, "x")
			r.settle(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "main", Command: "make"}) // as the tools name the one that the user talks to
			}()
			r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			if got := strings.Contains(r.buf.String(), "\a"); got != tc.rings {
				t.Errorf("rings = %v, want %v", got, tc.rings)
			}
			if tc.rings && !strings.Contains(r.buf.String(), "\x1b]9;kode waits for your answer") {
				t.Error("the notification does not say that kode waits")
			}
			r.typeKeys(t, "\x03")
			<-done
		})
	}
}

// A terminal that can shows what it is about, and nothing that a text could smuggle in.
func TestANotificationSaysWhatItIsAbout(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 24)
	r.scr.SetBell(true)
	r.scr.SetNotices(true, false)
	r.ed.now = func() time.Time { return time.Now().Add(time.Hour) }
	r.ed.Ring("Done after 2m0s: repair the\nlogin\x1b]0;x\x07 " + strings.Repeat("and more ", 40))
	got := r.buf.String()
	_, got, _ = strings.Cut(got, "\x1b]9;")
	got, _, ok := strings.Cut(got, "\x1b\\")
	if !ok || !strings.HasPrefix(got, "Done after 2m0s: repair the login") || strings.ContainsAny(got, "\x1b\x07\n") || len(got) > 200 {
		t.Errorf("the notification: %q", got)
	}
}

func TestTheTabShowsTheProgressOfATurn(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 24)
	r.scr.SetNotices(false, true)
	saw := func(what, seq string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !strings.Contains(r.buf.String(), "\x1b]9;4;"+seq+"\x1b\\"); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s was not shown", what)
			}
		}
	}
	r.scr.SetTurnRunning(true)
	saw("a turn", "3")
	r.scr.SetTodos([]TodoItem{{ID: "1", Status: TodoCompleted}, {ID: "2", Status: TodoInProgress}, {ID: "3"}, {ID: "4"}})
	r.scr.setWaiting(true)
	saw("a question", "4;100")
	r.scr.setWaiting(false)
	saw("a quarter of the checklist", "1;25")
	r.scr.SetTurnRunning(false)
	saw("the end", "0")
}
