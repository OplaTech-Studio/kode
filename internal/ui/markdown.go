package ui

import (
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

const (
	minMarkdownWidth = 20
	// maxRuleCols caps how wide a horizontal rule is drawn.
	maxRuleCols   = 76
	codeTabSpaces = "    "
	// maxMarkdownLineBytes is the longest source line parsed as Markdown;
	// longer lines print as plain wrapped text, so one huge line costs linear time.
	maxMarkdownLineBytes = 16 << 10
	// inlineLookahead caps how far ahead a closing emphasis, code or link
	// marker is searched for.
	inlineLookahead = 4 << 10
	// maxInlineDepth caps nested emphasis parsing.
	maxInlineDepth = 8
	// minTableCellWidth is the narrowest a table column shrinks before the
	// table prints as plain "a | b" rows instead.
	minTableCellWidth = 4
)

type spanStyle uint16

const (
	spanPlain spanStyle = 0
	spanBold  spanStyle = 1 << iota
	spanItalic
	spanCode
	spanDim
	spanStrike
	spanAccent
	spanString
	spanKeyword
	spanNumber
	spanUnderline
)

// styledSpan is a run of text in one style. link is its validated hyperlink
// target, or empty.
type styledSpan struct {
	text  string
	style spanStyle
	link  string
}

// spanBuilder collects styled text, merging adjacent runs of one style and
// link in a strings.Builder so long runs cost linear time.
type spanBuilder struct {
	out   []styledSpan
	cur   strings.Builder
	style spanStyle
	link  string
}

func (b *spanBuilder) add(text string, st spanStyle) { b.addLinked(text, st, "") }

func (b *spanBuilder) addLinked(text string, st spanStyle, link string) {
	if text == "" {
		return
	}
	if b.cur.Len() > 0 && (st != b.style || link != b.link) {
		b.out = append(b.out, styledSpan{text: b.cur.String(), style: b.style, link: b.link})
		b.cur.Reset()
	}
	b.style, b.link = st, link
	b.cur.WriteString(text)
}

func (b *spanBuilder) spans() []styledSpan {
	if b.cur.Len() > 0 {
		b.out = append(b.out, styledSpan{text: b.cur.String(), style: b.style, link: b.link})
		b.cur.Reset()
	}
	return b.out
}

// blockKind is the kind of the last block printed, which decides the blank
// line before the next one.
type blockKind uint8

const (
	blockNone blockKind = iota
	blockParagraph
	blockHeading
	blockList
	blockQuote
	blockCode
	blockTable
	blockRule
)

// inlineLayout is how a paragraph, list item or quote line prints: its inline
// text starts at textStart in the source line, its first row takes first
// (firstW columns) and later rows take cont.
type inlineLayout struct {
	kind      blockKind
	textStart int
	first     string
	firstW    int
	cont      string
	contW     int
	style     spanStyle
}

// markdownStream renders streaming TermSafe Markdown line-by-line without external
// TUI dependencies, starting answer blocks with a Claude Code-style ⏺ marker.
type markdownStream struct {
	out     io.Writer
	styles  Styles
	widthFn func() int
	// links is nil when hyperlinks and inline images are off. pendingImgs
	// are the local images of the line being printed, drawn below it;
	// imgBudget is the image data the stream may still draw.
	links       *linker
	pendingImgs []inlineImage
	imgBudget   *int
	// onImageRows, when set, learns the rows a drawn image takes beyond its
	// one line break, which only the terminal sees.
	onImageRows func(int)

	lineBuf       strings.Builder
	started       bool
	wroteAnything bool
	inCode        bool
	codeLang      string
	codeFenceCh   byte
	codeFenceLen  int
	// codeIndent is the column the code sits at, past the answer's own
	// indent: an item's content column for a block inside a list, else 0.
	// codeStrip is how many leading spaces of each code line belong to the
	// fence's indentation and are dropped.
	codeIndent int
	codeStrip  int
	tableRaw   []string

	lastBlock    blockKind
	pendingBlank bool

	// A long paragraph, list item or quote line prints its full rows before
	// its newline arrives. progLayout is its layout, progOff the byte offset in
	// the line where the unprinted text starts, and progRetry the line length
	// at which a flush that had to wait is tried again.
	progActive bool
	progLayout inlineLayout
	progOff    int
	progRetry  int
}

// newMarkdownStream renders to out. Streams sharing imgBudget share its image
// limit; nil gives the stream its own.
func newMarkdownStream(out io.Writer, styles Styles, widthFn func() int, links *linker, imgBudget *int) *markdownStream {
	if imgBudget == nil {
		imgBudget = new(int)
		*imgBudget = maxImageBytesPerStream
	}
	return &markdownStream{
		out:       out,
		styles:    styles,
		widthFn:   widthFn,
		links:     links,
		imgBudget: imgBudget,
	}
}

// inline parses a line's inline Markdown for printing, queueing its local
// images to draw below it.
func (m *markdownStream) inline(s string) []styledSpan {
	return parseInline(s, m.links, &m.pendingImgs)
}

// termWidth is the width the answer may use: the terminal less its last
// column, which stays free like the rest of the chrome.
func (m *markdownStream) termWidth() int {
	if m.widthFn != nil {
		if w := m.widthFn(); w > 0 {
			return max(minMarkdownWidth, w-1)
		}
	}
	return defaultTermWidth - 1
}

func (m *markdownStream) innerWidth() int {
	return max(minMarkdownWidth-2, m.termWidth()-2)
}

// Write consumes a sanitized chunk. Only the chunk is searched for line
// breaks, so a long line arriving in small chunks costs linear time.
func (m *markdownStream) Write(safeChunk string) error {
	for safeChunk != "" {
		nl := strings.IndexByte(safeChunk, '\n')
		if nl < 0 {
			m.lineBuf.WriteString(safeChunk)
			return m.progress()
		}
		line := safeChunk[:nl]
		if m.lineBuf.Len() > 0 {
			m.lineBuf.WriteString(line)
			line = m.lineBuf.String()
			m.lineBuf.Reset()
		}
		safeChunk = safeChunk[nl+1:]
		m.progRetry = 0
		if err := m.processLine(line); err != nil {
			return err
		}
	}
	return nil
}

func (m *markdownStream) Flush() error {
	if m.lineBuf.Len() > 0 {
		rem := m.lineBuf.String()
		m.lineBuf.Reset()
		m.progRetry = 0
		if err := m.processLine(rem); err != nil {
			return err
		}
	}
	if err := m.flushPendingTable(); err != nil {
		return err
	}
	if m.inCode {
		if err := m.closeCodeBlock(); err != nil {
			return err
		}
	}
	return nil
}

func (m *markdownStream) emitPrefixed(content string) error {
	m.wroteAnything = true
	prefix := "  "
	if !m.started {
		m.started = true
		prefix = m.styles.Accent("⏺") + " "
	}
	_, err := io.WriteString(m.out, prefix+content+"\n")
	return err
}

// beginBlock prints the blank line that separates a block of kind k from the
// previous one: always around headings, code blocks, tables, lists, quotes and
// rules, and between paragraphs only where the source had a blank line. It
// never prints one before the first block, and a blank line at the end of the
// answer is never printed, so nothing trails before the footer.
func (m *markdownStream) beginBlock(k blockKind) error {
	prev, blank := m.lastBlock, m.pendingBlank
	m.lastBlock, m.pendingBlank = k, false
	if prev == blockNone {
		return nil
	}
	sameRun := k == prev && (k == blockParagraph || k == blockList || k == blockQuote)
	if !blank && sameRun {
		return nil
	}
	_, err := io.WriteString(m.out, "\n")
	return err
}

func (m *markdownStream) flushPendingTable() error {
	if len(m.tableRaw) == 0 {
		return nil
	}
	return m.flushTable()
}

// processLine prints one complete source line, then the local images in it.
func (m *markdownStream) processLine(line string) error {
	if err := m.renderLine(line); err != nil {
		return err
	}
	return m.drawImages()
}

func (m *markdownStream) renderLine(line string) error {
	// Inside a fenced code block: check closing fence or render highlighted code line.
	if m.inCode {
		if isClosingFence(line, m.codeFenceCh, m.codeFenceLen) {
			return m.closeCodeBlock()
		}
		return m.emitCodeLine(line)
	}
	if m.progActive {
		return m.finishProgressLine(line)
	}

	if len(line) > maxMarkdownLineBytes {
		// A paragraph, list item or quote this long prints row by row as if it
		// had streamed, so it looks the same however it arrived and each row
		// costs one window. Other long lines print as plain text either way.
		if _, ok := m.progressiveLayout(line); ok {
			if err := m.progressLine(line); err != nil {
				return err
			}
			if m.progActive {
				return m.finishProgressLine(line)
			}
		}
		if err := m.flushPendingTable(); err != nil {
			return err
		}
		if err := m.beginBlock(blockParagraph); err != nil {
			return err
		}
		return m.emitWrappedSpans([]styledSpan{{text: strings.TrimSpace(line)}}, "", 0, "", 0)
	}

	// Buffer candidate pipe-table rows until a non-table line arrives.
	if isTableCandidateLine(line) {
		m.tableRaw = append(m.tableRaw, line)
		return nil
	}
	if err := m.flushPendingTable(); err != nil {
		return err
	}

	// Opening fenced code block (```lang or ~~~lang).
	if ch, n, lang, ok := parseOpeningFence(line); ok {
		return m.openCodeBlock(ch, n, lang, line)
	}

	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		if m.lastBlock != blockNone {
			m.pendingBlank = true
		}
		return nil
	}

	// Horizontal rule (---, ***, ___).
	if isHorizontalRule(trimmed) {
		if err := m.beginBlock(blockRule); err != nil {
			return err
		}
		w := min(m.innerWidth(), maxRuleCols)
		return m.emitPrefixed(m.styles.Dim(strings.Repeat("─", max(3, w))))
	}

	// Headings (# .. ######).
	if level, headingText, ok := parseHeading(trimmed); ok {
		if err := m.beginBlock(blockHeading); err != nil {
			return err
		}
		return m.emitHeading(level, headingText)
	}

	lay := m.layoutInline(line)
	if err := m.beginBlock(lay.kind); err != nil {
		return err
	}
	return m.emitInline(lay, strings.TrimSpace(line[lay.textStart:]), true, false)
}

// layoutInline classifies a blockquote, list item or paragraph line.
func (m *markdownStream) layoutInline(line string) inlineLayout {
	lead := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
	if lead < len(line) && line[lead] == '>' {
		bar := m.styles.Dim("│ ")
		return inlineLayout{kind: blockQuote, textStart: lead + 1, first: bar, firstW: 2, cont: bar, contW: 2, style: spanItalic | spanDim}
	}
	if indent, start, ok := unorderedListStart(line); ok {
		return inlineLayout{
			kind: blockList, textStart: start,
			first: strings.Repeat(" ", indent) + "• ", firstW: indent + 2,
			cont: strings.Repeat(" ", indent+2), contW: indent + 2,
		}
	}
	if indent, marker, start, ok := orderedListStart(line); ok {
		w := indent + len(marker) + 1
		return inlineLayout{
			kind: blockList, textStart: start,
			first: strings.Repeat(" ", indent) + marker + " ", firstW: w,
			cont: strings.Repeat(" ", w), contW: w,
		}
	}
	return inlineLayout{kind: blockParagraph, textStart: lead}
}

// emitInline prints text in lay. first selects the first-row prefix; a
// continuation of a line that already printed rows uses the continuation
// prefix throughout. plain skips inline Markdown.
func (m *markdownStream) emitInline(lay inlineLayout, text string, first, plain bool) error {
	var spans []styledSpan
	if plain {
		spans = []styledSpan{{text: text}}
	} else {
		spans = m.inline(text)
	}
	if lay.style != 0 {
		for i := range spans {
			spans[i].style |= lay.style
		}
	}
	if first {
		return m.emitWrappedSpans(spans, lay.first, lay.firstW, lay.cont, lay.contW)
	}
	return m.emitWrappedSpans(spans, lay.cont, lay.contW, lay.cont, lay.contW)
}

// progress prints the full rows of the unfinished last line when it is a
// paragraph, list item or quote wider than the terminal, so a long one-line
// paragraph appears while it streams. A row is printed only once its text
// can no longer change: it ends at a space followed by a complete word that
// overflows it, and it leaves no emphasis, code span or link open. Printed
// rows are never rewritten.
func (m *markdownStream) progress() error {
	if m.inCode {
		return nil
	}
	return m.progressLine(m.lineBuf.String())
}

// progressLine prints the settled full rows of line, complete or not.
func (m *markdownStream) progressLine(line string) error {
	avail := m.innerWidth()
	if len(line) <= avail || len(line) < m.progRetry {
		return nil
	}
	lay := m.progLayout
	start := m.progOff
	if !m.progActive {
		var ok bool
		if lay, ok = m.progressiveLayout(line); !ok {
			return nil
		}
		start = lay.textStart
	}
	for {
		pfx, pfxW := lay.cont, lay.contW
		if !m.progActive {
			pfx, pfxW = lay.first, lay.firstW
		}
		rowW := max(8, avail-pfxW)
		seg := line[start:]
		trimmed := strings.TrimLeft(seg, " \t")
		start += len(seg) - len(trimmed)
		seg = trimmed
		if len(seg) <= rowW {
			return nil
		}
		cut, next, ok := cutRow(seg, rowW, m.links)
		if !ok {
			m.progRetry = len(line) + rowW
			return nil
		}
		if !m.progActive {
			if err := m.flushPendingTable(); err != nil {
				return err
			}
			if err := m.beginBlock(lay.kind); err != nil {
				return err
			}
			m.progActive, m.progLayout = true, lay
		}
		spans := m.inline(seg[:cut])
		if lay.style != 0 {
			for i := range spans {
				spans[i].style |= lay.style
			}
		}
		if err := m.emitWrappedSpans(spans, pfx, pfxW, lay.cont, lay.contW); err != nil {
			return err
		}
		start += next
		m.progOff = start
	}
}

// progressiveLayout reports whether an unfinished line may print rows early:
// only paragraphs, list items and quotes, whose kind is already fixed by
// their first characters.
func (m *markdownStream) progressiveLayout(line string) (inlineLayout, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed[0] == '|' || trimmed[0] == '#' || isHorizontalRule(trimmed) {
		return inlineLayout{}, false
	}
	if _, _, _, ok := parseOpeningFence(line); ok {
		return inlineLayout{}, false
	}
	return m.layoutInline(line), true
}

// finishProgressLine prints what is left of a line that already printed rows:
// first the rows the complete line settles, as when it arrives whole, then
// the rest. The rest is plain text only when it alone is too long to parse.
func (m *markdownStream) finishProgressLine(line string) error {
	m.progRetry = 0
	if err := m.progressLine(line); err != nil {
		return err
	}
	lay := m.progLayout
	rest := ""
	if m.progOff < len(line) {
		rest = strings.TrimSpace(line[m.progOff:])
	}
	m.progActive, m.progLayout, m.progOff = false, inlineLayout{}, 0
	if rest == "" {
		return nil
	}
	return m.emitInline(lay, rest, false, len(rest) > maxMarkdownLineBytes)
}

// cutRow picks the end of the next row of seg (which starts with a non-space)
// for a row of rowW columns: the last space before the first word that
// overflows, or, when the first word alone is wider than a row and has no
// markup, the widest prefix of it that fits. next is where the following row
// starts. ok is false while the row could still change. Only a window of a
// few rows is examined, with a binary search over its word ends, so each call
// costs about one window. lk is the stream's linker, so rows are measured as
// they print.
func cutRow(seg string, rowW int, lk *linker) (cut, next int, ok bool) {
	window := seg[:min(len(seg), 8*rowW)]
	var ends []int
	for i := 1; i < len(window); i++ {
		if isSpaceByte(window[i]) && !isSpaceByte(window[i-1]) {
			ends = append(ends, i)
		}
	}
	// The window's end only tells whether the text after the last word
	// overflows; it is never a cut.
	ends = append(ends, len(window))
	k, _ := slices.BinarySearchFunc(ends, true, func(end int, _ bool) int {
		if fitsOneRow(seg[:end], rowW, lk) {
			return -1
		}
		return 1
	})
	switch {
	case k == len(ends):
		return 0, 0, false
	case !inlineSettled(seg[:ends[k]], lk) ||
		ends[k] == len(window) && strings.IndexByte("![]*_~`\\", window[len(window)-1]) >= 0:
		// The overflowing text is unfinished markup, such as a link or
		// image still arriving, which may yet print narrower.
		return 0, 0, false
	case k > 0:
		best := ends[k-1]
		if !inlineSettled(seg[:best], lk) {
			return 0, 0, false
		}
		return best, best + 1, true
	}
	word := seg[:ends[0]]
	n := cellPrefixLen(word, rowW)
	if n <= 0 || n >= len(word) {
		return 0, 0, false
	}
	// A word may still grow into a URL or path, so with links on it is cut
	// only once complete and unlinked.
	if lk.linksOn() && (ends[0] == len(window) || hasLink(parseInline(word, lk, nil))) {
		return 0, 0, false
	}
	head := word[:n]
	if sp := parseInline(head, lk, nil); len(sp) != 1 || sp[0].style != spanPlain || sp[0].text != head || !inlineSettled(head, lk) {
		return 0, 0, false
	}
	return n, n, true
}

// fitsOneRow reports whether s renders within one row of rowW columns. A
// rendered row is never wider than its source in bytes, except that an image
// "![alt](u)" prints as "[image: alt] (u)", 7 bytes more; that bound skips the
// parse for most candidates.
func fitsOneRow(s string, rowW int, lk *linker) bool {
	if len(s)+7*strings.Count(s, "![") <= rowW {
		return true
	}
	spans := parseInline(s, lk, nil)
	if w, ok := asciiRowWidth(spans); ok {
		return w <= rowW
	}
	return len(wrapStyledWords(spans, rowW, rowW)) == 1
}

// asciiRowWidth is the width wrapStyledWords gives ASCII spans on one row:
// runs of spaces count once and leading and trailing ones not at all. ok is
// false for other text, which needs grapheme widths.
func asciiRowWidth(spans []styledSpan) (int, bool) {
	w, pendingSpace := 0, false
	for _, sp := range spans {
		for i := 0; i < len(sp.text); i++ {
			switch c := sp.text[i]; {
			case c >= utf8.RuneSelf:
				return 0, false
			case isSpaceByte(c):
				pendingSpace = w > 0
			default:
				if pendingSpace {
					w++
					pendingSpace = false
				}
				w++
			}
		}
	}
	return w, true
}

// cellPrefixLen is the byte length of the longest grapheme prefix of s that
// fits in cols columns.
func cellPrefixLen(s string, cols int) int {
	used := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		from, _ := g.Positions()
		w := max(1, uniseg.StringWidth(g.Str()))
		if used+w > cols {
			return from
		}
		used += w
	}
	return len(s)
}

// inlineSettled reports whether s, parsed alone, leaves no marker that a
// later closing marker could still turn into emphasis, code or a link; only
// then does printing s early match printing the whole line.
func inlineSettled(s string, lk *linker) bool {
	for _, sp := range parseInline(s, lk, nil) {
		if sp.style&spanCode != 0 || sp.link != "" {
			continue
		}
		t := sp.text
		for i := 0; i < len(t); i++ {
			switch t[i] {
			case '`':
				return false
			case '~':
				if i+1 < len(t) && t[i+1] == '~' {
					return false
				}
			case '[':
				j := strings.IndexByte(t[i:], ']')
				if j < 0 {
					return false
				}
				if after := t[i+j+1:]; strings.HasPrefix(after, "(") && !strings.Contains(after, ")") {
					return false
				}
			case '*':
				if starCanOpen(t, i, 1) {
					return false
				}
			case '_':
				if underscoreCanOpen(t, i, 1) {
					return false
				}
			}
		}
	}
	return true
}

// emitHeading prints a heading in bold: level 1 also underlined in the
// accent color, level 2 in the accent color, deeper levels plain bold.
func (m *markdownStream) emitHeading(level int, text string) error {
	spans := m.inline(text)
	style := spanBold
	switch level {
	case 1:
		style |= spanAccent | spanUnderline
	case 2:
		style |= spanAccent
	}
	for i := range spans {
		spans[i].style |= style
	}
	return m.emitWrappedSpans(spans, "", 0, "", 0)
}

// openCodeBlock starts a fenced code block. Like Claude Code it draws no
// frame and no language label: the code lines alone, highlighted, at the
// answer's text column, or at the item's content column when the fence is
// indented under a list item.
func (m *markdownStream) openCodeBlock(ch byte, fenceLen int, lang, fenceLine string) error {
	inList := m.lastBlock == blockList
	if err := m.beginBlock(blockCode); err != nil {
		return err
	}
	m.inCode = true
	m.codeFenceCh = ch
	m.codeFenceLen = fenceLen
	m.codeLang = strings.ToLower(strings.TrimSpace(lang))
	m.codeStrip = len(fenceLine) - len(strings.TrimLeft(fenceLine, " "))
	m.codeIndent = 0
	if inList {
		m.codeIndent = m.codeStrip
	}
	return nil
}

func (m *markdownStream) closeCodeBlock() error {
	m.inCode = false
	return nil
}

// emitCodeLine prints one code line highlighted, wrapped at the answer width
// with continuation rows at the code's own indent; nothing is cut.
func (m *markdownStream) emitCodeLine(rawLine string) error {
	line := rawLine
	for i := 0; i < m.codeStrip && strings.HasPrefix(line, " "); i++ {
		line = line[1:]
	}
	expanded := strings.ReplaceAll(line, "\t", codeTabSpaces)
	if expanded == "" {
		return m.emitCodeRow("")
	}

	var spans []styledSpan
	if m.styles.NoColor() || len(expanded) > maxMarkdownLineBytes {
		spans = []styledSpan{{text: expanded, style: spanPlain}}
	} else {
		spans = highlightCodeLine(m.codeLang, expanded)
	}

	pad := strings.Repeat(" ", m.codeIndent)
	for _, row := range wrapCodeSpans(spans, max(8, m.innerWidth()-m.codeIndent)) {
		if err := m.emitCodeRow(pad + m.renderSpans(row)); err != nil {
			return err
		}
	}
	return nil
}

// emitCodeRow prints a code row; a blank one inside the answer is an empty
// line, with no indent left trailing.
func (m *markdownStream) emitCodeRow(row string) error {
	if row == "" && m.started {
		m.wroteAnything = true
		_, err := io.WriteString(m.out, "\n")
		return err
	}
	return m.emitPrefixed(row)
}

// emitWrappedSpans prints spans word-wrapped; no spans, as for a line that
// holds only a drawn image, print no row.
func (m *markdownStream) emitWrappedSpans(spans []styledSpan, firstPrefix string, firstW int, contPrefix string, contW int) error {
	if len(spans) == 0 {
		return nil
	}
	maxW := m.innerWidth()
	lines := wrapStyledWords(spans, max(8, maxW-firstW), max(8, maxW-contW))
	for i, row := range lines {
		pfx := contPrefix
		if i == 0 {
			pfx = firstPrefix
		}
		if err := m.emitPrefixed(pfx + m.renderSpans(row)); err != nil {
			return err
		}
	}
	return nil
}

func (m *markdownStream) flushTable() error {
	raw := m.tableRaw
	m.tableRaw = nil
	if len(raw) < 2 || !isTableSeparatorRow(raw[1]) {
		for _, line := range raw {
			if err := m.beginBlock(blockParagraph); err != nil {
				return err
			}
			spans := m.inline(strings.TrimSpace(line))
			if err := m.emitWrappedSpans(spans, "", 0, "", 0); err != nil {
				return err
			}
			if err := m.drawImages(); err != nil {
				return err
			}
		}
		return nil
	}

	headers := splitTableRow(raw[0])
	numCols := len(headers)
	if numCols == 0 {
		return nil
	}
	if err := m.beginBlock(blockTable); err != nil {
		return err
	}

	bodyRows := make([][]string, 0, len(raw)-2)
	for _, line := range raw[2:] {
		cells := splitTableRow(line)
		for len(cells) < numCols {
			cells = append(cells, "")
		}
		bodyRows = append(bodyRows, cells[:numCols])
	}

	// Cells keep their inline styles and links; their images draw below the
	// table.
	cellSpans := func(cells []string, st spanStyle) [][]styledSpan {
		out := make([][]styledSpan, len(cells))
		for c, cell := range cells {
			out[c] = m.inline(cell)
			for i := range out[c] {
				out[c][i].style |= st
			}
		}
		return out
	}
	head := cellSpans(headers, spanBold)
	body := make([][][]styledSpan, len(bodyRows))
	for r, row := range bodyRows {
		body[r] = cellSpans(row, spanPlain)
	}

	avail := m.innerWidth()
	overhead := 3*numCols + 1 // "│ " + " │ " ... + " │"
	if overhead+minTableCellWidth*numCols > avail {
		if err := m.emitTableRows(head, body); err != nil {
			return err
		}
		return m.drawImages()
	}

	colW := make([]int, numCols)
	for _, row := range append([][][]styledSpan{head}, body...) {
		for c, cell := range row {
			colW[c] = max(colW[c], 3, spansWidth(cell))
		}
	}

	// Narrow the widest columns until the table fits; their cells wrap.
	totalW := overhead
	for _, w := range colW {
		totalW += w
	}
	for totalW > avail {
		widest := -1
		for c, w := range colW {
			if w > minTableCellWidth && (widest < 0 || w > colW[widest]) {
				widest = c
			}
		}
		if widest < 0 {
			break
		}
		colW[widest]--
		totalW--
	}

	drawBorder := func(left, mid, right string) error {
		var b strings.Builder
		b.WriteString(left)
		for c, w := range colW {
			if c > 0 {
				b.WriteString(mid)
			}
			b.WriteString(strings.Repeat("─", w+2))
		}
		b.WriteString(right)
		return m.emitPrefixed(m.styles.Dim(b.String()))
	}

	// drawRow prints one table row over as many lines as its tallest cell.
	drawRow := func(cells [][]styledSpan) error {
		wrapped := make([][][]styledSpan, len(cells))
		height := 1
		for c, cell := range cells {
			wrapped[c] = wrapStyledWords(cell, colW[c], colW[c])
			height = max(height, len(wrapped[c]))
		}
		for line := range height {
			var b strings.Builder
			b.WriteString(m.styles.Dim("│"))
			for c := range cells {
				var seg []styledSpan
				if line < len(wrapped[c]) {
					seg = wrapped[c][line]
				}
				b.WriteByte(' ')
				b.WriteString(m.renderSpans(seg))
				b.WriteString(strings.Repeat(" ", max(0, colW[c]-spansWidth(seg))+1))
				b.WriteString(m.styles.Dim("│"))
			}
			if err := m.emitPrefixed(b.String()); err != nil {
				return err
			}
		}
		return nil
	}

	if err := drawBorder("┌", "┬", "┐"); err != nil {
		return err
	}
	if err := drawRow(head); err != nil {
		return err
	}
	if err := drawBorder("├", "┼", "┤"); err != nil {
		return err
	}
	for _, row := range body {
		if err := drawRow(row); err != nil {
			return err
		}
	}
	if err := drawBorder("└", "┴", "┘"); err != nil {
		return err
	}
	return m.drawImages()
}

// spansWidth is the width spans take on one row.
func spansWidth(spans []styledSpan) int {
	w := 0
	for _, sp := range spans {
		w += uniseg.StringWidth(sp.text)
	}
	return w
}

// emitTableRows prints a table too wide for the terminal as wrapped
// "a | b" rows, the header in bold.
func (m *markdownStream) emitTableRows(head [][]styledSpan, body [][][]styledSpan) error {
	row := func(cells [][]styledSpan) error {
		var spans []styledSpan
		for c, cell := range cells {
			if c > 0 {
				spans = append(spans, styledSpan{text: " | ", style: spanDim})
			}
			spans = append(spans, cell...)
		}
		return m.emitWrappedSpans(spans, "", 0, "", 0)
	}
	if err := row(head); err != nil {
		return err
	}
	for _, r := range body {
		if err := row(r); err != nil {
			return err
		}
	}
	return nil
}

// renderSpans draws one row. A hyperlink is opened and closed within the
// row, so a link wrapped over rows is reopened on each; it takes no columns.
func (m *markdownStream) renderSpans(spans []styledSpan) string {
	var b strings.Builder
	link := ""
	for _, sp := range spans {
		if sp.text == "" {
			continue
		}
		if sp.link != link {
			if link != "" {
				b.WriteString(osc8Close)
			}
			if sp.link != "" {
				b.WriteString(osc8Open(sp.link))
			}
			link = sp.link
		}
		codes := ""
		if !m.styles.NoColor() {
			codes = sgrPrefixForStyle(sp.style)
		}
		if codes == "" {
			b.WriteString(sp.text)
			continue
		}
		b.WriteString(codes)
		b.WriteString(sp.text)
		b.WriteString(sgrReset)
	}
	if link != "" {
		b.WriteString(osc8Close)
	}
	return b.String()
}

func sgrPrefixForStyle(st spanStyle) string {
	var b strings.Builder
	if st&spanBold != 0 {
		b.WriteString(sgrBold)
	}
	if st&spanDim != 0 {
		b.WriteString(sgrDim)
	}
	if st&spanItalic != 0 {
		b.WriteString(sgrItalic)
	}
	if st&spanStrike != 0 {
		b.WriteString(sgrStrike)
	}
	if st&spanUnderline != 0 {
		b.WriteString(sgrUnderline)
	}
	switch {
	case st&spanAccent != 0:
		b.WriteString(sgrAccent)
	case st&spanCode != 0:
		b.WriteString(sgrCyan)
	case st&spanString != 0:
		b.WriteString(sgrGreen)
	case st&spanKeyword != 0:
		b.WriteString(sgrMagenta)
	case st&spanNumber != 0:
		b.WriteString(sgrYellow)
	}
	return b.String()
}

// parseInline converts inline Markdown syntax (**bold**, *italic*, `code`,
// ~~strike~~, [label](url), ![alt](url)) into styled spans without corrupting
// snake_case identifiers or globs such as **/*.go, with hyperlinks and local
// images from lk (nil for neither). A drawable local image prints no text; it
// is appended to imgs, when not nil, to be drawn below the line.
func parseInline(s string, lk *linker, imgs *[]inlineImage) []styledSpan {
	return parseInlineDepth(s, 0, lk, imgs)
}

func parseInlineDepth(s string, depth int, lk *linker, imgs *[]inlineImage) []styledSpan {
	p := inlineParser{s: s, depth: depth, lk: lk, imgs: imgs}
	return p.parse()
}

func hasLink(spans []styledSpan) bool {
	for _, sp := range spans {
		if sp.link != "" {
			return true
		}
	}
	return false
}

// inlineParser scans one line left to right. A closing marker is valid or not
// regardless of where its opener is, so the first valid closer at or after a
// position is remembered per marker: every byte is scanned once per marker
// kind, and the whole parse stays linear.
type inlineParser struct {
	s     string
	depth int
	lk    *linker
	imgs  *[]inlineImage
	b     spanBuilder
	memo  map[string]closerMemo
}

// closerMemo records that at is the first valid closer at or after from, or
// that none exists when at is negative.
type closerMemo struct{ from, at int }

// closer returns the first valid position of delim at or after from, or -1.
// Closers further than inlineLookahead are ignored.
func (p *inlineParser) closer(delim string, from int, valid func(s string, pos int) bool) int {
	if from > len(p.s) {
		return -1
	}
	if c, ok := p.memo[delim]; ok && from >= c.from && (c.at < 0 || from <= c.at) {
		return p.withinLookahead(c.at, from)
	}
	at := -1
	for off := from; off <= len(p.s); {
		idx := strings.Index(p.s[off:], delim)
		if idx < 0 {
			break
		}
		pos := off + idx
		if valid == nil || valid(p.s, pos) {
			at = pos
			break
		}
		off = pos + 1
	}
	if p.memo == nil {
		p.memo = make(map[string]closerMemo, 4)
	}
	p.memo[delim] = closerMemo{from: from, at: at}
	return p.withinLookahead(at, from)
}

func (p *inlineParser) withinLookahead(at, from int) int {
	if at < 0 || at-from > inlineLookahead {
		return -1
	}
	return at
}

// wrapped parses inner with extra style and appends it.
func (p *inlineParser) wrapped(inner string, extra spanStyle) { p.nested(inner, extra, false, "") }

// nested parses inner with extra style and appends it; with setLink all of
// it links to target, or to nothing when target is empty.
func (p *inlineParser) nested(inner string, extra spanStyle, setLink bool, target string) {
	if p.depth >= maxInlineDepth {
		p.b.addLinked(inner, extra, target)
		return
	}
	for _, sp := range parseInlineDepth(inner, p.depth+1, p.lk, p.imgs) {
		if setLink {
			sp.link = target
		}
		p.b.addLinked(sp.text, sp.style|extra, sp.link)
	}
}

func (p *inlineParser) parse() []styledSpan {
	s := p.s
	plainStart := 0
	i := 0
	for i < len(s) {
		if strings.IndexByte("\\`[*_~!", s[i]) >= 0 {
			// Plain text so far goes first; the builder merges it with any
			// literal marker the construct leaves.
			p.b.add(s[plainStart:i], spanPlain)
			plainStart = i
			if next, ok := p.construct(i); ok {
				i, plainStart = next, next
				continue
			}
		} else if p.lk.linksOn() && (i == 0 || isSpaceByte(s[i-1])) {
			// Each word is examined once, at its start, for a bare URL or a
			// file reference.
			if start, end, target, ok := p.lk.autoLink(s, i); ok {
				p.b.add(s[plainStart:start], spanPlain)
				p.b.addLinked(s[start:end], spanUnderline, target)
				i, plainStart = end, end
				continue
			}
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	p.b.add(s[plainStart:], spanPlain)
	return p.b.spans()
}

// construct parses the inline construct starting at i, if any, appends it and
// returns the index after it.
func (p *inlineParser) construct(i int) (int, bool) {
	s := p.s
	switch s[i] {
	case '\\':
		if i+1 < len(s) && isMarkdownEscapable(s[i+1]) {
			p.b.add(s[i+1:i+2], spanPlain)
			return i + 2, true
		}
	case '`':
		ticks := 1
		for i+ticks < len(s) && s[i+ticks] == '`' {
			ticks++
		}
		delim := s[i : i+ticks]
		if end := p.closer(delim, i+ticks, nil); end >= 0 {
			content := s[i+ticks : end]
			if ticks > 1 && len(content) >= 2 && content[0] == ' ' && content[len(content)-1] == ' ' {
				content = content[1 : len(content)-1]
			}
			if p.lk.linksOn() {
				if target, ok := p.lk.fileURL(content); ok {
					p.b.addLinked(content, spanCode|spanUnderline, target)
					return end + ticks, true
				}
			}
			p.b.add(content, spanCode)
			return end + ticks, true
		}
		// An unmatched run of backticks is literal as a whole.
		p.b.add(delim, spanPlain)
		return i + ticks, true
	case '!':
		if i+1 < len(s) && s[i+1] == '[' {
			return p.link(i+1, true)
		}
	case '[':
		return p.link(i, false)
	case '*':
		for _, delim := range [...]string{"***", "**"} {
			n := len(delim)
			if strings.HasPrefix(s[i:], delim) && starCanOpen(s, i, n) {
				if end := p.closer(delim, i+n, starClose(n)); end > i+n {
					st := spanBold
					if n == 3 {
						st |= spanItalic
					}
					p.wrapped(s[i+n:end], st)
					return end + n, true
				}
			}
		}
		if i+1 < len(s) && s[i+1] != '*' && starCanOpen(s, i, 1) {
			if end := p.closer("*", i+1, starClose(1)); end > i+1 {
				p.wrapped(s[i+1:end], spanItalic)
				return end + 1, true
			}
		}
	case '_':
		if strings.HasPrefix(s[i:], "__") && underscoreCanOpen(s, i, 2) {
			if end := p.closer("__", i+2, underscoreClose(2)); end > i+2 {
				p.wrapped(s[i+2:end], spanBold)
				return end + 2, true
			}
		}
		if i+1 < len(s) && s[i+1] != '_' && underscoreCanOpen(s, i, 1) {
			if end := p.closer("_", i+1, underscoreClose(1)); end > i+1 {
				p.wrapped(s[i+1:end], spanItalic)
				return end + 1, true
			}
		}
	case '~':
		if strings.HasPrefix(s[i:], "~~") {
			if end := p.closer("~~", i+2, nil); end > i+2 {
				p.wrapped(s[i+2:end], spanStrike|spanDim)
				return end + 2, true
			}
		}
	}
	return 0, false
}

// link parses "[label](href)" at s[i], or "![alt](href)" when image. With
// links on, the label links to a validated target, followed by the dim host
// or path when the label does not name it. Otherwise, and for a target that
// cannot be linked, the label prints bold with the dim href after it. An
// image prints as "[image: alt]"; a local one the terminal can draw prints
// nothing and is queued to draw below the line.
func (p *inlineParser) link(i int, image bool) (int, bool) {
	s := p.s
	closeBracket := p.closer("]", i+1, nil)
	if closeBracket < 0 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return 0, false
	}
	closeParen := p.closer(")", closeBracket+2, nil)
	if closeParen < 0 {
		return 0, false
	}
	label := s[i+1 : closeBracket]
	href := strings.TrimSpace(s[closeBracket+2 : closeParen])
	if image {
		if d := p.lk.image(href); d != nil {
			if p.imgs != nil {
				*p.imgs = append(*p.imgs, inlineImage{alt: label, ref: href, data: d})
			}
			return closeParen + 1, true
		}
		label = imageLabel(label)
	}
	if p.lk.linksOn() {
		if target, hint, ok := p.lk.mdTarget(label, href); ok {
			p.nested(label, spanUnderline|spanAccent, true, target)
			if hint != "" {
				p.b.add(" ("+hint+")", spanDim)
			}
			return closeParen + 1, true
		}
	}
	p.nested(label, spanBold, true, "")
	if href != "" && href != label {
		p.b.add(" ("+href+")", spanDim)
	}
	return closeParen + 1, true
}

func isMarkdownEscapable(b byte) bool {
	switch b {
	case '\\', '`', '*', '_', '{', '}', '[', ']', '(', ')', '#', '+', '-', '.', '!', '|', '~':
		return true
	default:
		return false
	}
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isSpaceByte(b byte) bool { return b == ' ' || b == '\t' }

// starCanOpen reports whether the n stars at s[i] may open emphasis: not
// preceded by a letter or digit, and followed by a letter, digit or an
// opening code, link or quote mark. Globs (**/*.go, src/*/x) and spaced
// operators (a * b) stay literal.
func starCanOpen(s string, i, n int) bool {
	if i+n >= len(s) {
		return false
	}
	if i > 0 {
		if prev, _ := utf8.DecodeLastRuneInString(s[:i]); isWordRune(prev) {
			return false
		}
	}
	next, _ := utf8.DecodeRuneInString(s[i+n:])
	return isWordRune(next) || strings.ContainsRune("`[(\"'", next)
}

// starClose validates n closing stars: preceded by a non-space that is not an
// escape, and not followed by a letter or digit.
func starClose(n int) func(s string, pos int) bool {
	return func(s string, pos int) bool {
		if pos == 0 || isSpaceByte(s[pos-1]) || s[pos-1] == '\\' || (n == 1 && s[pos-1] == '*') {
			return false
		}
		if pos+n < len(s) {
			if next, _ := utf8.DecodeRuneInString(s[pos+n:]); isWordRune(next) || (n == 1 && next == '*') {
				return false
			}
		}
		return true
	}
}

// underscoreCanOpen reports whether the n underscores at s[i] may open
// emphasis: at a word start (so snake_case stays intact) and followed by a non-space.
func underscoreCanOpen(s string, i, n int) bool {
	if i+n >= len(s) || isSpaceByte(s[i+n]) {
		return false
	}
	if i > 0 {
		if prev, _ := utf8.DecodeLastRuneInString(s[:i]); isWordRune(prev) {
			return false
		}
	}
	return true
}

// underscoreClose validates n closing underscores: preceded by a non-space
// and not followed by a letter or digit.
func underscoreClose(n int) func(s string, pos int) bool {
	return func(s string, pos int) bool {
		if pos == 0 || isSpaceByte(s[pos-1]) || s[pos-1] == '\\' {
			return false
		}
		if pos+n < len(s) {
			if next, _ := utf8.DecodeRuneInString(s[pos+n:]); isWordRune(next) {
				return false
			}
		}
		return true
	}
}

func parseOpeningFence(line string) (ch byte, length int, lang string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch = trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	if fields := strings.Fields(rest); len(fields) > 0 {
		lang = fields[0]
	}
	return ch, n, lang, true
}

func isClosingFence(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		switch trimmed[i] {
		case ch:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func parseHeading(trimmed string) (level int, text string, ok bool) {
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 || n >= len(trimmed) || trimmed[n] != ' ' {
		return 0, "", false
	}
	return n, strings.TrimSpace(trimmed[n+1:]), true
}

// unorderedListStart reports a "-", "*" or "+" list item: its indent and the
// offset where its text starts.
func unorderedListStart(line string) (indent, start int, ok bool) {
	spaces := leadingSpaces(line)
	rest := line[spaces:]
	if len(rest) >= 2 && (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && rest[1] == ' ' {
		return min(spaces, 12), spaces + 2, true
	}
	return 0, 0, false
}

// orderedListStart reports a "1." or "1)" list item: its indent, marker and
// the offset where its text starts.
func orderedListStart(line string) (indent int, marker string, start int, ok bool) {
	spaces := leadingSpaces(line)
	rest := line[spaces:]
	i := 0
	for i < len(rest) && i < 4 && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(rest) || (rest[i] != '.' && rest[i] != ')') || rest[i+1] != ' ' {
		return 0, "", 0, false
	}
	return min(spaces, 12), rest[:i+1], spaces + i + 2, true
}

func leadingSpaces(line string) int {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
	}
	return n
}

func isTableCandidateLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "|") && strings.Contains(trimmed[1:], "|")
}

func isTableSeparatorRow(line string) bool {
	cells := splitTableRow(line)
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		c := strings.TrimSpace(cell)
		if c == "" {
			return false
		}
		c = strings.TrimPrefix(c, ":")
		c = strings.TrimSuffix(c, ":")
		if len(c) < 1 {
			return false
		}
		for i := 0; i < len(c); i++ {
			if c[i] != '-' {
				return false
			}
		}
	}
	return true
}

func splitTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if trimmed[i] == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(trimmed[i])
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells
}

// wrapStyledWords wraps styled spans at whitespace boundaries to fit firstMax / contMax
// terminal columns without splitting normal words mid-word. Words are kept
// as slices of the span text, so a huge word costs linear time.
func wrapStyledWords(spans []styledSpan, firstMax, contMax int) [][]styledSpan {
	type wordToken struct {
		isSpace bool
		parts   []styledSpan
		width   int
	}

	var tokens []wordToken
	var curWord []styledSpan
	curW := 0
	flushWord := func() {
		if len(curWord) == 0 {
			return
		}
		tokens = append(tokens, wordToken{parts: curWord, width: curW})
		curWord = nil
		curW = 0
	}

	for _, sp := range spans {
		pieceStart := -1
		g := uniseg.NewGraphemes(sp.text)
		for g.Next() {
			from, _ := g.Positions()
			cl := g.Str()
			if cl == " " || cl == "\t" {
				if pieceStart >= 0 {
					curWord = append(curWord, styledSpan{text: sp.text[pieceStart:from], style: sp.style, link: sp.link})
					pieceStart = -1
				}
				flushWord()
				if len(tokens) == 0 || !tokens[len(tokens)-1].isSpace {
					// A space inside a link keeps the link, so the link stays
					// one hyperlink across words.
					tokens = append(tokens, wordToken{isSpace: true, parts: []styledSpan{{text: " ", style: spanPlain, link: sp.link}}, width: 1})
				}
				continue
			}
			if pieceStart < 0 {
				pieceStart = from
			}
			curW += max(1, uniseg.StringWidth(cl))
		}
		if pieceStart >= 0 {
			curWord = append(curWord, styledSpan{text: sp.text[pieceStart:], style: sp.style, link: sp.link})
		}
	}
	flushWord()

	if len(tokens) == 0 {
		return [][]styledSpan{nil}
	}

	var lines [][]styledSpan
	var curLine []styledSpan
	curLineW := 0
	limit := firstMax

	pushLine := func() {
		// Trim trailing plain space.
		if n := len(curLine); n > 0 && curLine[n-1].style == spanPlain {
			curLine[n-1].text = strings.TrimRight(curLine[n-1].text, " ")
			if curLine[n-1].text == "" {
				curLine = curLine[:n-1]
			}
		}
		lines = append(lines, curLine)
		curLine = nil
		curLineW = 0
		limit = contMax
	}

	appendPart := func(p styledSpan) {
		if p.text == "" {
			return
		}
		if n := len(curLine); n > 0 && curLine[n-1].style == p.style && curLine[n-1].link == p.link {
			curLine[n-1].text += p.text
		} else {
			curLine = append(curLine, p)
		}
	}

	for _, tok := range tokens {
		if tok.isSpace {
			if curLineW == 0 {
				continue
			}
			if curLineW+1 <= limit {
				appendPart(tok.parts[0])
				curLineW++
			}
			continue
		}
		if curLineW > 0 && curLineW+tok.width > limit {
			pushLine()
		}
		if tok.width <= limit {
			for _, p := range tok.parts {
				appendPart(p)
			}
			curLineW += tok.width
			continue
		}
		// Single word exceeds line width: hard-wrap cleanly on grapheme boundaries.
		for _, part := range tok.parts {
			segStart := 0
			g := uniseg.NewGraphemes(part.text)
			for g.Next() {
				from, _ := g.Positions()
				w := max(1, uniseg.StringWidth(g.Str()))
				if curLineW > 0 && curLineW+w > limit {
					appendPart(styledSpan{text: part.text[segStart:from], style: part.style, link: part.link})
					segStart = from
					pushLine()
				}
				curLineW += w
			}
			appendPart(styledSpan{text: part.text[segStart:], style: part.style, link: part.link})
		}
	}
	if len(curLine) > 0 || len(lines) == 0 {
		pushLine()
	}
	return lines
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
	if maxCols <= 0 {
		maxCols = defaultTermWidth
	}
	maxCols = max(8, maxCols)
	var out []string
	for _, line := range strings.Split(TermSafe(text), "\n") {
		out = append(out, wrapPlainLine(line, maxCols, hangingIndent(line, maxCols))...)
	}
	return strings.Join(out, "\n")
}

// hangingIndent is the column continuation rows of line start at: after a
// leading marker ("✓ ", "[ok] ", "- ", "1. "), then at the second column of
// a "label  description" row or after a short "label: ". A column past half
// the width is not used, so a continuation row keeps room for text.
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
			word = word[n:]
			ww = uniseg.StringWidth(word)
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

// highlightCodeLine performs lightweight keyword/string/comment/number highlighting
// for common languages without external syntax libraries.
func highlightCodeLine(lang, line string) []styledSpan {
	commentPfx := lineCommentPrefix(lang)
	kw := keywordsForLang(lang)

	var b spanBuilder
	i := 0
	for i < len(line) {
		if commentPfx != "" && strings.HasPrefix(line[i:], commentPfx) {
			b.add(line[i:], spanDim)
			break
		}
		if line[i] == '"' || line[i] == '\'' || line[i] == '`' {
			q := line[i]
			j := i + 1
			for j < len(line) {
				if line[j] == '\\' && q != '`' && j+1 < len(line) {
					j += 2
					continue
				}
				if line[j] == q {
					j++
					break
				}
				j++
			}
			j = min(j, len(line))
			b.add(line[i:j], spanString)
			i = j
			continue
		}
		if isIdentStart(line[i]) {
			j := i + 1
			for j < len(line) && isIdentPart(line[j]) {
				j++
			}
			word := line[i:j]
			if kw[word] {
				b.add(word, spanKeyword)
			} else {
				b.add(word, spanPlain)
			}
			i = j
			continue
		}
		if line[i] >= '0' && line[i] <= '9' && (i == 0 || !isIdentPart(line[i-1])) {
			j := i + 1
			for j < len(line) && ((line[j] >= '0' && line[j] <= '9') || line[j] == '.' || line[j] == '_' || line[j] == 'x' || line[j] == 'X' || (line[j] >= 'a' && line[j] <= 'f') || (line[j] >= 'A' && line[j] <= 'F')) {
				j++
			}
			b.add(line[i:j], spanNumber)
			i = j
			continue
		}
		_, w := utf8.DecodeRuneInString(line[i:])
		b.add(line[i:i+w], spanPlain)
		i += w
	}
	return b.spans()
}
func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func lineCommentPrefix(lang string) string {
	switch lang {
	case "go", "golang", "js", "javascript", "ts", "typescript", "tsx", "jsx", "rs", "rust", "c", "cpp", "java":
		return "//"
	case "py", "python", "sh", "bash", "zsh", "shell", "yaml", "yml", "toml":
		return "#"
	case "sql":
		return "--"
	default:
		return ""
	}
}

var (
	goKeywords = map[string]bool{
		"break": true, "case": true, "chan": true, "const": true, "continue": true,
		"default": true, "defer": true, "else": true, "err": false, "fallthrough": true,
		"false": true, "for": true, "func": true, "go": true, "if": true, "import": true,
		"interface": true, "map": true, "nil": true, "package": true, "range": true,
		"return": true, "select": true, "struct": true, "switch": true, "true": true,
		"type": true, "var": true,
	}
	jsKeywords = map[string]bool{
		"async": true, "await": true, "break": true, "case": true, "catch": true,
		"class": true, "const": true, "continue": true, "default": true, "else": true,
		"export": true, "extends": true, "false": true, "finally": true, "for": true,
		"from": true, "function": true, "if": true, "import": true, "interface": true,
		"let": true, "new": true, "null": true, "return": true, "switch": true,
		"throw": true, "true": true, "try": true, "type": true, "undefined": true,
		"var": true, "while": true,
	}
	pyKeywords = map[string]bool{
		"and": true, "as": true, "assert": true, "async": true, "await": true,
		"break": true, "class": true, "continue": true, "def": true, "elif": true,
		"else": true, "except": true, "False": true, "finally": true, "for": true,
		"from": true, "if": true, "import": true, "in": true, "is": true, "lambda": true,
		"None": true, "not": true, "or": true, "pass": true, "raise": true,
		"return": true, "True": true, "try": true, "while": true, "with": true, "yield": true,
	}
	rustKeywords = map[string]bool{
		"as": true, "async": true, "await": true, "break": true, "const": true,
		"continue": true, "crate": true, "else": true, "enum": true, "false": true,
		"fn": true, "for": true, "if": true, "impl": true, "in": true, "let": true,
		"loop": true, "match": true, "mod": true, "move": true, "mut": true, "pub": true,
		"ref": true, "return": true, "self": true, "Self": true, "struct": true,
		"trait": true, "true": true, "type": true, "unsafe": true, "use": true,
		"where": true, "while": true,
	}
	shellKeywords = map[string]bool{
		"case": true, "do": true, "done": true, "elif": true, "else": true, "esac": true,
		"export": true, "fi": true, "for": true, "function": true, "if": true, "in": true,
		"local": true, "return": true, "set": true, "then": true, "until": true, "while": true,
	}
	sqlKeywords = map[string]bool{
		"SELECT": true, "FROM": true, "WHERE": true, "INSERT": true, "INTO": true,
		"VALUES": true, "UPDATE": true, "SET": true, "DELETE": true, "CREATE": true,
		"TABLE": true, "INDEX": true, "JOIN": true, "LEFT": true, "INNER": true,
		"ON": true, "AND": true, "OR": true, "NOT": true, "NULL": true, "ORDER": true,
		"BY": true, "GROUP": true, "LIMIT": true, "AS": true,
		"select": true, "from": true, "where": true, "insert": true, "into": true,
		"values": true, "update": true, "set": true, "delete": true, "create": true,
		"table": true, "index": true, "join": true, "on": true, "and": true, "or": true,
		"order": true, "by": true, "limit": true, "as": true,
	}
	jsonKeywords = map[string]bool{
		"true": true, "false": true, "null": true,
	}
)

func keywordsForLang(lang string) map[string]bool {
	switch lang {
	case "go", "golang":
		return goKeywords
	case "js", "javascript", "ts", "typescript", "tsx", "jsx":
		return jsKeywords
	case "py", "python":
		return pyKeywords
	case "rs", "rust":
		return rustKeywords
	case "sh", "bash", "zsh", "shell":
		return shellKeywords
	case "sql":
		return sqlKeywords
	case "json", "yaml", "yml":
		return jsonKeywords
	default:
		return nil
	}
}
