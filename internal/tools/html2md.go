package tools

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"net/url"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

type htmlTokenKind uint8

const (
	htmlTokText htmlTokenKind = iota
	htmlTokOpen
	htmlTokClose
)

type htmlToken struct {
	kind        htmlTokenKind
	tag         string
	attrs       map[string]string
	text        string
	selfClosing bool
}

// quoteMark says that the output from offset at on lies in depth blockquotes.
type quoteMark struct{ at, depth int }

type htmlListFrame struct {
	ordered bool
	index   int
}

const (
	// maxHTMLNestDepth caps the rendered list indentation and blockquote
	// prefix depth. Without it a page of nested <ul> or <blockquote> tags grows
	// the output quadratically in the input size.
	maxHTMLNestDepth = 16
	// maxHTMLMarkdownBytes caps the converted document; the rest is dropped
	// with a truncation note.
	maxHTMLMarkdownBytes = 2 << 20
	// htmlCtxCheckEvery is how many tokens are converted between checks of ctx.
	htmlCtxCheckEvery = 4096
	// maxHTMLCellBytes is up to where a table cell stays on the line of its row. Old pages lay all
	// of their text out in one.
	maxHTMLCellBytes = 300
)

// htmlTruncationNote is appended when the converted document hits maxHTMLMarkdownBytes.
const htmlTruncationNote = "[web_fetch: converted document truncated at 2 MiB]"

// HTMLToMarkdown converts rawHTML into readable Markdown text using a single-pass
// O(n) tokenizer without external HTML dependencies or backtracking regular expressions.
// Script, style, noscript, svg, iframe, template, object, and comment blocks are
// stripped; headings, links, lists, blockquotes, inline code, and preformatted
// code blocks are preserved; HTML entities are decoded with html.UnescapeString.
// Nesting depth and output size are bounded, and ctx cancellation stops the
// conversion with ctx's error.
func HTMLToMarkdown(ctx context.Context, rawHTML, rawBaseURL string) (string, error) {
	c := &htmlConverter{baseURL: parseHTMLBaseURL(rawBaseURL), cell: -1}
	truncated, err := c.convert(ctx, rawHTML)
	if err != nil {
		return "", err
	}
	c.flushOpen()
	md := cleanMarkdownLines(c.quoted())
	if truncated || len(md) > maxHTMLMarkdownBytes {
		md = strings.ToValidUTF8(md[:min(len(md), maxHTMLMarkdownBytes)], "")
		md += "\n\n" + htmlTruncationNote
	}
	return md, nil
}

// parseHTMLBaseURL returns the base relative links resolve against, or nil
// when rawBaseURL is not an absolute URL with a host.
func parseHTMLBaseURL(rawBaseURL string) *url.URL {
	trimmed := strings.TrimSpace(rawBaseURL)
	if trimmed == "" {
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil
	}
	parsed.User = nil
	return parsed
}

// htmlConverter holds the output buffers and the open elements of one
// HTMLToMarkdown conversion.
type htmlConverter struct {
	baseURL *url.URL

	out         strings.Builder
	suppressed  map[string]int
	suppressSum int

	inPre   int
	preLang string
	preBuf  strings.Builder

	inCode  int
	codeBuf strings.Builder

	inLink   bool
	linkHref string
	linkBuf  strings.Builder

	lists      []htmlListFrame
	quotes     []quoteMark
	blockquote int
	rowHasCell bool
	cell       int // where the open table cell begins in out, -1 outside of one
	item       int // where the text of the latest list item begins in out
}

// convert walks rawHTML token by token into the output. It reports whether the
// output reached maxHTMLMarkdownBytes before the input ended.
func (c *htmlConverter) convert(ctx context.Context, rawHTML string) (truncated bool, err error) {
	for tokens, pos := 0, 0; pos < len(rawHTML); tokens++ {
		if tokens%htmlCtxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if c.written() > maxHTMLMarkdownBytes {
			return true, nil
		}
		var tok htmlToken
		tok, pos = nextHTMLToken(rawHTML, pos)
		c.token(tok)
	}
	return false, nil
}

// written is the size of everything the conversion holds so far.
func (c *htmlConverter) written() int {
	return c.out.Len() + c.linkBuf.Len() + c.preBuf.Len() + c.codeBuf.Len()
}

// flushOpen writes the inline code, link or preformatted block still open at
// the end of the document, and ends the quotes.
func (c *htmlConverter) flushOpen() {
	if c.inCode > 0 {
		c.flushInlineCode()
	}
	if c.inLink {
		c.flushLink()
	}
	if c.inPre > 0 {
		c.inPre = 0 // or its fence could not start a line
		c.flushPre()
	}
	if c.blockquote > 0 {
		c.blockquote = 1
		c.closeBlockquote()
	}
}

// token converts one token, counting the stripped elements it opens or closes
// while one of them is open.
func (c *htmlConverter) token(tok htmlToken) {
	if c.suppressSum > 0 {
		c.countSuppressed(tok)
		return
	}
	switch tok.kind {
	case htmlTokText:
		c.text(tok.text)
	case htmlTokOpen:
		c.openTag(tok)
	case htmlTokClose:
		c.closeTag(tok)
	}
}

// countSuppressed tracks the stripped elements inside one that is open, so
// nothing they hold reaches the output.
func (c *htmlConverter) countSuppressed(tok htmlToken) {
	switch tok.kind {
	case htmlTokOpen:
		if isSuppressedTag(tok.tag) {
			c.enterSuppressed(tok)
		}
	case htmlTokClose:
		if count := c.suppressed[tok.tag]; count > 0 {
			c.suppressed[tok.tag] = count - 1
			c.suppressSum--
		}
	}
}

// enterSuppressed records a stripped element that has a closing tag; a void or
// self-closing one hides nothing.
func (c *htmlConverter) enterSuppressed(tok htmlToken) {
	if tok.selfClosing || isVoidHTMLTag(tok.tag) {
		return
	}
	if c.suppressed == nil {
		c.suppressed = make(map[string]int, 4)
	}
	c.suppressed[tok.tag]++
	c.suppressSum++
}

// text writes decoded text where it belongs: the preformatted block, inline
// code, or the output with its white space collapsed.
func (c *htmlConverter) text(raw string) {
	if raw == "" {
		return
	}
	decoded := html.UnescapeString(raw)
	switch {
	case c.inPre > 0:
		c.preBuf.WriteString(decoded)
	case c.inCode > 0:
		c.codeBuf.WriteString(decoded)
	default:
		writeCollapsedText(c.target(), decoded)
	}
}

// openTag converts an open tag, its stripped elements hidden and its content
// inside preformatted text kept verbatim.
func (c *htmlConverter) openTag(tok htmlToken) {
	if isSuppressedTag(tok.tag) {
		c.enterSuppressed(tok)
		return
	}
	if c.inPre > 0 {
		c.openPreTag(tok)
		return
	}
	if level := headingLevel(tok.tag); level > 0 {
		c.cell = -1
		c.openHeading(level)
		return
	}
	switch tok.tag {
	case "p", "div", "section", "article", "main", "header", "footer", "nav", "aside", "title", "dl", "figure", "figcaption":
		if c.out.Len() != c.item { // the text of an item goes beside its bullet
			c.ensureBlankLine()
		}
	case "table":
		c.cell = -1
		c.ensureBlankLine()
	case "option", "button":
		writeCollapsedText(c.target(), " ")
	case "dt", "dd":
		c.ensureNewline()
	case "blockquote":
		c.cell = -1
		c.openBlockquote(tok)
	case "br":
		c.breakLine()
	case "hr":
		c.cell = -1
		c.closeLink()
		c.ensureBlankLine()
		c.out.WriteString("---\n\n")
	case "pre":
		c.cell = -1
		c.openPre(tok)
	case "code":
		if !tok.selfClosing {
			c.inCode++
		}
	case "a":
		c.openLink(tok)
	case "ul", "ol":
		c.openList(tok, tok.tag == "ol")
	case "li":
		c.openListItem()
	case "tr":
		c.cell = -1
		c.ensureNewline()
		c.rowHasCell = false
	case "td", "th":
		c.openTableCell()
	case "img":
		c.writeImage(tok)
	}
}

// openHeading starts a heading. A link that holds nothing before it, as around
// the title of a card, goes on inside it; any other ends first.
func (c *htmlConverter) openHeading(level int) {
	around := c.inLink && strings.TrimSpace(c.linkBuf.String()) == ""
	if around {
		c.inLink = false
	}
	c.closeLink()
	c.ensureBlankLine()
	c.out.WriteString(strings.Repeat("#", level) + " ")
	c.inLink = around
}

// openPreTag handles an open tag inside preformatted text.
func (c *htmlConverter) openPreTag(tok htmlToken) {
	switch tok.tag {
	case "pre":
		if !tok.selfClosing {
			c.inPre++
		}
	case "code":
		if c.preLang == "" {
			c.preLang = extractCodeLanguage(tok.attrs["class"])
		}
	case "br":
		c.preBuf.WriteByte('\n')
	}
}

// openBlockquote starts a quoted block, whose lines quoted marks at the end.
func (c *htmlConverter) openBlockquote(tok htmlToken) {
	c.ensureBlankLine()
	if !tok.selfClosing {
		c.blockquote++
		c.quotes = append(c.quotes, quoteMark{at: c.out.Len(), depth: c.blockquote})
	}
}

// openPre starts a preformatted block, closing inline code and a link first.
func (c *htmlConverter) openPre(tok htmlToken) {
	if c.inCode > 0 {
		c.flushInlineCode()
		c.inCode = 0
	}
	c.closeLink()
	if !tok.selfClosing {
		c.inPre = 1
		c.preLang = extractCodeLanguage(tok.attrs["class"])
	}
}

// openLink starts a link; one that is already open ends first.
func (c *htmlConverter) openLink(tok htmlToken) {
	c.closeLink()
	if !tok.selfClosing {
		c.inLink = true
		c.linkHref = html.UnescapeString(tok.attrs["href"])
	}
}

// openList starts a bullet or numbered list, after a blank line at the outer
// level and a single newline inside another list.
func (c *htmlConverter) openList(tok htmlToken, ordered bool) {
	if tok.selfClosing {
		return
	}
	if len(c.lists) == 0 {
		c.ensureBlankLine()
	} else {
		c.ensureNewline()
	}
	c.lists = append(c.lists, htmlListFrame{ordered: ordered})
}

// openListItem starts a list item, indented by its depth and numbered inside an
// ordered list.
func (c *htmlConverter) openListItem() {
	c.closeLink()
	c.ensureNewline()
	indent := strings.Repeat("  ", min(max(0, len(c.lists)-1), maxHTMLNestDepth))
	if n := len(c.lists); n > 0 && c.lists[n-1].ordered {
		c.lists[n-1].index++
		_, _ = fmt.Fprintf(&c.out, "%s%d. ", indent, c.lists[n-1].index)
	} else {
		c.out.WriteString(indent + "- ")
	}
	c.item = c.out.Len()
}

// openTableCell writes the separator before a cell that follows another one.
func (c *htmlConverter) openTableCell() {
	if c.rowHasCell {
		writeCollapsedText(c.target(), " ")
		c.target().WriteString("| ")
	}
	c.rowHasCell = true
	c.cell = c.out.Len()
}

// inCell reports whether the output is in a table cell that stays on one line.
func (c *htmlConverter) inCell() bool {
	return c.cell >= 0 && c.out.Len()-c.cell < maxHTMLCellBytes
}

// writeImage writes an image's alt text, when it has one, as its own text.
func (c *htmlConverter) writeImage(tok htmlToken) {
	alt := strings.TrimSpace(html.UnescapeString(tok.attrs["alt"]))
	if alt != "" {
		writeCollapsedText(c.target(), "[image: "+alt+"]")
	}
}

// breakLine writes a line break where it belongs: a space inside inline code or
// a link's label, a newline in the output.
func (c *htmlConverter) breakLine() {
	switch {
	case c.inCode > 0:
		c.codeBuf.WriteByte(' ')
	case c.inLink:
		c.linkBuf.WriteByte(' ')
	case c.inCell():
		c.out.WriteByte(' ')
	default:
		c.out.WriteByte('\n')
	}
}

// closeTag converts a close tag of an element the conversion follows.
func (c *htmlConverter) closeTag(tok htmlToken) {
	if c.inPre > 0 {
		c.closePreTag(tok)
		return
	}
	switch tok.tag {
	case "code":
		c.closeCode()
	case "a":
		c.closeAnchor()
	case "h1", "h2", "h3", "h4", "h5", "h6":
		c.closeLink()
		c.ensureBlankLine()
	case "p", "div", "section", "article", "main", "header", "footer", "nav", "aside", "title", "table", "dl", "figure", "figcaption":
		c.ensureBlankLine()
	case "blockquote":
		c.closeBlockquote()
	case "ul", "ol":
		c.closeList()
	case "td", "th":
		c.cell = -1
	case "li", "tr", "dt", "dd":
		c.ensureNewline()
	}
}

// closePreTag closes preformatted text; the outermost pre writes what it holds.
func (c *htmlConverter) closePreTag(tok htmlToken) {
	if tok.tag != "pre" {
		return
	}
	c.inPre--
	if c.inPre == 0 {
		c.flushPre()
	}
}

// closeCode ends inline code, writing it at the outermost one.
func (c *htmlConverter) closeCode() {
	if c.inCode > 0 {
		c.inCode--
		if c.inCode == 0 {
			c.flushInlineCode()
		}
	}
}

// closeAnchor writes the open link, inline code still open inside its label
// written into the label first.
func (c *htmlConverter) closeAnchor() {
	if !c.inLink {
		return
	}
	if c.inCode > 0 {
		c.inCode = 0
		c.flushInlineCode()
	}
	c.flushLink()
}

// closeBlockquote ends one level of quoting after its last line of text.
func (c *htmlConverter) closeBlockquote() {
	if c.blockquote > 0 {
		c.blockquote--
		end := len(strings.TrimRight(c.out.String(), " \n"))
		c.quotes = append(c.quotes, quoteMark{at: end, depth: c.blockquote})
	}
	c.ensureBlankLine()
}

// quoted is the output with every line of a blockquote behind its prefix, which
// is capped at maxHTMLNestDepth so that nested quotes cannot grow the output
// quadratically.
func (c *htmlConverter) quoted() string {
	if len(c.quotes) == 0 {
		return c.out.String()
	}
	var b strings.Builder
	marks, depth, at := c.quotes, 0, 0
	for line := range strings.Lines(c.out.String()) {
		for len(marks) > 0 && marks[0].at <= at {
			depth, marks = marks[0].depth, marks[1:]
		}
		b.WriteString(strings.Repeat("> ", min(depth, maxHTMLNestDepth)))
		b.WriteString(line)
		at += len(line)
	}
	return b.String()
}

// closeList ends the innermost list and its indentation.
func (c *htmlConverter) closeList() {
	if n := len(c.lists); n > 0 {
		c.lists = c.lists[:n-1]
	}
	if len(c.lists) == 0 {
		c.ensureBlankLine()
		return
	}
	c.ensureNewline()
}

// target is where inline content goes: an open link collects its label.
func (c *htmlConverter) target() *strings.Builder {
	if c.inLink {
		return &c.linkBuf
	}
	return &c.out
}

// mayBreak reports whether a block may break the line; a link's label and a table
// cell stay on one line, a space keeping their blocks apart.
func (c *htmlConverter) mayBreak() bool {
	if c.inLink {
		c.linkBuf.WriteByte(' ')
	} else if c.inPre == 0 && c.inCell() {
		writeCollapsedText(&c.out, " ")
		return false
	}
	return c.inPre == 0 && !c.inLink
}

// ensureNewline ends the output's line when there is one to end.
func (c *htmlConverter) ensureNewline() {
	if !c.mayBreak() {
		return
	}
	s := c.out.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		return
	}
	c.out.WriteByte('\n')
}

// ensureBlankLine separates what follows by a blank line.
func (c *htmlConverter) ensureBlankLine() {
	if !c.mayBreak() {
		return
	}
	s := c.out.String()
	if s == "" {
		return
	}
	trimmed := strings.TrimRight(s, " \t")
	if trimmed == "" {
		c.out.Reset()
		return
	}
	if strings.HasSuffix(trimmed, "\n\n") {
		return
	}
	if strings.HasSuffix(trimmed, "\n") {
		c.out.WriteByte('\n')
		return
	}
	c.out.WriteString("\n\n")
}

// flushInlineCode writes the inline code collected so far in a backtick fence
// the code itself does not contain.
func (c *htmlConverter) flushInlineCode() {
	raw := strings.Join(strings.Fields(c.codeBuf.String()), " ")
	c.codeBuf.Reset()
	if raw == "" {
		return
	}
	fence := inlineBacktickFence(raw)
	dst := c.target()
	if strings.HasPrefix(raw, "`") || strings.HasSuffix(raw, "`") {
		dst.WriteString(fence + " " + raw + " " + fence)
		return
	}
	dst.WriteString(fence + raw + fence)
}

// flushPre writes the preformatted block collected so far.
func (c *htmlConverter) flushPre() {
	text := strings.ReplaceAll(c.preBuf.String(), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.Trim(text, "\n")
	lang := sanitizeFenceLang(c.preLang)
	c.preBuf.Reset()
	c.preLang = ""
	c.ensureBlankLine()
	fence := textutil.CodeFence(text)
	c.out.WriteString(fence + lang + "\n" + text + "\n" + fence + "\n\n")
}

// flushLink writes the open link: its label with its target, the one of them
// that is not empty, or nothing when both are.
func (c *htmlConverter) flushLink() {
	label := strings.TrimSpace(strings.Join(strings.Fields(c.linkBuf.String()), " "))
	href := resolveSafeHref(c.linkHref, c.baseURL)
	c.linkBuf.Reset()
	c.linkHref = ""
	c.inLink = false
	switch {
	case href == "" && label == "":
		return
	case href == "":
		c.out.WriteString(label)
	case label == "":
		c.out.WriteString(href)
	default:
		escapedLabel := strings.NewReplacer("[", `\[`, "]", `\]`).Replace(label)
		c.out.WriteString("[" + escapedLabel + "](" + escapeMarkdownLinkDest(href) + ")")
	}
}

// closeLink ends an open link, so a block element can start.
func (c *htmlConverter) closeLink() {
	if c.inLink {
		c.flushLink()
	}
}

// headingLevel returns the level of an h1 to h6 tag, or 0 for another tag.
func headingLevel(tag string) int {
	if len(tag) != 2 || tag[0] != 'h' || tag[1] < '1' || tag[1] > '6' {
		return 0
	}
	return int(tag[1] - '0')
}

// writeCollapsedText appends text with each run of white space as one space.
func writeCollapsedText(dst *strings.Builder, decoded string) {
	if decoded == "" {
		return
	}
	var collapsed strings.Builder
	collapsed.Grow(len(decoded))
	prevSpace := false
	for _, r := range decoded {
		if isHTMLSpace(r) {
			if !prevSpace {
				collapsed.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		collapsed.WriteRune(r)
	}
	chunk := collapsed.String()
	if chunk == " " {
		cur := dst.String()
		if cur == "" || strings.HasSuffix(cur, "\n") || strings.HasSuffix(cur, " ") {
			return
		}
		dst.WriteByte(' ')
		return
	}
	cur := dst.String()
	if strings.HasPrefix(chunk, " ") && (cur == "" || strings.HasSuffix(cur, "\n") || strings.HasSuffix(cur, " ")) {
		chunk = chunk[1:]
	}
	dst.WriteString(chunk)
}

// minMainText is how much text the main part of a page has at least. With less
// the page fills it with a script, or marks another part.
const minMainText = 200

// PageToMarkdown converts the part a page marks as its main content, and all of
// a page that marks none. Menus and footers would come first, and take the room
// of the text.
func PageToMarkdown(ctx context.Context, page, address string) (string, error) {
	baseURL := pageBase(page, address)
	if part := mainPart(page); part != "" {
		md, err := HTMLToMarkdown(ctx, part, baseURL)
		if err != nil || len(md) >= minMainText {
			return md + "\n\n[only the main part of the page: its menus, header and footer are left out]", err
		}
	}
	return HTMLToMarkdown(ctx, page, baseURL)
}

// pageBase returns the address that the relative links of a page begin at: that of
// its <base>, or its own.
func pageBase(page, address string) string {
	for pos := 0; pos < len(page); {
		tok, next := nextHTMLToken(page, pos)
		switch {
		case tok.kind != htmlTokOpen:
		case tok.tag == "body":
			return address
		case tok.tag == "base" && tok.attrs["href"] != "":
			return cmp.Or(resolveSafeHref(html.UnescapeString(tok.attrs["href"]), parseHTMLBaseURL(address)), address)
		}
		pos = next
	}
	return address
}

// mainPart returns what is inside the first <main> of a page or its first
// element with role="main", or "".
func mainPart(page string) string {
	tag, start, depth := "", 0, 0
	for pos := 0; pos < len(page); {
		tok, next := nextHTMLToken(page, pos)
		switch {
		case tag == "" && tok.kind == htmlTokOpen && !tok.selfClosing && (tok.tag == "main" || strings.EqualFold(tok.attrs["role"], "main")):
			tag, start, depth = tok.tag, next, 1
		case tag == "" || tok.tag != tag:
		case tok.kind == htmlTokOpen && !tok.selfClosing:
			depth++
		case tok.kind == htmlTokClose:
			if depth--; depth == 0 {
				return page[start:pos]
			}
		}
		pos = next
	}
	return ""
}

func nextHTMLToken(src string, pos int) (htmlToken, int) {
	if src[pos] != '<' {
		next := strings.IndexByte(src[pos:], '<')
		if next < 0 {
			return htmlToken{kind: htmlTokText, text: src[pos:]}, len(src)
		}
		return htmlToken{kind: htmlTokText, text: src[pos : pos+next]}, pos + next
	}

	rest := src[pos:]
	// HTML comment: <!-- ... -->
	if strings.HasPrefix(rest, "<!--") {
		end := strings.Index(rest[4:], "-->")
		if end < 0 {
			return htmlToken{kind: htmlTokText}, len(src)
		}
		return htmlToken{kind: htmlTokText}, pos + 4 + end + 3
	}
	// CDATA section: <![CDATA[ ... ]]>
	if len(rest) >= 9 && strings.EqualFold(rest[:9], "<![cdata[") {
		end := strings.Index(rest[9:], "]]>")
		if end < 0 {
			return htmlToken{kind: htmlTokText, text: html.EscapeString(rest[9:])}, len(src)
		}
		return htmlToken{kind: htmlTokText, text: html.EscapeString(rest[9 : 9+end])}, pos + 9 + end + 3
	}
	// DOCTYPE, declaration, or XML processing instruction.
	if strings.HasPrefix(rest, "<!") || strings.HasPrefix(rest, "<?") {
		end := scanTagEnd(src, pos+2)
		return htmlToken{kind: htmlTokText}, end
	}

	// Closing tag: </tag ...>
	if strings.HasPrefix(rest, "</") {
		nameStart := pos + 2
		for nameStart < len(src) && isHTMLSpace(rune(src[nameStart])) {
			nameStart++
		}
		nameEnd := nameStart
		for nameEnd < len(src) && isTagNameByte(src[nameEnd], nameEnd == nameStart) {
			nameEnd++
		}
		if nameEnd == nameStart {
			return htmlToken{kind: htmlTokText, text: "<"}, pos + 1
		}
		tag := strings.ToLower(src[nameStart:nameEnd])
		end := scanTagEnd(src, nameEnd)
		return htmlToken{kind: htmlTokClose, tag: tag}, end
	}

	// Opening tag: <tag attr="val">
	if pos+1 >= len(src) || !isTagNameByte(src[pos+1], true) {
		return htmlToken{kind: htmlTokText, text: "<"}, pos + 1
	}
	nameEnd := pos + 1
	for nameEnd < len(src) && isTagNameByte(src[nameEnd], false) {
		nameEnd++
	}
	tag := strings.ToLower(src[pos+1 : nameEnd])
	attrs, selfClosing, end := parseTagAttributes(src, nameEnd)

	// HTML raw-text elements (<script>, <style>) consume everything up to their
	// matching closing tag without interpreting inner '<' as child tags.
	if !selfClosing && (tag == "script" || tag == "style") {
		afterClose := skipRawTextElement(src, end, tag)
		return htmlToken{kind: htmlTokText}, afterClose
	}
	return htmlToken{
		kind:        htmlTokOpen,
		tag:         tag,
		attrs:       attrs,
		selfClosing: selfClosing,
	}, end
}

func scanTagEnd(src string, i int) int {
	var quote byte
	for i < len(src) {
		ch := src[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			i++
			continue
		}
		if ch == '>' {
			return i + 1
		}
		i++
	}
	return len(src)
}

// parseTagAttributes reads the attributes of a tag from i up to its closing
// '>'. It keeps the attributes kode reads, reports whether a '/' closes the
// tag, and returns the position after the tag.
func parseTagAttributes(src string, i int) (map[string]string, bool, int) {
	var attrs map[string]string
	for i < len(src) {
		var end, closes bool
		i, end, closes = scanTagGap(src, i)
		if end {
			return attrs, closes, i
		}
		key, at := parseTagAttributeName(src, i)
		val, next := parseTagAttributeValue(src, at)
		if isKeptHTMLAttr(key) {
			attrs = storeHTMLAttr(attrs, key, val)
		}
		i = next
	}
	return attrs, false, len(src)
}

// skipHTMLSpace returns the position after a run of HTML white space.
func skipHTMLSpace(src string, i int) int {
	for i < len(src) && isHTMLSpace(rune(src[i])) {
		i++
	}
	return i
}

// scanTagGap skips what is not an attribute name: white space, a stray '=' and
// a '/' that does not close the tag. It stops at a name, or reports end once
// the tag's '>' is passed, telling whether a '/' closed it.
func scanTagGap(src string, i int) (next int, end, selfClosing bool) {
	for i < len(src) {
		switch {
		case isHTMLSpace(rune(src[i])):
			i++
		case src[i] == '>':
			return i + 1, true, false
		case src[i] == '/':
			after := skipHTMLSpace(src, i+1)
			if after < len(src) && src[after] == '>' {
				return after + 1, true, true
			}
			i = after
		case src[i] == '=':
			i++
		default:
			return i, false, false
		}
	}
	return len(src), true, false
}

// parseTagAttributeName reads the attribute name at i in lower case and returns
// the position after it.
func parseTagAttributeName(src string, i int) (name string, next int) {
	start := i
	for i < len(src) && !isHTMLSpace(rune(src[i])) && src[i] != '=' && src[i] != '>' && src[i] != '/' {
		i++
	}
	return strings.ToLower(src[start:i]), i
}

// parseTagAttributeValue reads an attribute value from the position after its
// name: quoted or bare after an '=', and empty when no '=' follows.
func parseTagAttributeValue(src string, i int) (val string, next int) {
	i = skipHTMLSpace(src, i)
	if i >= len(src) || src[i] != '=' {
		return "", i
	}
	i = skipHTMLSpace(src, i+1)
	if i < len(src) && (src[i] == '"' || src[i] == '\'') {
		quote := src[i]
		start := i + 1
		end := strings.IndexByte(src[start:], quote)
		if end < 0 {
			return src[start:], len(src)
		}
		return src[start : start+end], start + end + 1
	}
	start := i
	for i < len(src) && !isHTMLSpace(rune(src[i])) && src[i] != '>' {
		i++
	}
	return src[start:i], i
}

// isKeptHTMLAttr reports whether kode reads an attribute of this name.
func isKeptHTMLAttr(key string) bool {
	switch key {
	case "href", "class", "alt", "role":
		return true
	default:
		return false
	}
}

// storeHTMLAttr records an attribute kode reads, starting the map at the first.
func storeHTMLAttr(attrs map[string]string, key, val string) map[string]string {
	if attrs == nil {
		attrs = make(map[string]string, 2)
	}
	attrs[key] = val
	return attrs
}

func skipRawTextElement(src string, i int, tag string) int {
	needleLen := 2 + len(tag) // "</script" or "</style"
	for i < len(src) {
		lt := strings.IndexByte(src[i:], '<')
		if lt < 0 {
			return len(src)
		}
		cand := i + lt
		if cand+needleLen <= len(src) && src[cand+1] == '/' && strings.EqualFold(src[cand+2:cand+needleLen], tag) {
			after := cand + needleLen
			if after == len(src) {
				return len(src)
			}
			ch := src[after]
			if ch == '>' || ch == '/' || isHTMLSpace(rune(ch)) {
				return scanTagEnd(src, after)
			}
		}
		i = cand + 1
	}
	return len(src)
}

func isTagNameByte(b byte, first bool) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
		return true
	}
	if first {
		return false
	}
	return (b >= '0' && b <= '9') || b == '-' || b == ':' || b == '_'
}

func isHTMLSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	default:
		return false
	}
}

func isSuppressedTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "iframe", "template", "object", "canvas", "audio", "video":
		return true
	default:
		return false
	}
}

func isVoidHTMLTag(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func extractCodeLanguage(classAttr string) string {
	for tok := range strings.FieldsSeq(classAttr) {
		lower := strings.ToLower(tok)
		for _, pfx := range []string{"language-", "lang-"} {
			if rest, ok := strings.CutPrefix(lower, pfx); ok && rest != "" {
				return sanitizeFenceLang(rest)
			}
		}
	}
	return ""
}

func sanitizeFenceLang(lang string) string {
	var b strings.Builder
	for i := 0; i < len(lang) && b.Len() < 24; i++ {
		ch := lang[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '+' || ch == '-' || ch == '_' || ch == '#' {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func inlineBacktickFence(code string) string {
	maxRun, cur := 0, 0
	for i := 0; i < len(code); i++ {
		if code[i] == '`' {
			cur++
			maxRun = max(maxRun, cur)
		} else {
			cur = 0
		}
	}
	return strings.Repeat("`", maxRun+1)
}

func resolveSafeHref(rawHref string, base *url.URL) string {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	lower := strings.ToLower(trimmed)
	for _, bad := range []string{"javascript:", "vbscript:", "data:", "file:", "blob:"} {
		if strings.HasPrefix(lower, bad) {
			return ""
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	u.User = nil
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "https" || scheme == "http" || scheme == "mailto":
		return u.String()
	case scheme == "" && strings.HasPrefix(trimmed, "#"):
		return trimmed
	default:
		return ""
	}
}

func escapeMarkdownLinkDest(href string) string {
	return strings.NewReplacer("(", "%28", ")", "%29", " ", "%20").Replace(href)
}

func cleanMarkdownLines(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	lines := strings.Split(raw, "\n")
	var out strings.Builder
	blankRun := 0
	inFence := false
	fencePrefix := ""
	for _, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmedLeft, "```") {
			ticks := 0
			for ticks < len(trimmedLeft) && trimmedLeft[ticks] == '`' {
				ticks++
			}
			marker := trimmedLeft[:ticks]
			if !inFence {
				inFence = true
				fencePrefix = marker
			} else if ticks >= len(fencePrefix) && strings.TrimSpace(trimmedLeft[ticks:]) == "" {
				inFence = false
				fencePrefix = ""
			}
		}
		if !inFence {
			line = strings.TrimRight(line, " \t")
			if strings.TrimSpace(line) == "" {
				blankRun++
				if blankRun <= 1 && out.Len() > 0 {
					out.WriteByte('\n')
				}
				continue
			}
		}
		blankRun = 0
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return strings.TrimSpace(out.String())
}
