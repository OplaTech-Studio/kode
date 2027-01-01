package ui

import (
	"fmt"
	"strings"
	"testing"
)

// marked are the texts that the open search marks on s, and the one that is shown, each row
// by itself.
func marked(s *Screen) (all []string, now string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookLocked()
	for r := range s.vt.lines {
		cells := s.vt.appendCells(nil, r)
		before := s.vt.appendCells(nil, r)
		s.paintFoundLocked(r, cells)
		run := ""
		for c := 0; c <= len(cells); c++ {
			if c < len(cells) && cells[c].st != before[c].st {
				run += cells[c].ch
				if cells[c].st.attrs&attrInverse != 0 && cells[c].w != 0 { // without colors
					now += cells[c].ch
				}
				continue
			}
			if run != "" {
				all = append(all, run)
			}
			run = ""
		}
	}
	return all, now
}

func TestFindComparesAsPeopleType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text, typed string
		want              string // what is marked, by |
		now               string
	}{
		{"case does not matter", "Alpha alpha ALPHA", "aLpha", "Alpha|alpha|ALPHA", "Alpha"},
		{"accents that are not typed do not matter", "một lỗi, hai LỖI, loi", "loi", "lỗi|LỖI|loi", "lỗi"},
		{"accents that are typed count", "một lỗi, hai LỖI, loi, lối", "lỗi", "lỗi|LỖI", "lỗi"},
		{"a typed accent may come as a letter of its own", "một lỗi", "lo\u0302\u0303i", "lỗi", "lỗi"},
		{"the Vietnamese d", "Đường đi duong", "duong", "Đường|duong", "Đường"},
		{"wide characters", "前の漢字です 漢字", "漢字", "漢字|漢字", "漢字"},
		{"blanks are one", "a    b", "a b", "a    b", "a    b"},
		{"a blank at the end is not typed to its end yet", "loss = 2", "loss ", "loss", "loss"},
		{"over a break of the terminal", strings.Repeat("x", 36) + "overflow", "overflow", "over|flow", "overflow"},
		{"not over the end of a line", "one\r\ntwo", "one two", "", ""},
		{"nothing", "one", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestScreen(t, 40, 12, true)
			_, _ = s.Write([]byte(tc.text + "\r\n"))
			s.startFind(nil)
			s.find(tc.typed, 0)
			all, now := marked(s)
			if got := strings.Join(all, "|"); got != tc.want || now != tc.now {
				t.Errorf("marks %q, now %q; want %q, %q", got, now, tc.want, tc.now)
			}
		})
	}
}

func TestFindFollowsTextThatKodeWraps(t *testing.T) {
	t.Parallel()
	tty := newResizableTTY(40, 20)
	s := NewScreen(&syncBuf{}, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	defer s.exit()
	r := NewRenderer(s, NewStyles(true))
	r.SetInteractive(func() int { cols, _, _ := tty.Size(); return cols })
	st := r.BeginStream()
	if err := st.WriteText("The gradient points uphill, so the step goes against the slope.\n\n> a quote that is long enough for two rows of the screen\n\n| name | value |\n|---|---|\n| slope | 42 |\n"); err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(); err != nil {
		t.Fatal(err)
	}
	s.startFind(nil)
	for typed, want := range map[string]string{
		"so the step goes": "so the step goes", "enough for two rows of the screen": "enough for two rows of the screen", "42": "42", "slope": "slopeslope",
	} {
		s.find(typed, 0)
		all, _ := marked(s)
		if got := strings.Join(strings.Fields(strings.Join(all, " ")), ""); got != strings.ReplaceAll(want, " ", "") {
			t.Errorf("%q marks %q", typed, all)
		}
	}
	// The same after the window got narrower, when the rows are others.
	s.find("so the step goes", 0)
	tty.resize(24, 20)
	s.resized()
	if all, now := marked(s); len(all) < 2 || strings.ReplaceAll(now, " ", "") != "sothestepgoes" {
		t.Errorf("in a narrower window: %q, now %q", all, now)
	}
}

// finds waits until the field says said and the rows above it are as wanted: with the first
// text and without the second.
func (r *fullscreenRig) finds(t *testing.T, said, with, without string) {
	t.Helper()
	r.waitScreen(t, said, func(rows []string) bool {
		above := strings.Join(rows[:len(rows)-1], "\n")
		return strings.Contains(rows[len(rows)-1], said) && strings.Contains(above, with) && (without == "" || !strings.Contains(above, without))
	})
}

func TestFindOpensAFoldedText(t *testing.T) {
	t.Parallel()
	r := foldRig(t)
	r.typeKeys(t, "draft")
	r.waitScreen(t, "the draft", shows("> draft"))
	r.typeKeys(t, "\x06PRINTED line 07")
	r.finds(t, "07   1 of 1", "printed line 07", "37 lines before")
	r.finds(t, "07   1 of 1", "> draft", "")
	// What the rows around the line show anyway is no reason to open it.
	r.typeKeys(t, "\x15printed line 39")
	r.finds(t, "39   1 of 1", "37 lines before", "printed line 07")
	r.typeKeys(t, "\x15line 1")
	r.finds(t, "1 of 10", "printed line 10", "37 lines before")
	r.typeKeys(t, "\r\r")
	r.finds(t, "3 of 10", "printed line 12", "")
	r.typeKeys(t, "\x1b[A")
	r.finds(t, "2 of 10", "printed line 11", "")
	r.typeKeys(t, "\x1b[13;2u")
	r.finds(t, "1 of 10", "printed line 10", "")
	r.typeKeys(t, "\x1b[A")
	r.finds(t, "10 of 10", "printed line 19", "")
	// The view stays where it is, and esc then goes back to the conversation.
	r.typeKeys(t, "\x1b")
	rows := strings.Join(r.waitScreen(t, "the closed field", func(rows []string) bool { return !shows("find:")(rows) }), "\n")
	if !strings.Contains(rows, "printed line 19") || !strings.Contains(rows, "> draft") {
		t.Errorf("after esc:\n%s", rows)
	}
	r.typeKeys(t, "\x1b")
	r.waitScreen(t, "the conversation", shows("37 lines before"))
	r.typeKeys(t, "!")
	r.waitScreen(t, "the draft goes on", shows("> draft!"))
}

// What the rows around a folded line show of its text is the same text, and was found there once more.
func TestFindCountsWhatAFoldedTextShowsOnce(t *testing.T) {
	t.Parallel()
	r := foldRig(t) // which shows the last three of forty lines
	r.typeKeys(t, "\x06printed line 3")
	r.finds(t, "1 of 10", "printed line 30", "37 lines before")
	r.typeKeys(t, strings.Repeat("\r", 7))
	r.finds(t, "8 of 10", "37 lines before", "printed line 30")
	r.typeKeys(t, "\r\r\r")
	r.finds(t, "1 of 10", "printed line 30", "37 lines before")
	r.typeKeys(t, "\x15make test") // the name of the command is no part of what it printed
	r.finds(t, "1 of 1", "Bash(make test)", "")
}

func TestFindStaysAtItsPlaceWhileTextArrives(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 60, 16)
	writeLines(r.scr, 1, 30)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "\x06line 29")
	r.finds(t, "29   1 of 1", "line 29", "")
	place := func(rows []string) int {
		for i, row := range rows {
			if strings.Contains(row, "line 29") && !strings.Contains(row, "find:") {
				return i
			}
		}
		return -1
	}
	before := place(frame(r.scr, r.buf))
	writeLines(r.scr, 290, 299)
	r.finds(t, "1 of 11", "line 29", "")
	if after := place(frame(r.scr, r.buf)); before < 0 || after != before {
		t.Errorf("the match went from row %d to %d", before, after)
	}
	r.typeKeys(t, "9x")
	r.finds(t, "no match", "", "")
	r.typeKeys(t, "\x1b")
	r.waitScreen(t, "the closed field", func(rows []string) bool { return !shows("find:")(rows) })
}

func TestFindOutlivesRowsThatAreDropped(t *testing.T) {
	t.Parallel()
	s, _ := newTestScreen(t, 40, 12, true)
	writeLines(s, 1, maxScreenLines-10)
	s.startFind(nil)
	s.find("line 1", 0)
	s.find("line 1", 1) // goes on from the top
	s.find("line 1", 1)
	s.mu.Lock()
	shown := func() string {
		rows, hit, ok := s.finder.shown()
		if !ok {
			return ""
		}
		return lineText(s.vt.appendCells(nil, rows.rowAt(hit)))
	}
	before := shown()
	s.mu.Unlock()
	writeLines(s, 1, 11) // the first of all goes
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookLocked()
	if after := shown(); before == "" || after != before {
		t.Errorf("%q is shown, before it was %q", after, before)
	}
}

func TestFindInTheClassicViewSaysWhoDoesIt(t *testing.T) {
	t.Parallel()
	for typed, says := range map[string]bool{"ab\x06\r": true, "ab\x01\x06\r": false} {
		out := &syncBuf{}
		ed := NewEditor(EditorOptions{In: strings.NewReader(typed), Out: out, Styles: NewStyles(true), Terminal: screenTTY{100, 24}})
		if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "ab" {
			t.Fatalf("read %q, %v", line, err)
		}
		if got := strings.Contains(out.String(), "/tui fullscreen"); got != says {
			t.Errorf("%q: says where to find is %v, want %v", typed, got, says)
		}
	}
}

func BenchmarkFindInALongConversation(b *testing.B) {
	s := NewScreen(&syncBuf{}, screenTTY{120, 40}, NewStyles(true))
	if err := s.enter(); err != nil {
		b.Fatal(err)
	}
	defer s.exit()
	for i := range maxScreenLines {
		_, _ = fmt.Fprintf(s, "step %d: đã sửa lỗi trong internal/ui/find.go and ran the tests again, all of them pass\r\n", i)
	}
	s.startFind(nil)
	for b.Loop() {
		s.find("loi", 0)
		s.find("lỗi", 0)
		s.find("e", 0)
	}
}
