package ui

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/rivo/uniseg"
)

// locked runs do with the lock of the editor and gives it back also when do panics: what puts
// the terminal in order on the way out takes it too, and kode would hang with a fault that
// nobody gets to see.
func (e *Editor) locked(do func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	do()
}

func (s *editSession) redrawLocked(showMenu bool) {
	if s.hits = (dockHits{}); s.covered {
		return
	}
	cols, termRows, _ := s.editor.tty.Size()
	if rows := narrowRows(cols); rows != nil && !s.done && s.editor.screen == nil {
		var frame bytes.Buffer
		s.moveToTopLocked(&frame, cols)
		frame.WriteString("\r\x1b[J")
		prefix := frame.Len()
		frame.WriteString(strings.Join(rows, "\r\n"))
		s.finishFrameLocked(&frame, prefix, len(rows)-1, 0, cellPos{row: len(rows) - 1})
		return
	}
	cols = drawnCols(cols)
	// Everything is drawn within cols-1, so no row ends in the last column
	// and makes the terminal wrap on its own.
	width := cols - 1

	var frame bytes.Buffer
	s.moveToTopLocked(&frame, cols)
	frame.WriteString("\r\x1b[J")
	prefix := frame.Len()
	if s.editor.aside.open && !s.done && !s.transient {
		s.drawAsideLocked(&frame, prefix, width, termRows)
		return
	}

	keyLines, petRows := s.aboveBoxLocked(cols, width, termRows)
	row := s.drawPetLocked(&frame, petRows, cols)
	boxTop := row

	// On final submit of a non-empty user message in interactive mode, render
	// a subtle high-contrast shaded prompt line to separate user turns visually.
	if s.done && !s.transient && len(s.clusters) > 0 && !s.editor.styles.NoColor() {
		s.drawSubmittedLocked(&frame, width, prefix)
		return
	}

	// While the user types, the input sits between two rules with the status
	// line under them, as in Claude Code. The final redraw on submit (s.done)
	// drops the box, so only "> text" stays in the scrollback.
	boxed := !s.done && !s.transient
	rule := s.ruleLocked(width)
	if boxed {
		frame.WriteString(rule + "\r\n")
		row++
	}

	statusText, tint := s.statusAndTintLocked()
	row, col := s.drawPromptLocked(&frame, row, width, tint)
	if ph := s.placeholderText(); ph != "" && width-col > 3 {
		frame.WriteString(s.editor.styles.Dim(fitPlaceholder(TermSafe(ph), width-col)))
	}
	baseRow := row
	s.textCol = col
	layout := s.wrapInput(col, cols, width)
	row, col = layout.draw(&frame, baseRow)
	s.hits = dockHits{text: layout, base: baseRow}
	target := layout.cursorCell(s.cursor, s.done)
	cursor := cellPos{row: baseRow + target.row, col: target.col}
	if ghost := s.argHintGhost(); ghost != "" && col+uniseg.StringWidth(ghost) <= width {
		frame.WriteString(s.editor.styles.Dim(ghost))
	}

	if boxed {
		frame.WriteString("\r\n" + rule)
		row++
	}
	row = s.writeQueueLocked(&frame, row, width)
	row += s.belowBoxLocked(&frame, showMenu, keyLines, statusText, cols, width)

	s.finishFrameLocked(&frame, prefix, row, boxTop, cursor)
}

// aboveBoxLocked is the "?" list, with the box (two rules and an empty input
// row) under the pet: when they do not fit the terminal the pet goes, then the
// list ends with where the rest is.
func (s *editSession) aboveBoxLocked(cols, width, termRows int) (keyLines, petRows []string) {
	petRows = s.petRowsLocked(cols)
	if !s.showKeys || s.done {
		return nil, petRows
	}
	const box = 3
	most, rest := 0, "/help lists all"
	if s.editor.view != nil || s.editor.agents.view == boardView {
		rest = "a taller window shows them"
	}
	if termRows > 0 {
		most = max(1, termRows-box)
	}
	keyLines = strings.Split(FormatKeyList(s.editor.helpKeys(), width, most, rest), "\n")
	if termRows > 0 && len(petRows)+box+len(keyLines) > termRows {
		petRows = nil
	}
	return keyLines, petRows
}

// drawPetLocked writes the pet rows into frame and returns the rows they take.
// The pet sits in the rows above the prompt, inside the redrawn region, so the
// final redraw on submit (s.done) leaves it out and it never piles up in the
// scrollback.
func (s *editSession) drawPetLocked(frame *bytes.Buffer, petRows []string, cols int) int {
	if len(petRows) == 0 {
		return 0
	}
	pad := strings.Repeat(" ", cols-s.editor.pet.Width()-1)
	for _, r := range petRows {
		frame.WriteString(pad + r + "\r\n")
	}
	return len(petRows)
}

// ruleLocked is the horizontal rule of the box.
func (s *editSession) ruleLocked(width int) string {
	rule := s.editor.styles.Dim(strings.Repeat("─", max(1, width)))
	if s.bash && !s.editor.styles.NoColor() {
		// Bash mode draws the box in its own color.
		rule = sgrBash + strings.Repeat("─", max(1, width)) + sgrReset
	}
	return rule
}

// statusAndTintLocked is the status line under the box, and the SGR code the
// prompt takes from the tone it reports.
func (s *editSession) statusAndTintLocked() (string, string) {
	statusText, tone := "", ToneNormal
	if s.editor.status != nil && !s.transient {
		statusText, tone = s.editor.status()
	}
	statusText = s.hintText(statusText)
	return statusText, s.editor.styles.toneCode(tone)
}

// drawPromptLocked writes the prompt on the cursor's row from column 0, wrapped
// within width, and returns the row and column the input starts at. The prompt
// is built by kode itself and may carry SGR styling (the dim feedback prompt,
// for one). Those sequences go out as they are and take no columns; everything
// else is drawn like typed text.
func (s *editSession) drawPromptLocked(frame *bytes.Buffer, row, width int, tint string) (int, int) {
	rest := s.prompt
	if s.bash {
		rest = BashPrefix + " "
		if tint = ""; !s.editor.styles.NoColor() {
			tint = sgrBash
		}
	}
	col := 0
	frame.WriteString(tint)
	for rest != "" {
		loc := promptSGR.FindStringIndex(rest)
		text := rest
		if loc != nil {
			text = rest[:loc[0]]
		}
		row, col = writeWrappedText(frame, text, row, col, width)
		if loc == nil {
			break
		}
		frame.WriteString(rest[loc[0]:loc[1]])
		rest = rest[loc[1]:]
	}
	if tint != "" {
		frame.WriteString(sgrReset)
	}
	return row, col
}

// writeWrappedText draws text as typed text, wrapping onto a new row before a
// cluster that would pass width, and returns where it ends.
func writeWrappedText(frame *bytes.Buffer, text string, row, col, width int) (int, int) {
	for _, pcl := range splitGraphemes(text) {
		if w := clusterCols(pcl); col+w > width {
			frame.WriteString("\r\n")
			row++
			col = 0
		}
		frame.WriteString(TermSafe(pcl))
		col += clusterCols(pcl)
	}
	return row, col
}

// inputLayout is the typed input laid out under the prompt: the cell each
// cluster is drawn at, where the text ends, the column its continuation rows
// start at, and the length of a leading "/name" command drawn in the accent
// color (like the prompt's SGR, the escapes take no columns).
type inputLayout struct {
	clusters []string
	pos      []cellPos
	end      cellPos
	indent   int
	cmdLen   int
}

// wrapInput lays the typed clusters out from column start. Continuation rows
// start under the first character after the prompt, so a multi-line message
// reads as one block.
func (s *editSession) wrapInput(start, cols, width int) inputLayout {
	indent := 0
	if start < cols/2 {
		indent = start
	}
	cmdLen := s.commandTokenLen()
	pos, end := wrapRows(s.clusters, start, indent, width)
	return inputLayout{clusters: s.clusters, pos: pos, end: end, indent: indent, cmdLen: cmdLen}
}

// draw writes the laid-out clusters into frame from row base, breaking rows as
// the layout says and drawing a leading "/name" command in the accent color,
// and returns the row and column the input ends at.
func (l inputLayout) draw(frame *bytes.Buffer, base int) (int, int) {
	cur := 0
	newRows := func(to int) {
		for ; cur < to; cur++ {
			frame.WriteString("\r\n" + strings.Repeat(" ", l.indent))
		}
	}
	for i, cl := range l.clusters {
		newRows(l.pos[i].row)
		if i == 0 && l.cmdLen > 0 {
			frame.WriteString(sgrAccent)
		}
		switch cl {
		case "\n":
		case "\t":
			frame.WriteString(strings.Repeat(" ", tabVisualSpaces))
		default:
			frame.WriteString(TermSafe(cl))
		}
		if i == l.cmdLen-1 {
			frame.WriteString(sgrReset)
		}
	}
	newRows(l.end.row)
	return base + l.end.row, l.end.col
}

// cursorCell is the cell the cursor is drawn at: the one of the cluster under
// it, or the end of the text once the input is done.
func (l inputLayout) cursorCell(cursor int, done bool) cellPos {
	if cursor < len(l.clusters) && !done {
		return l.pos[cursor]
	}
	return l.end
}

// clusterAt is the cluster drawn at column col of row, or the last one of that row for a
// place behind it, and false for a row that has none of the text.
func (l inputLayout) clusterAt(row, col int) (at int, ok bool) {
	if row < 0 || row > l.end.row || len(l.clusters) == 0 {
		return 0, false
	}
	if row == l.end.row && col >= l.end.col {
		return len(l.clusters), true
	}
	for i, p := range l.pos {
		if p.row == row && (!ok || p.col <= col) {
			at, ok = i, true
		}
	}
	return at, ok
}

// belowBoxLocked writes the rows under the box: the open menu, else the "?" key
// list, and under either the search bar while the history is searched; the
// footer line only when there is none of them. It returns how many rows they
// take.
func (s *editSession) belowBoxLocked(frame *bytes.Buffer, showMenu bool, keyLines []string, statusText string, cols, width int) int {
	var lines []string
	if showMenu {
		lines = slices.Clip(s.listLinesLocked(cols))
	}
	if len(lines) == 0 {
		for _, ln := range keyLines {
			lines = append(lines, keyRow(ln, s.editor.styles))
		}
	}
	if s.search != nil && !s.done {
		lines = append(lines, s.search.status(s.editor.styles, width))
	}
	if len(lines) == 0 && !s.done {
		if footer := s.footerLine(statusText, width); footer != "" {
			lines = append(lines, footer)
		}
	}
	for _, ln := range lines {
		frame.WriteString("\r\n" + ln)
	}
	return len(lines)
}

// finishFrameLocked puts the cursor back on the cell it belongs at, writes the
// frame and remembers the rows it holds.
func (s *editSession) finishFrameLocked(frame *bytes.Buffer, prefix, row, boxTop int, target cellPos) {
	if up := row - target.row; up > 0 {
		_, _ = fmt.Fprintf(frame, "\x1b[%dA", up)
	}
	frame.WriteByte('\r')
	if target.col > 0 {
		_, _ = fmt.Fprintf(frame, "\x1b[%dC", target.col)
	}

	s.renderedCursorRow = target.row
	s.frameRows = row + 1
	live := s.frameRows
	if s.done {
		live = 0
	}
	s.emitLocked(frame.Bytes(), prefix, live, boxTop)
}

// drawSubmittedLocked draws the sent line shaded, wrapped at word boundaries
// within width, each row under the text after "> ", and writes the frame.
func (s *editSession) drawSubmittedLocked(frame *bytes.Buffer, width, prefix int) {
	lead := strings.TrimSpace(s.prompt)
	if s.bash {
		lead = BashPrefix
	}
	if lead != "" {
		lead += " "
	}
	leadW := uniseg.StringWidth(lead)
	cont := strings.Repeat(" ", leadW)
	// One shaded space pads each side of a row.
	text := strings.Join(s.clusters, "")
	rows := wrapWords(text, max(10, width-leadW-2))
	marks := make([]string, len(rows))
	if s.editor.screen.Active() {
		marks = wrapMarks(TermSafe(text), rows)
	}
	for i, ln := range rows {
		prefix := lead
		if i > 0 {
			frame.WriteString("\r\n")
			prefix = cont
		}
		row := expandTabs(ln) + " "
		if prefix = " " + prefix; marks[i] != "" {
			frame.WriteString(s.editor.styles.UserPrompt(prefix) + marks[i])
			prefix = ""
		}
		frame.WriteString(s.editor.styles.UserPrompt(prefix + row))
	}
	s.renderedCursorRow = len(rows) - 1
	s.frameRows = len(rows)
	s.emitLocked(frame.Bytes(), prefix, 0, 0)
}
