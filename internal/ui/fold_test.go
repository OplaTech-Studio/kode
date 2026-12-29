package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// foldRig is a session in fullscreen whose last command printed many lines.
func foldRig(t *testing.T) *fullscreenRig {
	t.Helper()
	r := newFullscreenRig(t, 90, 24)
	r.scr.SetPointers(true)
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), false, func() int { return 90 })
	r.p = NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: a})
	go func() { _, _ = r.ed.ReadLine(r.ctx, "> ") }()
	for waiting := false; !waiting; time.Sleep(time.Millisecond) { // a click before the prompt does nothing
		r.ed.mu.Lock()
		waiting = r.ed.active != nil && !r.ed.active.background
		r.ed.mu.Unlock()
	}
	var out strings.Builder
	for i := range 40 {
		fmt.Fprintf(&out, "printed line %02d\n", i)
	}
	c := ToolCall{Label: "Bash(make test)", Count: 1}
	a.Start(c)
	c.Printed = out.String()
	a.Done(c, "Done", false)
	return r
}

// find is the 1-based place of text on the screen.
func (r *fullscreenRig) find(t *testing.T, text string) (x, y int) {
	t.Helper()
	for i, row := range r.waitScreen(t, text, shows(text)) {
		if at := strings.Index(row, text); at >= 0 {
			return len([]rune(row[:at])) + 2, i + 1
		}
	}
	return 0, 0
}

func (r *fullscreenRig) click(x, y int) {
	r.scr.mouse(mouseEvent{press: true, x: x, y: y})
	r.scr.mouse(mouseEvent{release: true, x: x, y: y})
}

func TestAClickOpensWhatALineStandsFor(t *testing.T) {
	t.Parallel()
	r := foldRig(t)
	x, y := r.find(t, "37 lines before (ctrl+o to show)")
	r.click(x, y)
	rows := strings.Join(r.waitScreen(t, "the whole output", shows("printed line 00")), "\n")
	if !strings.Contains(rows, "Bash(make test)") || !strings.Contains(rows, "esc back to kode") {
		t.Errorf("the page:\n%s", rows)
	}
	r.typeKeys(t, "\x1b")
	r.waitScreen(t, "the conversation", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, "37 lines before") && !strings.Contains(all, "printed line 00")
	})
	if strings.Contains(r.buf.String(), foldLink) {
		t.Error("the terminal got a link that only kode can open")
	}
	r.click(x+200, y) // beside it
	r.scr.mouse(mouseEvent{press: true, x: x, y: y})
	r.scr.mouse(mouseEvent{drag: true, x: x + 6, y: y})
	r.scr.mouse(mouseEvent{release: true, x: x + 6, y: y})
	time.Sleep(50 * time.Millisecond)
	if rows := strings.Join(frame(r.scr, r.buf), "\n"); strings.Contains(rows, "printed line 00") {
		t.Error("selecting text opened the page")
	}
}

// ctrl+o shows what was left out in the place of the conversation, each text under its
// name, and leaves nothing in it.
func TestCtrlOOpensAndClosesWhatWasLeftOut(t *testing.T) {
	t.Parallel()
	r := foldRig(t)
	r.p.activity.keepThought(passage{"thought for 2s", strings.Repeat("three ways, and the simple one is best. ", 5)})
	r.waitScreen(t, "the conversation", shows("37 lines before"))
	for range 2 {
		r.typeKeys(t, "\x0f")
		rows := strings.Join(r.waitScreen(t, "the page", shows("printed line 00")), "\n")
		if !strings.Contains(rows, "\n  thought for 2s\n    three ways") || !strings.Contains(rows, "\n  Bash(make test)\n    printed line 00") {
			t.Errorf("the page:\n%s", rows)
		}
		r.typeKeys(t, "\x0f")
		r.waitScreen(t, "the conversation again", func(rows []string) bool { return shows("37 lines before")(rows) && !shows("three ways")(rows) })
	}
}

func TestTheOldestTextsAreForgotten(t *testing.T) {
	var f foldStore
	first := f.add(passage{"", "first"})
	var last string
	for range maxFolds {
		last = f.add(passage{"", "more"})
	}
	if _, ok := f.text(first); ok {
		t.Error("the first text is still there")
	}
	if text, ok := f.text(last); !ok || text.text != "more" {
		t.Errorf("the last one: %v, %v", text, ok)
	}
	big := f.add(passage{"", strings.Repeat("x", maxFoldBytes+1)})
	if _, ok := f.text(big); !ok || len(f.texts) != 1 {
		t.Errorf("%d texts beside a very large one", len(f.texts))
	}
	for _, link := range []string{foldLink, foldLink + "x", foldLink + "-1", foldLink + "99999"} {
		if _, ok := f.text(link); ok {
			t.Errorf("%q has a text", link)
		}
	}
}

func TestThePointerSaysWhatTheMouseCanDo(t *testing.T) {
	t.Parallel()
	r := foldRig(t)
	x, y := r.find(t, "37 lines before")
	last := func() string {
		all := strings.Split(r.buf.String(), "\x1b]22;")
		shape, _, _ := strings.Cut(all[len(all)-1], "\x1b\\")
		return shape
	}
	for _, step := range []struct {
		x, y int
		want string
	}{{x, y, "pointer"}, {x + 1, y, "pointer"}, {1, 1, "default"}} {
		r.typeKeys(t, fmt.Sprintf("\x1b[<35;%d;%dM", step.x, step.y))
		r.settle(t)
		r.settle(t)
		if got := last(); got != step.want {
			t.Errorf("at %d, %d: %q, want %q", step.x, step.y, got, step.want)
		}
	}
	if n := strings.Count(r.buf.String(), "\x1b]22;pointer"); n != 1 {
		t.Errorf("the same pointer was asked for %d times", n)
	}
	if err := r.ed.SetFullscreen(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := last(); got != "default" || !strings.Contains(r.buf.String(), "\x1b[?1003l") {
		t.Errorf("left behind: the pointer %q", got)
	}
}
