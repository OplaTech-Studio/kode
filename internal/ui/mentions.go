package ui

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	maxFileMenuMatches = 200
	AttachedFilesOpen  = "<attached_files"
	AttachedFilesClose = "</attached_files>"
)

// SingleLineTermSafe escapes newlines, carriage returns, tabs, control bytes,
// and bidi overrides so untrusted filenames or summaries always fit on one
// terminal line without forging rows or escape sequences.
func SingleLineTermSafe(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prev := rune(0)
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\x0a`)
		case '\r':
			b.WriteString(`\x0d`)
		case '\t':
			b.WriteString(`\x09`)
		default:
			writeSafeRune(&b, prev, r)
		}
		prev = r
	}
	return b.String()
}

// AttachmentRead prints a compact "  ⎿  Read path (detail)" transcript line
// under a submitted user message, sanitized through SingleLineTermSafe.
func (r *Renderer) AttachmentRead(displayPath, detail string) {
	safePath := SingleLineTermSafe(displayPath)
	safeDetail := SingleLineTermSafe(detail)
	text := "Read " + safePath
	if safeDetail != "" {
		text += " (" + safeDetail + ")"
	}
	r.attachment(text, r.styles.Dim)
}

// attachment prints what came of an attachment, whole: its end says what to do.
func (r *Renderer) attachment(text string, style func(string) string) {
	markBlock(r.rows.w, false)
	r.block(func(cols, _ int) string {
		var b strings.Builder
		lead := r.styles.Dim(toolResultIndent)
		for _, row := range wrapWords(text, max(4, cols-1-toolResultCols)) {
			b.WriteString(lead + style(row) + "\n")
			lead = strings.Repeat(" ", toolResultCols)
		}
		return b.String()
	})
}

// AttachmentRefused prints a compact "  ⎿  Not attached: @path: reason" notice line
// when an @-mention is blocked by pathguard, permissions, or file type checks.
func (r *Renderer) AttachmentRefused(displayPath, reason string) {
	safePath := SingleLineTermSafe(strings.TrimPrefix(displayPath, "@"))
	safeReason := SingleLineTermSafe(reason)
	text := "Not attached: @" + safePath
	if safeReason != "" {
		text += ": " + safeReason
	}
	r.attachment(text, r.styles.Warn)
}

// StripAttachedFiles removes the trailing <attached_files ...>...</attached_files>
// block appended to a stored user message so TypedText shows only what the user typed.
func StripAttachedFiles(content string) string {
	idx := strings.Index(content, "\n\n"+AttachedFilesOpen)
	if idx >= 0 && strings.HasSuffix(strings.TrimSpace(content[idx:]), AttachedFilesClose) {
		return content[:idx]
	}
	if strings.HasPrefix(content, AttachedFilesOpen) && strings.HasSuffix(strings.TrimSpace(content), AttachedFilesClose) {
		return ""
	}
	return content
}

// RefreshMenu redraws the active editor session when a background file-list
// scan finishes while an @-mention menu is open.
func (e *Editor) RefreshMenu() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.active
	if st == nil || st.done || st.menuDismissed {
		return
	}
	if _, ok := st.activeFileMention(); ok {
		st.redrawLocked(true)
	}
}

type fileMentionSpan struct {
	start int // cluster index of "@"
	end   int // cluster index after the active @token
	query string
	// blanks says that query has some although it is in no quotes.
	blanks bool
}

func isMentionBoundaryCluster(cl string) bool {
	return cl == " " || cl == "\t" || cl == "\n" || cl == "(" || cl == "["
}

func isBlankOrNewlineCluster(cl string) bool {
	return cl == " " || cl == "\t" || cl == "\n"
}

// cursorLineStart is the cluster index the line the cursor is on starts at.
func (s *editSession) cursorLineStart() int {
	for i := s.cursor - 1; i >= 0; i-- {
		if s.clusters[i] == "\n" {
			return i + 1
		}
	}
	return 0
}

func (s *editSession) activeFileMention() (fileMentionSpan, bool) {
	if s.transient || s.bash || s.menuDismissed || s.editor.files == nil || s.cursor <= 0 {
		return fileMentionSpan{}, false
	}
	if len(s.activeMenuItems()) > 0 {
		return fileMentionSpan{}, false
	}

	for i := s.cursorLineStart(); i < s.cursor; i++ {
		if s.clusters[i] != "@" || (i > 0 && !isMentionBoundaryCluster(s.clusters[i-1])) {
			continue
		}
		at := s.mentionAt(i)
		if at.open {
			return at.span, true
		}
		if at.stop {
			return fileMentionSpan{}, false
		}
		i = at.next
	}
	return fileMentionSpan{}, false
}

// mentionHit is what the "@" at one cluster turns out to be for the mention the
// cursor ends: the span of the mention the cursor sits inside (open), a mention
// already finished before the cursor (the scan goes on at next), or a token
// that can never name a file (the scan stops).
type mentionHit struct {
	span fileMentionSpan
	open bool
	next int
	stop bool
}

// mentionAt resolves the "@" at clusters[i] into a mentionHit.
func (s *editSession) mentionAt(i int) mentionHit {
	if i+1 < s.cursor && s.clusters[i+1] == `"` {
		// Quoted mention @"...
		return s.quotedMentionAt(i)
	}
	// Unquoted mention @...
	return s.unquotedMentionAt(i)
}

// quotedMentionAt resolves the "@\"..." that starts at clusters[i].
func (s *editSession) quotedMentionAt(i int) mentionHit {
	j := i + 2
	closed := false
	for j < s.cursor {
		if s.clusters[j] == `\` && j+1 < s.cursor {
			j += 2
			continue
		}
		if s.clusters[j] == `"` {
			closed = true
			break
		}
		j++
	}
	if closed {
		return mentionHit{next: j}
	}
	raw := strings.Join(s.clusters[i+2:s.cursor], "")
	if strings.Contains(raw, "#") {
		return mentionHit{stop: true}
	}
	end := s.cursor
	if end < len(s.clusters) && s.clusters[end] == `"` {
		end++
	}
	return mentionHit{
		span: fileMentionSpan{
			start: i,
			end:   end,
			query: UnescapeQuotedMention(raw),
		},
		open: true,
	}
}

// unquotedMentionAt resolves the plain "@token" that starts at clusters[i].
func (s *editSession) unquotedMentionAt(i int) mentionHit {
	j := i + 1
	for j < s.cursor && !isBlankOrNewlineCluster(s.clusters[j]) {
		j++
	}
	if j < s.cursor {
		if hit := s.mentionWithBlanksAt(i, j); hit.open {
			return hit
		}
		return mentionHit{next: j}
	}
	raw := strings.Join(s.clusters[i+1:s.cursor], "")
	if strings.HasPrefix(raw, "@") || strings.Contains(raw, "#") {
		return mentionHit{stop: true}
	}
	end := s.cursor
	for end < len(s.clusters) && !isBlankOrNewlineCluster(s.clusters[end]) {
		end++
	}
	return mentionHit{
		span: fileMentionSpan{
			start: i,
			end:   end,
			query: raw,
		},
		open: true,
	}
}

// mentionWithBlanksAt is the "@token" at clusters[i] that goes on behind the blank at first,
// while a file has all of that in its name, and what stands before the blank is none.
func (s *editSession) mentionWithBlanksAt(i, first int) mentionHit {
	raw := strings.Join(s.clusters[i+1:s.cursor], "")
	files := s.editor.files()
	if dead := s.noFile; strings.ContainsAny(raw, "\n@#") || dead.query != "" && dead.files == len(files) && strings.HasPrefix(raw, dead.query) {
		return mentionHit{}
	}
	if slices.Contains(files, strings.Join(s.clusters[i+1:first], "")) || len(filesNamed(files, raw)) == 0 {
		s.noFile = deadMention{raw, len(files)} // typing on cannot change that
		return mentionHit{}
	}
	return mentionHit{span: fileMentionSpan{start: i, end: s.cursor, query: raw, blanks: true}, open: true}
}

// deadMention is a name that none of so many files had.
type deadMention struct {
	query string
	files int
}

// filesNamed are the entries that have query in their name as it is, also when it was
// typed without accents.
func filesNamed(all []string, query string) []string {
	for _, spell := range []func(string) string{composed, FoldName} {
		var out []string
		for _, item := range all {
			if strings.Contains(strings.ToLower(spell(item)), strings.ToLower(composed(query))) {
				out = append(out, item)
			}
		}
		if len(out) > 0 {
			return shallowFirstPaths(out)
		}
	}
	return nil
}

func (s *editSession) activeFileMenuItems() ([]string, fileMentionSpan) {
	span, ok := s.activeFileMention()
	switch {
	case !ok:
		return nil, fileMentionSpan{}
	case span.blanks:
		return filesNamed(s.editor.files(), span.query), span
	}
	return MatchFileItems(s.editor.files(), span.query), span
}

func (s *editSession) acceptFileMentionLocked(span fileMentionSpan, item string) {
	isDir := strings.HasSuffix(item, "/")
	inserted := FormatMentionToken(item)

	before := strings.Join(s.clusters[:span.start], "")
	after := strings.Join(s.clusters[span.end:], "")

	if !isDir {
		if strings.HasPrefix(after, " ") {
			// Reuse the existing space after the token and place cursor past it.
			combined := before + inserted + after
			s.setText(combined, len(splitGraphemes(before+inserted+" ")))
			s.resetMenu()
			return
		}
		inserted += " "
	}

	combined := before + inserted + after
	at := before + inserted
	if isDir && strings.HasSuffix(inserted, `"`) {
		at = strings.TrimSuffix(at, `"`) // what is typed next goes on with the path
	}
	s.setText(combined, len(splitGraphemes(at)))
	s.resetMenu()
}

// leaveFolderLocked puts the cursor behind the quote of a folder that was taken from the
// menu, where the message goes on.
func (s *editSession) leaveFolderLocked() {
	span, ok := s.activeFileMention()
	if ok && strings.HasSuffix(span.query, "/") && s.cursor == span.end-1 && s.clusters[s.cursor] == `"` {
		s.cursor = span.end
	}
}

// FormatMentionToken formats a workspace path for insertion after "@".
// Paths with spaces, quotes, backslashes, "#", or
// control/bidi characters are quoted and escaped.
func FormatMentionToken(item string) string {
	needsQuote := false
	for _, r := range item {
		if unicode.IsSpace(r) || r == '"' || r == '\\' || r == '#' || unsafeRune(r) {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return "@" + item
	}
	return `@"` + EscapeQuotedMention(item) + `"`
}

// EscapeQuotedMention escapes special and control/bidi characters for @"...".
func EscapeQuotedMention(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unsafeRune(r):
			if r <= 0xff {
				_, _ = fmt.Fprintf(&b, `\x%02x`, r)
			} else if r <= 0xffff {
				_, _ = fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				_, _ = fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// UnescapeQuotedMention decodes escapes inside @"..." back to the path string.
func UnescapeQuotedMention(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case '\\', '"':
			b.WriteByte(s[i])
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteRune(rune(v))
					i += 2
					continue
				}
			}
			b.WriteString(`\x`)
		case 'u':
			if i+4 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+5], 16, 16); err == nil {
					b.WriteRune(rune(v))
					i += 4
					continue
				}
			}
			b.WriteString(`\u`)
		case 'U':
			if i+8 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+9], 16, 32); err == nil && v <= unicode.MaxRune {
					b.WriteRune(rune(v))
					i += 8
					continue
				}
			}
			b.WriteString(`\U`)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func (s *editSession) fileMenuLinesLocked(cols int) []string {
	matches, span := s.activeFileMenuItems()
	if len(matches) == 0 {
		return nil
	}
	if s.menuIndex >= len(matches) {
		s.menuIndex = 0
	}
	visible := min(len(matches), maxMenuVisible)
	if s.menuIndex < s.menuTop {
		s.menuTop = s.menuIndex
	}
	if s.menuIndex >= s.menuTop+visible {
		s.menuTop = s.menuIndex - visible + 1
	}
	s.menuTop = min(max(0, s.menuTop), len(matches)-visible)

	maxLabelW := max(1, cols-1-2)
	lines := make([]string, 0, visible+1)
	for i := s.menuTop; i < s.menuTop+visible; i++ {
		label := ellipsize(SingleLineTermSafe(matches[i]), maxLabelW)
		if i == s.menuIndex {
			lines = append(lines, s.editor.styles.Accent("› "+label))
		} else {
			lines = append(lines, "  "+label)
		}
	}
	var hint []string
	if len(matches) > visible {
		hint = []string{fmt.Sprintf("%d/%d", s.menuIndex+1, len(matches)), "↑/↓ to scroll"}
	}
	if strings.HasSuffix(span.query, "/") { // a folder was taken, and may be all that is meant
		hint = append(hint, "tab/enter to go on", "esc to take the whole folder")
	} else {
		hint = append(hint, "tab/enter to complete", "esc to close")
	}
	return append(lines, s.editor.styles.Dim("  "+fitHint(cols-3, "↑/↓ to scroll", hint...)))
}

type scoredFileItem struct {
	path  string
	score int
	depth int
}

// MatchFileItems filters and ranks workspace file/directory entries against
// query using path-aware fuzzy matching (e.g. "int/ui/ed" -> "internal/ui/editor.go").
func MatchFileItems(all []string, query string) []string {
	if len(all) == 0 {
		return nil
	}
	qLower := strings.ToLower(composed(strings.TrimPrefix(query, "./")))

	// Empty query ("@"): shallowest entries first, then alphabetical.
	if qLower == "" {
		return shallowFirstPaths(all)
	}

	// Directory drill-in ("@internal/"): descendants of that directory first,
	// immediate children before deeper descendants.
	if strings.HasSuffix(qLower, "/") {
		if out := drillInPaths(all, qLower); out != nil {
			return out
		}
	}

	if out := rankedFuzzyPaths(all, qLower, composed); len(out) > 0 {
		return out
	}
	return rankedFuzzyPaths(all, qLower, FoldName)
}

// composed is a name with each accent in its letter, as it is typed. Apps on macOS
// store the accents of a file name apart from the letters.
func composed(name string) string { return norm.NFC.String(name) }

// FoldName is a name in small letters and without accents, as people type it.
func FoldName(name string) string {
	bare := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsMark(r):
			return -1
		case r == '\u0111': // the Vietnamese d with a stroke is one letter
			return 'd'
		}
		return r
	}, norm.NFD.String(strings.ToLower(name)))
	return norm.NFC.String(bare)
}

// shallowFirstPaths lists every entry shallowest first, then alphabetically,
// which is what an empty query shows.
func shallowFirstPaths(all []string) []string {
	scored := make([]scoredFileItem, len(all))
	for i, item := range all {
		clean := strings.TrimSuffix(item, "/")
		scored[i] = scoredFileItem{
			path:  item,
			depth: strings.Count(clean, "/"),
		}
	}
	return depthRankedPaths(scored)
}

// drillInPaths lists what lies under the directory a query ending in "/" names,
// immediate children before deeper descendants, and nil when nothing does.
func drillInPaths(all []string, qLower string) []string {
	var children []scoredFileItem
	for _, item := range all {
		lower := strings.ToLower(composed(item))
		if len(lower) <= len(qLower) || !strings.HasPrefix(lower, qLower) {
			continue
		}
		rel := strings.TrimSuffix(lower[len(qLower):], "/")
		children = append(children, scoredFileItem{
			path:  item,
			depth: strings.Count(rel, "/"),
		})
	}
	if len(children) == 0 {
		return nil
	}
	return depthRankedPaths(children)
}

// depthRankedPaths sorts shallowest first, then alphabetically, and keeps the
// first maxFileMenuMatches.
func depthRankedPaths(items []scoredFileItem) []string {
	slices.SortFunc(items, func(a, b scoredFileItem) int {
		if c := cmp.Compare(a.depth, b.depth); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})
	return cappedPaths(items)
}

// rankedFuzzyPaths ranks the entries the query's runes are a subsequence of,
// best score first, ties to the shorter and then shallower path. The names are read as
// spell writes them.
func rankedFuzzyPaths(all []string, qLower string, spell func(string) string) []string {
	qRunes := []rune(strings.TrimSuffix(qLower, "/"))
	qSegs := strings.Split(strings.TrimSuffix(qLower, "/"), "/")
	hasSlash := len(qSegs) > 1

	var matches []scoredFileItem
	for _, item := range all {
		clean := spell(strings.TrimSuffix(item, "/"))
		lower := strings.ToLower(clean)
		if !isRuneSubsequence(qRunes, lower) {
			continue
		}
		score, ok := scoreFuzzyPath(clean, lower, strings.HasSuffix(item, "/"), qLower, qRunes, qSegs, hasSlash)
		if !ok {
			continue
		}
		matches = append(matches, scoredFileItem{
			path:  item,
			score: score,
			depth: strings.Count(clean, "/"),
		})
	}

	slices.SortFunc(matches, func(a, b scoredFileItem) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if c := cmp.Compare(len(a.path), len(b.path)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.depth, b.depth); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})

	return cappedPaths(matches)
}

// cappedPaths is the paths of the ranked items, at most maxFileMenuMatches.
func cappedPaths(items []scoredFileItem) []string {
	n := min(len(items), maxFileMenuMatches)
	out := make([]string, n)
	for i := range n {
		out[i] = items[i].path
	}
	return out
}

func isRuneSubsequence(needle []rune, haystack string) bool {
	if len(needle) == 0 {
		return true
	}
	ni := 0
	for _, r := range haystack {
		if r == needle[ni] {
			ni++
			if ni == len(needle) {
				return true
			}
		}
	}
	return false
}

func scoreFuzzyPath(
	clean string,
	lower string,
	isDir bool,
	qLower string,
	qRunes []rune,
	qSegs []string,
	hasSlash bool,
) (int, bool) {
	score := 0
	baseLower := path.Base(lower)

	if hasSlash {
		cSegs := strings.Split(lower, "/")
		segScore, ok := matchQuerySegments(qSegs, cSegs)
		if !ok {
			return 0, false
		}
		score += segScore
	}

	switch {
	case lower == qLower:
		score += 3000
	case baseLower == qLower:
		score += 2400
	case strings.HasPrefix(lower, qLower):
		score += 1800
	case strings.HasPrefix(baseLower, qLower):
		score += 1500
	case strings.Contains(baseLower, qLower):
		score += 900
	case strings.Contains(lower, qLower):
		score += 600
	}

	score += boundarySubsequenceScore(clean, lower, qRunes)
	if !isDir && strings.HasSuffix(baseLower, "_test.go") {
		score -= 25
	}
	score -= min(len(clean), 200)
	return score, true
}

func matchQuerySegments(qSegs, cSegs []string) (int, bool) {
	ci := 0
	score := 0
	prevMatched := -1
	for qi, qs := range qSegs {
		if qs == "" {
			continue
		}
		qsr := []rune(qs)
		found := -1
		best := -1
		for k := ci; k < len(cSegs); k++ {
			cs := cSegs[k]
			if !isRuneSubsequence(qsr, cs) {
				continue
			}
			s := 50
			switch {
			case cs == qs:
				s = 300
			case strings.HasPrefix(cs, qs):
				s = 220
			case strings.Contains(cs, qs):
				s = 130
			}
			if qi == len(qSegs)-1 && k == len(cSegs)-1 {
				s += 150 // final query segment matches the basename/leaf
			}
			if prevMatched >= 0 && k == prevMatched+1 {
				s += 60 // contiguous path segments
			}
			if s > best {
				best = s
				found = k
			}
		}
		if found < 0 {
			return 0, false
		}
		score += best
		prevMatched = found
		ci = found + 1
	}
	return score, true
}

func boundarySubsequenceScore(clean, lower string, qRunes []rune) int {
	origRunes := []rune(clean)
	lowRunes := []rune(lower)
	if len(qRunes) == 0 || len(lowRunes) == 0 {
		return 0
	}
	baseStart := 0
	for i := len(lowRunes) - 1; i >= 0; i-- {
		if lowRunes[i] == '/' {
			baseStart = i + 1
			break
		}
	}

	qi := 0
	prevIdx := -2
	score := 0
	for i := 0; i < len(lowRunes) && qi < len(qRunes); i++ {
		if lowRunes[i] != qRunes[qi] {
			continue
		}
		// Prefer a boundary occurrence ahead if current is mid-word and not consecutive.
		if i != prevIdx+1 && !isWordBoundary(origRunes, i) {
			for look := i + 1; look < len(lowRunes); look++ {
				if lowRunes[look] == qRunes[qi] && isWordBoundary(origRunes, look) &&
					hasRemainingSubsequence(qRunes[qi+1:], lowRunes[look+1:]) {
					i = look
					break
				}
			}
		}
		if i == prevIdx+1 {
			score += 35
		}
		if i == 0 || (i > 0 && origRunes[i-1] == '/') {
			score += 45
		} else if isWordBoundary(origRunes, i) {
			score += 25
		}
		if i >= baseStart {
			score += 15
		}
		prevIdx = i
		qi++
	}
	return score
}

func hasRemainingSubsequence(needle, haystack []rune) bool {
	if len(needle) == 0 {
		return true
	}
	ni := 0
	for _, r := range haystack {
		if r == needle[ni] {
			ni++
			if ni == len(needle) {
				return true
			}
		}
	}
	return false
}

func isWordBoundary(runes []rune, idx int) bool {
	if idx <= 0 {
		return true
	}
	prev := runes[idx-1]
	switch prev {
	case '/', '_', '-', '.', ' ':
		return true
	}
	return idx < len(runes) && unicode.IsLower(prev) && unicode.IsUpper(runes[idx])
}
