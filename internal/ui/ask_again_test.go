package ui

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

// TestTheWaitForAProviderIsAllVisible: what is wrong, when the next try comes, when
// kode gives up and which keys help are on the screen whole, at every usual width.
func TestTheWaitForAProviderIsAllVisible(t *testing.T) {
	t.Parallel()
	scr := newFullscreenRig(t, 120, 30).scr
	for _, cols := range []int{120, 80, 76, 60} {
		now := time.Unix(1_700_000_000, 0)
		a := NewActivity(NewRenderer(scr, NewStyles(true)), false, func() int { return cols })
		a.now = func() time.Time { return now }
		a.Thinking(1)
		a.AskAgain(AskAgain{
			Why: "the provider has a fault (HTTP 500)",
			In:  27*time.Second + 100*time.Millisecond, Left: 124 * time.Second,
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
			return strings.ReplaceAll(strings.Join(strings.Fields(strings.Join(lines, " ")), " "), " · ", " ")
		}
		for _, step := range []struct {
			later time.Duration
			want  []string
		}{
			{0, []string{"the provider has a fault (HTTP 500)", "kode tries again in 28s", "gives up in about 2 minutes", "esc to stop", "/model for another model"}},
			{20 * time.Second, []string{"kode tries again in 8s", "gives up in about 2 minutes"}},
			{10 * time.Second, []string{"kode tries again now", "gives up in about 2 minutes"}},
			{20 * time.Second, []string{"gives up in about 1 minute esc to stop"}},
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
		if got := shown(); !strings.Contains(got, "pauses in about 2 minutes, then goes on by itself") {
			t.Errorf("at %d columns a goal seems to end: %q", cols, got)
		}
		a.Thinking(2)
		if got := shown(); !strings.Contains(got, "Thinking…") || strings.Contains(got, "gives up") {
			t.Errorf("at %d columns the next step shows %q", cols, got)
		}
	}
}

// Nothing goes on then, so the line has the color of a warning. The keys stand on one row, behind what
// comes where there is room, and the pet takes none of it apart.
func TestAWaitForTheProviderIsAWarning(t *testing.T) {
	t.Parallel()
	st := NewStyles(false)
	const keys = "esc to stop · /model for another model"
	scr := newFullscreenRig(t, 100, 30).scr
	for _, tc := range []struct {
		cols    int
		pet     bool
		want    string
		classic bool
	}{
		{cols: 100, want: "the quota is used up · kode tries again in 4s|pauses in about 2 minutes, then goes on by itself · " + keys},
		{cols: 80, want: "the quota is used up · kode tries again in 4s|pauses in about 2 minutes, then goes on by itself|" + keys},
		{cols: 80, want: "the quota is used up · kode tries again in 4s|pauses in about 2 minutes, then goes on by itself · ctrl+c to stop", classic: true},
		{cols: 44, want: "the quota is used up|kode tries again in 4s|pauses in about 2 minutes, then goes on|by itself|" + keys},
		{cols: 100, pet: true, want: "|the quota is used up · kode tries again in 4s|pauses in about 2 minutes, then goes on by itself|" + keys},
	} {
		now := time.Unix(1_700_000_000, 0)
		out := io.Writer(scr)
		if tc.classic {
			out = &bytes.Buffer{}
		}
		a := NewActivity(NewRenderer(out, st), false, func() int { return tc.cols })
		a.now = func() time.Time { return now }
		if tc.pet {
			a.AttachPet(NewAxolotlPet(st))
		}
		a.Thinking(1)
		a.AskAgain(AskAgain{Why: "the quota is used up", In: 4 * time.Second, Left: 124 * time.Second, GoesOn: true})
		_, text, _ := a.zoneLocked()
		head, _, _ := strings.Cut(strings.TrimPrefix(tc.want, "|"), "|")
		if !strings.Contains(text, st.Warn(string([]rune(spinnerFrames)[0])+" "+head)) {
			t.Errorf("%+v: the line is not in the color of a warning: %q", tc, text)
		}
		var rows []string
		for _, row := range strings.Split(text, "\r\n") {
			row = strings.TrimLeft(stripSGR(row), " "+spinnerFrames)
			row, _, _ = strings.Cut(row, "  ") // the time, or the pet
			rows = append(rows, strings.TrimRight(row, " ▀▄█"))
		}
		if got := strings.Join(rows, "|"); got != tc.want {
			t.Errorf("%+v: the rows are %q, want %q", tc, got, tc.want)
		}
	}
}

// In the classic view kode reads no key during a turn: esc does nothing there, and /model waits for its end.
func TestHowToStopIsSaidForTheViewThatTheUserHas(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		out        io.Writer
		stop, wait string
	}{
		{&lockedBuffer{}, "ctrl+c to stop", "ctrl+c to stop"},
		{newFullscreenRig(t, 100, 30).scr, "esc to stop", "esc to stop · /model for another model"},
	} {
		a := NewActivity(NewRenderer(tc.out, NewStyles(true)), true, func() int { return 100 })
		began := time.Unix(1_700_000_000, 0)
		at := func(later time.Duration, rows func() string) string {
			a.mu.Lock()
			defer a.mu.Unlock()
			was := a.now
			a.now = func() time.Time { return began.Add(later) }
			defer func() { a.now = was }()
			return rows()
		}
		a.now = func() time.Time { return began }
		a.Thinking(1)
		if got := a.StopHelp(); got != tc.stop {
			t.Errorf("it says %q, want %q", got, tc.stop)
		}
		silent := at(42*time.Second, func() string { _, text, _ := a.zoneLocked(); return text })
		if !strings.HasSuffix(silent, "no word from the provider for 42s\r\n  "+tc.wait) {
			t.Errorf("want %q while the provider is silent: %q", tc.wait, silent)
		}
		a.Streaming()
		a.unfinishedLine([]string{"  for"})
		still := at(25*time.Second, func() string { seq, _ := a.unfinishedSeqLocked(); return string(seq) })
		if !strings.HasSuffix(still, "for 25s · "+tc.stop) {
			t.Errorf("want %q where the answer stands still: %q", tc.stop, still)
		}
		a.Finish()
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
		a.AskAgain(AskAgain{Why: "waits for the second model: the quota is used up", In: 42 * time.Second})
		if got := line(); !strings.Contains(got, "waits for the second model: the quota is used up · kode tries again in 42s") ||
			!strings.HasSuffix(got, "\r\n  ctrl+c to stop") || strings.Contains(got, "git push") {
			t.Errorf("while it waits: %q", got)
		}
		a.AnsweredAgain()
		if got := line(); !strings.Contains(got, "bash(git push)") || strings.Contains(got, "second model") || strings.Contains(got, "to stop") {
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
