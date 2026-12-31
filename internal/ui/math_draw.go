package ui

import (
	"cmp"
	"iter"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// mathDrawn is what a node looks like. Those around it ask for that more than once, and each
// level that is worked out twice doubles the time for all below it.
type mathDrawn struct {
	row  string
	full mathBox
	// How many bytes were written for each, with all that is below; 0 for not drawn yet.
	rowWork, fullWork int
}

// inline is the formula in one row.
func (n *mathNode) inline() string {
	if n.kind == mathText {
		return n.text
	}
	if n.rowWork == 0 {
		n.row = n.oneRow()
		n.rowWork = mathWork(len(n.row))
		for k := range n.below() {
			n.rowWork += k.rowWork
		}
		if n.rowWork > maxMathWork {
			n.row = ""
		}
	}
	return n.row
}

// box draws n in as many rows as it needs.
func (n *mathNode) box() mathBox {
	if n.fullWork == 0 {
		n.full = n.rowsOf()
		size := 0
		for _, row := range n.full.rows {
			size += 1 + len(row)
		}
		n.fullWork = mathWork(size)
		for k := range n.below() {
			n.fullWork += k.fullWork
		}
		if n.fullWork > maxMathWork {
			n.full = mathLine("")
		}
	}
	return n.full
}

// mathWork is what a piece of size bytes costs. One that is too large takes all there is, so
// that nothing is made of it by those around it.
func mathWork(size int) int {
	if size > maxMathOut {
		return maxMathWork + 1
	}
	return 1 + size
}

// below are the nodes that n is made of.
func (n *mathNode) below() iter.Seq[*mathNode] {
	return func(yield func(*mathNode) bool) {
		for _, row := range append(n.rows, n.kids) {
			for _, k := range row {
				if k != nil && !yield(k) {
					return
				}
			}
		}
	}
}

// tooMuch reports whether the formula is over a bound. What was drawn of it is of no use
// then, and it is shown as it was written.
func (n *mathNode) tooMuch() bool {
	n.inline()
	n.box()
	return max(n.rowWork, n.fullWork) > maxMathWork
}

func (n *mathNode) oneRow() string {
	switch n.kind {
	case mathFrac:
		over := strings.TrimSpace(n.kids[0].inline())
		if strings.ContainsAny(over, " /") && !mathWhole(over) { // a product over a line needs none
			over = "(" + over + ")"
		}
		return over + "/" + n.kids[1].grouped()
	case mathRoot:
		return mathDegree(n.kids[1]) + "√" + n.kids[0].grouped()
	case mathScript:
		below, above := mathShift(n.kids[1], mathBelow, "_"), mathShift(n.kids[2], mathAbove, "^")
		return n.kids[0].inline() + below + above
	case mathAccent:
		return mathMarked(n.kids[0].inline(), n.text)
	case mathFence:
		return n.text + strings.TrimSpace(n.kids[0].inline()) + n.shut
	case mathBrace:
		return n.kids[0].grouped()
	case mathGrid:
		var rows []string
		for _, row := range n.rows {
			var cells []string
			for _, c := range row {
				cells = append(cells, strings.TrimSpace(c.inline()))
			}
			between := ", "
			if n.text != "" && !strings.HasSuffix(n.text, "matrix") && n.text != "array" {
				between = " "
			}
			rows = append(rows, strings.TrimSpace(strings.Join(cells, between)))
		}
		return strings.Join(rows, "; ")
	}
	var b strings.Builder
	for i, k := range n.kids {
		mathJoin(&b, k.spaced(i, n.kids))
	}
	return b.String()
}

// operator reports whether n is a name or a sign that works on what follows, such as
// "log" or a sum with its limits.
func (n *mathNode) operator() bool {
	if n.kind == mathScript {
		n = n.kids[0]
	}
	return n.word || n.big || n.kind == mathText && n.text != "" && strings.Contains("∫∬∭∮", n.text)
}

// spaced is n in one row, the i-th of kids, with a space where one is needed to tell it
// from its neighbours.
func (n *mathNode) spaced(i int, kids []*mathNode) string {
	s := n.inline()
	open := false // a bracket follows
	if i+1 < len(kids) {
		next := kids[i+1]
		open = next.kind == mathFence || next.kind == mathText && (next.text == "(" || next.text == "[")
	}
	switch {
	case n.word && i > 0 && !kids[i-1].operator():
		s = " " + s
		fallthrough
	case n.operator():
		if named := n.word || n.kind == mathScript && n.kids[0].word; !named || !open {
			s += " "
		}
	case (n.kind == mathFrac || n.kind == mathScript && n.kids[0].kind == mathBrace) && i+1 < len(kids) && !kids[i+1].closes():
		s += " "
	case n.kind == mathScript && i+1 < len(kids) && mathOpenEnd.Get().MatchString(s) && mathOpenEnd.Get().MatchString("_"+firstLetter(kids[i+1].inline())):
		s += " " // S_xy z is not S_xyz
	}
	return s
}

// mathOpenEnd is a script that has no small characters and no brackets.
var mathOpenEnd = textutil.Lazily(`[_^][\pL\pM\d]+$`)

// mathOneWord is a script that needs no brackets.
var mathOneWord = textutil.Lazily(`^[\pL\pM\d]+$`)

func firstLetter(s string) string {
	r, _ := utf8.DecodeRuneInString(s)
	return string(r)
}

// relation reports whether a long formula may go on in a new line in front of n.
func (n *mathNode) relation() bool {
	s := strings.TrimSpace(n.text)
	return n.kind == mathText && (s == "" && len(n.text) > 1 || s != "" && strings.Contains("=≈≤≥≡∝⟶→⇒⟹⇔⟺≔", s)) ||
		n.kind == mathRow && len(n.kids) > 0 && n.kids[0].relation()
}

// lines are the boxes of a formula that is wider than w, one below the other, or nothing
// when it cannot be parted, or only with more work than it is worth.
func (n *mathNode) lines(w int) []mathBox {
	var out []mathBox
	work := 0
	for from := 0; from < len(n.kids); {
		var fits mathBox
		to := 0
		for i := from + 1; i <= len(n.kids); i++ {
			if i < len(n.kids) && !n.kids[i].relation() {
				continue
			}
			if work += i - from; work > maxMathWork/4 {
				return nil
			}
			b := mathOf(mathRow, n.kids[from:i]...).box()
			if from > 0 {
				b = beside(mathLine("    "), b)
			}
			if b.w > w {
				break
			}
			fits, to = b, i
		}
		if to == 0 {
			return nil
		}
		out, from = append(out, fits), to
	}
	return out
}

// closes reports whether n stands right at what is before it, as a comma does.
func (n *mathNode) closes() bool {
	return n.kind == mathText && n.text != "" && strings.Contains(" ,.;:)]!?", n.text[:1])
}

// grouped is n in one row, in brackets when it is more than one piece.
func (n *mathNode) grouped() string {
	s := strings.TrimSpace(n.inline())
	for n.kind == mathRow && len(n.kids) == 1 {
		n = n.kids[0]
	}
	differential := n.kind == mathRow && len(n.kids) == 2 && strings.Contains("∂d", n.kids[0].text) && n.kids[0].text != ""
	if n.kind == mathRow && len(n.kids) > 1 && !mathWhole(s) && !differential || n.kind == mathFrac {
		return "(" + s + ")"
	}
	return s
}

// mathJoin adds next to b with one space between them at most. A sign in front of a
// number has none behind it.
func mathJoin(b *strings.Builder, next string) {
	before := strings.TrimRight(b.String(), " ")
	if next == " − " || next == " + " {
		last := ""
		if r, size := utf8.DecodeLastRuneInString(before); size > 0 {
			last = string(r)
		}
		if last == "" || strings.Contains("=(,[{<>≤≥≠≈≔→⇒∈·×+−/|:;∼", last) {
			next = strings.TrimSpace(next)
		}
	}
	if strings.HasSuffix(b.String(), " ") && !strings.HasPrefix(next, "  ") {
		next = strings.TrimPrefix(next, " ")
	}
	if b.Len() == 0 {
		next = strings.TrimLeft(next, " ")
	}
	b.WriteString(next)
}

// mathWhole reports whether one pair of brackets is around all of s.
func mathWhole(s string) bool {
	if !strings.HasPrefix(s, "(") {
		return false
	}
	depth := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i == len(s)-1
			}
		}
	}
	return false
}

func mathDegree(n *mathNode) string {
	if n == nil {
		return ""
	}
	return mathShift(n, mathAbove, "")
}

// mathShift is n in the small characters of table, or behind mark when there are not some
// for all of it.
func mathShift(n *mathNode, table map[rune]rune, mark string) string {
	if n == nil {
		return ""
	}
	s := strings.TrimSpace(n.inline())
	small, ok := mathSmall(s, table)
	if ok {
		return small
	}
	s = strings.ReplaceAll(s, " ", "")
	bracketed := strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]")
	if uniseg.GraphemeClusterCount(s) > 1 && !bracketed && !mathOneWord.Get().MatchString(s) {
		s = "(" + s + ")"
	}
	return mark + s
}

func mathSmall(s string, table map[rune]rune) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, " ", "") {
		small, ok := table[r]
		if !ok {
			return "", false
		}
		b.WriteRune(small)
	}
	return b.String(), true
}

// mathMarked is s with an accent on its first letter, or a line over all of it.
func mathMarked(s, mark string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	g := uniseg.NewGraphemes(s)
	for i := 0; g.Next(); i++ {
		b.WriteString(g.Str())
		if i == 0 || strings.Contains("\u0304\u0332\u0336", mark) {
			b.WriteString(mark)
		}
	}
	return b.String()
}

// mathBox is a formula as it stands in a book: rows of one width, of which base is the one
// that stands in the line.
type mathBox struct {
	rows []string
	base int
	w    int
}

func mathLine(s string) mathBox { return mathBox{rows: []string{s}, w: uniseg.StringWidth(s)} }

func (b mathBox) flat() bool { return len(b.rows) == 1 }

// row is row i counted from the base, blank outside of the box.
func (b mathBox) row(i int) string {
	if i += b.base; i < 0 || i >= len(b.rows) {
		return strings.Repeat(" ", b.w)
	}
	return b.rows[i]
}

// centered pads s to w columns.
func centered(s string, w int) string {
	left := (w - uniseg.StringWidth(s)) / 2
	return strings.Repeat(" ", max(0, left)) + s + strings.Repeat(" ", max(0, w-left-uniseg.StringWidth(s)))
}

func padded(s string, w int) string { return s + strings.Repeat(" ", max(0, w-uniseg.StringWidth(s))) }

// beside puts boxes into one line.
func beside(boxes ...mathBox) mathBox {
	up, down, w := 0, 0, 0
	for _, b := range boxes {
		up, down, w = max(up, b.base), max(down, len(b.rows)-1-b.base), w+b.w
	}
	if (up+1+down)*w > maxMathOut {
		return mathTooLarge()
	}
	out := mathBox{base: up, w: w}
	for i := -up; i <= down; i++ {
		var row strings.Builder
		for _, b := range boxes {
			row.WriteString(b.row(i))
		}
		out.rows = append(out.rows, row.String())
	}
	return out
}

// mathTooLarge stands for a box that is not made, as it would be over the bound: a tall piece
// beside a wide one is mostly blank.
func mathTooLarge() mathBox { return mathLine(strings.Repeat(" ", maxMathOut+1)) }

// stack puts boxes on each other, in the middle; base is the row in the line.
func stack(base int, boxes ...mathBox) mathBox {
	out := mathBox{base: base}
	height := 0
	for _, b := range boxes {
		out.w, height = max(out.w, b.w), height+len(b.rows)
	}
	if out.w*height > maxMathOut {
		return mathTooLarge()
	}
	for _, b := range boxes {
		for _, row := range b.rows {
			out.rows = append(out.rows, centered(row, out.w))
		}
	}
	return out
}

func (n *mathNode) rowsOf() mathBox {
	switch n.kind {
	case mathRow:
		return n.rowBox()
	case mathFrac:
		over, under := n.kids[0].box().trimmed(), n.kids[1].box().trimmed()
		return stack(len(over.rows), over, mathLine(strings.Repeat("─", max(over.w, under.w)+2)), under)
	case mathRoot:
		return n.rootBox()
	case mathScript:
		return n.scriptBox()
	case mathFence:
		return n.kids[0].box().trimmed().between(n.text, n.shut)
	case mathGrid:
		return n.gridBox()
	case mathBrace:
		return n.braceBox(nil)
	}
	return mathLine(n.inline())
}

// trimmed is b without blank columns at its sides, if it is one row.
func (b mathBox) trimmed() mathBox {
	if b.flat() {
		return mathLine(strings.TrimSpace(b.rows[0]))
	}
	return b
}

func (n *mathNode) rowBox() mathBox {
	var boxes []mathBox
	var text strings.Builder
	last := ""
	flush := func() {
		if text.Len() > 0 {
			boxes = append(boxes, mathLine(text.String()))
			text.Reset()
		}
	}
	for i, k := range n.kids {
		b := k.box()
		if b.flat() {
			b = mathLine(k.spaced(i, n.kids))
			if strings.Contains(b.rows[0], "/") && k.kind != mathText {
				b = k.box()
			}
			// What stands before the text says how it begins.
			if text.Len() == 0 && last != "" {
				var with strings.Builder
				with.WriteString(last)
				mathJoin(&with, b.rows[0])
				text.WriteString(strings.TrimPrefix(with.String(), last))
			} else {
				mathJoin(&text, b.rows[0])
			}
			continue
		}
		flush()
		boxes, last = append(boxes, b), "x"
		if k.kind == mathFrac && i+1 < len(n.kids) && !n.kids[i+1].closes() && (!n.kids[i+1].operator() || n.kids[i+1].box().w <= 2) {
			boxes, last = append(boxes, mathLine(" ")), " "
		}
	}
	flush()
	if len(boxes) == 0 {
		return mathLine("")
	}
	return beside(boxes...)
}

func (n *mathNode) rootBox() mathBox {
	in := n.kids[0].box().trimmed()
	if in.flat() {
		return mathLine(n.inline())
	}
	out := mathBox{base: in.base + 1, w: in.w + 4}
	out.rows = append(out.rows, "  ┌"+strings.Repeat("─", in.w+1))
	for i, row := range in.rows {
		edge := "  │"
		if i == len(in.rows)-1 {
			degree := mathDegree(n.kids[1])
			if uniseg.StringWidth(degree) != 1 {
				degree = " "
			}
			edge = degree + "√│"
		}
		out.rows = append(out.rows, edge+row+" ")
	}
	return out
}

func (n *mathNode) scriptBox() mathBox {
	base := n.kids[0].box()
	below, above := n.kids[1], n.kids[2]
	if n.kids[0].kind == mathBrace {
		return n.kids[0].braceBox(cmp.Or(below, above))
	}
	if n.kids[0].big {
		boxes, at := []mathBox{}, 0
		if above != nil {
			boxes = append(boxes, above.tight())
			at = len(boxes[0].rows)
		}
		boxes = append(boxes, mathLine(strings.TrimSpace(n.kids[0].text)))
		if below != nil {
			boxes = append(boxes, below.tight())
		}
		return beside(stack(at, boxes...), mathLine(" "))
	}
	one := n.inline()
	marks := strings.TrimPrefix(one, n.kids[0].inline())
	// A long exponent in a row of its own reads as something that stands over the line: e^zᵢ.
	long := above != nil && !strings.Contains(marks, "_") && above.tight().flat() && uniseg.GraphemeClusterCount(above.tight().rows[0]) > 1
	if base.flat() && (long || !strings.ContainsAny(marks, "^_")) {
		return mathLine(one)
	}
	// What has no small characters stands higher and lower, beside the base.
	side := mathBox{}
	if above != nil {
		up := above.tight()
		side.rows, side.w = append(side.rows, up.rows...), up.w
	}
	side.base = len(side.rows) + base.base
	for range len(base.rows) {
		side.rows = append(side.rows, "")
	}
	if below != nil {
		down := below.tight()
		side.rows, side.w = append(side.rows, down.rows...), max(side.w, down.w)
	}
	for i := range side.rows {
		side.rows[i] = padded(side.rows[i], side.w)
	}
	return beside(base, side)
}

// braceBox draws the brace of n and what is said of it.
func (n *mathNode) braceBox(says *mathNode) mathBox {
	in, label := n.kids[0].box().trimmed(), mathLine("")
	if says != nil {
		label = says.tight()
	}
	w := max(in.w, 3)
	left := (w - 3) / 2
	brace := func(from, mid, to string) mathBox {
		return mathLine(from + strings.Repeat("─", left) + mid + strings.Repeat("─", w-3-left) + to)
	}
	if n.text == "over" {
		parts := []mathBox{brace("╭", "┴", "╮"), in}
		if says != nil {
			parts = append([]mathBox{label}, parts...)
		}
		out := stack(0, parts...)
		out.base = len(out.rows) - len(in.rows) + in.base
		return out
	}
	parts := []mathBox{in, brace("╰", "┬", "╯")}
	if says != nil {
		parts = append(parts, label)
	}
	return stack(in.base, parts...)
}

// tight is the box of a limit or a script, without spaces around its signs.
func (n *mathNode) tight() mathBox {
	b := n.box()
	if b.flat() {
		return mathLine(strings.ReplaceAll(b.rows[0], " ", ""))
	}
	return b
}

// mathHigh are the parts of brackets that are higher than a row: top, middle, bottom, and
// for a brace the one in between.
var mathHigh = map[string][4]string{
	"(": {"⎛", "⎜", "⎝", "⎜"}, ")": {"⎞", "⎟", "⎠", "⎟"}, "[": {"⎡", "⎢", "⎣", "⎢"}, "]": {"⎤", "⎥", "⎦", "⎥"},
	"{": {"⎧", "⎪", "⎩", "⎨"}, "}": {"⎫", "⎪", "⎭", "⎬"}, "|": {"│", "│", "│", "│"}, "‖": {"║", "║", "║", "║"},
	"⟨": {"╱", " ", "╲", "⟨"}, "⟩": {"╲", " ", "╱", "⟩"}, "⌊": {"⎢", "⎢", "⎣", "⎢"}, "⌋": {"⎥", "⎥", "⎦", "⎥"}, "⌈": {"⎡", "⎢", "⎢", "⎢"}, "⌉": {"⎤", "⎥", "⎥", "⎥"},
}

func (b mathBox) between(open, shut string) mathBox {
	side := func(s string) mathBox {
		out := mathBox{base: b.base, w: uniseg.StringWidth(s)}
		parts, ok := mathHigh[s]
		for i := range b.rows {
			c := s
			switch {
			case b.flat() || s == "":
			case !ok && i != b.base:
				c = strings.Repeat(" ", out.w)
			case !ok:
			case i == 0:
				c = parts[0]
			case i == len(b.rows)-1:
				c = parts[2]
			case i == len(b.rows)/2:
				c = parts[3]
			default:
				c = parts[1]
			}
			out.rows = append(out.rows, c)
		}
		return out
	}
	if b.flat() {
		return beside(side(open), b, side(shut))
	}
	return beside(side(open), mathLine(" "), b, mathLine(" "), side(shut))
}

func (n *mathNode) gridBox() mathBox {
	cells, widths := make([][]mathBox, len(n.rows)), []int{}
	high, height := false, 0
	for i, row := range n.rows {
		up, down := 0, 0
		for j, c := range row {
			b := c.box().trimmed()
			up, down = max(up, b.base), max(down, len(b.rows)-1-b.base)
			cells[i] = append(cells[i], b)
			if j == len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], b.w)
			high = high || !b.flat()
		}
		height += up + 1 + down
	}
	width := 0
	for _, w := range widths {
		width += w
	}
	if width*height > maxMathOut {
		return mathTooLarge()
	}
	lines := strings.HasPrefix(n.text, "align") || strings.HasPrefix(n.text, "gather") || n.text == "split" || n.text == "equation"
	out := mathBox{}
	for i, row := range cells {
		if i > 0 && (high || lines) {
			out.rows = append(out.rows, "")
		}
		var parts []mathBox
		for j, b := range row {
			gap, left := 0, 0
			switch {
			case lines && j%2 == 0:
				left = widths[j] - b.w // the first of two columns ends where the second begins
			case lines:
				gap = 1
			case n.text != "cases":
				left = (widths[j] - b.w) / 2
			}
			if j > 0 && !lines {
				gap = 2
			}
			parts = append(parts, mathLine(strings.Repeat(" ", gap+left)), b, mathLine(strings.Repeat(" ", widths[j]-b.w-left)))
		}
		out.rows = append(out.rows, beside(parts...).rows...)
	}
	for _, row := range out.rows {
		out.w = max(out.w, uniseg.StringWidth(row))
	}
	for i := range out.rows {
		out.rows[i] = padded(out.rows[i], out.w)
	}
	out.base = (len(out.rows) - 1) / 2
	return out
}
