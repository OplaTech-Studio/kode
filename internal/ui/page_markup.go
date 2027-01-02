package ui

import (
	"encoding/base64"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// PageBlock is a block of an answer for the page of kode web, made by the parsers that draw it
// in the terminal. It holds text, names of styles and numbers, never HTML: whatever a model
// writes stays text there.
type PageBlock struct {
	Kind   string        `json:"k"`
	Level  int           `json:"n,omitempty"`      // of a heading
	Spans  []PageSpan    `json:"s,omitempty"`      // of a paragraph, heading or quote, and the title of a chart
	Blocks []PageBlock   `json:"blocks,omitempty"` // of a quote that holds blocks of its own
	Lines  [][]PageSpan  `json:"lines,omitempty"`  // of code
	Lang   string        `json:"lang,omitempty"`   // that the code is written in, for who copies it
	Items  []PageItem    `json:"items,omitempty"`
	Rows   [][]PageCells `json:"rows,omitempty"`  // of a table, the header first
	Sides  []string      `json:"sides,omitempty"` // of its columns: "", "middle" or "right"
	Math   any           `json:"m,omitempty"`     // MathML: a tag, its attributes, and what is in it

	Chart   *PageChart     `json:"chart,omitempty"`
	Legend  []PageColor    `json:"legend,omitempty"`
	Picture string         `json:"picture,omitempty"` // a PNG as a data URL
	Says    string         `json:"says,omitempty"`    // what a picture or drawing shows, in words
	Drawing *PageDrawing   `json:"drawing,omitempty"`
	Diff    []PageDiffLine `json:"diff,omitempty"` // of the file that Says names
}

// The kinds of a PageBlock.
const (
	pageText    = "p"
	pageHeading = "h"
	pageQuote   = "quote"
	pageList    = "list"
	pageCode    = "code"
	pageTable   = "table"
	pageRule    = "rule"
	pageMath    = "math"
	pageChart   = "chart"
	pagePicture = "picture"
	pageDrawing = "drawing"
	pageDiff    = "diff"
	pageWait    = "wait" // it is being written and shows once it is whole
)

// PageSpan is text in one style. Style has a letter for each: b bold, i italic, c code, x struck
// out, d dim, and of code k keyword, s string, n number.
type PageSpan struct {
	Text  string `json:"t"`
	Style string `json:"y,omitempty"`
	Link  string `json:"a,omitempty"` // http, https or mailto
	Math  any    `json:"m,omitempty"`
}

// PageCells is a cell of a table.
type PageCells = []PageSpan

// PageItem is an item of a list.
type PageItem struct {
	Level int        `json:"n,omitempty"`
	Mark  string     `json:"mark,omitempty"` // its number, "" for a dot
	Spans []PageSpan `json:"s"`
}

// PageChart is a chart of bars, lines or cells, or what stands around the picture of a plane. A
// value that is missing is nil.
type PageChart struct {
	Form   string       `json:"form"` // bars, lines, cells or plane
	Series []string     `json:"series,omitempty"`
	Labels []string     `json:"labels,omitempty"`
	Values [][]*float64 `json:"values,omitempty"`
	Low    float64      `json:"low"`
	High   float64      `json:"high"`
	Ends   []float64    `json:"ends,omitempty"`   // of an x axis of numbers
	Across []float64    `json:"across,omitempty"` // the numbers that stand at the x axis
	Up     []float64    `json:"up,omitempty"`     // and at the y axis
	Scale  string       `json:"scale,omitempty"`  // which color of a map is which height
	X      string       `json:"x,omitempty"`
	Y      string       `json:"y,omitempty"`
}

// PageColor says what a color of a chart stands for.
type PageColor struct {
	Color int    `json:"color"` // of chartColors, which chart.js of the page has too
	Name  string `json:"name"`
}

// PageDrawing is a diagram as lines and texts on a grid of cells.
type PageDrawing struct {
	Width  int        `json:"w"`
	Height int        `json:"h"`
	Lines  [][4]int   `json:"lines"`  // in halves of a cell
	Arrows [][3]int   `json:"arrows"` // a cell, and 0 up, 1 right, 2 down, 3 left
	Texts  []PageText `json:"texts"`
}

// PageText is a text that begins in a cell.
type PageText struct {
	X    int    `json:"x"`
	Y    int    `json:"y"`
	Text string `json:"t"`
}

const (
	pageDiagramCols = 64 // a phone shows so many at a size that can be read, wider ones scroll
	maxPageMemory   = 200
)

// Pages makes blocks for the page. It remembers what takes long to draw, as an answer is made
// into blocks again each time that more of it has come.
type Pages struct{ drawn map[string][]PageBlock }

// NewPages returns a Pages that remembers nothing yet.
func NewPages() *Pages { return &Pages{drawn: map[string][]PageBlock{}} }

// pageLinks makes links of web addresses alone.
var pageLinks = &linker{links: true}

var mailAddress = regexp.MustCompile(`^(?i:mailto:)[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+$`)

// Blocks makes blocks of an answer in Markdown. more says that it goes on.
func (p *Pages) Blocks(text string, more bool) []PageBlock {
	r := pageReader{pages: p, more: more, lines: strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")}
	for r.at < len(r.lines) {
		r.next()
	}
	return r.out
}

// PageText is a text in which nothing is Markdown, as one block.
func (p *Pages) PageText(text string) []PageBlock {
	return []PageBlock{{Kind: pageText, Spans: []PageSpan{{Text: TermSafe(text)}}}}
}

type pageReader struct {
	pages *Pages
	more  bool
	lines []string
	at    int
	depth int
	blank bool // an empty line came before
	out   []PageBlock
}

func (r *pageReader) add(b PageBlock) {
	r.out = append(r.out, b)
	r.blank = false
}

// next takes the lines of the next block.
func (r *pageReader) next() {
	line := r.lines[r.at]
	trimmed := strings.TrimSpace(line)
	if ch, n, lang, ok := parseOpeningFence(line); ok {
		r.fence(ch, n, lang)
		return
	}
	if r.formula(trimmed) {
		return
	}
	if d, _, _ := parseQuotePrefix(line, 1); d > 0 {
		r.quote()
		return
	}
	r.at++
	switch {
	case trimmed == "":
		r.blank = true
	case len(line) > maxMarkdownLineBytes:
		r.add(PageBlock{Kind: pageText, Spans: []PageSpan{{Text: TermSafe(trimmed)}}})
	case isTableCandidateLine(line):
		r.at--
		r.table()
	case isHorizontalRule(trimmed):
		r.add(PageBlock{Kind: pageRule})
	default:
		if level, text, ok := parseHeading(trimmed); ok {
			r.add(PageBlock{Kind: pageHeading, Level: level, Spans: pageSpans(text)})
			return
		}
		r.textLine(line)
	}
}

// quote takes consecutive lines beginning with ">" and parses their inner
// Markdown into child blocks. A quote holding one plain paragraph keeps the
// compact Spans form; any other holds its child blocks.
func (r *pageReader) quote() {
	var inner []string
	for r.at < len(r.lines) {
		d, rest, _ := parseQuotePrefix(r.lines[r.at], 1)
		if d == 0 {
			break
		}
		inner = append(inner, rest)
		r.at++
	}
	if r.depth >= maxQuoteDepth {
		var spans []PageSpan
		for _, ln := range inner {
			t := strings.TrimSpace(ln)
			if t == "" {
				continue
			}
			if len(spans) > 0 {
				spans = append(spans, PageSpan{Text: "\n"})
			}
			if len(ln) > maxMarkdownLineBytes {
				spans = append(spans, PageSpan{Text: TermSafe(t)})
			} else {
				spans = append(spans, pageSpans(t)...)
			}
		}
		if len(spans) > 0 {
			r.add(PageBlock{Kind: pageQuote, Spans: spans})
		}
		return
	}
	sub := pageReader{
		pages: r.pages,
		more:  r.more && r.at == len(r.lines),
		lines: inner,
		depth: r.depth + 1,
	}
	for sub.at < len(sub.lines) {
		sub.next()
	}
	if len(sub.out) == 0 {
		return
	}
	if len(sub.out) == 1 && sub.out[0].Kind == pageText {
		r.add(PageBlock{Kind: pageQuote, Spans: sub.out[0].Spans})
		return
	}
	r.add(PageBlock{Kind: pageQuote, Blocks: sub.out})
}

// textLine adds a line to the paragraph or list before it, or begins one.
func (r *pageReader) textLine(line string) {
	kind, item := pageText, PageItem{}
	start := leadingSpaces(line)
	if indent, at, ok := unorderedListStart(line); ok {
		kind, start, item.Level = pageList, at, indent/2
	} else if indent, mark, at, ok := orderedListStart(line); ok {
		kind, start, item.Level, item.Mark = pageList, at, indent/2, mark
	}
	spans := pageSpans(strings.TrimSpace(line[min(start, len(line)):]))
	var last *PageBlock
	if len(r.out) > 0 {
		last = &r.out[len(r.out)-1]
	}
	switch {
	case kind == pageList:
		item.Spans = spans
		if last == nil || last.Kind != pageList {
			r.add(PageBlock{Kind: pageList})
			last = &r.out[len(r.out)-1]
		}
		last.Items = append(last.Items, item)
	case last != nil && last.Kind == pageList && !r.blank && kind == pageText: // the item goes on
		of := &last.Items[len(last.Items)-1]
		of.Spans = append(append(of.Spans, PageSpan{Text: "\n"}), spans...)
	case last != nil && last.Kind == kind && !r.blank:
		last.Spans = append(append(last.Spans, PageSpan{Text: "\n"}), spans...)
	default:
		r.add(PageBlock{Kind: kind, Spans: spans})
	}
	r.blank = false
}

// formula takes one that has lines of its own.
func (r *pageReader) formula(trimmed string) bool {
	open, shut := "$$", "$$"
	if strings.HasPrefix(trimmed, `\[`) {
		open, shut = `\[`, `\]`
	}
	if !strings.HasPrefix(trimmed, open) {
		return false
	}
	var all strings.Builder
	for i := r.at; i < len(r.lines) && i < r.at+maxFormulaLines; i++ {
		if i > r.at && strings.TrimSpace(r.lines[i]) == "" {
			return false
		}
		all.WriteString(r.lines[i] + "\n")
		formula, rest, closed := strings.Cut(strings.TrimSpace(all.String())[2:], shut)
		if !closed {
			continue
		}
		rest = strings.TrimSpace(rest)
		if i == r.at && strings.Trim(rest, " .,;:") != "" {
			return false // the text goes on behind it
		}
		node := parseMath(formula)
		if node.tooMuch() {
			return false
		}
		tree := []any{"mrow", mathTree(node)}
		if rest != "" {
			tree = append(tree, []any{"mtext", rest})
		}
		r.add(PageBlock{Kind: pageMath, Math: tree, Says: TermSafe(strings.TrimSpace(node.inline()))})
		r.at = i + 1
		return true
	}
	if r.more {
		r.add(PageBlock{Kind: pageWait})
		r.at = len(r.lines)
		return true
	}
	return false
}

func (r *pageReader) table() {
	from := r.at
	for r.at < len(r.lines) && isTableCandidateLine(r.lines[r.at]) {
		r.at++
	}
	raw := r.lines[from:r.at]
	if len(raw) < 2 || !isTableSeparatorRow(raw[1]) {
		for _, line := range raw {
			r.textLine(line)
		}
		return
	}
	b := PageBlock{Kind: pageTable}
	for _, side := range columnSides(raw[1]) {
		b.Sides = append(b.Sides, map[cellSide]string{sideMiddle: "middle", sideRight: "right"}[side])
	}
	columns := 0
	for i, line := range slices.Delete(slices.Clone(raw), 1, 2) {
		var cells []PageCells
		for _, cell := range splitTableRow(line) {
			cells = append(cells, pageSpans(strings.TrimSpace(cell)))
		}
		if i == 0 {
			columns = len(cells)
		}
		for len(cells) < columns {
			cells = append(cells, PageCells{})
		}
		b.Rows = append(b.Rows, cells)
	}
	r.add(b)
}

// fence takes a block of code, or what is drawn from one.
func (r *pageReader) fence(ch byte, n int, lang string) {
	code, next, closed := fencedLines(r.lines, r.at, ch, n)
	r.at = next
	if lang == plotLang || lang == chartLang || lang == mermaidLang {
		for i := range code {
			code[i] = strings.ReplaceAll(code[i], "\t", codeTabSpaces)
		}
		if !closed && r.more {
			r.add(PageBlock{Kind: pageWait})
			return
		}
		if blocks := r.pages.draw(lang, code); blocks != nil {
			r.out = append(r.out, blocks...)
			r.blank = false
			return
		}
	}
	b := PageBlock{Kind: pageCode, Lang: SingleLineTermSafe(lang), Lines: make([][]PageSpan, len(code))}
	for i, line := range code {
		if len(line) > maxMarkdownLineBytes {
			b.Lines[i] = []PageSpan{{Text: TermSafe(line)}}
			continue
		}
		b.Lines[i] = spansOf(highlightCodeLine(lang, TermSafe(line)))
	}
	r.add(b)
}

// draw returns the picture of a chart, a plot or a diagram, or nil when it is none, and is shown
// as the text that it is.
func (p *Pages) draw(lang string, code []string) []PageBlock {
	key := lang + "\n" + strings.Join(code, "\n")
	if known, ok := p.drawn[key]; ok {
		return known
	}
	var blocks []PageBlock
	if len(code) <= maxPlotLines {
		switch lang {
		case chartLang:
			if c, err := parseChart(code); err == nil {
				blocks = []PageBlock{chartBlock(c)}
			}
		case plotLang:
			if plot, err := parsePlot(code); err == nil {
				names := &chart{arrows: plot.arrows}
				for _, of := range plot.of {
					names.points = append(names.points, planePoint{of: of})
				}
				says := strings.TrimPrefix(plot.caption()+plot.ranges(), " · ")
				blocks = []PageBlock{{Kind: pagePicture, Picture: pictureURL(plot.png(plotFront, plotSmooth)), Says: TermSafe(says), Legend: colorsOf(names)}}
			}
		case mermaidLang:
			if rows, err := drawMermaid(code, NewStyles(true), pageDiagramCols); err == nil {
				blocks = []PageBlock{{Kind: pageDrawing, Drawing: drawingOf(rows), Says: "A diagram: " + TermSafe(strings.Join(wordsOf(rows), ", "))}}
			}
		}
	}
	if len(p.drawn) >= maxPageMemory {
		clear(p.drawn)
	}
	p.drawn[key] = blocks
	return blocks
}

func pictureURL(png []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

func chartBlock(c *chart) PageBlock {
	b := PageBlock{Kind: pageChart, Legend: colorsOf(c)}
	if c.title != "" {
		b.Spans = []PageSpan{{Text: TermSafe(c.title), Style: "b"}}
	}
	form := "lines"
	switch {
	case c.xs != nil: // points, arrows and maps, for which a list of numbers says little
		form, b.Picture = "plane", pictureURL(encodeFast(c.planePicture(planeCols, planeRows, 4))) // which the page shows at half its size
		b.Says = TermSafe(fmt.Sprintf("%s from %s to %s, %s from %s to %s", c.xName, chartNumber(c.xs[0]), chartNumber(c.xs[1]), nameOr(c.yName, "y"), chartNumber(c.lo), chartNumber(c.hi)))
	case c.heat:
		form = "cells"
	case c.bars:
		form = "bars"
	}
	b.Chart = &PageChart{Form: form, Low: c.lo, High: c.hi, Ends: c.xs, X: TermSafe(c.xName), Y: TermSafe(c.yName)}
	if !c.heat {
		b.Chart.Up = c.yTicks()
	}
	if c.xs != nil {
		b.Chart.Across = c.xTicks()
		if c.field != nil {
			lo, hi := c.heights(planeCols, planeRows)
			b.Chart.Scale = "from " + chartNumber(lo) + " (violet) to " + chartNumber(hi) + " (yellow)"
		}
		return b
	}
	for _, l := range c.labels {
		b.Chart.Labels = append(b.Chart.Labels, TermSafe(l))
	}
	for _, s := range c.series {
		b.Chart.Series = append(b.Chart.Series, TermSafe(s))
	}
	for _, values := range c.values {
		row := make([]*float64, len(values))
		for i, v := range values {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				row[i] = &v
			}
		}
		b.Chart.Values = append(b.Chart.Values, row)
	}
	return b
}

func nameOr(name, other string) string {
	if name == "" {
		return other
	}
	return name
}

func colorsOf(c *chart) (out []PageColor) {
	for _, l := range c.legendNames() {
		out = append(out, PageColor{Color: l.color, Name: TermSafe(l.name)})
	}
	return out
}

func pageSpans(text string) []PageSpan {
	p := inlineParser{s: text, lk: pageLinks, page: true}
	return spansOf(p.parse())
}

var pageStyles = []struct {
	style  spanStyle
	letter string
}{{spanBold, "b"}, {spanItalic, "i"}, {spanCode, "c"}, {spanStrike, "x"}, {spanDim, "d"}, {spanKeyword, "k"}, {spanString, "s"}, {spanNumber, "n"}}

func spansOf(spans []styledSpan) []PageSpan {
	out := make([]PageSpan, len(spans))
	for i, sp := range spans {
		out[i] = PageSpan{Text: TermSafe(sp.text), Link: sp.link}
		if !strings.HasPrefix(sp.link, "https://") && !strings.HasPrefix(sp.link, "http://") && !mailAddress.MatchString(sp.link) {
			out[i].Link = ""
		}
		for _, s := range pageStyles {
			if sp.style&s.style != 0 {
				out[i].Style += s.letter
			}
		}
		if sp.formula != nil {
			out[i].Math = mathTree(sp.formula)
		}
	}
	return out
}

// mathTree is a formula as MathML: each element is its tag and what is in it.
func mathTree(n *mathNode) any {
	if n == nil {
		return []any{"mrow"}
	}
	kid := func(i int) any {
		if i >= len(n.kids) || n.kids[i] == nil {
			return []any{"mrow"}
		}
		return mathTree(n.kids[i])
	}
	has := func(i int) bool { return i < len(n.kids) && n.kids[i] != nil }
	switch n.kind {
	case mathText:
		return mathWords(n)
	case mathFrac:
		return []any{"mfrac", kid(0), kid(1)}
	case mathRoot:
		if has(1) {
			return []any{"mroot", kid(0), kid(1)}
		}
		return []any{"msqrt", kid(0)}
	case mathScript:
		tags := [3]string{"msub", "msup", "msubsup"}
		if has(0) && n.kids[0].big {
			tags = [3]string{"munder", "mover", "munderover"}
		}
		switch {
		case has(1) && has(2):
			return []any{tags[2], kid(0), kid(1), kid(2)}
		case has(1):
			return []any{tags[0], kid(0), kid(1)}
		}
		return []any{tags[1], kid(0), kid(2)}
	case mathAccent:
		return []any{"mover", map[string]string{"accent": "true"}, kid(0), []any{"mo", accentSign(n.text)}}
	case mathFence:
		return []any{"mrow", []any{"mo", n.text}, kid(0), []any{"mo", n.shut}}
	case mathGrid:
		table := []any{"mtable"}
		for _, cells := range n.rows {
			row := []any{"mtr"}
			for _, c := range cells {
				row = append(row, []any{"mtd", mathTree(c)})
			}
			table = append(table, row)
		}
		return table
	case mathBrace:
		if n.text == "over" {
			return []any{"mover", kid(0), []any{"mo", "⏞"}}
		}
		return []any{"munder", kid(0), []any{"mo", "⏟"}}
	}
	row := []any{"mrow"}
	for i := range n.kids {
		row = append(row, kid(i))
	}
	return onlyOne(row)
}

// accentSign is the sign over a letter that stands by itself in MathML, where the terminal has one
// that joins the letter.
func accentSign(mark string) string {
	signs := map[string]string{"\u0302": "^", "\u0303": "~", "\u0304": "¯", "\u0305": "¯", "\u0307": "˙", "\u0308": "¨", "\u20d7": "→", "\u030c": "ˇ", "\u0306": "˘", "\u0301": "´", "\u0300": "`"}
	return nameOr(signs[mark], strings.TrimSpace(mark))
}

// mathWords takes the letters, numbers and signs of a piece of a formula apart.
func mathWords(n *mathNode) any {
	text := TermSafe(n.text)
	if n.prose || strings.TrimSpace(text) == "" {
		return []any{"mtext", text}
	}
	if n.big {
		return []any{"mo", text}
	}
	if n.word {
		return []any{"mi", text}
	}
	row := []any{"mrow"}
	for text = strings.TrimSpace(text); text != ""; text = strings.TrimSpace(text) {
		first := []rune(text)[0]
		tag, same := "mo", func(rune) bool { return false }
		switch {
		case unicode.IsDigit(first):
			tag, same = "mn", func(c rune) bool { return unicode.IsDigit(c) || c == '.' }
		case unicode.IsLetter(first):
			tag, same = "mi", unicode.IsMark
		}
		end := len(string(first))
		for i, c := range text {
			if i >= end {
				if !same(c) {
					break
				}
				end = i + len(string(c))
			}
		}
		row = append(row, []any{tag, text[:end]})
		text = text[end:]
	}
	return onlyOne(row)
}

// onlyOne is the element in row when it has just one.
func onlyOne(row []any) any {
	if len(row) == 2 {
		return row[1]
	}
	return row
}

// drawingOf turns rows of characters that draw lines into lines.
func drawingOf(rows []string) *PageDrawing {
	d := &PageDrawing{Height: len(rows), Lines: [][4]int{}, Arrows: [][3]int{}, Texts: []PageText{}}
	for y, row := range rows {
		text, from := "", 0
		glyphs := glyphsOf(row) // one for each cell, an empty one behind a wide sign
		d.Width = max(d.Width, len(glyphs))
		flush := func() {
			if trimmed := strings.TrimRight(text, " "); trimmed != "" {
				d.Texts = append(d.Texts, PageText{X: from, Y: y, Text: TermSafe(trimmed)})
			}
			text = ""
		}
		for x, g := range glyphs {
			ends := lineEnds[g.text]
			arrow := slices.IndexFunc([]string{"▲", "►", "▼", "◄"}, func(a string) bool { return g.text == a })
			if g.text == "+" || g.text == "|" {
				ends = 0
			}
			switch {
			case ends != 0:
				flush()
				for _, arm := range []struct{ end, dx, dy int }{{endUp, 0, -1}, {endDown, 0, 1}, {endLeft, -1, 0}, {endRight, 1, 0}} {
					if ends&arm.end != 0 {
						d.Lines = append(d.Lines, [4]int{2*x + 1, 2*y + 1, 2*x + 1 + arm.dx, 2*y + 1 + arm.dy})
					}
				}
			case arrow >= 0:
				flush()
				d.Arrows = append(d.Arrows, [3]int{x, y, arrow})
			case g.text == " " && (text == "" || strings.HasSuffix(text, "  ")):
				flush()
			default:
				if text == "" {
					from = x
				}
				text += g.text
			}
		}
		flush()
	}
	return d
}

// wordsOf are the texts in a drawing.
func wordsOf(rows []string) (words []string) {
	for _, t := range drawingOf(rows).Texts {
		words = append(words, t.Text)
	}
	return words
}
