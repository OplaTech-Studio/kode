package ui

import (
	"bytes"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// The line that the model is writing cannot be printed for good yet: the next word may
// make a heading, a link or a table of it. Until it can, it is drawn in the place of the
// spinner, as it would look if it ended here, and drawn again with every word.

const (
	// maxUnfinishedRows is how much of a table or a drawing is shown while it grows.
	maxUnfinishedRows = 10
	// maxUnfinishedBytes is how much is laid out anew for every word.
	maxUnfinishedBytes = 4 << 10
)

// unfinished is the rows of what m holds back.
func (m *markdownStream) unfinished() []string {
	line := m.lineBuf.String()
	size := len(line) - m.progOff
	for _, held := range [][]string{m.tableRaw, m.formula, m.drawing} {
		for _, ln := range held {
			size += len(ln)
		}
	}
	if size > maxUnfinishedBytes {
		tail := textutil.TailUTF8(line, m.innerWidth())
		return []string{"  " + m.styles.Dim(strings.TrimSpace(tail))}
	}
	var b bytes.Buffer
	p := *m
	p.out, p.lineBuf, p.links, p.onImageRows, p.imgBudget = &b, strings.Builder{}, nil, nil, new(int)
	if _, rest, _ := parseQuotePrefix(line, maxQuoteDepth); strings.Trim(rest, " `~") == "" { // a fence or empty quote bar, perhaps
		line = ""
	}
	_ = p.showHeld(line) // a buffer takes everything
	if b.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
}

// showHeld prints what m holds back and then line, which is not over.
func (m *markdownStream) showHeld(line string) error {
	if m.inCode {
		return m.showHeldCode(line)
	}
	m.tableRaw, m.formula = slices.Clone(m.tableRaw), slices.Clone(m.formula)
	if line != "" {
		limit := maxQuoteDepth
		if len(m.formula) > 0 {
			limit = m.quoteDepth
		}
		depth, inner, _ := parseQuotePrefix(line, limit)
		switch {
		case !m.progActive && depth == m.quoteDepth && len(m.tableRaw) > 0 && strings.HasPrefix(strings.TrimSpace(inner), "|"):
			m.tableRaw = append(m.tableRaw, strings.TrimRight(inner, " |")+" |")
		case !m.progActive && depth == m.quoteDepth && len(m.formula) > 0:
			m.formula = append(m.formula, inner)
		default:
			if err := m.processLine(line); err != nil {
				return err
			}
		}
	}
	if err := m.flushPendingTable(); err != nil {
		return err
	}
	return m.flushMath()
}

func (m *markdownStream) showHeldCode(line string) error {
	held := slices.Clone(m.drawing)
	if line != "" {
		depth, inner, _ := parseQuotePrefix(line, m.quoteDepth)
		if depth < m.quoteDepth {
			for _, ln := range held {
				if err := m.emitCodeLine(ln); err != nil {
					return err
				}
			}
			if err := m.setQuoteDepth(depth); err != nil {
				return err
			}
			return m.processLine(line)
		}
		if strings.Trim(inner, " `~") != "" {
			held = append(held, m.codeText(inner))
		}
	}
	for _, ln := range held {
		if err := m.emitCodeLine(ln); err != nil {
			return err
		}
	}
	return nil
}

// forget drops what m holds back, for an answer that comes again from its beginning.
func (m *markdownStream) forget() {
	m.lineBuf.Reset()
	m.tableRaw, m.formula, m.drawing, m.drawingOpen = nil, nil, nil, 0
	m.inCode, m.drawn, m.quoteDepth = false, false, 0
	m.progActive, m.progLayout, m.progOff, m.progRetry = false, inlineLayout{}, 0, 0
}

// Drop ends the stream of an answer that broke off and is asked for again: the rows that
// are printed stay, the unfinished line does not, as it would stand there twice.
func (s *StreamSession) Drop() error {
	if s.md != nil {
		s.md.forget()
		s.textBuf = utf8StreamSanitizer{}
	}
	return s.Finish()
}

// showUnfinished draws the line that is being written.
func (s *StreamSession) showUnfinished() {
	if s.unfinished == nil {
		return
	}
	rows := s.md.unfinished()
	if len(rows) > 0 {
		s.hook.fire()
	}
	s.unfinished(rows)
}

// unfinishedLine shows rows under the answer until it is called again; nil takes them
// away, which comes before anything is printed.
func (a *Activity) unfinishedLine(rows []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase != phaseStreaming || len(rows) > 0 && slices.Equal(rows, a.unfinished) {
		return
	}
	a.unfinished, a.heard = rows, a.now()
	// One write for both, so that nothing flickers.
	frame := a.clearSeqLocked()
	next, n := a.drawSeqLocked()
	if frame = append(frame, next...); len(frame) > 0 {
		writeLive(a.r.statusOut(), frame, n)
	}
}

// unfinishedSeqLocked is the frame of the unfinished line and its rows, with a last one
// that says so when the answer stands still.
func (a *Activity) unfinishedSeqLocked() ([]byte, int) {
	most := maxUnfinishedRows
	if a.height != nil && a.height() > 0 {
		most = max(1, min(most, a.height()/2))
	}
	rows := slices.Clone(a.unfinished[max(0, len(a.unfinished)-most):])
	quiet := a.quietLocked(a.now())
	if a.stands = quiet > 0 && a.animate; a.stands {
		rows = append(rows, "  "+a.r.styles.Dim("no more from the provider for "+formatElapsed(quiet)+" · "+a.StopHelp()))
	}
	if len(rows) == 0 {
		return nil, 0
	}
	for i := range rows {
		rows[i] = clipStyled(rows[i], a.cols()-1)
	}
	a.shownRows = len(rows)
	return []byte(hideCursor + strings.Join(rows, "\r\n")), len(rows)
}

// cols is the width of the terminal.
func (a *Activity) cols() int {
	if a.width != nil {
		if w := a.width(); w > 0 {
			return w
		}
	}
	return defaultTermWidth
}
