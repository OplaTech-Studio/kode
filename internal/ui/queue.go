package ui

import (
	"bytes"
	"io"
	"slices"
	"strings"

	"github.com/rivo/uniseg"
)

// queuedLine is a message sent from the input box during a turn, kept as
// the box showed it, or the Ctrl+D that ends the session.
type queuedLine struct {
	text   string
	bash   bool
	pastes map[string]string
	images []attachedImage
	eof    bool
	// now marks a message the user chose to send into the running turn; it
	// goes at the turn's next step (TakeSendNow), or as the next message
	// when the turn ends first.
	now bool
}

// sendable reports whether q can go into a running turn: plain text, as a
// command, a bash-mode line or an image needs the prompt to run it.
func (q queuedLine) sendable() bool {
	text := strings.TrimSpace(q.text)
	return !q.eof && !q.bash && len(q.images) == 0 && text != "" && !strings.HasPrefix(text, "/")
}

// sendNowAction is the queued row's action; sendingNowNote replaces it once
// chosen.
const (
	sendNowAction  = "ctrl+x send now"
	sendingNowNote = "sending at the next step"
)

// queueHit is where a queued row's send-now action was drawn in the input
// box frame: frame row and columns [c0, c1), for the queue entry at index.
type queueHit struct{ row, c0, c1, index int }

// SentNow is a queued message taken into the running turn: Shown as the box
// showed it, Text with its pastes expanded, as the model gets it.
type SentNow struct{ Shown, Text string }

// TakeSendNow removes the queued messages the user chose to send now and
// returns them, oldest first. The agent loop calls it between steps; a
// message it never takes stays queued and goes as the next message.
func (e *Editor) TakeSendNow() []SentNow {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []SentNow
	kept := e.queue[:0]
	for _, q := range e.queue {
		if !q.now {
			kept = append(kept, q)
			continue
		}
		out = append(out, SentNow{Shown: q.text, Text: expandPastes(q.text, q.pastes)})
		e.recordHistoryLocked(q.text, false, q.pastes)
	}
	clear(e.queue[len(kept):])
	e.queue = kept
	if st := e.active; len(out) > 0 && st != nil && st.background && !st.done {
		st.redrawLocked(true)
	}
	return out
}

// markSendNowLocked marks the queued message at index to be sent into the
// running turn, or with index < 0 the oldest one not marked yet, and
// reports whether it marked one.
func (e *Editor) markSendNowLocked(index int) bool {
	for i := range e.queue {
		if (index < 0 || i == index) && !e.queue[i].now && e.queue[i].sendable() {
			e.queue[i].now = true
			return true
		}
	}
	return false
}

// dockPressed handles a click in the fullscreen input box at frame row and
// column: on a queued row's send-now action it marks that message.
func (e *Editor) dockPressed(row, col int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.active
	if st == nil || !st.background || st.done {
		return
	}
	for _, h := range st.queueHits {
		if h.row == row && col >= h.c0 && col < h.c1 && e.markSendNowLocked(h.index) {
			st.redrawLocked(true)
			return
		}
	}
}

// popQueued sends the oldest message queued from the input box during a
// turn: it is drawn as a sent line under prompt and returned, as if typed
// now. ok is false when nothing is queued.
func (e *Editor) popQueued(prompt string) (line string, ok bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastPrompt = prompt
	if len(e.queue) == 0 {
		return "", false, nil
	}
	q := e.queue[0]
	e.queue = slices.Delete(e.queue, 0, 1)
	if q.eof {
		return "", true, io.EOF
	}
	st := &editSession{editor: e, prompt: prompt}
	st.setEntry(q.text, q.bash)
	st.pastes, st.images = q.pastes, q.images
	return st.submitLocked(), true, nil
}

// queueLocked keeps the box's message for when the turn is over and empties
// the box for the next one.
func (s *editSession) queueLocked() {
	e := s.editor
	e.queue = append(e.queue, queuedLine{text: strings.Join(s.clusters, ""), bash: s.bash, pastes: s.pastes, images: s.images})
	s.setText("", 0)
	s.bash = false
	s.pastes, s.images = nil, nil
	s.resetMenu()
	s.historyCursor = len(e.history)
	s.redrawLocked(true)
}

// writeQueueLocked draws the queued messages under the box, whose last frame
// row is row, and returns the frame's last row now: each message on its own
// row, a plain one with its send-now action at the end.
func (s *editSession) writeQueueLocked(frame *bytes.Buffer, row, width int) int {
	s.queueHits = s.queueHits[:0]
	if !s.background {
		return row
	}
	for i, q := range s.editor.queue {
		if q.eof {
			continue
		}
		text := q.text
		if q.bash {
			text = BashPrefix + " " + text
		}
		action := ""
		switch {
		case q.now:
			action = sendingNowNote
		case q.sendable():
			action = sendNowAction
		}
		row++
		if action == "" {
			frame.WriteString("\r\n" + s.editor.styles.Dim(ellipsize("  queued: "+oneLine(text), width)))
			continue
		}
		aw := uniseg.StringWidth(action)
		head := ellipsize("  queued: "+oneLine(text), max(12, width-aw-3)) + " · "
		frame.WriteString("\r\n" + s.editor.styles.Dim(head))
		if q.now {
			frame.WriteString(s.editor.styles.Dim(action))
			continue
		}
		frame.WriteString(s.editor.styles.Accent(action))
		c0 := uniseg.StringWidth(head)
		s.queueHits = append(s.queueHits, queueHit{row: row, c0: c0, c1: c0 + aw, index: i})
	}
	return row
}
