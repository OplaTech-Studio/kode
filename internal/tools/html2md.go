package tools

import (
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
	var baseURL *url.URL
	if strings.TrimSpace(rawBaseURL) != "" {
		if parsed, err := url.Parse(strings.TrimSpace(rawBaseURL)); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			parsed.User = nil
			baseURL = parsed
		}
	}

	var (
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

		lists       []htmlListFrame
		blockquote  int
		inTableCell bool
		rowHasCell  bool
	)

	target := func() *strings.Builder {
		if inLink {
			return &linkBuf
		}
		return &out
	}

	// A link's label stays on one line: a space keeps its blocks apart.
	mayBreak := func() bool {
		if inLink {
			linkBuf.WriteByte(' ')
		}
		return inPre == 0 && !inLink
	}

	ensureNewline := func() {
		if !mayBreak() {
			return
		}
		s := out.String()
		if s == "" || strings.HasSuffix(s, "\n") {
			return
		}
		out.WriteByte('\n')
	}

	ensureBlankLine := func() {
		if !mayBreak() {
			return
		}
		s := out.String()
		if s == "" {
			return
		}
		trimmed := strings.TrimRight(s, " \t")
		if trimmed == "" {
			out.Reset()
			return
		}
		if strings.HasSuffix(trimmed, "\n\n") {
			return
		}
		if strings.HasSuffix(trimmed, "\n") {
			out.WriteByte('\n')
			return
		}
		out.WriteString("\n\n")
	}

	flushInlineCode := func() {
		raw := strings.Join(strings.Fields(codeBuf.String()), " ")
		codeBuf.Reset()
		if raw == "" {
			return
		}
		fence := inlineBacktickFence(raw)
		dst := target()
		if strings.HasPrefix(raw, "`") || strings.HasSuffix(raw, "`") {
			dst.WriteString(fence + " " + raw + " " + fence)
		} else {
			dst.WriteString(fence + raw + fence)
		}
	}

	flushPre := func() {
		text := strings.ReplaceAll(preBuf.String(), "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
		text = strings.Trim(text, "\n")
		lang := sanitizeFenceLang(preLang)
		preBuf.Reset()
		preLang = ""
		ensureBlankLine()
		fence := textutil.CodeFence(text)
		out.WriteString(fence + lang + "\n" + text + "\n" + fence + "\n\n")
	}

	flushLink := func() {
		label := strings.TrimSpace(strings.Join(strings.Fields(linkBuf.String()), " "))
		href := resolveSafeHref(linkHref, baseURL)
		linkBuf.Reset()
		linkHref = ""
		inLink = false

		switch {
		case href == "" && label == "":
			return
		case href == "":
			out.WriteString(label)
		case label == "":
			out.WriteString(href)
		default:
			escapedLabel := strings.NewReplacer("[", `\[`, "]", `\]`).Replace(label)
			out.WriteString("[" + escapedLabel + "](" + escapeMarkdownLinkDest(href) + ")")
		}
	}

	pos := 0
	truncated := false
	for tokens := 0; pos < len(rawHTML); tokens++ {
		if tokens%htmlCtxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		if out.Len()+linkBuf.Len()+preBuf.Len()+codeBuf.Len() > maxHTMLMarkdownBytes {
			truncated = true
			break
		}
		var tok htmlToken
		tok, pos = nextHTMLToken(rawHTML, pos)

		if suppressSum > 0 {
			switch tok.kind {
			case htmlTokOpen:
				if !tok.selfClosing && !isVoidHTMLTag(tok.tag) && isSuppressedTag(tok.tag) {
					suppressed[tok.tag]++
					suppressSum++
				}
			case htmlTokClose:
				if count := suppressed[tok.tag]; count > 0 {
					suppressed[tok.tag] = count - 1
					suppressSum--
				}
			}
			continue
		}

		switch tok.kind {
		case htmlTokText:
			if tok.text == "" {
				continue
			}
			decoded := html.UnescapeString(tok.text)
			switch {
			case inPre > 0:
				preBuf.WriteString(decoded)
			case inCode > 0:
				codeBuf.WriteString(decoded)
			default:
				writeCollapsedText(target(), decoded)
			}

		case htmlTokOpen:
			if isSuppressedTag(tok.tag) {
				if !tok.selfClosing && !isVoidHTMLTag(tok.tag) {
					if suppressed == nil {
						suppressed = make(map[string]int, 4)
					}
					suppressed[tok.tag]++
					suppressSum++
				}
				continue
			}

			if inPre > 0 {
				switch tok.tag {
				case "pre":
					if !tok.selfClosing {
						inPre++
					}
				case "code":
					if preLang == "" {
						preLang = extractCodeLanguage(tok.attrs["class"])
					}
				case "br":
					preBuf.WriteByte('\n')
				}
				continue
			}

			switch tok.tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
				if inLink {
					flushLink()
				}
				ensureBlankLine()
				level := int(tok.tag[1] - '0')
				out.WriteString(strings.Repeat("#", level) + " ")
			case "p", "div", "section", "article", "main", "header", "footer", "nav", "aside", "title", "dl", "figure", "figcaption":
				ensureBlankLine()
			case "dt", "dd":
				ensureNewline()
			case "blockquote":
				if !tok.selfClosing {
					blockquote++
				}
				ensureBlankLine()
				out.WriteString(strings.Repeat("> ", min(max(1, blockquote), maxHTMLNestDepth)))
			case "br":
				if inCode > 0 {
					codeBuf.WriteByte(' ')
				} else if inLink {
					linkBuf.WriteByte(' ')
				} else {
					out.WriteByte('\n')
				}
			case "hr":
				if inLink {
					flushLink()
				}
				ensureBlankLine()
				out.WriteString("---\n\n")
			case "pre":
				if inCode > 0 {
					flushInlineCode()
					inCode = 0
				}
				if inLink {
					flushLink()
				}
				if !tok.selfClosing {
					inPre = 1
					preLang = extractCodeLanguage(tok.attrs["class"])
				}
			case "code":
				if !tok.selfClosing {
					inCode++
				}
			case "a":
				if inLink {
					flushLink()
				}
				if !tok.selfClosing {
					inLink = true
					linkHref = html.UnescapeString(tok.attrs["href"])
				}
			case "ul":
				if !tok.selfClosing {
					if len(lists) == 0 {
						ensureBlankLine()
					} else {
						ensureNewline()
					}
					lists = append(lists, htmlListFrame{ordered: false})
				}
			case "ol":
				if !tok.selfClosing {
					if len(lists) == 0 {
						ensureBlankLine()
					} else {
						ensureNewline()
					}
					lists = append(lists, htmlListFrame{ordered: true})
				}
			case "li":
				if inLink {
					flushLink()
				}
				ensureNewline()
				indent := strings.Repeat("  ", min(max(0, len(lists)-1), maxHTMLNestDepth))
				if len(lists) > 0 && lists[len(lists)-1].ordered {
					lists[len(lists)-1].index++
					_, _ = fmt.Fprintf(&out, "%s%d. ", indent, lists[len(lists)-1].index)
				} else {
					out.WriteString(indent + "- ")
				}
			case "table":
				ensureBlankLine()
			case "tr":
				ensureNewline()
				rowHasCell = false
			case "td", "th":
				if rowHasCell {
					target().WriteString(" | ")
				}
				rowHasCell = true
				inTableCell = true
			case "img":
				alt := strings.TrimSpace(html.UnescapeString(tok.attrs["alt"]))
				if alt != "" {
					writeCollapsedText(target(), "[image: "+alt+"]")
				}
			}

		case htmlTokClose:
			if inPre > 0 {
				if tok.tag == "pre" {
					inPre--
					if inPre == 0 {
						flushPre()
					}
				}
				continue
			}

			switch tok.tag {
			case "code":
				if inCode > 0 {
					inCode--
					if inCode == 0 {
						flushInlineCode()
					}
				}
			case "a":
				if inLink {
					if inCode > 0 {
						inCode = 0
						flushInlineCode()
					}
					flushLink()
				}
			case "h1", "h2", "h3", "h4", "h5", "h6":
				if inLink {
					flushLink()
				}
				ensureBlankLine()
			case "p", "div", "section", "article", "main", "header", "footer", "nav", "aside", "title", "table", "dl", "figure", "figcaption":
				ensureBlankLine()
			case "blockquote":
				if blockquote > 0 {
					blockquote--
				}
				ensureBlankLine()
			case "ul", "ol":
				if len(lists) > 0 {
					lists = lists[:len(lists)-1]
				}
				if len(lists) == 0 {
					ensureBlankLine()
				} else {
					ensureNewline()
				}
			case "li", "tr", "dt", "dd":
				inTableCell = false
				ensureNewline()
			case "td", "th":
				_ = inTableCell
				inTableCell = false
			}
		}
	}

	if inCode > 0 {
		flushInlineCode()
	}
	if inLink {
		flushLink()
	}
	if inPre > 0 {
		flushPre()
	}

	md := cleanMarkdownLines(out.String())
	if truncated || len(md) > maxHTMLMarkdownBytes {
		md = strings.ToValidUTF8(md[:min(len(md), maxHTMLMarkdownBytes)], "")
		md += "\n\n" + htmlTruncationNote
	}
	return md, nil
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
func PageToMarkdown(ctx context.Context, page, baseURL string) (string, error) {
	if part := mainPart(page); part != "" {
		md, err := HTMLToMarkdown(ctx, part, baseURL)
		if err != nil || len(md) >= minMainText {
			return md + "\n\n[only the main part of the page: its menus, header and footer are left out]", err
		}
	}
	return HTMLToMarkdown(ctx, page, baseURL)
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

func parseTagAttributes(src string, i int) (attrs map[string]string, selfClosing bool, nextPos int) {
	for i < len(src) {
		for i < len(src) && isHTMLSpace(rune(src[i])) {
			i++
		}
		if i >= len(src) {
			return attrs, selfClosing, len(src)
		}
		if src[i] == '>' {
			return attrs, selfClosing, i + 1
		}
		if src[i] == '/' {
			i++
			for i < len(src) && isHTMLSpace(rune(src[i])) {
				i++
			}
			if i < len(src) && src[i] == '>' {
				return attrs, true, i + 1
			}
			continue
		}

		// Attribute name.
		kStart := i
		for i < len(src) && !isHTMLSpace(rune(src[i])) && src[i] != '=' && src[i] != '>' && src[i] != '/' {
			i++
		}
		if i == kStart {
			i++
			continue
		}
		key := strings.ToLower(src[kStart:i])

		for i < len(src) && isHTMLSpace(rune(src[i])) {
			i++
		}
		val := ""
		if i < len(src) && src[i] == '=' {
			i++
			for i < len(src) && isHTMLSpace(rune(src[i])) {
				i++
			}
			if i < len(src) && (src[i] == '"' || src[i] == '\'') {
				q := src[i]
				i++
				vStart := i
				for i < len(src) && src[i] != q {
					i++
				}
				val = src[vStart:i]
				if i < len(src) {
					i++
				}
			} else {
				vStart := i
				for i < len(src) && !isHTMLSpace(rune(src[i])) && src[i] != '>' {
					i++
				}
				val = src[vStart:i]
			}
		}
		switch key {
		case "href", "class", "alt", "role":
			if attrs == nil {
				attrs = make(map[string]string, 2)
			}
			attrs[key] = val
		}
	}
	return attrs, selfClosing, len(src)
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
