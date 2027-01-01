package ui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// The board shows how a team stands at a glance: each pane is a box with short
// lines. Everything is in full under the activity for the item that is
// highlighted, over the page with space, and in the conversation of its agent.

const (
	// boardCols is as wide as the board gets: more members stand in a row then, and
	// more is shown of each task and entry.
	boardCols = 300
	// boardTitleCols and boardTextCols are what is shown of the title of a task
	// in the list, and of an entry of the activity where there is no more room.
	boardTitleCols = 48
	boardTextCols  = 60
	// boardDetailRows is what is shown of the highlighted item.
	boardDetailRows = 5
	// minGistCols keeps a shortened text from being one word.
	minGistCols = 12
)

// boardHit is where an item stands on the page, for the mouse.
type boardHit struct {
	pane      boardPane
	y, x0, x1 int
	key       string
}

// hit notes where an item is drawn: its row in its pane and its columns.
func (f boardFrame) hit(pane boardPane, y, x0, x1 int, key string) {
	f.hits = append(f.hits, boardHit{pane: pane, y: y, x0: x0, x1: x1, key: key})
}

// place moves the hits of each pane to where it stands on the page.
func (f boardFrame) place(head, tasks, team int) {
	top := [boardPanes]int{paneTasks: head, paneTeam: head + tasks, paneLog: head + tasks + team}
	for i := range f.hits {
		f.hits[i].y += top[f.hits[i].pane]
	}
}

// click highlights what stands at column x and row y. It opens what was
// highlighted before, and a member at once.
func (b *teamBoard) click(x, y int) (found, open bool) {
	i := slices.IndexFunc(b.hits, func(h boardHit) bool { return h.y == y && x >= h.x0 && x < h.x1 })
	if i < 0 || b.reads {
		return false, false
	}
	h := b.hits[i]
	keys := b.keys(h.pane)
	at := b.at(h.pane)
	open = h.pane == paneTeam || b.pane == h.pane && at >= 0 && keys[at] == h.key
	b.pane, b.sel[h.pane], b.scroll = h.pane, h.key, 0
	return true, open
}

// mouse hands m to the screen, and has a click on the board choose or open what
// is there. A press that moves is a selection.
func (e *Editor) mouse(m mouseEvent) {
	e.screen.mouse(m)
	e.mu.Lock()
	defer e.mu.Unlock()
	b, st := e.agents.board, e.active
	if b == nil || st == nil || st.transient || st.done || e.view != nil || e.agents.list || e.agents.view != boardView {
		return
	}
	switch {
	case m.press:
		b.pressed = m
	case m.drag:
		b.pressed = mouseEvent{}
	case m.release && b.pressed.press && b.pressed.x == m.x && b.pressed.y == m.y:
		b.pressed = mouseEvent{}
		found, open := b.click(m.x-1, m.y-1)
		if !found {
			return
		}
		if st.notice = ""; open {
			st.openFromBoardLocked(b.agent())
		}
		st.redrawLocked(true)
	}
}

// inside is the frame for what is drawn in a box.
func (f boardFrame) inside() boardFrame {
	f.width = max(1, f.width-4)
	return f
}

// box draws lines in a frame that has the title in its upper edge, and right at
// the end of it. The frame of the pane with the keys is bright, and its title has
// a mark for terminals without colors.
func (f boardFrame) box(pane boardPane, title, count, right string, lines []string) []string {
	tl, tr, bl, br, h, v := boxChars(f.st)
	tint := f.st.Dim
	if f.pane == pane {
		tint = f.st.Accent
	}
	head := clipStyled(tint(tl)+" "+f.title(pane, title, count)+" ", max(1, f.width-1))
	tail := tint(tr)
	if right != "" && visibleWidth(head)+uniseg.StringWidth(right)+4 < f.width {
		tail = " " + f.st.Dim(right) + " " + tail
	}
	out := make([]string, 0, len(lines)+2)
	out = append(out, head+tint(strings.Repeat(h, max(0, f.width-visibleWidth(head)-visibleWidth(tail))))+tail)
	inner := f.inside().width
	for _, l := range lines {
		l = clipStyled(l, inner)
		out = append(out, tint(v)+" "+l+strings.Repeat(" ", max(0, inner-visibleWidth(l)))+" "+tint(v))
	}
	return append(out, tint(bl+strings.Repeat(h, max(0, f.width-2))+br))
}

// title is the name of a pane and how many there are in it.
func (f boardFrame) title(pane boardPane, name, count string) string {
	if f.pane == pane {
		return f.st.Accent("❯ "+name) + f.st.Dim(" · "+count)
	}
	return f.st.Bold(name) + f.st.Dim(" · "+count)
}

// narrowFacts joins the facts that fit in w columns. A fact is left out whole,
// the least important first, so that a narrow terminal does not cut one in the
// middle: the tokens written, then how much was cached, then the tokens read,
// then what was used of the limit. Before all of these goes how the limit counts.
// Price and time stay longest.
func narrowFacts(facts []string, w int) string {
	kept := slices.Clone(facts)
	shown := func() string { return oneLine(strings.Join(kept, " · ")) }
	drop := func(has func(string) bool) {
		if uniseg.StringWidth(shown()) > w {
			kept = slices.DeleteFunc(kept, has)
		}
	}
	shorten := func(aside string) {
		if uniseg.StringWidth(shown()) > w {
			for i, s := range kept {
				if at := strings.Index(s, " ("); at > 0 && strings.HasSuffix(s, aside) {
					kept[i] = s[:at]
				}
			}
		}
	}
	shorten(" a tenth)")
	drop(func(s string) bool { return strings.HasSuffix(s, " out") })
	shorten(" cached)")
	drop(func(s string) bool { return strings.HasSuffix(s, " tokens in") })
	drop(func(s string) bool { return strings.HasSuffix(s, " of the limit") })
	for len(kept) > 1 && uniseg.StringWidth(shown()) > w {
		kept = kept[:len(kept)-1]
	}
	return shown()
}

// gist is the first sentence of the first line of s.
func gist(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	s = oneLine(s)
	for from := 0; ; {
		i := strings.Index(s[from:], ". ")
		if i < 0 {
			return s
		}
		end := from + i
		next, _ := utf8.DecodeRuneInString(strings.TrimLeft(s[end+2:], " "))
		last, _ := utf8.DecodeLastRuneInString(s[:end])
		if unicode.IsUpper(next) && !unicode.IsDigit(last) && uniseg.StringWidth(s[:end]) >= minGistCols {
			return s[:end]
		}
		from = end + 2
	}
}

// said is what an entry says in cols columns: its first line, or else the first
// sentence of that, with a mark that there is more.
func said(text string, cols int) string {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	first = oneLine(first)
	if uniseg.StringWidth(first) <= cols {
		return first
	}
	if short := gist(first); uniseg.StringWidth(short) < cols {
		return short + "…"
	}
	return ellipsize(first, cols)
}

// label shortens the title of a task to boardTitleCols, at the place where its
// first part ends when there is one: models put all that is to do into it.
func label(title string) string {
	title = oneLine(title)
	if uniseg.StringWidth(title) <= boardTitleCols {
		return title
	}
	for i := range title {
		for _, end := range []string{": ", "; ", ", ", " ("} {
			if !strings.HasPrefix(title[i:], end) {
				continue
			}
			switch cols := uniseg.StringWidth(title[:i]); {
			case cols >= boardTitleCols:
				return ellipsize(title, boardTitleCols)
			case cols < minGistCols:
			case end == ": ":
				return title[:i]
			default:
				return title[:i] + "…"
			}
		}
	}
	return ellipsize(title, boardTitleCols)
}
