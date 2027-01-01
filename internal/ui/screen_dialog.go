package ui

import (
	"bytes"
	"io"
	"slices"
)

// setDialog is called before a dialog is drawn in the live region, and once it is gone.
func (s *Screen) setDialog(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialog, s.frame, s.frameRows = open, nil, 0
	if rest := s.behind; !open && len(rest) > 0 {
		s.behind = nil
		s.putLocked(rest)
	}
}

// print takes what belongs to the conversation. While a dialog is open it goes above that, whole lines
// at a time.
func (s *Screen) print(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dialog || s.frameRows == 0 && len(s.behind) == 0 {
		s.putLocked(p)
		return len(p), nil
	}
	s.behind = append(s.behind, p...)
	// One that the terminal has wrapped anew, or that is higher than the window, cannot be taken away
	// line by line. What is printed waits for the next one that the dialog draws.
	if cols, height := s.size(); s.frame != nil && cols == s.frameCols && s.frameRows < height {
		frame, rows := s.frame, s.frameRows
		var top bytes.Buffer
		(&inlineFrame{rows: rows}).top(&top)
		s.dialogLocked(top.Bytes(), frame, rows)
	}
	return len(p), nil
}

// writeFrame draws a dialog of some rows: top takes the last frame away, and body is the new one.
func writeFrame(w io.Writer, top, body []byte, rows int) {
	s, ok := w.(*Screen)
	if !ok {
		_, _ = w.Write(slices.Concat(top, body))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialogLocked(top, body, rows)
}

func (s *Screen) dialogLocked(top, body []byte, rows int) {
	lines := bytes.LastIndexByte(s.behind, '\n') + 1
	p := slices.Concat(top, s.behind[:lines])
	if !s.on { // in one write, so that nothing flickers, and to a terminal in raw mode
		p = slices.Concat(top, bytes.ReplaceAll(s.behind[:lines], []byte("\n"), []byte("\r\n")), body)
	}
	s.behind = slices.Clone(s.behind[lines:])
	s.putLocked(p)
	if s.on {
		defer s.onConversationLocked()()
		s.live = 0
		s.feedLocked(body)
		s.live = rows
		s.scheduleLocked()
	}
	s.frame, s.frameRows = slices.Clone(body), rows
	s.frameCols, _ = s.size()
}

// putLocked writes p where the cursor is.
func (s *Screen) putLocked(p []byte) {
	if !s.on {
		s.passLocked(p)
		return
	}
	defer s.onConversationLocked()()
	s.feedLocked(p)
}
