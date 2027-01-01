package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// tabbed is a list of models as /model makes it, whose lists can still come.
type tabbed struct {
	mu      sync.Mutex
	lists   []PickTab
	asked   []int
	changed chan struct{}
}

func newTabbed() *tabbed {
	keys := []PickKey{{Key: 'm', Label: "main"}, {Key: 's', Label: "strong"}, {Key: 'f', Label: "fast"}}
	row := func(from, name string, cells ...string) PickRow {
		return PickRow{ID: from + "/" + name, Label: name, From: from, Cells: cells, Facts: []string{from, "answers up to 64k"}, Keys: keys}
	}
	now := row("gate", "mimo-pro", "image", "1M", "$0.44/$0.87")
	now.Role, now.Current = "main", true
	big := []PickRow{now}
	for i := range 600 {
		big = append(big, row("gate", fmt.Sprintf("lab/model-%03d", i), "", "128k", "$1/$2"))
	}
	return &tabbed{changed: make(chan struct{}, 1), lists: []PickTab{
		{Name: "Recent", Rows: []PickRow{now, row("other", "glm-flash", "", "200k", "$0.05/$0.17")}},
		{Name: "gate", Count: "601", Rows: big, Note: "601 models"},
		{Name: "other", Note: "asking other for its models", Asks: "still asking other"},
	}}
}

func (b *tabbed) tabs() Tabs {
	return Tabs{Title: "Select a model", Hint: "type to search all providers", Changed: b.changed,
		Lists: func() []PickTab { b.mu.Lock(); defer b.mu.Unlock(); return append([]PickTab(nil), b.lists...) },
		Need:  func(tab int) { b.mu.Lock(); defer b.mu.Unlock(); b.asked = append(b.asked, tab) },
	}
}

func (b *tabbed) comes(tab PickTab) {
	b.mu.Lock()
	b.lists[2] = tab
	b.mu.Unlock()
	b.changed <- struct{}{}
}

// Each key does in the list with tabs what its hint says, and a letter that is a key of the row
// can begin a search as well.
func TestTheListWithTabs(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		keys []string // a pause after each
		want TabChoice
		ok   bool
		err  error
	}{
		"enter takes what is in use":     {[]string{"\r"}, TabChoice{Row: "gate/mimo-pro"}, true, nil},
		"a letter and enter are a key":   {[]string{"\x1b[B", "s", "\r"}, TabChoice{Row: "other/glm-flash", Key: 's'}, true, nil},
		"esc takes the letter back":      {[]string{"m", "\x1b", "\r"}, TabChoice{Row: "gate/mimo-pro"}, true, nil},
		"and so does another row":        {[]string{"m", "\x1b[B", "\r"}, TabChoice{Row: "other/glm-flash"}, true, nil},
		"two letters are a search":       {[]string{"m", "i", "\r"}, TabChoice{Row: "gate/mimo-pro"}, true, nil},
		"however slowly they come":       {[]string{"f", "wait", "l", "wait", "a", "\r"}, TabChoice{Row: "other/glm-flash"}, true, nil},
		"by what it can":                 {[]string{"pro image", "\r"}, TabChoice{Row: "gate/mimo-pro"}, true, nil},
		"a search goes through all":      {[]string{"model-123", "\r"}, TabChoice{Row: "gate/lab/model-123"}, true, nil},
		"also by the provider":           {[]string{"other flash", "\r"}, TabChoice{Row: "other/glm-flash"}, true, nil},
		"to the next tab":                {[]string{"\x1b[C", "\x1b[B", "\r"}, TabChoice{Tab: 1, Row: "gate/lab/model-000"}, true, nil},
		"and round to the last":          {[]string{"\x1b[D", "\x1b[D", "\x1b[F", "\r"}, TabChoice{Tab: 1, Row: "gate/lab/model-599"}, true, nil},
		"esc goes to what was found":     {[]string{"model-512", "\x1b", "s", "\r"}, TabChoice{Tab: 1, Row: "gate/lab/model-512", Key: 's'}, true, nil},
		"esc leaves":                     {[]string{"\x1b"}, TabChoice{}, false, nil},
		"nothing found is nothing taken": {[]string{"zzz", "\r", "\x1b", "\x1b"}, TabChoice{}, false, nil},
		"ctrl+c":                         {[]string{"\x03"}, TabChoice{}, false, ErrInputInterrupted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 100, 30)
			p := NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true)})
			type result struct {
				choice TabChoice
				ok     bool
				err    error
			}
			done := make(chan result, 1)
			go func() {
				c, ok, err := p.PickTabs(context.Background(), newTabbed().tabs())
				done <- result{c, ok, err}
			}()
			r.waitText(t, "Select a model")
			for _, key := range tc.keys {
				if key == "wait" {
					time.Sleep(700 * time.Millisecond)
					continue
				}
				r.send(t, key)
				time.Sleep(120 * time.Millisecond) // as fast as one types
			}
			select {
			case got := <-done:
				if got.choice != tc.want || got.ok != tc.ok || !errors.Is(got.err, tc.err) {
					t.Errorf("it gives %+v, want %+v %v %v", got, tc.want, tc.ok, tc.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("still open:\n%s", strings.Join(frame(r.scr, r.buf), "\n"))
			}
		})
	}
}

// A list that comes while another one is read, or while all are searched, takes its place without
// moving the cursor, and one that does not come holds nothing up.
func TestAListThatComesLater(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	p := NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true)})
	b := newTabbed()
	done := make(chan TabChoice, 1)
	go func() {
		c, _, _ := p.PickTabs(context.Background(), b.tabs())
		done <- c
	}()
	r.waitText(t, "type to search all providers")
	r.send(t, "flash")
	r.waitText(t, "1 found · still asking other")
	b.comes(PickTab{Name: "other", Count: "2", Rows: []PickRow{{ID: "other/glm-flash", Label: "glm-flash", From: "other"}, {ID: "other/flash-new", Label: "flash-new", From: "other"}}})
	r.waitText(t, "2 found")
	r.send(t, "\x1b[B")
	b.comes(PickTab{Name: "other", Count: "✗", Asks: "other does not answer"})
	r.waitText(t, "1 found · other does not answer")
	r.send(t, "\r")
	if got := <-done; got.Row != "other/glm-flash" {
		t.Errorf("it gives %+v", got)
	}
	if fmt.Sprint(b.asked) != "[0 -1]" {
		t.Errorf("the lists asked for are %v, want the first and then all", b.asked)
	}
}

// The frame has the same height wherever the cursor is, no row is wider than the terminal, and what
// the user has to see is there at every size.
func TestTheListWithTabsFits(t *testing.T) {
	t.Parallel()
	for _, size := range [][2]int{{120, 40}, {80, 24}, {60, 20}, {40, 12}, {30, 8}} {
		l := newTabList(newTabbed().tabs())
		l.turn(1)
		high := len(l.lines(NewStyles(true), size[0], size[1]))
		if high > size[1] {
			t.Errorf("%v: %d rows", size, high)
		}
		for _, ev := range []inputEvent{{kind: keyDown}, {kind: keyEnd}, {kind: keyUp}, {kind: keyLeft}, {kind: keyPaste, text: "nothing has this name"}, {kind: keyEscape}} {
			l.press(ev)
			rows := l.lines(NewStyles(true), size[0], size[1])
			if len(rows) != high && size[1] > 12 {
				t.Errorf("%v after %v: %d rows, and %d before", size, ev, len(rows), high)
			}
			for _, row := range rows {
				if visibleWidth(row) >= size[0] && !strings.Contains(row, "Select a model") {
					t.Errorf("%v: a row of %d: %q", size, visibleWidth(row), stripSGR(row))
				}
			}
			if all := stripSGR(strings.Join(rows, "\n")); !strings.Contains(all, "esc") {
				t.Errorf("%v: nobody learns how to leave:\n%s", size, all)
			}
		}
	}
}

func BenchmarkTheListWithTabs(b *testing.B) {
	l := newTabList(newTabbed().tabs())
	l.turn(1)
	for b.Loop() {
		l.press(inputEvent{kind: keyDown})
		l.refresh()
		l.lines(NewStyles(true), 120, 40)
	}
}

func TestALongNameKeepsItsEnds(t *testing.T) {
	t.Parallel()
	const name = "deepseek/deepseek-v4.1-flash-1214:thinking"
	for width, want := range map[int]string{60: name, len(name): name, 28: "deepseek/…lash-1214:thinking", 3: "d…g", 1: "…"} {
		if got := withoutMiddle(name, width); got != want || visibleWidth(got) > width {
			t.Errorf("in %d columns it is %q, want %q", width, got, want)
		}
	}
}
