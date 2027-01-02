package ui

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Renderer formats inline terminal messages, streaming assistant tokens, and turn footers.
type Renderer struct {
	out         io.Writer
	styles      Styles
	rows        *rowCounter
	pet         *Pet
	interactive bool
	widthFn     func() int
	links       *linker
	// onStreamOutput runs right before a stream session writes its first bytes.
	onStreamOutput func()
	// unfinished draws the line that a stream is still writing, nil to wait for its end.
	unfinished func(rows []string)
	// keepThought takes the thinking a session shows only on ctrl+o; set by
	// NewActivity.
	keepThought func(p passage) (link string)
	thinksNow   func(text string) // see foldedThought.now
}

// rowCounter counts the line breaks written through it. It also notes
// whether anything was written since the last blank line the renderer
// printed, so a closing block can put exactly one blank line before itself.
type rowCounter struct {
	w     io.Writer
	mu    sync.Mutex
	rows  int
	dirty bool
}

func (c *rowCounter) Write(p []byte) (int, error) {
	write := c.w.Write
	if s, ok := c.w.(*Screen); ok {
		write = s.print
	}
	n, err := write(p)
	c.mu.Lock()
	c.dirty = c.dirty || n > 0
	c.rows += bytes.Count(p[:n], []byte("\n"))
	c.mu.Unlock()
	return n, err
}

// add counts n more rows on screen that no line break shows, the rows an
// inline image takes beyond its one line break, and tells the Screen.
func (c *rowCounter) add(n int) {
	if n <= 0 {
		return
	}
	c.mu.Lock()
	c.rows += n
	c.mu.Unlock()
	addScreenRows(c.w, n)
}

// writeBlank prints a blank line and marks the output clean.
func (c *rowCounter) writeBlank() {
	_, _ = c.Write([]byte("\n"))
	c.mu.Lock()
	c.dirty = false
	c.mu.Unlock()
}

// separate prints a blank line when something was written since the last one.
func (c *rowCounter) separate() {
	c.mu.Lock()
	dirty := c.dirty
	c.mu.Unlock()
	if dirty {
		c.writeBlank()
	}
}

// NewRenderer creates a Renderer writing to out.
func NewRenderer(out io.Writer, styles Styles) *Renderer {
	rows := &rowCounter{w: out}
	return &Renderer{
		out:    rows,
		styles: styles,
		rows:   rows,
	}
}

// AttachPet lets the renderer drive the pet: it flashes "happy" after a
// streamed answer and "error" after an error line. On a Screen the pet also
// stays hidden while the welcome banner's mascot may be in view.
func (r *Renderer) AttachPet(p *Pet) {
	if p == nil {
		return
	}
	r.pet = p
	if s, ok := r.rows.w.(*Screen); ok {
		p.setScreen(s)
	}
}

// SetInteractive enables streaming Markdown rendering, ⏺ answer blocks, and
// terminal word-wrapping using widthFn (nil defaults to 80 columns).
// Non-interactive print mode (-p) leaves this off so stdout carries raw text.
func (r *Renderer) SetInteractive(widthFn func() int) {
	r.interactive = true
	r.widthFn = widthFn
}

// SetWidth is for an output that is no terminal.
func (r *Renderer) SetWidth(cols int) { r.widthFn = func() int { return cols } }

// SetLinks turns on OSC 8 hyperlinks and inline images in streamed Markdown
// and the /resume transcript, as the terminal supports them. It must be
// called before streaming starts; the zero LinkOptions keeps plain text.
func (r *Renderer) SetLinks(opts LinkOptions) {
	r.links = newLinker(opts)
	if s, ok := r.rows.w.(*Screen); ok && r.links != nil {
		r.links.screen = s
	}
}

// SetFullscreen says whether a Screen draws the output, which changes how images are
// shown: in cells of text, or as their [image: alt] label where the terminal cannot.
func (r *Renderer) SetFullscreen(on bool) {
	if r.links != nil {
		r.links.fullscreen.Store(on)
	}
}

// OnStreamOutput registers fn to run right before each stream session writes
// its first bytes, reasoning or answer. Streamed Markdown holds a line back
// until it can print it, so this, not the first delta, is when a spinner
// should give way to the reply.
func (r *Renderer) OnStreamOutput(fn func()) {
	r.onStreamOutput = fn
}

// BlankLine prints one empty line to separate conversation blocks.
func (r *Renderer) BlankLine() {
	r.rows.writeBlank()
}

// cols is the terminal width, 80 when unknown.
func (r *Renderer) cols() int {
	if r.widthFn != nil {
		if w := r.widthFn(); w > 0 {
			return w
		}
	}
	return defaultTermWidth
}

// statusOut writes the transient status zone (spinner, pet). Its rows are
// erased again, so they are not counted as output.
func (r *Renderer) statusOut() io.Writer { return r.rows.w }

// Out returns the underlying output writer.
func (r *Renderer) Out() io.Writer { return r.out }

// Styles returns the active style configuration.
func (r *Renderer) Styles() Styles { return r.styles }

// BannerInfo is what the startup banner shows.
type BannerInfo struct {
	Version string
	// Model is what answers, with its effort; "" leaves the row out.
	Model   string
	CWD     string
	HomeDir string
	// Art is kode's axolotl (see AxolotlWelcome), each row exactly ArtWidth
	// columns wide. It is printed as is, without TermSafe. Without it, as when
	// the output is no terminal, the banner is one line.
	Art      []string
	ArtWidth int
	// Width is the terminal width in columns, used to fit the welcome box;
	// 0 means unknown and 80 is assumed.
	Width int
	// Height is the terminal height in rows, 0 when unknown: a short window has a
	// box that fits it.
	Height int
	// Intro plays the color sprite's short greeting, about a second, when
	// the output is a terminal Screen, then keeps its idle frame.
	Intro bool
}

// Banner prints the startup header: the welcome box with the mascot to the
// left of the session info, or one dim line when there is no mascot (output
// is not a terminal).
func (r *Renderer) Banner(b BannerInfo) {
	if len(b.Art) == 0 {
		line := "kode " + b.Version + " · cwd: " + ShortenPath(b.CWD, b.HomeDir, 0)
		_, _ = io.WriteString(r.out, r.styles.Dim(line)+"\n")
		return
	}
	r.welcomeBox(b)
}

// ellipsize shortens s to at most w columns, ending in "…" when it was cut.
func ellipsize(s string, w int) string {
	if uniseg.StringWidth(s) <= w {
		return s
	}
	return truncateCells(s, w-1) + "…"
}

// shorten is ellipsize for a sentence: it ends where a part of the sentence does,
// or at least a word, so that what is left can be read.
func shorten(s string, w int) string {
	if uniseg.StringWidth(s) <= w {
		return s
	}
	cut := truncateCells(s, w-1)
	if open := strings.LastIndex(cut, " ("); open > strings.LastIndex(cut, ")") {
		cut = cut[:open] + " ("
	}
	end := 0
	for _, sep := range []string{" (", "; ", ": ", ", ", " · ", ". "} {
		end = max(end, strings.LastIndex(cut, sep))
	}
	if end < len(cut)/2 {
		end = strings.LastIndex(cut, " ")
	}
	if end < len(cut)/2 {
		return ellipsize(s, w)
	}
	return strings.TrimRight(cut[:end], " ") + "…"
}

// ShortenPath replaces homeDir with "~" and, when maxCols > 0 and the path is
// still wider, truncates from the left ("…/parent/project") so the tail stays visible.
func ShortenPath(p, homeDir string, maxCols int) string {
	short := p
	if homeDir != "" {
		cleanHome := strings.TrimRight(filepath.Clean(homeDir), string(filepath.Separator))
		cleanP := filepath.Clean(p)
		if cleanP == cleanHome {
			short = "~"
		} else if cleanHome != "" && strings.HasPrefix(cleanP, cleanHome+string(filepath.Separator)) {
			short = "~" + cleanP[len(cleanHome):]
		}
	}
	if maxCols <= 0 || uniseg.StringWidth(short) <= maxCols {
		return short
	}
	sep := "/"
	if strings.Contains(short, `\`) && !strings.Contains(short, "/") {
		sep = `\`
	}
	parts := strings.Split(short, sep)
	// Keep as many trailing segments as fit behind "…/".
	var tail []string
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "" {
			continue
		}
		cand := "…" + sep + strings.Join(append([]string{parts[i]}, tail...), sep)
		if uniseg.StringWidth(cand) > maxCols {
			break
		}
		tail = append([]string{parts[i]}, tail...)
	}
	if len(tail) > 0 {
		return "…" + sep + strings.Join(tail, sep)
	}
	// Single basename wider than maxCols: keep the rightmost graphemes behind "…".
	clusters := splitGraphemes(short)
	used := 1 // "…"
	start := len(clusters)
	for start > 0 {
		w := max(1, uniseg.StringWidth(clusters[start-1]))
		if used+w > maxCols {
			break
		}
		used += w
		start--
	}
	return "…" + strings.Join(clusters[start:], "")
}

// Line prints sanitized plain text, word-wrapped short of the last column in
// interactive mode, with diagnostic status badges as colored marks.
func (r *Renderer) Line(text string) {
	_, _ = io.WriteString(r.out, strings.Join(r.layoutPlain(TermSafe(text), r.cols()-1), "\n")+"\n")
}

// commandResultIndent is where a slash command's output starts: toolResultIndent on
// its first line, spaces on the rest.
const commandResultIndent = toolResultCols

// CommandResultWidth is the width a slash command lays out its output to for
// a terminal cols wide, so CommandResult prints it unchanged: the output
// starts at column 5 and stops short of the last column.
func CommandResultWidth(cols int) int {
	if cols <= 0 {
		cols = defaultTermWidth
	}
	return max(minMarkdownWidth, cols-1-commandResultIndent)
}

// CommandResult prints a slash command's output under the command line:
// "⎿" before the first line, the rest indented to match. Lines that fit
// CommandResultWidth print as laid out; longer ones wrap with their spacing
// kept and continuation rows under their text.
func (r *Renderer) CommandResult(text string) {
	r.commandPage(func(cols int) string { return r.at(cols).commandResult(text, false) })
}

// CommandPage is CommandResult of what lay lays out for CommandResultWidth columns, and
// again when the window gets another width. The headings of its parts stand out.
func (r *Renderer) CommandPage(lay func(width int) string) {
	r.commandPage(func(cols int) string { return r.at(cols).commandResult(lay(CommandResultWidth(cols)), true) })
}

// commandPage prints what draw makes for cols columns. What is longer than the window is shown from
// its command line on.
func (r *Renderer) commandPage(draw func(cols int) string) {
	markBlock(r.rows.w, false)
	s := r.screen()
	from := s.nextRow()
	r.block(func(cols, _ int) string { return draw(cols) })
	s.showFrom(from - 1)
}

func (r *Renderer) commandResult(text string, parts bool) string {
	lines := r.layoutPlain(TermSafe(strings.TrimRight(text, "\n")), CommandResultWidth(r.cols()))
	if parts {
		for i := 1; i+1 < len(lines); i++ { // a heading is not set in, and its rows are
			if _, above := behindMark(lines[i-1]); above == "" && leadingSpaces(lines[i]) == 0 && leadingSpaces(lines[i+1]) > 1 {
				lines[i] = styledRow(lines[i], r.styles.Bold)
			}
		}
	}
	var b strings.Builder
	for i, ln := range lines {
		switch {
		case i == 0:
			b.WriteString(r.styles.Dim(toolResultIndent) + ln + "\n")
		case ln == "":
			b.WriteString("\n")
		default:
			b.WriteString(strings.Repeat(" ", commandResultIndent) + ln + "\n")
		}
	}
	return b.String()
}

// diagnosticBadges maps the text badges of /doctor and /lsp lines to the
// marks shown when colors are on.
var diagnosticBadges = []struct{ text, mark string }{
	{"  [ok] ", "  ✓ "},
	{"  [warn] ", "  ! "},
	{"  [fail] ", "  ✗ "},
	{"  [info] ", "  · "},
}

// layoutPlain wraps safe text to width in interactive mode and, with colors
// on, shows diagnostic badges as colored marks. The marks replace the badges
// before wrapping, so continuation rows line up under the text.
func (r *Renderer) layoutPlain(safe string, width int) []string {
	color := !r.styles.NoColor()
	lines := strings.Split(safe, "\n")
	if color {
		for i, ln := range lines {
			for _, bd := range diagnosticBadges {
				if rest, ok := strings.CutPrefix(ln, bd.text); ok {
					lines[i] = bd.mark + rest
					break
				}
			}
		}
	}
	if r.interactive {
		lines = strings.Split(r.wrapPlain(strings.Join(lines, "\n"), width), "\n")
	}
	if !color {
		return lines
	}
	inInfo := false
	badge := map[string]func(string) string{"✓": r.styles.DiffAdd, "!": r.styles.Warn, "✗": r.styles.DiffDel}
	for i, ln := range lines {
		lead, text := behindMark(ln)
		mark, rest, more := strings.Cut(text, " ")
		switch first := leadingSpaces(ln) == 2 && more; {
		case first && badge[mark] != nil:
			lines[i], inInfo = lead+badge[mark](mark)+" "+rest, false
		case first && mark == "·":
			lines[i], inInfo = lead+r.styles.Dim(text), true
		case inInfo && leadingSpaces(ln) >= 4: // a wrapped info line stays dim
			lines[i] = lead + r.styles.Dim(text)
		default:
			inInfo = false
		}
	}
	return lines
}

// Info prints a dim notice at column 2, wrapped short of the last column with
// continuation rows under its text.
func (r *Renderer) Info(text string) {
	if strings.TrimSpace(text) != "" {
		markBlock(r.rows.w, false)
	}
	_, _ = io.WriteString(r.out, r.notice(text, r.styles.Dim))
}

// Warn prints a notice like Info in the warning color.
func (r *Renderer) Warn(text string) {
	markBlock(r.rows.w, false)
	_, _ = io.WriteString(r.out, r.notice(text, r.styles.Warn))
}

// notice lays out text as notice rows at column 2, each row styled with
// style, newline included. Indent the caller gave beyond the first line's is
// kept.
func (r *Renderer) notice(text string, style func(string) string) string {
	lines := strings.Split(TermSafe(strings.TrimRight(text, "\n")), "\n")
	lead := leadingSpaces(lines[0])
	for i, ln := range lines {
		lines[i] = "  " + ln[min(lead, leadingSpaces(ln)):]
	}
	body := strings.Join(lines, "\n")
	if r.interactive {
		body = r.wrapPlain(body, r.cols()-1)
	}
	var b strings.Builder
	for ln := range strings.Lines(body + "\n") {
		ln = strings.TrimSuffix(ln, "\n")
		if strings.TrimSpace(ln) == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString(styledRow(ln, style) + "\n")
	}
	return b.String()
}

// FormatError turns raw upstream HTTP JSON errors, unreachable servers and
// transport EOFs into short, human-readable messages.
func FormatError(msg string) string {
	trimmed := strings.TrimSpace(msg)
	const statusPfx = "upstream http status "
	if idx := strings.Index(trimmed, statusPfx); idx >= 0 {
		rest := trimmed[idx+len(statusPfx):]
		codeEnd := 0
		for codeEnd < len(rest) && rest[codeEnd] >= '0' && rest[codeEnd] <= '9' {
			codeEnd++
		}
		if codeEnd > 0 {
			code := rest[:codeEnd]
			body := strings.TrimSpace(strings.TrimPrefix(rest[codeEnd:], ":"))
			if msg, _, _ := llm.ParseAPIErrorBody(body); msg != "" {
				return fmt.Sprintf("API %s: %s", code, msg)
			}
			return "API " + code
		}
	}
	if friendly, ok := unreachableServer(trimmed); ok {
		return friendly
	}
	if isTransportEOF(trimmed) {
		return "the connection broke before the answer was complete"
	}
	return trimmed
}

// httpRequestErrRE matches Go's *url.Error text: `Post "https://host/path": cause`.
var httpRequestErrRE = regexp.MustCompile(`\b(?:Get|Post|Put|Patch|Delete|Head) "([^"]+)": (.+)$`)

// dialErrRE matches the cause alone: "dial tcp host:443: connect: cause", or
// "lookup host: cause".
var dialErrRE = regexp.MustCompile(`^(?:dial tcp(?:: lookup)?|lookup) (\S+?):? (.+)$`)

// netFailures are the causes of a request that never reached a server.
var netFailures = []string{
	"connection refused",
	"no such host",
	"i/o timeout",
	"connection reset by peer",
	"network is unreachable",
	"no route to host",
	"host is down",
	"server misbehaving",
	"TLS handshake timeout",
	"Client.Timeout exceeded",
}

// unreachableServer rewrites a failed request to a server kode cannot reach as
// one line naming the host.
func unreachableServer(msg string) (string, bool) {
	m := httpRequestErrRE.FindStringSubmatch(msg)
	if m == nil {
		m = dialErrRE.FindStringSubmatch(msg)
	}
	if m == nil {
		return "", false
	}
	reason := ""
	for _, f := range netFailures {
		if strings.Contains(m[2], f) {
			reason = f
			break
		}
	}
	if reason == "" {
		return "", false
	}
	host := m[1]
	if u, err := url.Parse(m[1]); err == nil && u.Host != "" {
		host = u.Host
	}
	return fmt.Sprintf("cannot reach %s (%s)", host, reason), true
}

// isTransportEOF reports an "unexpected EOF" from the HTTP connection or the
// event stream, not one from parsing some file, or a connection that was reset while
// it was read.
func isTransportEOF(msg string) bool {
	if strings.HasPrefix(msg, "read tcp ") && strings.HasSuffix(msg, "connection reset by peer") {
		return true
	}
	if !strings.HasSuffix(msg, "unexpected EOF") {
		return false
	}
	if msg == "unexpected EOF" || httpRequestErrRE.MatchString(msg) {
		return true
	}
	low := strings.ToLower(msg)
	for _, ctx := range []string{"stream", "sse ", "read response"} {
		if strings.Contains(low, ctx) {
			return true
		}
	}
	return false
}

// Error prints a failed turn or command as its own block: "  ✗ " and the
// human-readable message in red, wrapped under its text short of the last
// column. One blank line separates it from output above it and follows it,
// so the caller prints no blank line of its own.
func (r *Renderer) Error(msg string) { r.ErrorWithHint(msg, "") }

// ErrorWithHint is Error with a dim hint line under the message, when hint is
// not empty.
func (r *Renderer) ErrorWithHint(msg, hint string) {
	r.rows.separate()
	markBlock(r.rows.w, false)
	text := FormatError(msg)
	if text == "" {
		text = "unknown error"
	}
	width := r.cols() - 1 - 4 // "  ✗ " takes 4 columns; the last one stays free
	var b strings.Builder
	for i, ln := range strings.Split(TermSafe(text), "\n") {
		rows := []string{ln}
		if r.interactive {
			rows = wrapPlainLine(ln, max(8, width), 0)
		}
		for j, row := range rows {
			if i == 0 && j == 0 {
				b.WriteString("  " + r.styles.DiffDel("✗ "+row) + "\n")
				continue
			}
			b.WriteString("    " + r.styles.DiffDel(row) + "\n")
		}
	}
	if hint = strings.TrimSpace(hint); hint != "" {
		rows := []string{TermSafe(hint)}
		if r.interactive {
			rows = wrapPlainLine(rows[0], max(8, width), 0)
		}
		for _, row := range rows {
			b.WriteString("    " + r.styles.Dim(row) + "\n")
		}
	}
	_, _ = io.WriteString(r.out, b.String())
	r.rows.writeBlank()
	if r.pet != nil {
		r.pet.Flash("error")
	}
}

// Interrupted ends a turn Ctrl+C stopped with a dim "interrupted" notice,
// spaced like Error: the caller prints no blank line of its own. next is set when a
// message of the user waits, which goes now.
func (r *Renderer) Interrupted(next bool) {
	r.rows.separate()
	then := "type what kode should do instead"
	if next {
		then = "the message that waited goes now"
	}
	r.Info("interrupted · " + then)
	r.rows.writeBlank()
}

// ToolStatus prints a finished tool call the way Claude Code does: "⏺
// Name(target)", then "  ⎿  result" under it. A failure reads "Error: …" in
// red, so it stays distinguishable under NO_COLOR.
func (r *Renderer) ToolStatus(agentName, riskLabel, resultSummary string, isError bool) {
	outcome := toolOK
	if isError {
		outcome = toolFailed
	}
	_, _ = io.WriteString(r.out, r.toolEntry(agentName, riskLabel, resultSummary, outcome, -1))
}

// toolOutcome is how a tool call ended, for its result row.
type toolOutcome uint8

const (
	toolOK toolOutcome = iota
	toolFailed
	toolDeclined // the user said no to its approval, or stopped it
)

// of is the color of what is said about a call with this outcome. A no of the user is their
// decision and no error.
func (o toolOutcome) of(st Styles) func(string) string {
	if o == toolFailed {
		return st.DiffDel
	}
	return st.Dim
}

// toolEntry formats a finished tool call, newline included: the call, and its
// result under it when there is one. elapsed, when not negative, follows the
// result. Line breaks inside the label or result show as ⏎ and every row is
// cut to the terminal width, so a command or path cannot imitate other lines;
// why a call failed goes on in rows under it.
func (r *Renderer) toolEntry(agentName, riskLabel, resultSummary string, outcome toolOutcome, elapsed time.Duration) string {
	raw, target := splitToolLabel(riskLabel)
	head := toolHead(agentName, riskLabel)
	text := ""
	switch outcome {
	case toolOK:
		text = toolResultText(raw, target, flatten(resultSummary))
	case toolFailed:
		text = "Error: " + firstNonEmpty(toolSummary(raw+" "+target, flatten(resultSummary)), "failed")
	case toolDeclined:
		text = firstNonEmpty(flatten(resultSummary), "Declined")
	}
	if elapsed >= 0 && text == "" {
		text = "Done"
	}
	if elapsed >= time.Second && outcome != toolDeclined { // less says nothing, and that would be the time of the question
		text += fmt.Sprintf(" (%.1fs)", elapsed.Seconds())
	}
	width := r.cols() - 1
	mark := r.styles.DiffAdd("⏺")
	if outcome != toolOK {
		mark = outcome.of(r.styles)("⏺")
	}
	var b strings.Builder
	b.WriteString(mark + " " + r.styledHead(ellipsize(head, max(4, width-2))) + "\n")
	if text != "" {
		rows := []string{shorten(text, max(4, width-toolResultCols))}
		if outcome != toolOK {
			rows = wrapPlainLine(text, max(4, width-toolResultCols), 0)
		}
		for i, row := range rows {
			lead := toolResultPad
			if i == 0 {
				lead = r.styles.Dim(toolResultIndent)
			}
			b.WriteString(lead + outcome.of(r.styles)(row) + "\n")
		}
	}
	return b.String()
}

// maxReasonRunes is how much of why a call failed the user is shown.
const maxReasonRunes = 240

// editFailures are the reasons of edit_file that name its parameters, and how they are said to who
// knows nothing of those.
var editFailures = []struct {
	told *regexp.Regexp
	said string
}{
	{regexp.MustCompile(`^edit_file (.+?): (?:edit \d+ of \d+: )?old_text not found in file\b.*`), "the text to replace is not in $1"},
	{regexp.MustCompile(`^edit_file (.+?): (?:edit \d+ of \d+: )?old_text matched (\d+) locations\b.*`), "the text to replace stands in $1 $2 times"},
	{regexp.MustCompile(`^edit_file: (?:edit \d+ of \d+: )?old_text and new_text are identical$`), "the new text is the one that it would replace"},
}

// FailureReason is why a call failed, for the user, out of what the model is told: the
// sentences of its first line that are not too many to read.
func FailureReason(content string) string {
	// The words of a stranger stand in a tag, below a line about it.
	if lines := strings.SplitN(content, "\n", 4); len(lines) > 3 && strings.HasPrefix(content, "<untrusted_") && strings.HasPrefix(lines[1], "[untrusted ") {
		content = lines[2]
	}
	first := strings.TrimSpace(FirstLine(content))
	for _, f := range editFailures {
		if f.told.MatchString(first) {
			return f.told.ReplaceAllString(first, f.said)
		}
	}
	reason := []rune(first)
	if len(reason) <= maxReasonRunes {
		return string(reason)
	}
	cut := string(reason[:maxReasonRunes-1])
	if end := strings.LastIndex(cut, ". "); end > 0 {
		return cut[:end+1]
	}
	return cut + "…"
}

// toolResultIndent starts a tool's result row; toolResultPad lines further
// rows up under its text, toolResultCols columns in.
const (
	toolResultIndent = "  ⎿  "
	toolResultPad    = "     "
	toolResultCols   = 5
)

// styledHead bolds the tool name of "Name(target)".
func (r *Renderer) styledHead(head string) string {
	if name, rest, ok := strings.Cut(head, "("); ok && name != "" {
		return r.styles.Bold(name) + r.styles.Plain("("+rest)
	}
	return r.styles.Plain(head)
}

func firstNonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// toolHead is a tool call as Claude Code shows it, "Bash(go test ./...)",
// after its sub-agent's name when it is not the main agent's.
func toolHead(agentName, riskLabel string) string {
	prefix := ""
	if name := flatten(agentName); name != "" && name != "main" {
		prefix = name + " · "
	}
	raw, target := splitToolLabel(riskLabel)
	name := toolDisplayName(raw)
	if target == "" {
		return prefix + name
	}
	return prefix + name + "(" + target + ")"
}

// splitToolLabel splits a risk label, "bash: go test" or "read_file a.go",
// into the tool's name and its target. A label that does not start with a
// tool name (bash mode's "! cmd") is all name.
func splitToolLabel(label string) (name, target string) {
	label = flatten(label)
	for _, sep := range []string{": ", " "} {
		if n, t, ok := strings.Cut(label, sep); ok && isToolName(n) {
			return n, strings.TrimSpace(t)
		}
	}
	return label, ""
}

// toolDisplayNames holds the names Claude Code gives the tools kode also has, and for its own ones
// such names.
var toolDisplayNames = map[string]string{
	"bash":               "Bash",
	"bash_output":        "BashOutput",
	"bash_kill":          "BashKill",
	"terminal_start":     "Terminal",
	"terminal_type":      "Type",
	"read_file":          "Read",
	"edit_file":          "Update",
	"write_file":         "Write",
	"notebook_edit":      "NotebookEdit",
	"delete_file":        "Delete",
	"move_file":          "Move",
	"lsp_edit":           "Refactor",
	"grep":               "Search",
	"glob":               "Glob",
	"explore_codebase":   "Explore",
	"task":               "Task",
	"start_mode":         "Start",
	"wake_me":            "Wake",
	"kode_info":          "Kode",
	"artifact_write":     "Artifact",
	"artifact_read":      "ReadArtifact",
	"plan_submit":        "SubmitPlan",
	"ask_user":           "Question",
	"todo_write":         "TodoWrite",
	"web_fetch":          "WebFetch",
	"web_search":         "WebSearch",
	"debug_start":        "DebugStart",
	"debug_attach":       "DebugAttach",
	"debug_break":        "DebugBreak",
	"debug_continue":     "DebugContinue",
	"debug_step":         "DebugStep",
	"debug_stack":        "DebugStack",
	"debug_eval":         "DebugEval",
	"debug_stop":         "DebugStop",
	"browser_open":       "BrowserOpen",
	"browser_snapshot":   "BrowserSnapshot",
	"browser_click":      "BrowserClick",
	"browser_type":       "BrowserType",
	"browser_act":        "BrowserAct",
	"browser_screenshot": "BrowserScreenshot",
	"browser_console":    "BrowserConsole",
	"browser_close":      "BrowserClose",
	"team_spawn":         "Start",
	"team_message":       "Message",
	"team_status":        "Team",
	"team_result":        "Result",
	"team_shutdown":      "End",
	"task_create":        "AddTasks",
	"task_list":          "Board",
	"task_get":           "Read",
	"task_claim":         "Take",
	"task_update":        "Update",
	"task_complete":      "Complete",
	"desktop_open":       "OpenApp",
	"desktop_look":       "LookAtApp",
	"desktop_do":         "WorkInApp",
}

func toolDisplayName(raw string) string {
	return cmp.Or(toolDisplayNames[raw], raw)
}

// toolResultText words a tool's result summary like Claude Code: "Read 120
// lines", "Updated a.go with 3 additions and 1 removal", "Done". A shell
// command's own timing is dropped, since the row shows the call's time.
func toolResultText(raw, target, sum string) string {
	switch raw {
	case "bash":
		return shellTiming.ReplaceAllString(toolSummary(raw+" "+target, sum), "")
	case "read_file":
		// read_file reports "path:first-last", or "path (0 lines)".
		if i := strings.LastIndexByte(sum, ':'); i >= 0 {
			if from, to, ok := strings.Cut(sum[i+1:], "-"); ok {
				a, errA := strconv.Atoi(from)
				z, errZ := strconv.Atoi(to)
				if errA == nil && errZ == nil && z >= a {
					return "Read " + countOf(z-a+1, "line", "lines")
				}
			}
		}
		if strings.HasSuffix(sum, "(0 lines)") {
			return "Read 0 lines"
		}
	case "edit_file", "write_file":
		return editResultText(raw, target, toolSummary(raw+" "+target, sum))
	case "notebook_edit":
		file, _, _ := strings.Cut(target, ": ") // behind it stands what is done to which cell
		return editResultText(raw, file, toolSummary(raw+" "+file, sum))
	}
	return toolSummary(raw+" "+target, sum)
}

var shellTiming = regexp.MustCompile(`,? ?\d+(\.\d+)?s$`)

// updatedPrefix starts the heading of an edit's result, before the path of the
// file it changed.
const updatedPrefix = "Updated "

// editResultText turns an edit's "+3 -1; reformatted by gofmt" into "Updated
// a.go with 3 additions and 1 removal; reformatted by gofmt".
func editResultText(raw, path, sum string) string {
	parts := strings.Split(sum, "; ")
	added, removed, counted := 0, 0, false
	if f := strings.Fields(parts[0]); len(f) > 0 && len(f) <= 2 {
		counted = true
		for _, tok := range f {
			n, err := strconv.Atoi(tok[min(1, len(tok)):])
			switch {
			case err != nil:
				counted = false
			case tok[0] == '+':
				added = n
			case tok[0] == '-':
				removed = n
			default:
				counted = false
			}
		}
	}
	rest := parts
	var head string
	switch {
	case counted && raw == "write_file" && removed == 0:
		head, rest = "Wrote "+countOf(added, "line", "lines")+" to "+path, parts[1:]
	case counted:
		var changes []string
		if added > 0 {
			changes = append(changes, countOf(added, "addition", "additions"))
		}
		if removed > 0 {
			changes = append(changes, countOf(removed, "removal", "removals"))
		}
		head, rest = updatedPrefix+path+" with "+strings.Join(changes, " and "), parts[1:]
	case sum == "" || sum == path:
		head, rest = updatedPrefix+path, nil
	default:
		head = updatedPrefix + path
	}
	return strings.Join(append([]string{head}, rest...), "; ")
}

func countOf(n int, one, many string) string {
	return strconv.Itoa(n) + " " + textutil.Plural(n, one, many)
}

func isToolName(s string) bool {
	return s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// toolSummary drops from a result summary the target its label already
// shows: "hello.go:1-7" after "read_file hello.go" reads "lines 1-7", and
// "hello.go (0 lines)" reads "0 lines".
func toolSummary(label, sum string) string {
	_, target, ok := strings.Cut(label, " ")
	if !ok || target == "" {
		return sum
	}
	for _, t := range []string{label, target, filepath.Clean(target)} {
		rest, found := strings.CutPrefix(sum, t)
		if !found {
			continue
		}
		switch {
		case rest == "":
			return ""
		case rest[0] == ':' && len(rest) > 1 && strings.Trim(rest[1:], "0123456789-") == "":
			return "lines " + rest[1:]
		case strings.HasPrefix(rest, ": "):
			return rest[2:]
		case strings.HasPrefix(rest, " (") && strings.HasSuffix(rest, ")"):
			return rest[2 : len(rest)-1]
		}
	}
	return sum
}

// User turns that /resume reprints: in fullscreen, where one scrolls through them, as
// many as fill its rows; 200 take 50 ms.
const (
	transcriptMaxTurns  = 20
	transcriptPageTurns = 200
)

// transcriptPrompt writes a restored user prompt like the submitted input
// line: shaded, or after marker ("> ", or "! " for a bash-mode command) under
// NO_COLOR. Rows wrap short of the last column, continuation rows under the
// text after the marker, each row shaded.
func (r *Renderer) transcriptPrompt(b *strings.Builder, marker, text string) {
	first, cont := " "+marker+" ", "   "
	if r.styles.NoColor() {
		first, cont = marker+" ", "  "
	}
	shade := 0 // the space that closes a shaded row
	if !r.styles.NoColor() {
		shade = 1
	}
	width := max(8, r.cols()-1-len(first)-shade)
	for i, ln := range strings.Split(TermSafe(text), "\n") {
		rows := wrapPlainLine(ln, width, 0)
		marks := wrapMarks(ln, rows)
		for j, row := range rows {
			pfx := cont
			if i == 0 && j == 0 {
				pfx = first
			}
			if marks[j] != "" && r.screen() != nil {
				b.WriteString(r.styles.UserPrompt(pfx) + marks[j] + r.styles.UserPrompt(row+strings.Repeat(" ", shade)) + "\n")
				continue
			}
			if r.styles.NoColor() {
				b.WriteString(strings.TrimRight(pfx+row, " ") + "\n")
				continue
			}
			b.WriteString(r.styles.UserPrompt(pfx+row+" ") + "\n")
		}
	}
}

// FirstLine is the first line of s that has something in it.
func FirstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// contextTags name the blocks kode itself puts into user messages to tell the
// model something the user did not type.
var contextTags = []string{"artifact_comments", "artifact_decision", "diff_comments", "worktree_update", "background_task", "team_message", "goal_status", "memory_note", "user_memory_news", "files_changed", "study", "moved_here", "from_kode"}

// ContextBlock is a block with something for the model that the user did not
// type. The text may quote files and other people, so it cannot end the block or
// begin another one.
func ContextBlock(tag, text string) string {
	return "<" + tag + ">\n" + EscapeContext(text) + "\n</" + tag + ">"
}

// EscapeContext is text as it stands in such a block.
func EscapeContext(text string) string {
	for _, name := range contextTags {
		text = textutil.EscapeTag(text, name)
	}
	return text
}

// UserComments returns the blocks of a user message with what the user wrote at the lines of a diff
// or an artifact, "" when it has none.
func UserComments(content string) string {
	var out []string
	for _, tag := range []string{"artifact_comments", "diff_comments"} {
		for rest := content; ; {
			_, block, found := strings.Cut(rest, "<"+tag+">\n")
			text, after, closed := strings.Cut(block, "\n</"+tag+">")
			if !found || !closed {
				break
			}
			out, rest = append(out, "<"+tag+">\n"+text+"\n</"+tag+">"), after
		}
	}
	return strings.Join(out, "\n")
}

// StripContextBlocks removes those blocks from a user message.
func StripContextBlocks(content string) string {
	for _, tag := range contextTags {
		for {
			before, block, found := strings.Cut(content, "<"+tag+">")
			_, after, closed := strings.Cut(block, "</"+tag+">")
			// A user may ask what the word means. A block of kode, which begins with a line of its
			// own, can have lost its end with a secret that was left out: all behind it is of the block.
			if !found || !closed && !strings.HasPrefix(block, "\n") {
				break
			}
			content = strings.TrimSpace(before + "\n" + after)
		}
	}
	return content
}

// TypedText is how a stored user message reads as what the user typed: a
// /<skill> line was sent to the model as the expanded <skill name="...">
// block, so it shows as "/name" instead of the skill body, and bash-mode
// blocks show as their "! command" lines. What kode told the model with the
// message is left out.
func TypedText(content string) string {
	content = StripAttachedFiles(StripContextBlocks(content))
	if runs, rest := SplitBashContext(content); len(runs) > 0 {
		cmds := make([]string, 0, len(runs)+1)
		for _, run := range runs {
			cmds = append(cmds, "! "+strings.TrimSpace(run.Command))
		}
		if rest = strings.TrimSpace(rest); rest != "" {
			cmds = append(cmds, TypedText(rest))
		}
		return strings.Join(cmds, "\n")
	}
	// A session title is the message collapsed and cut, so only its command
	// may be whole.
	if cmd, _, ok := cutTag(content, bashInputTag); ok {
		return "! " + strings.TrimSpace(cmd)
	}
	if rest, ok := strings.CutPrefix(content, `<skill name="`); ok {
		if name, rest, found := strings.Cut(rest, `"`); found && name != "" {
			return strings.TrimSpace("/" + name + " " + skillArguments(rest))
		}
	}
	return typedTeam(content)
}

// skillArguments is what the user typed behind a skill, out of its tag.
func skillArguments(rest string) string {
	quoted, _ := strings.CutPrefix(rest, " arguments=")
	quoted, err := strconv.QuotedPrefix(quoted)
	if err != nil { // there is none, or this is a title, which is cut anywhere
		return ""
	}
	typed, _ := strconv.Unquote(quoted)
	return typed
}

// How the messages begin that /swarm, /teamwork and /teamwork revise send to the
// model. Most of such a message is from kode: rules, and the form of a
// specification with values that the user has not chosen.
const (
	SwarmOpening     = "I want a team for this, and you are its lead:"
	GoalOpening      = "I want this to be true in the end, and you go on until it is:"
	ChallengeOpening = "I want this looked at with fresh eyes, and you see to it:"
	StudyOpening     = "I want to learn this, and you teach me until I can do it alone:"
	TeamworkOpening  = "I want to hand a longer project to a teamwork run:"
	ReviseOpening    = "Change the specification of the teamwork run "

	// MyLanguage is for all of them: kode writes these messages in English, and the
	// model answered in English who had written the goal in another language.
	MyLanguage = "Write to me, also your questions and the documents for me, in the language that I wrote in myself, not in that of these lines."
)

// typedTeam is the command line behind such a message, or content itself.
func typedTeam(content string) string {
	if rest, ok := strings.CutPrefix(content, ReviseOpening); ok {
		if _, what, ok := strings.Cut(rest, ": "); ok {
			what, _, _ = strings.Cut(what, "\n")
			return "/teamwork revise " + what
		}
	}
	for opening, command := range map[string]string{SwarmOpening: "/swarm ", TeamworkOpening: "/teamwork ", GoalOpening: "/goal ", ChallengeOpening: "/challenge ", StudyOpening: "/study "} {
		if _, rest, ok := strings.Cut(content, "<goal>\n"); ok && strings.HasPrefix(content, opening) {
			goal, _, _ := strings.Cut(rest, "\n</goal>")
			return command + goal
		}
	}
	return content
}

// flatten trims s and shows its line breaks as ⏎.
func flatten(s string) string {
	return strings.NewReplacer("\r\n", "⏎", "\n", "⏎", "\r", "⏎").Replace(strings.TrimSpace(s))
}

// ContextPercent is the share of the context window the last request used, as
// the turn footer shows it, or 0 when unknown.
func ContextPercent(usage llm.TokenUsage, contextWindow int) int {
	if contextWindow <= 0 || usage.InputTokens <= 0 {
		return 0
	}
	return max(1, int(math.Round((float64(usage.InputTokens)/float64(contextWindow))*100.0)))
}

// TurnFooter prints, in one line where it fits, what a turn used, all its steps and sub-agents
// together, how long it took, and how full the context window is.
func (r *Renderer) TurnFooter(used llm.UsageSummary, took time.Duration, contextPercent int) {
	parts := []string{
		fmt.Sprintf("in %s (%.0f%% cached)", FormatTokens(used.InputTokens), used.CacheHitRatio()),
		"out " + FormatTokens(used.OutputTokens),
	}
	if speed := used.TokensPerSecond(); speed > 0 {
		parts = append(parts, fmt.Sprintf("%.0f tok/s", speed))
	}
	if used.HasCostUSD {
		parts = append(parts, fmt.Sprintf("$%.4f", used.TotalCostUSD))
	}
	parts = append(parts, formatElapsed(took))
	if contextPercent > 0 {
		parts = append(parts, fmt.Sprintf("ctx %d%%", contextPercent))
	}
	r.block(func(cols, _ int) string {
		var b strings.Builder
		for _, row := range packParts(max(1, cols-1-2), parts) {
			b.WriteString("  " + r.styles.Dim(row) + "\n")
		}
		return b.String()
	})
}

// BeginStream starts a stateful UTF-8 streaming session that safely reassembles
// multi-byte UTF-8 runes split across SSE chunks before applying TermSafe.
// When SetInteractive is enabled, assistant text is rendered as streaming Markdown.
func (r *Renderer) BeginStream() *StreamSession {
	// The answer is a new block, counted when its first row prints.
	out := &streamHook{w: r.out, first: func() {
		markBlock(r.rows.w, false)
		if r.onStreamOutput != nil {
			r.onStreamOutput()
		}
	}}
	s := &StreamSession{
		out:    out,
		hook:   out,
		styles: r.styles,
		pet:    r.pet,
	}
	if r.interactive {
		if s.unfinished = r.unfinished; s.unfinished != nil {
			out.each = func() { s.unfinished(nil) }
		}
		s.md = newMarkdownStream(out, r.styles, r.widthFn, r.links, nil)
		s.md.onImageRows = r.rows.add
		if scr, ok := r.rows.w.(*Screen); ok {
			s.md.keepIn(scr)
		}
		s.thought.keep, s.thought.now, s.folded = r.keepThought, r.thinksNow, r.folded
	}
	return s
}

// streamHook runs first once, right before anything of the answer shows, and each, if
// it is set, before every write that reaches w.
type streamHook struct {
	w     io.Writer
	first func()
	each  func()
	fired bool
}

func (h *streamHook) fire() {
	if !h.fired {
		h.fired = true
		h.first()
	}
}

func (h *streamHook) Write(p []byte) (int, error) {
	if len(p) > 0 {
		h.fire()
		if h.each != nil {
			h.each()
		}
	}
	return h.w.Write(p)
}

// StreamSession buffers incomplete trailing UTF-8 bytes across Write calls so
// Vietnamese and other multi-byte characters never degrade into U+FFFD.
type StreamSession struct {
	out           io.Writer
	hook          *streamHook
	unfinished    func(rows []string)            // draws the line that is being written, if that is wanted
	folded        func(line, link string) string // set with thought.keep
	styles        Styles
	pet           *Pet
	md            *markdownStream
	textBuf       utf8StreamSanitizer
	reasoningBuf  utf8StreamSanitizer
	thought       foldedThought
	afterThought  bool // the answer still needs a blank line before it
	inReasoning   bool
	wroteAnything bool
	wroteText     bool
	endedNewline  bool
}

// WriteReasoning streams incremental thinking/reasoning deltas in dim text, or
// collects them where ctrl+o can show them.
func (s *StreamSession) WriteReasoning(delta string) error {
	if delta == "" {
		return nil
	}
	safe := s.reasoningBuf.Feed(delta, false)
	if safe == "" {
		return nil
	}
	if s.thought.keep != nil {
		s.thought.add(safe)
		return nil
	}
	s.inReasoning = true
	s.wroteAnything = true
	s.endedNewline = strings.HasSuffix(safe, "\n")
	_, err := io.WriteString(s.out, s.styles.Dim(safe))
	return err
}

// WroteText reports whether a part of the answer was printed.
func (s *StreamSession) WroteText() bool { return s.wroteText }

// WriteText streams incremental assistant answer deltas.
func (s *StreamSession) WriteText(delta string) error {
	if delta == "" {
		return nil
	}
	if err := s.closeThought(); err != nil {
		return err
	}
	if s.inReasoning {
		if tail := s.reasoningBuf.Feed("", true); tail != "" {
			if _, err := io.WriteString(s.out, s.styles.Dim(tail)); err != nil {
				return err
			}
			s.endedNewline = strings.HasSuffix(tail, "\n")
		}
		sep := "\n\n"
		if s.endedNewline {
			sep = "\n"
		}
		if _, err := io.WriteString(s.out, sep); err != nil {
			return err
		}
		s.inReasoning = false
	}

	safe := s.textBuf.Feed(delta, false)
	if safe == "" {
		return nil
	}
	if s.afterThought {
		s.afterThought = false
		if _, err := io.WriteString(s.out, "\n"); err != nil {
			return err
		}
	}
	s.wroteAnything, s.wroteText = true, true
	if s.md != nil {
		s.endedNewline = true
		err := s.md.Write(safe)
		s.showUnfinished()
		return err
	}
	s.endedNewline = strings.HasSuffix(safe, "\n")
	_, err := io.WriteString(s.out, safe)
	return err
}

// Finish flushes any remaining buffered bytes and ensures a trailing newline.
func (s *StreamSession) Finish() error {
	if err := s.closeThought(); err != nil {
		return err
	}
	if remReason := s.reasoningBuf.Feed("", true); remReason != "" {
		s.wroteAnything = true
		s.endedNewline = strings.HasSuffix(remReason, "\n")
		if _, err := io.WriteString(s.out, s.styles.Dim(remReason)); err != nil {
			return err
		}
	}
	if remText := s.textBuf.Feed("", true); remText != "" {
		s.wroteAnything = true
		if s.md != nil {
			if err := s.md.Write(remText); err != nil {
				return err
			}
		} else {
			s.endedNewline = strings.HasSuffix(remText, "\n")
			if _, err := io.WriteString(s.out, remText); err != nil {
				return err
			}
		}
	}
	if s.md != nil {
		if err := s.md.Flush(); err != nil {
			return err
		}
		s.showUnfinished()
		if s.md.wroteAnything {
			s.wroteAnything = true
			s.endedNewline = true
		}
	}
	if s.wroteAnything && s.pet != nil {
		s.pet.Flash("happy")
	}
	if s.wroteAnything && !s.endedNewline {
		_, err := io.WriteString(s.out, "\n")
		return err
	}
	return nil
}

type utf8StreamSanitizer struct {
	pending [utf8.UTFMax]byte
	n       int
	last    rune // the rune before the next one, as TermSafe judges some by it
}

func (u *utf8StreamSanitizer) Feed(chunk string, flush bool) string {
	total := u.n + len(chunk)
	if total == 0 {
		return ""
	}

	combined := make([]byte, total)
	copy(combined, u.pending[:u.n])
	copy(combined[u.n:], chunk)
	u.n = 0

	var out strings.Builder
	out.Grow(total)

	i := 0
	for i < len(combined) {
		if !flush && i == len(combined)-1 && combined[i] == '\r' {
			// The next chunk shows whether it starts a CRLF.
			u.n = 1
			u.pending[0] = '\r'
			break
		}
		if !flush && !utf8.FullRune(combined[i:]) {
			// Save trailing 1..3 bytes that may complete a valid UTF-8 sequence on next chunk.
			rem := len(combined) - i
			if rem < utf8.UTFMax && mightStartValidUTF8(combined[i:]) {
				u.n = rem
				copy(u.pending[:], combined[i:])
				break
			}
		}
		r, width := utf8.DecodeRune(combined[i:])
		i += width
		if r == '\r' && i < len(combined) && combined[i] == '\n' {
			continue // a CRLF line break is a "\n"; a lone "\r" is escaped
		}
		writeSafeRune(&out, u.last, r)
		u.last = r
	}
	return out.String()
}

func mightStartValidUTF8(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	b0 := b[0]
	// Single-byte ASCII or continuation byte (0x80..0xBF) or invalid >0xF4 cannot start a valid multi-byte rune.
	if b0 < 0xC2 || b0 > 0xF4 {
		return false
	}
	for j := 1; j < len(b); j++ {
		if (b[j] & 0xC0) != 0x80 {
			return false
		}
	}
	return true
}

// FormatTokens shortens a token count for a column: 128000 is "128k",
// 1000000 is "1M", 1050000 is "1.05M".
func FormatTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(n)/1e6), "0"), ".") + "M"
	case n >= 1000:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.1f", float64(n)/1e3), "0"), ".") + "k"
	}
	return strconv.Itoa(n)
}

// FormatInt formats an integer with comma thousands separators.
func FormatInt(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 || (n < 0 && len(s) <= 4) {
		return s
	}
	neg := ""
	if s[0] == '-' {
		neg = "-"
		s = s[1:]
	}
	var b strings.Builder
	b.Grow(len(neg) + len(s) + len(s)/3)
	b.WriteString(neg)
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
