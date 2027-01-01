package codeindex

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	maxSignatureBytes = 160
	maxChunkLines     = 70
	chunkOverlapLines = 5
)

var sqlDDLPattern = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?(?:UNIQUE\s+)?(?:MATERIALIZED\s+)?(TABLE|VIEW|INDEX|FUNCTION|PROCEDURE|TRIGGER|TYPE)\s+(?:IF\s+NOT\s+EXISTS\s+)?((?:"[^"]*"|` + "`[^`]*`" + `|[A-Za-z0-9_.]+)+)`)

// SymbolOutline describes a top-level or member code declaration extracted from AST.
type SymbolOutline struct {
	Name      string
	Kind      string
	Receiver  string
	Signature string
	StartLine int
	EndLine   int
	TopLevel  bool
}

// ASTChunk is a bounded, syntax-aligned code slice stored in SQLite FTS5 and optionally embedded.
type ASTChunk struct {
	ChunkIndex    int
	SymbolName    string
	SymbolKind    string
	StartLine     int
	EndLine       int
	Content       string
	ContentSHA256 string
}

// ParsedFile holds extracted symbols and chunks for a single source file.
type ParsedFile struct {
	RelPath   string
	Language  string
	LineCount int
	Symbols   []SymbolOutline
	Chunks    []ASTChunk
}

// ParseFile parses src according to relPath's language grammar (native C go-tree-sitter
// when built with CGo, pure-Go fallback when CGO_ENABLED=0 or the language has no
// grammar here) and produces both a
// token-minimal SymbolOutline list and syntax-aligned ASTChunks.
// selfExecutable is the kode that parses a large file with OutlineSubcommand,
// within limits; without one the file is parsed here.
func ParseFile(ctx context.Context, selfExecutable, relPath string, src []byte) (ParsedFile, error) {
	if err := ctx.Err(); err != nil {
		return ParsedFile{}, err
	}

	lang := DetectLanguage(relPath)
	normText := strings.ReplaceAll(string(src), "\r\n", "\n")
	lines := splitSourceLines(normText)

	var symbols []SymbolOutline
	switch {
	case lang == "sql" && len(lines) > 0:
		symbols = normalizeSymbols(extractSQLStatements(lines), len(lines))
	case lang != "text" && len(lines) > 0:
		extracted, err := extractWithinLimits(ctx, selfExecutable, lang, []byte(normText))
		if err != nil {
			return ParsedFile{}, err
		}
		symbols = normalizeSymbols(extracted, len(lines))
	case strings.HasSuffix(strings.ToLower(relPath), ".md"):
		symbols = extractMarkdownHeadings(lines)
	}

	// Chunks are embedded and uploaded one by one, so secrets that take more
	// than one line are redacted before the text is cut. An accent that is a letter of its
	// own, as in text out of macOS, would end a word of the index.
	chunks := buildChunksFromSymbols(splitSourceLines(norm.NFC.String(memory.RedactAcrossLines(normText))), symbols)

	return ParsedFile{
		RelPath:   relPath,
		Language:  lang,
		LineCount: len(lines),
		Symbols:   symbols,
		Chunks:    chunks,
	}, nil
}

// FormatOutline renders a compact 1-line-per-symbol outline typically >85-93% smaller than full source.
func FormatOutline(displayPath string, parsed ParsedFile) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "outline: %s (%s, %d lines, %d symbols)",
		displayPath, parsed.Language, parsed.LineCount, len(parsed.Symbols))

	if len(parsed.Symbols) == 0 {
		b.WriteString("\n  (no declarations extracted; use read_file with start_line/end_line)")
		return b.String()
	}

	for _, sym := range parsed.Symbols {
		indent := "  "
		if !sym.TopLevel {
			indent = "    "
		}
		lineSpan := fmt.Sprintf("L%d-%d", sym.StartLine, sym.EndLine)
		if sym.StartLine == sym.EndLine {
			lineSpan = fmt.Sprintf("L%d", sym.StartLine)
		}
		sig := sym.Signature
		if sig == "" {
			if sym.Receiver != "" {
				sig = fmt.Sprintf("%s (%s) %s", sym.Kind, sym.Receiver, sym.Name)
			} else {
				sig = fmt.Sprintf("%s %s", sym.Kind, sym.Name)
			}
		}
		_, _ = fmt.Fprintf(&b, "\n%s%-9s %s", indent, lineSpan, sig)
	}
	return b.String()
}

func splitSourceLines(norm string) []string {
	if norm == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(norm, "\n")
	return strings.Split(trimmed, "\n")
}

func normalizeSymbols(in []SymbolOutline, totalLines int) []SymbolOutline {
	if len(in) == 0 || totalLines <= 0 {
		return nil
	}
	out := make([]SymbolOutline, 0, len(in))
	for _, s := range in {
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" {
			continue
		}
		s.StartLine = max(1, min(s.StartLine, totalLines))
		s.EndLine = max(s.StartLine, min(s.EndLine, totalLines))
		s.Signature = cleanOneLineSignature(s.Signature)
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b SymbolOutline) int {
		if a.StartLine != b.StartLine {
			return cmp.Compare(a.StartLine, b.StartLine)
		}
		return cmp.Compare(a.EndLine, b.EndLine)
	})
	return out
}

func cleanOneLineSignature(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	collapsed = strings.TrimSpace(strings.TrimSuffix(collapsed, "{"))
	collapsed = strings.TrimSpace(collapsed)
	if len(collapsed) <= maxSignatureBytes {
		return collapsed
	}
	return strings.TrimSpace(textutil.TruncateUTF8(collapsed, maxSignatureBytes)) + "..."
}

func extractMarkdownHeadings(lines []string) []SymbolOutline {
	var out []SymbolOutline
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes > 3 || hashes >= len(trimmed) || trimmed[hashes] != ' ' {
			continue
		}
		title := strings.TrimSpace(trimmed[hashes:])
		if title == "" {
			continue
		}
		out = append(out, SymbolOutline{
			Name:      title,
			Kind:      "heading",
			Signature: cleanOneLineSignature(trimmed),
			StartLine: idx + 1,
			EndLine:   idx + 1,
			TopLevel:  hashes <= 2,
		})
	}
	for i := range out {
		if i+1 < len(out) {
			out[i].EndLine = max(out[i].StartLine, out[i+1].StartLine-1)
		} else {
			out[i].EndLine = max(out[i].StartLine, len(lines))
		}
	}
	return out
}

func parseSQLDDLHeader(stmtText string) (kind string, name string) {
	m := sqlDDLPattern.FindStringSubmatch(stmtText)
	if len(m) != 3 {
		return "", ""
	}
	rawKind := strings.ToLower(m[1])
	switch rawKind {
	case "function", "procedure":
		kind = "func"
	default:
		kind = rawKind
	}
	name = strings.NewReplacer("`", "", `"`, "").Replace(m[2])
	return kind, name
}

// extractSQLStatements splits SQL text on statement-terminating semicolons outside
// string literals and comments, extracting DDL declarations with exact line spans.
func extractSQLStatements(lines []string) []SymbolOutline {
	var s sqlScanner
	for idx, line := range lines {
		lineNo := idx + 1
		if s.stmtStartLine == 0 && strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "--") {
			s.stmtStartLine = lineNo
		}
		s.scanLine(line, lineNo)
	}
	if s.stmtStartLine > 0 {
		s.flush(len(lines))
	}
	return s.out
}

// sqlScanner reads SQL text statement by statement, tracking whether it is
// inside a string literal or a block comment and buffering the statement it is
// in.
type sqlScanner struct {
	out            []SymbolOutline
	stmtBuf        strings.Builder
	stmtStartLine  int
	inSingle       bool
	inDouble       bool
	inBlockComment bool
}

// scanLine runs one line through the scanner and closes the line in the
// statement buffer while a statement is open.
func (s *sqlScanner) scanLine(line string, lineNo int) {
	for i := 0; i < len(line); {
		advance, stop := s.step(line, i, lineNo)
		if stop {
			break
		}
		i += advance
	}
	if s.stmtStartLine > 0 {
		s.stmtBuf.WriteByte('\n')
	}
}

// step takes the byte at i: advance is how many bytes the scan moves on (two
// after a comment delimiter), and stop says the rest of the line is a --
// comment.
func (s *sqlScanner) step(line string, i, lineNo int) (advance int, stop bool) {
	if s.inBlockComment {
		return s.stepBlockComment(line, i)
	}
	return s.stepCode(line, i, lineNo)
}

// stepBlockComment swallows what is inside /* ... */ until the closing */.
func (s *sqlScanner) stepBlockComment(line string, i int) (advance int, stop bool) {
	if line[i] == '*' && byteAfter(line, i) == '/' {
		s.inBlockComment = false
		return 2, false
	}
	return 1, false
}

func (s *sqlScanner) stepCode(line string, i, lineNo int) (advance int, stop bool) {
	ch := line[i]
	if !s.inSingle && !s.inDouble {
		if handled, advance, stop := s.openComment(ch, byteAfter(line, i)); handled {
			return advance, stop
		}
	}
	if s.toggleQuote(ch) {
		return 1, false
	}
	if ch == ';' && !s.inSingle && !s.inDouble {
		s.flush(lineNo)
		return 1, false
	}
	s.appendChar(lineNo, ch)
	return 1, false
}

// openComment takes the comment delimiters that count only outside quotes: a
// -- comment runs to the end of the line (stop), and /* moves the scan two
// bytes on into a block comment. handled is false when ch opens no comment.
func (s *sqlScanner) openComment(ch, next byte) (handled bool, advance int, stop bool) {
	switch {
	case ch == '-' && next == '-':
		return true, 0, true
	case ch == '/' && next == '*':
		s.inBlockComment = true
		return true, 2, false
	}
	return false, 0, false
}

// toggleQuote opens or closes a quoted string when ch is a quote the current
// state accepts, keeping the quote in the statement.
func (s *sqlScanner) toggleQuote(ch byte) bool {
	switch {
	case ch == '\'' && !s.inDouble:
		s.inSingle = !s.inSingle
	case ch == '"' && !s.inSingle:
		s.inDouble = !s.inDouble
	default:
		return false
	}
	s.stmtBuf.WriteByte(ch)
	return true
}

// appendChar records the line the statement opens on and keeps the byte.
func (s *sqlScanner) appendChar(lineNo int, ch byte) {
	if s.stmtStartLine == 0 && ch != ' ' && ch != '\t' {
		s.stmtStartLine = lineNo
	}
	s.stmtBuf.WriteByte(ch)
}

// flush closes the statement buffered so far, which ends at endLine.
func (s *sqlScanner) flush(endLine int) {
	raw := strings.TrimSpace(s.stmtBuf.String())
	s.stmtBuf.Reset()
	start := s.stmtStartLine
	s.stmtStartLine = 0
	if raw == "" || start <= 0 {
		return
	}
	kind, name := parseSQLDDLHeader(raw)
	if name == "" {
		return
	}
	s.out = append(s.out, sqlStatementSymbol(raw, kind, name, start, endLine))
}

// sqlStatementSymbol describes the DDL statement that the raw text starts.
func sqlStatementSymbol(raw, kind, name string, start, endLine int) SymbolOutline {
	firstLine := raw
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	return SymbolOutline{
		Name:      name,
		Kind:      kind,
		Signature: cleanOneLineSignature(strings.TrimSuffix(strings.TrimSpace(firstLine), "(")),
		StartLine: start,
		EndLine:   max(start, endLine),
		TopLevel:  true,
	}
}

// byteAfter is the byte that follows i in line, and 0 at the end of it.
func byteAfter(line string, i int) byte {
	if i+1 < len(line) {
		return line[i+1]
	}
	return 0
}

func buildChunksFromSymbols(lines []string, symbols []SymbolOutline) []ASTChunk {
	total := len(lines)
	if total == 0 {
		return nil
	}

	b := chunkBuilder{lines: lines}
	topSpans := topLevelSpans(symbols)
	if len(topSpans) == 0 {
		b.window(1, total, chunkLabel{})
		return b.chunks
	}

	cursor := 1
	for _, sp := range topSpans {
		if cursor < sp.StartLine {
			b.window(cursor, sp.StartLine-1, chunkLabel{})
		}
		b.appendSpan(symbols, sp)
		cursor = sp.EndLine + 1
	}
	if cursor <= total {
		b.window(cursor, total, chunkLabel{})
	}
	return b.chunks
}

// topLevelSpans keeps the top-level symbols of one file in line order, skipping
// the ones that overlap the span before them so lines are never duplicated
// unnecessarily.
func topLevelSpans(symbols []SymbolOutline) []SymbolOutline {
	var out []SymbolOutline
	for _, s := range symbols {
		if !s.TopLevel {
			continue
		}
		if n := len(out); n > 0 && s.StartLine <= out[n-1].EndLine {
			continue
		}
		out = append(out, s)
	}
	return out
}

// chunkLabel names what a chunk belongs to: the label of the declaration it
// sits in, or the Type.method of the member it holds. The zero label is the
// lines that belong to no declaration.
type chunkLabel struct {
	name string
	kind string
}

func spanLabel(sp SymbolOutline) chunkLabel {
	label := sp.Name
	if sp.Receiver != "" && !strings.Contains(label, sp.Receiver) {
		label = sp.Receiver + "." + sp.Name
	}
	return chunkLabel{name: label, kind: sp.Kind}
}

func memberChunkLabel(m SymbolOutline) chunkLabel {
	return chunkLabel{name: memberLabel(m), kind: m.Kind}
}

// chunkBuilder cuts the lines of one file into bounded, overlapping windows and
// collects them as chunks, numbered as they are added.
type chunkBuilder struct {
	lines  []string
	chunks []ASTChunk
}

// window adds the chunks of startLine..endLine under label. Blank lines at
// either edge fall outside the window.
func (b *chunkBuilder) window(startLine, endLine int, label chunkLabel) {
	if startLine < 1 || endLine > len(b.lines) {
		return
	}
	for startLine <= endLine && strings.TrimSpace(b.lines[startLine-1]) == "" {
		startLine++
	}
	for endLine >= startLine && strings.TrimSpace(b.lines[endLine-1]) == "" {
		endLine--
	}
	for cur := startLine; cur <= endLine; {
		winEnd := min(endLine, cur+maxChunkLines-1)
		b.addWindow(cur, winEnd, label)
		if winEnd == endLine {
			break
		}
		cur = max(cur+1, winEnd-chunkOverlapLines+1)
	}
}

// addWindow appends the chunk of one window of lines. A span of only closing
// braces or blank lines carries nothing to find and is left out.
func (b *chunkBuilder) addWindow(startLine, endLine int, label chunkLabel) {
	body := strings.Join(b.lines[startLine-1:endLine], "\n")
	if !strings.ContainsFunc(body, isWordRune) {
		return
	}
	sum := sha256.Sum256([]byte(body))
	b.chunks = append(b.chunks, ASTChunk{
		ChunkIndex:    len(b.chunks),
		SymbolName:    label.name,
		SymbolKind:    label.kind,
		StartLine:     startLine,
		EndLine:       endLine,
		Content:       body,
		ContentSHA256: hex.EncodeToString(sum[:]),
	})
}

// appendSpan cuts one top-level span into its header, its members and the tail
// after the last one, labelling each part with what it belongs to. Members
// (methods of a class, impl or trait) are chunk boundaries: the header up to the
// first member keeps the type's label, and each member takes the lines after
// the previous one (its comments and decorators).
func (b *chunkBuilder) appendSpan(symbols []SymbolOutline, sp SymbolOutline) {
	label := spanLabel(sp)
	cur := sp.StartLine
	for i, m := range membersWithin(symbols, sp) {
		if i == 0 && cur < m.StartLine {
			b.window(cur, m.StartLine-1, label)
			cur = m.StartLine
		}
		b.window(cur, m.EndLine, memberChunkLabel(m))
		cur = m.EndLine + 1
	}
	b.window(cur, sp.EndLine, label)
}

// membersWithin returns the non-overlapping member symbols (those with a
// receiver) inside the top-level span sp. Symbols and result are in line order.
func membersWithin(symbols []SymbolOutline, sp SymbolOutline) []SymbolOutline {
	var out []SymbolOutline
	next := sp.StartLine
	first, _ := slices.BinarySearchFunc(symbols, next, func(s SymbolOutline, line int) int { return cmp.Compare(s.StartLine, line) })
	for _, s := range symbols[first:] {
		if s.StartLine > sp.EndLine {
			break
		}
		if s.TopLevel || s.Receiver == "" || s.StartLine < next || s.EndLine > sp.EndLine {
			continue
		}
		out = append(out, s)
		next = s.EndLine + 1
	}
	return out
}

// memberLabel names a member chunk Type.method; for a Rust trait impl
// ("Display for Store") the type is the part after "for".
func memberLabel(m SymbolOutline) string {
	recv := m.Receiver
	if _, typ, ok := strings.Cut(recv, " for "); ok {
		recv = strings.TrimSpace(typ)
	}
	return recv + "." + m.Name
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
