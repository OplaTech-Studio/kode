package ui

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// queuedLine is a message sent from the input box during a turn, kept as
// the box showed it, or the Ctrl+D that ends the session.
type queuedLine struct {
	text   string
	bash   bool
	pastes map[string]string
	images []attachedImage
	eof    bool
	// now marks a message that the user chose to send into the running turn
	// although something before it waits, see goesLocked.
	now bool
	// seq numbers the messages in the order they were first sent, from 1,
	// and the queue is sorted by it.
	seq int
	// late marks what is left in the box of a message that was queued, but still
	// being changed when the turn ended that was to take it.
	late bool
}

// ends reports whether q is the Ctrl+D that ends the session.
func (q queuedLine) ends() bool { return q.eof }

// sendable reports whether q can go into a running turn: plain text, as a
// command, a bash-mode line or an image needs the prompt to run it.
func (q queuedLine) sendable() bool {
	text := strings.TrimSpace(q.text)
	return !q.eof && !q.bash && len(q.images) == 0 && text != "" && !textutil.IsCommand(text)
}

// goesLocked reports whether q goes to the model at the next step of the running
// turn. A plain message does, unless something that was sent before it has to
// wait for the end of the turn and may change what the message is about; if the
// turn ends first, it is the next message.
func (e *Editor) goesLocked(q queuedLine) bool {
	return q.now || q.sendable() && !slices.ContainsFunc(e.queue, func(o queuedLine) bool {
		apart := e.apart != nil && !o.bash && !o.eof && textutil.IsCommand(o.text) && e.apart(o.text)
		return !o.sendable() && !apart && (q.seq == 0 || o.seq < q.seq)
	})
}

// sendNowAction is the action on the row of a message that waits;
// sendingNowNote is on that of one that goes, and waitingNote on that of what no
// turn can take, a command or a line for the shell.
const (
	sendNowAction  = "ctrl+x send now"
	sendingNowNote = "sending at the next step"
	waitingNote    = "runs after this turn"
	soonNote       = "runs after this step"
	leavesNote     = "ctrl+d: kode ends after this turn"
)

// editQueuedHint is drawn in the empty box while messages are queued.
const editQueuedHint = "↑ to edit queued messages"

// queueHit is where a queued row's send-now action was drawn in the input
// box frame: frame row and columns [c0, c1), for the queue entry at index.
type queueHit struct{ row, c0, c1, index int }

// dockHits is the typed text as it was drawn, from row base of the frame.
type dockHits struct {
	text inputLayout
	base int
}

// SentNow is a queued message taken into the running turn: Shown as the box
// showed it, Text with its pastes expanded, as the model gets it.
type SentNow struct{ Shown, Text string }

// TakeSendNow removes the queued messages that go into the running turn and
// returns them, oldest first. The agent loop calls it between steps; a message
// it never takes stays queued and goes as the next message.
func (e *Editor) TakeSendNow() []SentNow {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []SentNow
	var kept []queuedLine
	for _, q := range e.queue {
		if !e.goesLocked(q) {
			kept = append(kept, q)
			continue
		}
		out = append(out, SentNow{Shown: q.text, Text: expandPastes(q.text, q.pastes)})
		e.recordHistoryLocked(q.text, false, q.pastes)
	}
	e.queue = kept
	if st := e.active; len(out) > 0 && st != nil && st.background && !st.done {
		st.redrawLocked(true)
	}
	return out
}

// Unsent is a message that the user has sent and that no turn has taken. One for the shell begins
// with BashPrefix.
type Unsent struct {
	Text   string
	Images []llm.Image
}

// Unsent returns the messages that wait for the end of the turn, oldest first, and what is being
// typed, for a session that goes on in another process. They stay here.
func (e *Editor) Unsent() (waiting []Unsent, draft Unsent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	of := func(q queuedLine) Unsent {
		u := Unsent{Text: expandPastes(q.text, q.pastes)}
		if q.bash {
			u.Text = BashPrefix + u.Text
		}
		for _, img := range q.images {
			u.Images = append(u.Images, img.image)
		}
		return u
	}
	for _, q := range e.queue {
		if !q.eof {
			waiting = append(waiting, of(q))
		}
	}
	if e.draft != nil && !e.draft.blankLocked() {
		draft = of(e.draft.messageLocked())
	}
	return waiting, draft
}

// ShowElsewhere shows the messages under the box that came from another screen and that no turn has
// read yet: who sits here would write the same once more.
func (e *Editor) ShowElsewhere(texts []string) {
	for i := range texts {
		texts[i] = cmp.Or(SingleLineTermSafe(texts[i]), "pictures")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Equal(e.elsewhere, texts) {
		e.elsewhere = texts
		e.redrawActiveLocked()
	}
}

// HasSendNow reports whether TakeSendNow has something to take.
func (e *Editor) HasSendNow() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.ContainsFunc(e.queue, e.goesLocked)
}

// markSendNowLocked marks the queued message at index to be sent into the
// running turn, or with index < 0 the oldest one that waits, and reports
// whether it marked one.
func (e *Editor) markSendNowLocked(index int) bool {
	for i := range e.queue {
		if (index < 0 || i == index) && e.queue[i].sendable() && !e.goesLocked(e.queue[i]) {
			e.queue[i].now = true
			return true
		}
	}
	return false
}

// dockPressed handles a click in the fullscreen input box at frame row and
// column: on a queued row's send-now action it marks that message, and in the
// typed text it puts the cursor there.
func (e *Editor) dockPressed(row, col int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.active
	if st == nil || st.done || st.transient {
		return
	}
	if at, ok := st.hits.text.clusterAt(row-st.hits.base, col); ok && st.search == nil && len(st.hits.text.clusters) == len(st.clusters) {
		if st.cursor != at {
			st.cursor = at
			st.redrawLocked(true)
		}
		return
	}
	if !st.background {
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
	// The send-now marks were meant for the turn that is over.
	for i := range e.queue {
		e.queue[i].now = false
	}
	unsent := false
	if e.draft != nil {
		unsent = len(e.draft.clusters) > 0 || e.draft.taken.seq != 0
		e.draft.taken.now = false
	}
	quit := false
	for len(e.queue) > 0 && e.queue[0].eof {
		e.queue = slices.Delete(e.queue, 0, 1)
		quit = !unsent
	}
	switch {
	case len(e.queue) == 0 && quit:
		return "", true, io.EOF
	case len(e.queue) == 0:
		return "", false, nil
	case quit: // once what was written after Ctrl+D is sent
		e.enqueueLocked(queuedLine{eof: true})
	}
	q := e.queue[0]
	e.queue = slices.Delete(e.queue, 0, 1)
	st := &editSession{editor: e, prompt: prompt}
	st.setEntry(q.text, q.bash)
	st.pastes, st.images = q.pastes, q.images
	return st.submitLocked(), true, nil
}

// enqueueLocked queues q: a new message last, one taken back for editing at
// the place it had.
func (e *Editor) enqueueLocked(q queuedLine) {
	if q.seq == 0 {
		e.queueSeq++
		q.seq = e.queueSeq
	}
	at, _ := slices.BinarySearchFunc(e.queue, q.seq, func(o queuedLine, seq int) int { return cmp.Compare(o.seq, seq) })
	e.queue = slices.Insert(e.queue, at, q)
}

// blankLocked reports whether the box has nothing to send.
func (s *editSession) blankLocked() bool {
	return strings.TrimSpace(strings.Join(s.clusters, "")) == ""
}

// messageLocked is what the box would queue.
func (s *editSession) messageLocked() queuedLine {
	q := queuedLine{text: strings.Join(s.clusters, ""), bash: s.bash, pastes: s.pastes, images: s.images, seq: s.taken.seq}
	q.now = s.taken.now && q.sendable()
	return q
}

// queueLocked queues the box's message, see goesLocked, and empties the box for
// the next one. A queued message that was edited down to nothing
// goes back as it was: only Enter drops it (endEditLocked).
func (s *editSession) queueLocked() {
	switch {
	case !s.blankLocked():
		s.editor.enqueueLocked(s.messageLocked())
	case s.taken.seq != 0:
		s.editor.enqueueLocked(s.taken)
	}
	s.clearLocked()
}

// AsideCommand asks something beside the work.
const AsideCommand = "btw"

// GoalCommand without arguments shows how the goal stands.
const GoalCommand = "goal"

// TasksCommand shows the whole task list, and what runs in the background.
const TasksCommand = "tasks"

// SetAtOnce has run answer the commands typed during a turn that need not wait for
// its end. It reports whether line is one, and must not wait for the answer.
func (e *Editor) SetAtOnce(run func(line string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.atOnce = run
}

// SetApart says which commands have nothing to do with the conversation: while one of them waits
// for the end of the turn, what is sent after it goes to the model.
func (e *Editor) SetApart(is func(line string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.apart = is
}

// SetSoon says of which commands the turn ends between two steps.
func (e *Editor) SetSoon(is func(line string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.soon = is
}

// atOnceLocked runs the command in the box if it need not wait, and reports
// whether it did.
func (s *editSession) atOnceLocked() bool {
	line := strings.TrimSpace(strings.Join(s.clusters, ""))
	if s.bash || s.editor.atOnce == nil || !textutil.IsCommand(line) || !s.editor.atOnce(expandPastes(line, s.pastes)) {
		return false
	}
	s.editor.recordHistoryLocked(line, false, s.pastes)
	s.clearLocked()
	return true
}

// opensPanelLocked reports whether the box holds a command that is answered in the
// panel over the box, between turns too.
func (s *editSession) opensPanelLocked() bool {
	line := strings.ToLower(strings.TrimSpace(strings.Join(s.clusters, "")))
	name, _, _ := strings.Cut(line, " ")
	return (name == "/"+AsideCommand || line == "/"+GoalCommand) && !s.bash && !s.transient && s.editor.atOnce != nil
}

// endEditLocked handles the keys that end the edit of a queued message without
// queuing what is in the box, and reports whether ev was one: Esc puts the
// message back as it was, and Enter in the emptied box drops it.
func (s *editSession) endEditLocked(ev inputEvent) bool {
	switch {
	case s.taken.seq == 0 || s.showKeys:
		return false
	case ev.kind == keyEscape && !s.menuOpen():
		s.editor.enqueueLocked(s.taken)
	case ev.kind == keyEnter && s.blankLocked():
	default:
		return false
	}
	s.notice = ""
	s.clearLocked()
	s.redrawLocked(true)
	return true
}

// promptLocked makes the box used during a turn the one of the prompt after it.
// A queued message that was still being edited is an ordinary draft now, as it
// was if the box is empty; the history has it too, as browsing that replaces a
// draft.
func (s *editSession) promptLocked(prompt string) {
	s.prompt, s.background = prompt, false
	if s.taken.seq != 0 {
		if s.blankLocked() {
			s.setEntry(s.taken.text, s.taken.bash)
			s.pastes, s.images = s.taken.pastes, s.taken.images
		}
		s.editor.recordHistoryLocked(strings.Join(s.clusters, ""), s.bash, s.pastes)
		s.historyCursor = len(s.editor.history)
		s.taken = queuedLine{late: true}
	}
}

// clearLocked empties the box.
func (s *editSession) clearLocked() {
	s.setEntry("", false)
	s.pastes, s.images = nil, nil
	s.taken = queuedLine{}
	s.resetMenu()
	s.historyCursor = len(s.editor.history)
}

// browseQueueLocked takes the next older (delta < 0) or newer queued message
// into the box for editing, putting back the one that was there, and reports
// whether it took one. While it is in the box a message is not in the queue,
// so it cannot be sent half edited. It leaves an unsent draft alone.
func (s *editSession) browseQueueLocked(delta int) bool {
	from := s.taken.seq
	switch {
	case from != 0:
		s.queueLocked()
	case delta > 0:
		return false
	default:
		from = s.editor.queueSeq + 1
	}
	return s.takeQueuedLocked(from, delta)
}

// takeQueuedLocked takes the next queued message older or newer than from into
// the box, if the box is empty, and reports whether there was one.
func (s *editSession) takeQueuedLocked(from, delta int) bool {
	if !s.background || len(s.clusters) > 0 || s.bash {
		return false
	}
	e, next := s.editor, -1
	for i, q := range e.queue {
		switch {
		case q.eof:
		case delta < 0 && q.seq < from:
			next = i
		case delta > 0 && q.seq > from && next < 0:
			next = i
		}
	}
	if next < 0 {
		return false
	}
	q := e.queue[next]
	e.queue = slices.Delete(e.queue, next, next+1)
	s.setEntry(q.text, q.bash)
	s.pastes, s.images, s.taken = q.pastes, q.images, q
	s.menuDismissed = true
	return true
}

// placeholderText is drawn dim in the empty box: what bash mode takes, how to
// edit what is queued, or else the mode.
func (s *editSession) placeholderText() string {
	switch {
	case len(s.clusters) > 0 || s.transient || s.done || s.taken.seq != 0:
	case s.editor.view != nil:
		return s.editor.view.placeholder()
	case s.bash:
		return bashPlaceholder
	case s.editor.agents.view == boardView:
		return "Message " + s.editor.agents.board.to()
	case s.editor.agents.view != "" && !isFold(s.editor.agents.view):
		return "Message " + s.editor.agents.view
	case s.background && slices.ContainsFunc(s.editor.queue, func(q queuedLine) bool { return !q.eof }):
		return editQueuedHint
	case s.editor.suggested.text != "":
		return s.editor.suggested.text
	case s.editor.placeholder != nil:
		return s.editor.placeholder()
	}
	return ""
}

// hintText is the line under the box: what the keys do right now, or in an
// empty box the hint of the mode.
func (s *editSession) hintText(mode string) string {
	switch {
	case s.editor.view != nil && !s.transient:
		return s.editor.view.hintLocked(s)
	case s.notice != "":
		return s.notice
	case s.taken.seq != 0 && s.blankLocked():
		return "enter drops this message · esc keeps it"
	case s.taken.seq != 0 && s.editor.goesLocked(s.messageLocked()):
		return "editing a queued message · enter sends it at the next step · esc cancels"
	case s.taken.seq != 0:
		return "editing a queued message · enter puts it back · esc cancels"
	case s.taken.late && len(s.clusters) > 0 && !s.menuOpen():
		return "this message was not sent yet · enter sends it"
	case s.bash:
		return strings.TrimSpace(BashPrefix+" bash mode "+s.editor.bashIn) + " · esc to exit"
	case len(s.clusters) > 0 && s.editor.agents.view == "":
		if s.background && s.editor.onInterrupt != nil && !s.menuOpen() {
			if !s.messageLocked().sendable() {
				return "esc to stop"
			}
			return "enter sends it at the next step · esc to stop"
		}
		return ""
	case s.background && s.editor.onInterrupt != nil && mode != "":
		mode = "esc to stop" // see escapeLocked
	case s.editor.suggested.text != "" && s.placeholderText() == s.editor.suggested.text:
		mode = strings.TrimSuffix("tab uses the suggested message · "+mode, " · ")
	}
	return s.agentHint(mode)
}

// writeQueueLocked draws the queued messages under the box, whose last frame
// row is row, and returns the frame's last row now: each message on its own
// row, a plain one with when it goes, or the action to send it now, at the end.
func (s *editSession) writeQueueLocked(frame *bytes.Buffer, row, width int) int {
	s.queueHits = s.queueHits[:0]
	if !s.background {
		return row
	}
	for _, text := range s.editor.elsewhere {
		action := sendingNowNote
		if textutil.IsCommand(text) {
			action = waitingNote
		}
		row++
		frame.WriteString("\r\n" + s.editor.styles.Dim(shorten(ellipsize("  from another screen: "+oneLine(text), max(12, width-len(action)-3))+" · "+action, width)))
	}
	for i, q := range s.editor.queue {
		if q.eof {
			row++
			frame.WriteString("\r\n" + s.editor.styles.Dim(shorten("  "+leavesNote, width)))
			continue
		}
		text := q.text
		if q.bash {
			text = BashPrefix + " " + text
		}
		action := waitingNote
		switch {
		case s.editor.goesLocked(q):
			action = sendingNowNote
		case q.sendable():
			action = sendNowAction
		case !q.bash && s.editor.soon != nil && s.editor.soon(q.text):
			action = soonNote
		}
		row++
		aw := uniseg.StringWidth(action)
		if width-aw-3 < 12 { // only one of the two has room
			frame.WriteString("\r\n" + s.editor.styles.Dim(ellipsize("  queued: "+oneLine(text), width)))
			continue
		}
		head := ellipsize("  queued: "+oneLine(text), width-aw-3) + " · "
		frame.WriteString("\r\n" + s.editor.styles.Dim(head))
		if action != sendNowAction {
			frame.WriteString(s.editor.styles.Dim(action))
			continue
		}
		frame.WriteString(s.editor.styles.Accent(action))
		c0 := uniseg.StringWidth(head)
		s.queueHits = append(s.queueHits, queueHit{row: row, c0: c0, c1: c0 + aw, index: i})
	}
	return row
}

// abandonLocked ends an edit that sends nothing (Ctrl+C or Ctrl+D on an empty
// input) and erases the input box, so no bare prompt row stays behind. A
// transient prompt keeps its row, as its question stays meaningful.
func (s *editSession) abandonLocked() {
	if s.transient {
		s.clearMenuAndNewlineLocked()
		return
	}
	s.done = true
	var frame bytes.Buffer
	s.moveToTopLocked(&frame, s.cols())
	frame.WriteString("\r\x1b[J")
	s.emitLocked(frame.Bytes(), frame.Len(), 0, 0)
	s.renderedCursorRow, s.frameRows = 0, 0
}

// park takes the input box away because kode does something else now. What is
// in the box comes back with the next one.
func (s *editSession) park() {
	s.editor.mu.Lock()
	defer s.editor.mu.Unlock()
	if s.transient {
		return
	}
	s.abandonLocked()
	s.editor.draft = s
}

// RefreshFooter redraws the active editor prompt when footer metadata such as
// the running background-process count changes while the input box is open.
func (e *Editor) RefreshFooter() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.redrawActiveLocked()
}

// resized draws what is open again after the terminal got another size in
// fullscreen: the input box, or the dialog or list that has the keys.
func (e *Editor) resized() {
	e.RefreshFooter()
	e.src.poke()
}

func (e *Editor) redrawActiveLocked() {
	if st := e.active; st != nil && !st.done {
		st.redrawLocked(true)
	}
}
