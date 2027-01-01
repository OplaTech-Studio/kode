package ui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	agentPanelRows    = 8
	agentPanelRefresh = 200 * time.Millisecond
)

// agentPanel is how the user looks at sub-agents, messages one and stops one
// from the input box, in fullscreen: ↓ in the empty box opens the list of them
// under it, and enter puts the conversation of one in the place of kode's.
type agentPanel struct {
	tell func(name, text string) bool
	stop func(name string) bool

	list bool          // the list has the keys
	sel  string        // what it highlights, "" for kode itself
	view string        // whose conversation is shown, "" for kode's; or the link of a fold
	fold string        // the page of the fold
	done chan struct{} // ends the goroutine that keeps both up to date

	ctx    context.Context // of the session
	boards TeamBoards
	board  *teamBoard // while the board is open, also behind a member opened from it
}

// SetAgentControl gives the input box the running sub-agents: tell sends one a
// message and stop ends it. Each is false when it does not run any more.
func (e *Editor) SetAgentControl(tell func(name, text string) bool, stop func(name string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agents.tell, e.agents.stop = tell, stop
}

func (e *Editor) agentRowsLocked() []agentRow {
	if e.agents.tell == nil || e.activity == nil || !e.screen.Active() {
		return nil
	}
	rows := e.activity.agentRows()
	if brief := e.agents.boards.Brief; brief != nil {
		if status := brief(); status != "" {
			rows = slices.Insert(rows, 0, agentRow{name: boardView, title: "board", status: status})
		}
	}
	return rows
}

// footerLocked is the footer without what the open board shows already.
func (e *Editor) footerLocked() (mode string, tone Tone, detail string) {
	mode, tone, detail = e.footer()
	if e.agents.view != boardView || e.agents.boards.Footer == nil {
		return mode, tone, detail
	}
	parts := slices.DeleteFunc(strings.Split(detail, " · "), func(part string) bool { return slices.Contains(e.agents.boards.Footer(), part) })
	return mode, tone, strings.Join(parts, " · ")
}

// showAgentsLocked draws the list and the conversation the panel is at, and
// again as they change until both are closed.
func (e *Editor) showAgentsLocked() {
	p := &e.agents
	text := ""
	if isFold(p.view) {
		text = p.fold
	} else if p.view != "" && p.view != boardView {
		if text = e.activity.runText(p.view); text == "" && p.board != nil {
			p.view = boardView // where the user opened it from
		}
	}
	switch {
	case text != "":
		e.screen.showPage(text)
	case p.view != boardView: // showViewLocked draws the board, in what the box leaves
		p.view = ""
		e.closeBoardLocked()
		e.screen.closePage()
	}
	e.redrawActiveLocked()
	open := p.list || p.view != ""
	switch {
	case !open && p.done != nil:
		close(p.done)
		p.done = nil
	case open && p.done == nil:
		p.done = make(chan struct{})
		go e.refreshAgents(p.done)
	}
}

func (e *Editor) refreshAgents(done chan struct{}) {
	defer crash.Recover()
	tick := time.NewTicker(agentPanelRefresh)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			e.mu.Lock()
			if e.agents.done == done {
				e.showAgentsLocked()
			}
			e.mu.Unlock()
		}
	}
}

// closeAgents goes back to kode's conversation.
func (e *Editor) closeAgents() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agents.list, e.agents.view, e.find = false, "", findPanel{}
	e.showAgentsLocked()
}

// agentKeyLocked handles the keys of the panel and reports whether ev was one.
func (s *editSession) agentKeyLocked(ev inputEvent) bool {
	p := &s.editor.agents
	if v := s.editor.view; v != nil && !s.transient {
		return v.keyLocked(s, ev)
	}
	if s.transient || s.search != nil || s.showKeys {
		return false
	}
	if ev.kind == keyEnter && s.openBoardCommandLocked() {
		return true
	}
	if p.view != "" && s.forKodeLocked(ev) {
		// What it does shows in kode's conversation.
		p.view = ""
		s.editor.showAgentsLocked()
		return false
	}
	if s.menuOpen() {
		return false
	}
	if p.list {
		return s.agentListKeyLocked(ev)
	}
	if !s.agentPageKeyLocked(ev) {
		return false
	}
	s.editor.showAgentsLocked()
	return true
}

// agentPageKeyLocked handles the keys while the list is closed: those that open
// it, and those of the page that is shown.
func (s *editSession) agentPageKeyLocked(ev inputEvent) bool {
	p := &s.editor.agents
	empty := len(s.clusters) == 0 && !s.bash && s.taken.seq == 0
	switch {
	case p.view == boardView && s.boardKeyLocked(ev, empty):
	case ev.kind == keyLeft && empty && p.view == "" && s.editor.onLeave != nil:
		s.notice = s.editor.onLeave()
		s.redrawLocked(true)
		return true
	case ev.kind == keyDown && empty && s.historyCursor == len(s.editor.history):
		rows := s.editor.agentRowsLocked()
		if len(rows) == 0 {
			return false
		}
		p.list, p.sel = true, p.view
		if p.sel == "" {
			p.sel = rows[max(0, slices.IndexFunc(rows, func(r agentRow) bool { return r.running }))].name
		}
	case ev.kind == keyCtrlO && isFold(p.view): // the key that opened it closes it
		p.view = ""
	case ev.kind == keyEscape && p.view != "" && !s.bash:
		s.notice = "" // it was about what is left now
		if p.board != nil && p.view != boardView {
			p.view = boardView
			break
		}
		p.view = ""
	case ev.kind == keyEnter && p.view != "" && p.view != boardView && s.taken.seq == 0 && !s.blankLocked() && !s.continuesLocked():
		s.tellAgentLocked()
	default:
		return false
	}
	return true
}

// forKodeLocked reports whether ev acts on kode whatever is shown: sending a
// command or a bash line, and the keys that print or pin something there.
func (s *editSession) forKodeLocked(ev inputEvent) bool {
	if ev.kind == keyEnter && isFold(s.editor.agents.view) {
		return true
	}
	if ev.kind == keyEnter {
		return s.bash && !s.blankLocked() || strings.HasPrefix(strings.Join(s.clusters, ""), "/")
	}
	return ev.kind == keyCtrlO && !isFold(s.editor.agents.view) || ev.kind == keyCtrlT
}

func (s *editSession) agentListKeyLocked(ev inputEvent) bool {
	p, rows := &s.editor.agents, s.editor.agentRowsLocked()
	at := slices.IndexFunc(rows, func(r agentRow) bool { return r.name == p.sel }) // -1 is kode
	s.notice = ""
	taken := true
	switch {
	case ev.kind == keyUp && at < 0:
		p.list = false
	case ev.kind == keyUp && at == 0:
		p.sel = ""
	case ev.kind == keyUp:
		p.sel = rows[at-1].name
	case ev.kind == keyDown:
		p.sel = rows[min(at+1, len(rows)-1)].name
	case ev.kind == keyEnter && p.sel == boardView:
		s.editor.openBoardLocked("")
	case ev.kind == keyEnter:
		p.list, p.view = false, p.sel
	case ev.kind == keyText && ev.text == "x" && at >= 0 && p.sel != boardView:
		if !p.stop(p.sel) {
			s.notice = p.sel + " has ended already"
		}
	case ev.kind == keyMouse || ev.kind == keyPageUp || ev.kind == keyPageDown || ev.kind == keyNotice,
		ev.kind == keyText && ev.text == "": // a key that has no meaning here
		return false
	default:
		p.list = false
		taken = ev.kind == keyEscape // anything else is for the box
	}
	s.editor.showAgentsLocked()
	return taken
}

// tellAgentLocked sends what is in the box to the sub-agent that is shown.
func (s *editSession) tellAgentLocked() {
	e, q := s.editor, s.messageLocked()
	name := e.agents.view
	switch {
	case !q.sendable():
		s.notice = "only text can go to a sub-agent · esc back to kode"
	case !e.agents.tell(name, expandPastes(q.text, q.pastes)):
		to := "kode"
		if e.agents.board != nil {
			to = e.agents.board.to()
		}
		s.notice = "not sent, as " + name + " has ended · esc takes the text to " + to
	default:
		e.activity.SubagentTold(name, q.text)
		e.recordHistoryLocked(q.text, false, q.pastes)
		s.clearLocked()
		e.screen.jumpToBottom()
	}
}

// agentHint is what the keys do while the conversation of a sub-agent is
// shown, or that there are any to look at.
func (s *editSession) agentHint(mode string) string {
	rows := s.editor.agentRowsLocked()
	view := s.editor.agents.view
	running := slices.ContainsFunc(rows, func(r agentRow) bool { return r.running && (view == "" || r.name == view) })
	back, waits := "esc back to kode", ", which waits for you"
	if s.editor.agents.board != nil {
		back, waits = "esc back to the board", ""
	}
	switch {
	case view == boardView:
		return s.boardHint(s.lastCols - 1)
	case view == "" && len(rows) > 0 && rows[0].name == boardView:
		return "↓ for the team · " + mode
	case view == "" && running:
		return "↓ for sub-agents · " + mode
	case view == "":
		return mode
	case isFold(view):
		return back + " · pgup and pgdn to scroll"
	case !running:
		return back + " · " + view + " has ended"
	case !s.background:
		return back + waits + " · enter sends to " + view
	}
	return back + " · enter sends to " + view + " · ↓ for the others"
}

// agentLinesLocked draws the list: kode itself, then its sub-agents.
func (s *editSession) agentLinesLocked(cols int) []string {
	p := &s.editor.agents
	if !p.list {
		return nil
	}
	st := s.editor.styles
	rows := append([]agentRow{{title: "kode", status: "the conversation"}}, s.editor.agentRowsLocked()...)
	at := max(0, slices.IndexFunc(rows, func(r agentRow) bool { return r.name == p.sel }))
	nameW := 0
	for i := range rows {
		rows[i].title = ellipsize(oneLine(rows[i].title), cols/2)
		nameW = max(nameW, uniseg.StringWidth(rows[i].title))
	}
	visible := min(len(rows), agentPanelRows)
	top := max(0, min(at-visible/2, len(rows)-visible))
	lines := make([]string, 0, visible+1)
	for i, r := range rows[top : top+visible] {
		pad := strings.Repeat(" ", nameW-uniseg.StringWidth(r.title)+2)
		status := ellipsize(oneLine(r.status), max(4, cols-nameW-6))
		if top+i == at {
			lines = append(lines, st.Accent("❯ "+r.title+pad+status))
		} else {
			lines = append(lines, "  "+r.title+pad+st.Dim(status))
		}
	}
	hint := s.notice
	if hint == "" {
		parts := []string{"↑/↓ to choose", "enter to open", "x to stop", "esc to go back"}
		if !rows[at].running {
			parts = slices.Delete(parts, 2, 3)
		}
		if visible < len(rows) {
			parts = append([]string{fmt.Sprintf("%d/%d", at+1, len(rows))}, parts...)
		}
		hint = fitHint(cols-3, "↑/↓ to choose", parts...)
	}
	return append(lines, st.Dim("  "+ellipsize(hint, cols-3)))
}

// continuesLocked reports whether enter only breaks the line, as the text
// before the cursor ends in a backslash.
func (s *editSession) continuesLocked() bool {
	return !s.transient && s.cursor > 0 && s.clusters[s.cursor-1] == "\\"
}

// listLinesLocked is the list under the box, if one is open: the "/" menu, the
// "@" menu or the sub-agents.
func (s *editSession) listLinesLocked(cols int) []string {
	if lines := s.menuLinesLocked(cols); len(lines) > 0 {
		return lines
	}
	if lines := s.fileMenuLinesLocked(cols); len(lines) > 0 {
		return lines
	}
	return s.agentLinesLocked(cols)
}
