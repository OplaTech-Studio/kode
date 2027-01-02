package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// TestTheWaitForAProviderIsAllVisible: what is wrong, when the next try comes, when
// kode gives up and which keys help are on the screen whole, at every usual width.
func TestTheWaitForAProviderIsAllVisible(t *testing.T) {
	t.Parallel()
	for _, cols := range []int{120, 80, 76, 60} {
		now := time.Unix(1_700_000_000, 0)
		a := NewActivity(NewRenderer(&bytes.Buffer{}, NewStyles(true)), false, func() int { return cols })
		a.now = func() time.Time { return now }
		a.Thinking(1)
		a.AskAgain(AskAgain{
			Why: "the provider has a fault (HTTP 500)", Attempt: 9, Most: 10,
			In: 27*time.Second + 100*time.Millisecond, Left: 124 * time.Second, Help: WaitHelp,
		})
		shown := func() string {
			_, line, rows := a.zoneLocked()
			lines := strings.Split(line, "\r\n")
			if len(lines) != rows {
				t.Errorf("at %d columns %d rows are counted, %d drawn", cols, rows, len(lines))
			}
			for _, ln := range lines {
				if visibleWidth(ln) >= cols {
					t.Errorf("at %d columns the row %q is too wide", cols, ln)
				}
			}
			return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
		}
		for _, step := range []struct {
			later time.Duration
			want  []string
		}{
			{0, []string{"the provider has a fault (HTTP 500) · try 9 of 10 in 28s", "gives up in about 2 minutes", "esc to stop", "/model to choose another model"}},
			{20 * time.Second, []string{"try 9 of 10 in 8s", "gives up in about 2 minutes"}},
			{10 * time.Second, []string{"try 9 of 10 now", "gives up in about 2 minutes"}},
			{20 * time.Second, []string{"gives up in about 1 minute ·"}},
			{30 * time.Second, []string{"gives up in less than a minute"}},
		} {
			now = now.Add(step.later)
			got := shown()
			for _, want := range step.want {
				if !strings.Contains(got, want) {
					t.Errorf("at %d columns after %s: %q has no %q", cols, step.later, got, want)
				}
			}
		}
		a.AskAgain(AskAgain{Why: "the quota is used up", Left: 124 * time.Second, GoesOn: true})
		if got := shown(); !strings.Contains(got, "pauses in about 2 minutes and goes on later by itself") {
			t.Errorf("at %d columns a goal seems to end: %q", cols, got)
		}
		a.Thinking(2)
		if got := shown(); !strings.Contains(got, "Thinking…") || strings.Contains(got, "gives up") {
			t.Errorf("at %d columns the next step shows %q", cols, got)
		}
	}
}

// A wait of a tool that runs, as for the second model, has the line while it lasts. Nobody gives up
// there, so the row below has the keys alone, and then the line is that of the tool again.
func TestTheWaitOfAToolHasTheLineOfIt(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	a := NewActivity(NewRenderer(&bytes.Buffer{}, NewStyles(true)), false, func() int { return 100 })
	a.now = func() time.Time { return now }
	a.Thinking(1)
	a.Start(ToolCall{Label: "bash(git push)", Step: 1, Count: 1})
	line := func() string {
		_, line, _ := a.zoneLocked()
		return line
	}
	for range 2 {
		a.AskAgain(AskAgain{Why: "waits for the second model: the quota is used up", In: 42 * time.Second, Help: WaitHelp})
		if got := line(); !strings.Contains(got, "waits for the second model: the quota is used up · the next try in 42s") ||
			!strings.HasSuffix(got, "\r\n  "+WaitHelp) || strings.Contains(got, "git push") {
			t.Errorf("while it waits: %q", got)
		}
		a.AnsweredAgain()
		if got := line(); !strings.Contains(got, "bash(git push)") || strings.Contains(got, "second model") || strings.Contains(got, WaitHelp) {
			t.Errorf("behind the wait: %q", got)
		}
		if does, _, _ := a.turnNow(); does != "bash(git push)" {
			t.Errorf("the board says %q", does)
		}
	}
	a.Detail("indexes")
	if a.AnsweredAgain(); !strings.Contains(line(), "indexes") {
		t.Errorf("it took away what another tool says: %q", line())
	}
}
