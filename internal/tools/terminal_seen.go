package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/terminal"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// sight is what stood on a screen at one moment.
type sight struct {
	rows []string
	line int // the number of the first row among all lines that the program has written
}

func sightOf(v terminal.View) sight { return sight{rows: v.Lines, line: v.From + len(v.Scrolled)} }

// at is the row that stood at line, or "".
func (s sight) at(line int) string {
	if i := line - s.line; i >= 0 && i < len(s.rows) {
		return s.rows[i]
	}
	return ""
}

// news are the lines that have left the screen since s, without those that stood on it then.
func (s sight) news(v terminal.View) []string {
	var out []string
	for i, line := range v.Scrolled {
		if at := v.From + i - s.line; at >= len(s.rows) || s.rows[at] != line {
			out = append(out, line)
		}
	}
	return out
}

// rows are the rows of the screen with their numbers. changed says that they are only those
// that the agent has not seen where they come from, which it gets when they are fewer than the rest.
func (s *terminalSession) rows(v terminal.View, whole bool) (rows []string, changed bool) {
	var all, news []string
	top := sightOf(v).line
	for i, line := range v.Lines {
		row := fmt.Sprintf("%2d| %s", i+1, ui.TermSafe(line))
		if line != "" {
			all = append(all, row)
		}
		if s.seen.at(top+i) != line {
			news = append(news, strings.TrimRight(row, " "))
		}
	}
	if whole || len(s.seen.rows) != len(v.Lines) || 2*len(news) > len(all) {
		return all, false
	}
	return news, true
}

// comes looks for a line that matches among those that were not there at before. A prompt behind
// which a command has been typed since is no new one.
func (s *terminalSession) comes(before sight, matches func(string) bool) (line string, ok bool) {
	v := s.screen.View(before.line)
	for i, now := range append(v.Scrolled, v.Lines...) {
		old := before.at(v.From + i)
		if now == old || !matches(ui.TermSafe(now)) {
			continue
		}
		if old == "" || !strings.HasPrefix(now, old) || !matches(ui.TermSafe(old)) {
			return ui.TermSafe(now), true
		}
	}
	return "", false
}

// awaited is a text that a call waits for.
type awaited struct {
	text   string
	before sight  // what does not count
	typed  string // with the text in it, which the terminal shows when it is typed
}

// holds reports whether text stands in a row. The blanks at the end of a row are not kept, and a
// prompt is often named with the one behind it.
func (a awaited) holds(row string) bool { return strings.Contains(row+" ", a.text) }

// came reports whether the text has come. rest says that the program draws nothing at the moment.
func (s *terminalSession) came(a awaited, rest bool) bool {
	var echoes []string
	for line := range strings.Lines(a.typed) {
		if line = strings.TrimSpace(line); a.holds(line) {
			echoes = append(echoes, line)
		}
	}
	_, ok := s.comes(a.before, func(row string) bool {
		if !a.holds(row) {
			return false
		}
		// A long line that was typed takes several rows.
		i := slices.IndexFunc(echoes, func(e string) bool { return strings.Contains(row, e) || strings.Contains(e, strings.TrimSpace(row)) })
		if i >= 0 {
			echoes = slices.Delete(echoes, i, i+1)
		}
		return i < 0
	})
	if ok || !rest {
		return ok
	}
	// It may have been there all the time: as the prompt that the program waits at, or on a screen
	// that it draws as a whole, such as the head of a menu.
	v := s.screen.View(0)
	if v.Row == 0 || v.Other {
		return slices.ContainsFunc(v.Lines, a.holds)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return a.holds(s.atCursor(v))
}

// settle waits until the program has drawn what it draws now, or until a text has come, and
// reports whether it did.
func (s *terminalSession) settle(ctx context.Context, ended <-chan struct{}, a awaited, silent, most time.Duration) bool {
	// Who is silent for longer than usual before the first sign is so before the next, too.
	pause := terminalStill
	if silent == terminalEsc {
		pause = silent
	}
	timeUp, still := time.NewTimer(most), time.NewTimer(silent)
	defer timeUp.Stop()
	defer still.Stop()
	for {
		if a.text != "" && s.came(a, false) {
			return true
		}
		select {
		case <-s.drew:
			if s.text() != "" { // one that has only cleared the screen is about to draw
				still.Reset(pause)
			}
		case <-still.C:
			if a.text == "" || s.came(a, true) {
				return true
			}
		case <-ended:
			return a.text == "" || s.came(a, false)
		case <-timeUp.C:
			return a.text == ""
		case <-ctx.Done():
			return false
		}
	}
}

// awaits is what a call waits for. After something was typed that has to come from then on, else
// since the agent has looked last: it may have come while the model was thinking.
func (s *terminalSession) awaits(args terminalTypeArgs) awaited {
	text := strings.Trim(args.WaitFor, "\r\n") // of several lines the last one, as each row is looked at by itself
	if text = text[strings.LastIndexByte(text, '\n')+1:]; strings.TrimSpace(text) == "" {
		text = ""
	}
	a := awaited{text: text}
	if args.Text != "" || len(args.Keys) > 0 {
		a.before, a.typed = sightOf(s.screen.View(0)), args.Text
		return a
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a.before = s.seen
	return a
}

// missed says that a text has not come, and why that may be.
func (e *backgroundEntry) missed(a awaited, most time.Duration) string {
	text := ui.ClipOneLine(a.text, 80)
	switch {
	case !e.proc.State().Running:
		return fmt.Sprintf("[%q did not come before the program ended]\n", text)
	case slices.ContainsFunc(a.before.rows, a.holds):
		return fmt.Sprintf("[%q stood on the screen before, and did not come again within %s]\n", text, most)
	}
	return fmt.Sprintf("[%q did not come within %s]\n", text, most)
}
