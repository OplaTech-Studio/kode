package ui

import (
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
