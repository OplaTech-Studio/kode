package ui

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// rowOf is the first row that has text, -1 for none.
func rowOf(rows []string, text string) int {
	return slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, text) })
}

// The work goes on behind a list that stands open: what it prints comes above the list at once, and the
// list stays where it is and takes its keys.
func TestTheWorkPrintsAboveAnOpenList(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 24)
	act := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, nil)
	p := NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true), Activity: act})
	act.Thinking(1)
	picked := make(chan int, 1)
	go func() {
		i, _, _ := p.Pick(context.Background(), "Which one?", []PickItem{{Label: "the first"}, {Label: "the second"}})
		picked <- i
	}()
	r.waitText(t, "the second")
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		for _, line := range []string{"step one is done", "step two is done"} {
			act.Info(line)
		}
	}()
	select {
	case <-printed:
	case <-time.After(5 * time.Second):
		t.Fatal("the work waits for the list")
	}
	rows := r.waitScreen(t, "both lines above the list", func(rows []string) bool {
		one, two, list := rowOf(rows, "step one"), rowOf(rows, "step two"), rowOf(rows, "Which one?")
		return one >= 0 && one < two && two < list && rowOf(rows, "the second") > list
	})
	if n := strings.Count(strings.Join(rows, "\n"), "Which one?"); n != 1 || rowOf(rows, "Thinking") >= 0 {
		t.Errorf("the list stands there %d times:\n%s", n, strings.Join(rows, "\n"))
	}
	r.typeKeys(t, "\x1b[B")
	r.typeKeys(t, "\r")
	if i := <-picked; i != 1 {
		t.Errorf("the list gives %d", i)
	}
	r.waitScreen(t, "the work without the list", func(rows []string) bool {
		return rowOf(rows, "Which one?") < 0 && rowOf(rows, "step one") >= 0 && rowOf(rows, "Thinking") > rowOf(rows, "step two")
	})
}

// A line that is being typed has the cursor in it, so what is printed waits until it is sent, and a
// terminal without fullscreen gets the same.
func TestWhatIsPrintedBehindALineIsNotLost(t *testing.T) {
	t.Parallel()
	for _, fullscreen := range []bool{true, false} {
		r := newFullscreenRig(t, 80, 24)
		s, out := r.scr, r.buf
		if !fullscreen {
			out = &syncBuf{}
			s = NewScreen(out, r.tty, NewStyles(true))
		}
		rows := func() []string {
			if fullscreen {
				return frame(s, out)
			}
			other, buf := newTestScreen(t, 80, 24, true) // which reads what a terminal does
			_, _ = other.Write([]byte(out.String()))
			return frame(other, buf)
		}
		f := &inlineFrame{out: s}
		s.setDialog(true)
		f.drawAt([]string{"Name it", "", "esc to cancel"}, 80, 1, 0)
		_, _ = s.print([]byte("the work says\nhalf a"))
		if got := rows(); rowOf(got, "the work says") >= 0 {
			t.Errorf("fullscreen %v: it is printed into the line:\n%s", fullscreen, strings.Join(got, "\n"))
		}
		f.draw([]string{"Name it", "x", "esc to cancel"}, 80)
		got := rows()
		if says, name := rowOf(got, "the work says"), rowOf(got, "Name it"); says < 0 || name <= says || !fullscreen && name != says+1 || rowOf(got, "half a") >= 0 {
			t.Errorf("fullscreen %v:\n%s", fullscreen, strings.Join(got, "\n"))
		}
		f.erase()
		s.setDialog(false)
		if got := rows(); rowOf(got, "half a") != rowOf(got, "the work says")+1 || rowOf(got, "Name it") >= 0 {
			t.Errorf("fullscreen %v, once it is closed:\n%s", fullscreen, strings.Join(got, "\n"))
		}
	}
}

// writes keeps every write, as a terminal gets them.
type writes struct{ all []string }

func (w *writes) Write(p []byte) (int, error) {
	w.all = append(w.all, string(p))
	return len(p), nil
}

// A dialog that is higher than a terminal without fullscreen cannot be taken away: its first rows are in the
// scrollback. Every line that was printed left them there once more.
func TestADialogHigherThanTheTerminalIsNotRepeated(t *testing.T) {
	t.Parallel()
	out := &writes{}
	s := NewScreen(out, screenTTY{80, 6}, NewStyles(true))
	act := NewActivity(NewRenderer(s, NewStyles(true)), false, nil)
	release := act.hold(byNobody)
	f := &inlineFrame{out: s}
	f.draw([]string{"Which one?", "1", "2", "3", "4", "5", "6", "7"}, 80)
	for range 3 {
		act.Info("a step is done")
	}
	f.erase()
	release()
	term, _ := newTestScreen(t, 80, 6, true) // whose cursor does not get above the window either
	for _, w := range out.all {
		_, _ = term.Write([]byte(w))
	}
	term.scrollToTop()
	var b bytes.Buffer
	for i := range term.vt.lines {
		term.vt.renderRow(&b, i, 80)
	}
	if titles, steps := strings.Count(b.String(), "Which one?"), strings.Count(b.String(), "a step is done"); titles != 1 || steps != 3 {
		t.Errorf("the title is there %d times and the steps %d times:\n%s", titles, steps, b.String())
	}
}

// After the window has become narrower the terminal has wrapped the rows of the list. What came then left a
// broken copy of it in the conversation.
func TestOutputAfterAResizeLeavesNoSecondList(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 24)
	act := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, nil)
	p := NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true), Activity: act})
	go func() {
		note := "with a long text about it that needs the whole width of a window of 80"
		_, _, _ = p.Pick(r.ctx, "Which one?", []PickItem{{Label: "the first", Note: note}, {Label: "the second", Note: note}})
	}()
	r.waitText(t, "the second")
	r.tty.resize(34, 24)
	r.scr.resized()
	act.Info("a step is done")
	r.typeKeys(t, down)
	rows := strings.Join(r.waitScreen(t, "the second row chosen", shows("❯ the second")), "\n")
	if lists, steps := strings.Count(rows, "Which one?"), strings.Count(rows, "a step is done"); lists != 1 || steps != 1 {
		t.Errorf("the list is there %d times and the step %d times:\n%s", lists, steps, rows)
	}
}

// The tools work on behind a list, so their time goes on, too.
func TestToolsAreTimedBehindAList(t *testing.T) {
	t.Parallel()
	var out syncBuf
	act := NewActivity(NewRenderer(NewScreen(&out, screenTTY{80, 24}, NewStyles(true)), NewStyles(true)), false, nil)
	now := time.Now()
	act.now = func() time.Time { return now }
	before, behind := ToolCall{Agent: "main", Label: "bash: make a", Count: 2}, ToolCall{Agent: "main", Label: "bash: make b", Index: 1, Count: 2}
	act.Start(before)
	release := act.hold(byNobody)
	now = now.Add(10 * time.Second)
	act.Start(behind)
	now = now.Add(20 * time.Second)
	release()
	act.Done(before, "exit 0", false)
	act.Done(behind, "exit 0", false)
	if got := out.String(); !strings.Contains(got, "exit 0 (30") || !strings.Contains(got, "exit 0 (20") {
		t.Errorf("one has worked for 30 and one for 20 seconds:\n%s", got)
	}
}
