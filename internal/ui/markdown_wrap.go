package ui

import (
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// styledWord is one token of a wrap: a run of non-space graphemes, or a single
// space, made of the pieces of the spans it came from. Words are kept as
// slices of the span text, so a huge word costs linear time.
type styledWord struct {
	isSpace bool
	parts   []styledSpan
	width   int
}

// wordTokens collects the words and the single spaces between them of a run of
// spans.
type wordTokens struct {
	tokens []styledWord
	word   []styledSpan
	width  int
}

// addSpan cuts sp at its spaces, continuing the word in progress.
func (t *wordTokens) addSpan(sp styledSpan) {
	pieceStart := -1
	g := uniseg.NewGraphemes(sp.text)
	for g.Next() {
		from, _ := g.Positions()
		cl := g.Str()
		if cl == " " || cl == "\t" {
			if pieceStart >= 0 {
				t.word = append(t.word, styledSpan{text: sp.text[pieceStart:from], style: sp.style, link: sp.link})
				pieceStart = -1
			}
			t.flush()
			t.addSpace(sp.link)
			continue
		}
		if pieceStart < 0 {
			pieceStart = from
		}
		t.width += max(1, uniseg.StringWidth(cl))
	}
	if pieceStart >= 0 {
		t.word = append(t.word, styledSpan{text: sp.text[pieceStart:], style: sp.style, link: sp.link})
	}
}

// flush ends the word in progress.
func (t *wordTokens) flush() {
	if len(t.word) == 0 {
		return
	}
	t.tokens = append(t.tokens, styledWord{parts: t.word, width: t.width})
	t.word = nil
	t.width = 0
}

// addSpace adds one space, once: a run of spaces and tabs is a single break.
func (t *wordTokens) addSpace(link string) {
	if len(t.tokens) > 0 && t.tokens[len(t.tokens)-1].isSpace {
		return
	}
	// A space inside a link keeps the link, so the link stays
	// one hyperlink across words.
	t.tokens = append(t.tokens, styledWord{isSpace: true, parts: []styledSpan{{text: " ", style: spanPlain, link: link}}, width: 1})
}

// lineWrap fills lines with tokens. The first line has its own width limit,
// every later one the continuation limit.
type lineWrap struct {
	lines [][]styledSpan
	cut   []bool // which lines begin within a word; one more than there are lines
	cur   []styledSpan
	width int
	limit int
	cont  int
}

// push ends the current line, trimming its trailing plain space.
func (w *lineWrap) push() {
	if n := len(w.cur); n > 0 && w.cur[n-1].style == spanPlain {
		w.cur[n-1].text = strings.TrimRight(w.cur[n-1].text, " ")
		if w.cur[n-1].text == "" {
			w.cur = w.cur[:n-1]
		}
	}
	w.lines, w.cut = append(w.lines, w.cur), append(w.cut, false)
	w.cur = nil
	w.width = 0
	w.limit = w.cont
}

// append adds p to the line, merged into the span before it when the style and
// the link match.
func (w *lineWrap) append(p styledSpan) {
	if p.text == "" {
		return
	}
	if n := len(w.cur); n > 0 && w.cur[n-1].style == p.style && w.cur[n-1].link == p.link {
		w.cur[n-1].text += p.text
		return
	}
	w.cur = append(w.cur, p)
}

// place puts tok on the line, breaking the line before it when it no longer
// fits.
func (w *lineWrap) place(tok styledWord) {
	if tok.isSpace {
		w.placeSpace(tok)
		return
	}
	if w.width > 0 && w.width+tok.width > w.limit {
		w.push()
	}
	if tok.width <= w.limit {
		for _, p := range tok.parts {
			w.append(p)
		}
		w.width += tok.width
		return
	}
	// Single word exceeds line width: hard-wrap cleanly on grapheme boundaries.
	w.hardWrap(tok)
}

// placeSpace puts a space on the line when the line has text and the space
// still fits. A space before any text is dropped.
func (w *lineWrap) placeSpace(tok styledWord) {
	if w.width == 0 {
		return
	}
	if w.width+1 <= w.limit {
		w.append(tok.parts[0])
		w.width++
	}
}

// hardWrap breaks a word wider than the line on grapheme boundaries.
func (w *lineWrap) hardWrap(tok styledWord) {
	for _, part := range tok.parts {
		segStart := 0
		g := uniseg.NewGraphemes(part.text)
		for g.Next() {
			from, _ := g.Positions()
			width := max(1, uniseg.StringWidth(g.Str()))
			if w.width > 0 && w.width+width > w.limit {
				w.append(styledSpan{text: part.text[segStart:from], style: part.style, link: part.link})
				segStart = from
				w.push()
				w.cut[len(w.cut)-1] = true
			}
			w.width += width
		}
		w.append(styledSpan{text: part.text[segStart:], style: part.style, link: part.link})
	}
}

// wrapStyledWords wraps styled spans at whitespace boundaries to fit firstMax / contMax
// terminal columns without splitting normal words mid-word.
func wrapStyledWords(spans []styledSpan, firstMax, contMax int) [][]styledSpan {
	lines, _ := wrapStyledLines(spans, firstMax, contMax)
	return lines
}

// wrapStyledLines is wrapStyledWords that also tells which lines begin within a word.
func wrapStyledLines(spans []styledSpan, firstMax, contMax int) (lines [][]styledSpan, cut []bool) {
	var tokens wordTokens
	for _, sp := range spans {
		tokens.addSpan(sp)
	}
	tokens.flush()

	if len(tokens.tokens) == 0 {
		return [][]styledSpan{nil}, []bool{false}
	}

	w := lineWrap{limit: firstMax, cont: contMax, cut: []bool{false}}
	for _, tok := range tokens.tokens {
		w.place(tok)
	}
	if len(w.cur) > 0 || len(w.lines) == 0 {
		w.push()
	}
	return w.lines, w.cut
}

// wrapCodeSpans wraps pre-highlighted code spans to maxCols columns, after
// the last space that fits when the row has text before it, else at the last
// grapheme that fits.
func wrapCodeSpans(spans []styledSpan, maxCols int) [][]styledSpan {
	type grapheme struct {
		span, from, to, w int
		space             bool
	}
	var gs []grapheme
	for i, sp := range spans {
		g := uniseg.NewGraphemes(sp.text)
		for g.Next() {
			from, to := g.Positions()
			gs = append(gs, grapheme{i, from, to, max(1, uniseg.StringWidth(g.Str())), g.Str() == " "})
		}
	}
	row := func(part []grapheme) []styledSpan {
		var out []styledSpan
		for k := 0; k < len(part); {
			j := k + 1
			for j < len(part) && part[j].span == part[k].span {
				j++
			}
			sp := spans[part[k].span]
			out = append(out, styledSpan{text: sp.text[part[k].from:part[j-1].to], style: sp.style, link: sp.link})
			k = j
		}
		return out
	}
	lines := [][]styledSpan{}
	for start := 0; start < len(gs); {
		used, end, brk, text := 0, start, -1, false
		for end < len(gs) && (end == start || used+gs[end].w <= maxCols) {
			if gs[end].space && text {
				brk = end + 1
			}
			text = text || !gs[end].space
			used += gs[end].w
			end++
		}
		if end < len(gs) && brk > start {
			end = brk
		}
		lines = append(lines, row(gs[start:end]))
		start = end
	}
	if len(lines) == 0 {
		lines = append(lines, nil)
	}
	return lines
}

// WrapPlainWords wraps plain text to maxCols columns at spaces. Spacing inside
// a line is kept, so aligned columns survive, and a line that fits is left as
// is. A continuation row starts under the line's text (see hangingIndent). A
// word, such as a path or URL, is broken only when it alone is wider than a row.
func WrapPlainWords(text string, maxCols int) string {
	return wrapPlainText(text, maxCols, func(string, int, []string) { /* the rows stay as they are */ })
}

// wrapPlainText is WrapPlainWords that shows each the rows that a line was wrapped into,
// those after the first indented by hang.
func wrapPlainText(text string, maxCols int, each func(line string, hang int, rows []string)) string {
	if maxCols <= 0 {
		maxCols = defaultTermWidth
	}
	maxCols = max(8, maxCols)
	var out []string
	for _, line := range strings.Split(TermSafe(text), "\n") {
		hang := hangingIndent(line, maxCols)
		rows := wrapPlainLine(line, maxCols, hang)
		each(line, hang, rows)
		out = append(out, rows...)
	}
	return strings.Join(out, "\n")
}

// hangingIndent is the column continuation rows of line start at: after a
// leading marker ("✓ ", "[ok] ", "- ", "1. "), then at the second column of
// a "label  description" row or after a short "label: ". A column past half
// the width is not used, so a continuation row keeps room for text; under a
// label it is set in a little then, so as not to look like the next label.
func hangingIndent(line string, w int) int {
	lead := leadingSpaces(line)
	hang := min(lead, w/3)
	at := func(i int) { // continuation under line[i:]
		if col := uniseg.StringWidth(line[:i]); col <= w/2 {
			hang = col
		}
	}
	i := lead
	if tok, _, ok := strings.Cut(line[i:], " "); ok && isLineMarker(tok) {
		i += len(tok)
		i += len(line[i:]) - len(strings.TrimLeft(line[i:], " "))
		at(i)
	}
	rest := line[i:]
	if gap := strings.Index(rest, "  "); gap > 0 {
		if j := gap + len(rest[gap:]) - len(strings.TrimLeft(rest[gap:], " ")); j < len(rest) {
			hang = min(lead+2, w/3)
			at(i + j)
			return hang
		}
	}
	if tok, after, ok := strings.Cut(rest, " "); ok && len(tok) > 1 && strings.HasSuffix(tok, ":") && strings.TrimSpace(after) != "" {
		j := len(tok) + 1
		j += len(rest[j:]) - len(strings.TrimLeft(rest[j:], " "))
		at(i + j)
	}
	return hang
}

// isLineMarker reports a bullet, a status badge or an ordered list number
// that starts a line.
func isLineMarker(tok string) bool {
	switch tok {
	case "-", "*", "•", "·", "✓", "✗", "!", "└":
		return true
	}
	if len(tok) >= 3 && len(tok) <= 8 && tok[0] == '[' && tok[len(tok)-1] == ']' {
		return true
	}
	n := len(tok) - 1
	return n >= 1 && n <= 3 && (tok[n] == '.' || tok[n] == ')') && strings.Trim(tok[:n], "0123456789") == ""
}

// wrapPlainLine wraps one line of plain text to w columns, continuation rows
// indented by hang columns. Runs of spaces between words are kept except
// where a row breaks; the line's own indent stays on its first row.
func wrapPlainLine(line string, w, hang int) []string {
	line = expandTabs(line)
	if uniseg.StringWidth(line) <= w {
		return []string{line}
	}
	hang = min(hang, w/2)
	var rows []string
	var row strings.Builder
	lead := leadingSpaces(line)
	rowW := min(lead, w/2)
	row.WriteString(strings.Repeat(" ", rowW))
	content := false
	newRow := func() {
		rows = append(rows, strings.TrimRight(row.String(), " \t"))
		row.Reset()
		row.WriteString(strings.Repeat(" ", hang))
		rowW, content = hang, false
	}
	rest, gap := line[lead:], ""
	for rest != "" {
		if n := len(rest) - len(strings.TrimLeft(rest, " \t")); n > 0 {
			gap, rest = rest[:n], rest[n:]
			continue
		}
		end := strings.IndexAny(rest, " \t")
		if end < 0 {
			end = len(rest)
		}
		word := rest[:end]
		rest = rest[end:]
		ww := uniseg.StringWidth(word)
		if content && rowW+len(gap)+ww > w {
			newRow()
		} else if content {
			row.WriteString(gap)
			rowW += len(gap)
		}
		gap = ""
		// A word wider than a whole row is broken at grapheme boundaries.
		for rowW+ww > w {
			n := cellPrefixLen(word, w-rowW)
			if n == 0 {
				if content {
					newRow()
					continue
				}
				_, n = utf8.DecodeRuneInString(word)
			}
			row.WriteString(word[:n])
			ww -= uniseg.StringWidth(word[:n])
			word = word[n:]
			newRow()
		}
		if word != "" {
			row.WriteString(word)
			rowW += ww
			content = true
		}
	}
	if content || len(rows) == 0 {
		rows = append(rows, strings.TrimRight(row.String(), " \t"))
	}
	return rows
}
