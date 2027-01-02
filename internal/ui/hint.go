package ui

import (
	"slices"
	"strings"

	"github.com/rivo/uniseg"
)

const (
	// hintSep stands between the parts of a line that lists keys or facts.
	hintSep     = " · "
	hintSepCols = 3
	// minHintLabel is the least of a label that is worth its place beside the key
	// that leaves.
	minHintLabel = 12
	// minKeyCols and minMeaningCols are the narrowest columns of a list of keys, for
	// the keys and for what they do; a narrower window has the one under the other.
	minKeyCols     = 10
	minMeaningCols = 16
	scrollUpHint   = "pgup to scroll"
	// ShortcutsHint is the hint of an empty box.
	ShortcutsHint = "? for shortcuts"
)

// terseKeys says what a key does as a list with keys of its own does.
var terseKeys = strings.NewReplacer("enter to ", "enter ", "esc to ", "esc ", "space to ", "space ", "tab to ", "tab ", "←/→ to ", "←/→ ")

// terseDetail says how a team stands in the least room.
var terseDetail = strings.NewReplacer("team: ", "team ", " working", "")

// leavingKey reports whether part of a hint names the key that closes what is open.
func leavingKey(part string) bool {
	part = promptSGR.ReplaceAllString(part, "")
	return part == "esc" || strings.HasPrefix(part, "esc ") || strings.HasPrefix(part, "q ")
}

// packParts puts parts in rows of at most width columns. A row ends between two
// parts; only one that is wider than a row is broken, between its words.
func packParts(width int, parts []string) []string {
	var rows []string
	for _, part := range parts {
		w := visibleWidth(part)
		if n := len(rows) - 1; n >= 0 && visibleWidth(rows[n])+hintSepCols+w <= width {
			rows[n] += hintSep + part
			continue
		}
		switch {
		case w <= width:
			rows = append(rows, part)
		case strings.Contains(part, "\x1b"):
			rows = append(rows, clipStyled(part, width))
		default:
			rows = append(rows, wrapWords(part, width)...)
		}
	}
	return rows
}

// hintRows lays the parts of a key hint out in at most most rows of width columns,
// none of them cut. When one row is not enough the part equal to drop, which can be
// guessed, is left out; when most rows are not, "enter to select" becomes "enter
// select", and then the last ones are left out, too. The first,
// which says what the line is about, and the key that leaves stay, so that nobody is
// caught in what is open.
func hintRows(width, most int, drop string, parts ...string) []string {
	width, most = max(1, width), max(1, most)
	parts = slices.DeleteFunc(slices.Clone(parts), func(p string) bool { return p == "" })
	rows := packParts(width, parts)
	if len(rows) > 1 {
		parts = slices.DeleteFunc(parts, func(p string) bool { return p == drop })
		rows = packParts(width, parts)
	}
	if len(rows) > most { // fewer words before fewer keys
		parts = slices.Clone(parts)
		for i, p := range parts {
			parts[i] = terseKeys.Replace(p)
		}
		rows = packParts(width, parts)
	}
	for len(rows) > most {
		at := len(parts) - 1
		for at > 0 && leavingKey(parts[at]) {
			at--
		}
		if at <= 0 {
			return shortHint(width, parts)
		}
		parts = slices.Delete(parts, at, at+1)
		rows = packParts(width, parts)
	}
	return rows
}

// shortHint is the one row that is left when a label and the key that leaves are too
// much for the place: the label gives way.
func shortHint(width int, parts []string) []string {
	if len(parts) == 1 {
		return []string{shorten(parts[0], width)}
	}
	rest := strings.Join(parts[1:], hintSep)
	if room := width - hintSepCols - uniseg.StringWidth(rest); room >= minHintLabel {
		return []string{shorten(parts[0], room) + hintSep + rest}
	}
	return []string{shorten(rest, width)}
}

// fitHint is hintRows for the one row under a list or a box.
func fitHint(width int, drop string, parts ...string) string {
	return strings.Join(hintRows(width, 1, drop, parts...), "")
}

// refitHint is fitHint for a line whose parts are joined already.
func refitHint(width int, line string) string {
	return fitHint(width, "", strings.Split(line, hintSep)...)
}

// footerLine is the row under the input: the hint at the left, the mode and
// its detail at the right. When they do not fit side by side the detail goes
// first, then parts of the hint, but not the key that leaves: that one, a notice
// and what is said of a message that is being changed have the row before the mode.
func (s *editSession) footerLine(left string, width int) string {
	st := s.editor.styles
	mode, tone, detail := "", ToneNormal, ""
	if s.editor.footer != nil && !s.transient {
		mode, tone, detail = s.editor.footerLocked()
	}
	left, mode, detail = TermSafe(left), TermSafe(mode), TermSafe(detail)
	if left == "" && mode == "" {
		return ""
	}
	right := mode
	if detail != "" {
		right += hintSep + detail
	}
	fits := func(hint string) bool {
		return hint == "" || uniseg.StringWidth(hint)+uniseg.StringWidth(right)+2 <= width
	}
	left = s.withScrollKey(left, fits)
	if !fits(left) { // fewer words before none of them
		detail = terseDetail.Replace(detail)
		right = strings.TrimSuffix(mode+hintSep+detail, hintSep)
		left = s.withScrollKey(left, fits)
	}
	if !fits(left) && detail != "" {
		detail, right = "", mode
		left = s.withScrollKey(left, fits)
	}
	if !fits(left) {
		left = s.beside(left, width-uniseg.StringWidth(right)-2)
	}
	if mode == "" || !fits(left) || uniseg.StringWidth(right) >= width {
		return st.Dim(refitHint(width, left))
	}
	gap := strings.Repeat(" ", width-uniseg.StringWidth(left)-uniseg.StringWidth(right))
	name := mode
	if tone != ToneNormal {
		name = st.Status(mode, tone)
	}
	if detail != "" {
		name += st.Dim(hintSep + detail)
	}
	return st.Dim(left) + gap + name
}

// withScrollKey adds how to scroll to a hint in fullscreen, which owns scrolling, when
// there is room. Without room for both it takes the place of the shortcuts while
// a part of the conversation is out of sight.
func (s *editSession) withScrollKey(left string, fits func(string) bool) string {
	e := s.editor
	if left == "" || strings.Contains(left, "pgup") || !e.screen.Active() || e.view != nil || e.agents.view == boardView {
		return left
	}
	if more := left + hintSep + scrollUpHint; fits(more) {
		return more
	}
	if left == ShortcutsHint && fits(scrollUpHint) && e.screen.canScroll() {
		return scrollUpHint
	}
	return left
}

// beside is what is left of a hint that has only room columns next to the mode: as it
// is when it is worth more than the mode, nothing when it can be missed.
func (s *editSession) beside(left string, room int) string {
	short := refitHint(room, left)
	whole := !strings.Contains(short, "…")
	switch {
	case s.notice != "" || s.taken.seq != 0:
		return left
	case whole:
		return short
	case s.editor.view != nil || s.editor.agents.view != "" || slices.ContainsFunc(strings.Split(left, hintSep), leavingKey):
		return left
	}
	return ""
}
