package ui

import (
	"slices"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// sequence is a sequence diagram: who takes part, and what happens in order.
type sequence struct {
	fits       map[string][]labelFit // the labels, see labelWidth
	ids, names []string
	events     []sequenceEvent
	numbered   bool
	open       []string // the blocks that the next line is in
}

type sequenceKind uint8

const (
	sequenceMessage sequenceKind = iota
	sequenceNote
	sequenceBlock // the begin, a branch or the end of a loop, an alternative and so on
)

type sequenceEvent struct {
	kind          sequenceKind
	from, to      int
	text          string
	dashed, plain bool // plain has no arrow
}

var (
	sequenceSays  = textutil.Lazily(`^([^:]+?)\s*(<<)?(--?)(>>|>|x|\))\s*[+-]?\s*([^:]+?)\s*(?::\s*(.*))?$`)
	sequenceWho   = textutil.Lazily(`^(?:create\s+)?(?:participant|actor)\s+(\S.*?)(?:\s+as\s+(.+))?$`)
	sequenceNotes = textutil.Lazily(`(?i)^note\s+(?:over|left of|right of)\s+([^:,]+?)\s*(?:,\s*([^:]+?)\s*)?:\s*(.*)$`)
	sequencePart  = textutil.Lazily(`^(loop|alt|else|opt|par|and|critical|option|break|rect)\b\s*(.*)$`)
	sequenceSkip  = textutil.Lazily(`^(activate|deactivate|destroy|title|links?|acc\w+)\b`)
)

func (s *sequence) person(id string) int {
	id = strings.Trim(strings.TrimSpace(id), `"`)
	if i := slices.Index(s.ids, id); i >= 0 {
		return i
	}
	s.ids, s.names = append(s.ids, id), append(s.names, plainLabel(id))
	return len(s.ids) - 1
}

func parseSequence(lines []string) (*sequence, error) {
	s := &sequence{}
	for _, line := range lines {
		if !s.read(strings.TrimRight(line, "; ")) {
			return nil, errMermaid
		}
	}
	if len(s.ids) == 0 || len(s.ids) > 20 || len(s.events) == 0 {
		return nil, errMermaid
	}
	n := 0
	for i := range s.events {
		if s.numbered && s.events[i].kind == sequenceMessage {
			n++
			s.events[i].text = strconv.Itoa(n) + ". " + s.events[i].text
		}
	}
	return s, nil
}

// read takes one line, and reports false when it does not know it.
func (s *sequence) read(line string) bool {
	if m := sequenceWho.Get().FindStringSubmatch(line); m != nil {
		if i := s.person(m[1]); m[2] != "" {
			s.names[i] = plainLabel(m[2])
		}
		return true
	}
	if m := sequenceNotes.Get().FindStringSubmatch(line); m != nil {
		e := sequenceEvent{kind: sequenceNote, from: s.person(m[1]), text: plainLabel(m[3])}
		if e.to = e.from; m[2] != "" {
			e.to = s.person(m[2])
		}
		s.events = append(s.events, e)
		return true
	}
	if m := sequencePart.Get().FindStringSubmatch(line); m != nil || strings.HasPrefix(line, "box") || line == "end" {
		s.part(line, m)
		return true
	}
	if line == "autonumber" {
		s.numbered = true
		return true
	}
	if sequenceSkip.Get().MatchString(line) {
		return true
	}
	m := sequenceSays.Get().FindStringSubmatch(line)
	if m == nil {
		return false
	}
	s.events = append(s.events, sequenceEvent{from: s.person(m[1]), to: s.person(m[5]), text: plainLabel(m[6]), dashed: m[3] == "--", plain: m[4] == ">"})
	return true
}

// part begins, divides or ends a block. Those that only color a part are not shown.
func (s *sequence) part(line string, m []string) {
	say := func(text string) { s.events = append(s.events, sequenceEvent{kind: sequenceBlock, text: text}) }
	switch {
	case line == "end":
		if n := len(s.open); n > 0 {
			if last := s.open[n-1]; last != "" {
				say("end " + last)
			}
			s.open = s.open[:n-1]
		}
	case m == nil || m[1] == "rect":
		s.open = append(s.open, "")
	default:
		if m[1] != "else" && m[1] != "and" && m[1] != "option" {
			s.open = append(s.open, m[1])
		}
		say(strings.TrimSpace(m[1] + " " + plainLabel(m[2])))
	}
}

func (s *sequence) draw(st Styles, width int) ([]string, error) {
	const widest = 44
	// Texts that may be wider do not always make a wider diagram, as they break at other words.
	for wrap := widest; wrap >= flowMinWrap; wrap-- {
		if at, w := s.columns(wrap); w <= width {
			return s.paint(st, at, w, wrap), nil
		}
	}
	return nil, errMermaid
}

func textWidth(lines []string) (w int) {
	for _, l := range lines {
		w = max(w, uniseg.StringWidth(l))
	}
	return w
}

// wrapLabel breaks a label at its own breaks and at width.
func wrapLabel(s string, width int) (out []string) {
	for part := range strings.SplitSeq(s, "\n") {
		for _, line := range evenWrap(part, width) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

// labelFit is a label that is tried at many widths. How wide it gets depends on how many
// rows it takes, so that is worked out once for each number of rows.
type labelFit struct {
	text   string
	cells  []textCell
	least  int // below this width a word breaks
	byRows map[int]int
}

// labelWidth is the width of label once it is wrapped at wrap.
func (s *sequence) labelWidth(label string, wrap int) (width int) {
	parts, ok := s.fits[label]
	if !ok {
		for part := range strings.SplitSeq(label, "\n") {
			parts = append(parts, labelFit{part, cellsOf(splitGraphemes(part)), textWidth(strings.Fields(part)), map[int]int{}})
		}
		if s.fits == nil {
			s.fits = map[string][]labelFit{}
		}
		s.fits[label] = parts
	}
	for _, p := range parts {
		_, end := layOut(p.cells, 0, 0, wrap)
		w, known := p.byRows[end.row]
		if breaks := p.least > wrap; !known || breaks {
			if w = textWidth(wrapLabel(p.text, wrap)); !breaks {
				p.byRows[end.row] = w
			}
		}
		width = max(width, w)
	}
	return width
}

// columns finds the line of life of each participant, with room for what is said
// between them, and the width of all.
func (s *sequence) columns(wrap int) (at []int, width int) {
	n := len(s.ids)
	half := make([]int, n)
	for i, name := range s.names {
		half[i] = (s.labelWidth(name, min(wrap, 24)) + 5) / 2
	}
	gaps := make([]int, n) // gaps[i] is between i and i+1; the last is what stands right of all
	for i := range n - 1 {
		gaps[i] = half[i] + half[i+1] + 1
	}
	gaps[n-1] = half[n-1] + 1
	for _, e := range s.events {
		w := s.labelWidth(e.text, wrap)
		a, b := min(e.from, e.to), max(e.from, e.to)
		switch {
		case e.kind == sequenceBlock:
		case e.kind == sequenceNote && a == b:
			if gaps[a] = max(gaps[a], w/2+4); a > 0 {
				gaps[a-1] = max(gaps[a-1], w/2+4)
			}
		case a == b:
			gaps[a] = max(gaps[a], w+7)
		default:
			have := 0
			for i := a; i < b; i++ {
				have += gaps[i]
			}
			for i := a; have < w+7; i++ { // each gap in between takes its share
				gaps[a+(i-a)%(b-a)]++
				have++
			}
		}
	}
	at = make([]int, n)
	at[0] = (s.labelWidth(s.names[0], min(wrap, 24)) + 4) / 2 // the first box begins at the edge
	for _, e := range s.events {
		if e.kind == sequenceNote && e.from == 0 && e.to == 0 {
			at[0] = max(at[0], s.labelWidth(e.text, wrap)/2+2)
		}
	}
	for i := 1; i < n; i++ {
		at[i] = at[i-1] + gaps[i-1]
	}
	return at, at[n-1] + gaps[n-1]
}

func (s *sequence) paint(st Styles, at []int, width, wrap int) []string {
	head := 0
	names := make([][]string, len(s.names))
	for i, name := range s.names {
		names[i] = wrapLabel(name, min(wrap, 24))
		head = max(head, len(names[i])+2)
	}
	rows := head + 1
	tops := make([]int, len(s.events))
	for i, e := range s.events {
		tops[i] = rows
		rows += s.height(e, at, wrap) + 1
	}
	c := newDiagram(width, rows)
	for i, x := range at {
		c.line(x, head, x, rows-1, false)
		w := textWidth(names[i]) + 4
		tint := i%maxChartSeries + 1
		c.box(x-w/2, 0, w, head, "┌─┐│└┘", tint)
		c.text(x, head-1, "┬", tint)
		for j, line := range names[i] {
			c.text(x-w/2+(w-uniseg.StringWidth(line))/2, 1+(head-2-len(names[i]))/2+j, line, -1)
		}
	}
	for i, e := range s.events {
		s.paintEvent(c, e, at, tops[i], wrap)
	}
	return c.rows(st)
}

// roomFor is the width for the text of e: a note may take all of its box, and a message
// all of the way between the two.
func roomFor(e sequenceEvent, at []int, wrap int) int {
	apart := at[max(e.from, e.to)] - at[min(e.from, e.to)]
	if e.kind == sequenceNote {
		return max(wrap, apart-1)
	}
	return max(wrap, apart-7)
}

func (s *sequence) height(e sequenceEvent, at []int, wrap int) int {
	n := len(wrapLabel(e.text, roomFor(e, at, wrap)))
	switch {
	case e.kind == sequenceBlock:
		return 1
	case e.kind == sequenceNote:
		return n + 2
	case e.from == e.to:
		return n + 1
	}
	return n
}

func (s *sequence) paintEvent(c *diagramCanvas, e sequenceEvent, at []int, y, wrap int) {
	lines := wrapLabel(e.text, roomFor(e, at, wrap))
	a, b := at[e.from], at[e.to]
	switch {
	case e.kind == sequenceBlock:
		c.text(0, y, strings.Repeat("┄", c.w), 0)
		c.text(1, y, " "+strings.ReplaceAll(e.text, "\n", " ")+" ", 2)
	case e.kind == sequenceNote:
		w := textWidth(lines) + 4
		left, right := min(a, b), max(a, b)
		if left != right {
			w = max(w, right-left+3)
		}
		x := max(0, (left+right)/2-w/2)
		c.box(x, y, w, len(lines)+2, "╭─╮│╰╯", 6)
		for j, line := range lines {
			c.text(x+(w-uniseg.StringWidth(line))/2, y+1+j, line, -1)
		}
	case a == b:
		c.line(a, y, a+3, y, e.dashed)
		c.line(a+3, y, a+3, y+len(lines), e.dashed)
		c.line(a+3, y+len(lines), a, y+len(lines), e.dashed)
		c.text(a+1, y+len(lines), "◄", 0)
		for j, line := range lines {
			c.text(a+5, y+j, line, -1)
		}
	default:
		s.paintMessage(c, e, a, b, y, lines)
	}
}

// paintMessage draws the arrow with the last line of its text on it, the others above.
func (s *sequence) paintMessage(c *diagramCanvas, e sequenceEvent, a, b, y int, lines []string) {
	last := y + len(lines) - 1
	c.line(a, last, b, last, e.dashed)
	for x := min(a, b) + 1; x < max(a, b); x++ { // it passes in front of the lines of life
		c.at(x, last).ends = endLeft | endRight
	}
	*c.at(b, last) = diagramCell{ends: endUp | endDown}
	c.at(a, last).dashed = false
	if !e.plain {
		if a < b {
			c.text(b-1, last, "►", 0)
		} else {
			c.text(b+1, last, "◄", 0)
		}
	}
	for j, line := range lines {
		if line != "" {
			c.text((a+b)/2-uniseg.StringWidth(line)/2-1, y+j, " "+line+" ", -1)
		}
	}
}
