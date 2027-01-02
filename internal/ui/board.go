package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// The board of a team takes the place of the conversation, above the input box,
// as the conversation of a sub-agent does. A question or a dialog shows over it
// at once, and what is typed goes to kode.

// boardView is the board in the list of sub-agents. No agent has such a name.
const boardView = " board"

const (
	boardRefresh = time.Second
	// restingRefresh is for a board on which nobody works: that of a team that has
	// ended stays open for days.
	restingRefresh = 5 * time.Second
)

// What the footer of the board says of the two keys every pane takes: tab
// goes to the next pane, enter opens what is chosen.
const (
	nextPaneHint = "tab next pane"
	openItemHint = "enter to open"
)

// TeamBoard is what the board shows of a team.
type TeamBoard struct {
	Title  string
	Facts  []string  // how it stands, the most important first
	Brief  []string  // the same in few words, for a small screen
	Cost   *PageCost // nil when not reported
	Notice string    // what it waits for the user with
	// Lead is the member that is kode itself, whose conversation is the one
	// under the board. It gets what is typed.
	Lead string
	Over bool // the team has ended, so the lead waits for nobody but the user

	Tasks []BoardTask // or, with Stages, milestones and what is under them
	// Stages are the columns that every milestone goes through.
	Stages []string
	Team   []BoardMember
	Log    []BoardEntry // the oldest first
}

// BoardGroup is the column of a task.
type BoardGroup uint8

const (
	BoardWaiting BoardGroup = iota
	BoardWorking
	BoardBlocked
	BoardDone
	boardGroups
)

// BoardTask is an entry of the board.
type BoardTask struct {
	ID, Title, Owner string
	Group            BoardGroup
	Note             string // what it waits for, or is blocked by
	Asks             string // what its agent needs to know before it goes on
	Detail           string
	Cells            []string  // how far it is in each of the stages
	Under            bool      // part of the milestone above it
	At               time.Time // of its last change, when that is known
}

// BoardMember is an agent of the team.
type BoardMember struct {
	Name string
	Look int // which axolotl it is
	// State is idle, failed, ended or another word; "" is at work.
	State  string
	Usage  string    // "" for what the running agent has used so far
	Cost   *PageCost // nil while not yet counted
	Detail string
}

// BoardEntry is something an agent said or did.
type BoardEntry struct {
	Key      string // no other entry ever has it
	At       time.Time
	From, To string // BoardUser is the user
	Tag      string // what kind of message, or what was done
	Brief    string // the text in a few words, "" for its first sentence
	Text     string
	Good     bool
	Bad      bool
	Stuck    bool // it waits for an answer, and has not failed
}

// BoardUser is who an entry of the user is from.
const BoardUser = "you"

// TeamBoards is where the input box gets the board from.
type TeamBoards struct {
	// Brief is how the team of the session stands, in a few words, or "" when
	// there is none.
	Brief func() string
	// Footer are the parts of the footer that say the same, which an open board
	// takes out.
	Footer func() []string
	// Load reads the board of the kind that a command names, or of the team at
	// work for "".
	Load       func(ctx context.Context, kind string) (TeamBoard, error)
	Kanban     bool // show the tasks in columns
	SaveKanban func(on bool) error
}

// BoardKeys are the keys of the board, listed by "?" in it.
var BoardKeys = []HelpKey{
	{Keys: "tab", Does: "go to the next pane: tasks, team, activity"},
	{Keys: "↑/↓ · pgup/pgdn", Does: "choose in the pane; the end of the activity follows what comes in"},
	{Keys: "enter", Does: "open the agent of what is highlighted; with text in the box, send it to the lead"},
	{Keys: "click", Does: "choose a task or an entry, once more to open its agent; a member opens at once"},
	{Keys: "space", Does: "read what is highlighted over the whole page"},
	{Keys: "ctrl+s", Does: "show the tasks as a list or as a kanban board"},
	{Keys: "ctrl+f", Does: "only the activity of the agent that is highlighted, or all again"},
	{Keys: "ctrl+x", Does: "stop the agent that is highlighted"},
	{Keys: "esc", Does: "go back to the conversation; the team goes on"},
}

type boardPane uint8

const (
	paneTasks boardPane = iota
	paneTeam
	paneLog
	boardPanes
)

// teamBoard is the board while it is open. The editor's mu guards it.
type teamBoard struct {
	kind   string
	data   TeamBoard
	loaded bool
	err    error // why it is not up to date
	kanban bool

	pane boardPane
	// sel is what each pane highlights. "" in the activity is its end.
	sel    [boardPanes]string
	only   string // the agent whose activity is shown, or ""
	reads  bool   // one item takes the page
	scroll int    // of what is read
	page   int    // rows that the last page of it had
	close  context.CancelFunc

	asked   string // the last message to kode from here
	answers int    // of kode before it

	hits    []boardHit // of the page as it was drawn last
	pressed mouseEvent // the click that has begun
}

// SetTeamBoards gives the input box the board of the session's team. ctx is that
// of the session.
func (e *Editor) SetTeamBoards(ctx context.Context, b TeamBoards) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agents.boards, e.agents.ctx = b, ctx
}

// OpenTeamBoard shows the board of the kind that a command names.
func (e *Editor) OpenTeamBoard(ctx context.Context, kind string) error {
	e.mu.Lock()
	load := e.agents.boards.Load
	e.mu.Unlock()
	if load == nil || !e.screen.Active() {
		return errors.New("the board needs the fullscreen display (/tui fullscreen)")
	}
	data, err := load(ctx, kind)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.openBoardLocked(kind)
	e.agents.board.data, e.agents.board.loaded = data, true
	e.showAgentsLocked()
	return nil
}

// openBoardCommandLocked opens the board for a command that is sent during a
// turn. Any other command waits for the end of the turn then, but a board is most
// of use before that.
func (s *editSession) openBoardCommandLocked() bool {
	kind, ok := strings.CutSuffix(strings.TrimSpace(strings.Join(s.clusters, "")), " board")
	kind, slash := strings.CutPrefix(kind, "/")
	e := s.editor
	if !s.background || !ok || !slash || kind != "swarm" && kind != "teamwork" || e.agents.boards.Load == nil || !e.screen.Active() {
		return false
	}
	s.clearLocked()
	ctx := e.agents.ctx
	go func() { // the board is read first: without a team there is none to show
		defer crash.Recover()
		if err := e.OpenTeamBoard(ctx, kind); err != nil {
			e.mu.Lock()
			defer e.mu.Unlock()
			s.notice = oneLine(err.Error())
			e.redrawActiveLocked()
		}
	}()
	return true
}

func (e *Editor) openBoardLocked(kind string) {
	e.closeBoardLocked()
	p := &e.agents
	ctx, cancel := context.WithCancel(p.ctx)
	p.list, p.view = false, boardView
	p.board = &teamBoard{kind: kind, kanban: p.boards.Kanban, close: cancel}
	go e.followBoard(ctx, p.board, p.boards.Load)
}

func (e *Editor) closeBoardLocked() {
	if b := e.agents.board; b != nil {
		b.close()
		e.agents.board = nil
	}
}

// followBoard reads the board until it is closed. It never holds mu while the
// database answers.
func (e *Editor) followBoard(ctx context.Context, b *teamBoard, load func(context.Context, string) (TeamBoard, error)) {
	defer crash.Recover()
	for {
		data, err := load(ctx, b.kind)
		e.mu.Lock()
		if ctx.Err() == nil {
			if b.err = err; err == nil {
				b.data, b.loaded = data, true
			}
		}
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(data.refresh()):
		}
	}
}

// refresh is how long a board shows what it has read.
func (d TeamBoard) refresh() time.Duration {
	if d.Notice != "" && !slices.ContainsFunc(d.Team, func(m BoardMember) bool { return m.State == "" }) {
		return restingRefresh
	}
	return boardRefresh
}

// keys are what a pane can highlight, from top to bottom.
func (b *teamBoard) keys(pane boardPane) []string {
	var out []string
	switch pane {
	case paneTasks:
		for _, t := range b.data.Tasks {
			out = append(out, t.key())
		}
	case paneTeam:
		for _, m := range b.members() {
			out = append(out, m.Name)
		}
	case paneLog:
		for _, l := range b.log() {
			out = append(out, l.Key)
		}
	}
	return out
}

// key tells tasks of two milestones with the same id apart.
func (t BoardTask) key() string { return t.ID + "\x00" + t.Title }

// members are those that can be told something, or that say why not: who works
// comes first, and then the others by how they stand. Of a team that is over all are
// there to be looked at.
func (b *teamBoard) members() []BoardMember {
	out := slices.DeleteFunc(slices.Clone(b.data.Team), func(m BoardMember) bool { return m.State == "ended" })
	if len(out) == 0 && b.data.Notice != "" { // and not only between two of them
		return b.data.Team
	}
	slices.SortStableFunc(out, func(x, y BoardMember) int { return cmp.Compare(b.standing(x), b.standing(y)) })
	return out
}

// standing is how a member stands, "" when it works, in the order of the list.
type standing int

const (
	atWork standing = iota
	hasFailed
	isBlocked
	isIdle
	hasEnded
)

func (s standing) String() string {
	return [...]string{"at work", "failed", "blocked", "idle", "ended"}[s]
}

func (b *teamBoard) standing(m BoardMember) standing {
	switch {
	case m.State == "failed":
		return hasFailed
	case m.State == "ended":
		return hasEnded
	case m.State != "idle":
		return atWork
	case slices.ContainsFunc(b.data.Tasks, func(t BoardTask) bool { return t.Owner == m.Name && t.Group == BoardBlocked }):
		return isBlocked
	}
	return isIdle
}

func (b *teamBoard) log() []BoardEntry {
	if b.only == "" {
		return b.data.Log
	}
	return slices.DeleteFunc(slices.Clone(b.data.Log), func(l BoardEntry) bool { return l.From != b.only && l.To != b.only })
}

// at is the place of the highlight of a pane among its keys, -1 for none.
func (b *teamBoard) at(pane boardPane) int {
	keys := b.keys(pane)
	i := slices.Index(keys, b.sel[pane])
	switch {
	case i >= 0 || len(keys) == 0:
		return i
	case pane == paneLog:
		return len(keys) - 1
	case pane == paneTasks: // what goes on matters more than what is done
		for _, g := range []BoardGroup{BoardWorking, BoardBlocked, BoardWaiting} {
			if i := slices.IndexFunc(b.data.Tasks, func(t BoardTask) bool { return t.Group == g }); i >= 0 {
				return i
			}
		}
	}
	return 0
}

func (b *teamBoard) task() (BoardTask, bool)     { return atOf(b.data.Tasks, b.at(paneTasks)) }
func (b *teamBoard) member() (BoardMember, bool) { return atOf(b.members(), b.at(paneTeam)) }
func (b *teamBoard) entry() (BoardEntry, bool)   { return atOf(b.log(), b.at(paneLog)) }

func atOf[T any](items []T, i int) (item T, ok bool) {
	if i < 0 || i >= len(items) {
		return item, false
	}
	return items[i], true
}

// agent is who the highlighted item is about, or "".
func (b *teamBoard) agent() string {
	switch b.pane {
	case paneTeam:
		m, _ := b.member()
		return m.Name
	case paneLog:
		l, _ := b.entry()
		if l.From == BoardUser {
			return l.To
		}
		return l.From
	}
	t, _ := b.task()
	return t.Owner
}

// move puts the highlight of the pane by places further.
func (b *teamBoard) move(by int) {
	keys := b.keys(b.pane)
	if len(keys) == 0 {
		return
	}
	to := max(0, min(b.at(b.pane)+by, len(keys)-1))
	b.sel[b.pane], b.scroll = keys[to], 0
	if b.pane == paneLog && to == len(keys)-1 {
		b.sel[paneLog] = "" // at the end it follows
	}
}

// moveInColumns moves the highlight of the kanban board.
func (b *teamBoard) moveInColumns(ev inputEvent) bool {
	t, ok := b.task()
	if !ok {
		return false
	}
	columns := b.columns()
	at := slices.IndexFunc(columns[t.Group], func(o BoardTask) bool { return o.key() == t.key() })
	switch ev.kind {
	case keyUp:
		at--
	case keyDown:
		at++
	case keyLeft, keyRight:
		step := 1
		if ev.kind == keyLeft {
			step = -1
		}
		for g := int(t.Group) + step; g >= 0 && g < int(boardGroups); g += step {
			if len(columns[g]) > 0 {
				t.Group = BoardGroup(g)
				break
			}
		}
	default:
		return false
	}
	column := columns[t.Group]
	b.sel[paneTasks], b.scroll = column[max(0, min(at, len(column)-1))].key(), 0
	return true
}

func (b *teamBoard) columns() (out [boardGroups][]BoardTask) {
	for _, t := range b.data.Tasks {
		out[t.Group] = append(out[t.Group], t)
	}
	return out
}

// boardKeyLocked handles the keys of the board and reports whether ev was one.
func (s *editSession) boardKeyLocked(ev inputEvent, empty bool) bool {
	b := s.editor.agents.board
	s.notice = ""
	switch {
	case ev.ctrl == ctrlS:
		s.switchBoardLocked(b)
	case ev.ctrl == ctrlF:
		if name := b.agent(); b.only != "" {
			b.only = ""
		} else {
			b.only = name
		}
	case ev.kind == keyCtrlX:
		s.stopFromBoardLocked(b.agent())
	case !empty:
		if ev.kind == keyEnter {
			b.askLocked(s)
		}
		return false
	case b.readKey(ev):
	case ev.kind == keyTab:
		b.pane, b.scroll = (b.pane+1)%boardPanes, 0
	case ev.kind == keyEnter:
		s.openFromBoardLocked(b.agent())
	case ev.kind == keyText && ev.text == " ":
		b.reads, b.scroll = true, 0
	case b.pane == paneTasks && b.showsColumns(s.lastCols) && b.moveInColumns(ev):
	default:
		return b.moveKey(ev)
	}
	return true
}

// readKey handles the keys while one item takes the page.
func (b *teamBoard) readKey(ev inputEvent) bool {
	if !b.reads {
		return false
	}
	switch {
	case ev.kind == keyEscape, ev.kind == keyText && ev.text == " ":
		b.reads = false
	case ev.kind == keyPageUp:
		b.scroll -= max(1, b.page-1)
	case ev.kind == keyPageDown:
		b.scroll += max(1, b.page-1)
	default:
		return false
	}
	return true
}

func (b *teamBoard) moveKey(ev inputEvent) bool {
	const far = 1 << 20
	switch ev.kind {
	case keyUp, keyLeft:
		b.move(-1)
	case keyDown, keyRight:
		b.move(1)
	case keyPageUp:
		b.move(-10)
	case keyPageDown:
		b.move(10)
	case keyHome, keyCtrlHome:
		b.move(-far)
	case keyEnd, keyCtrlEnd:
		b.move(far)
	default:
		return false
	}
	return true
}

// switchBoardLocked shows the tasks the other way and keeps that choice.
func (s *editSession) switchBoardLocked(b *teamBoard) {
	if len(b.data.Stages) > 0 {
		s.notice = "the milestones of a teamwork run have this one view"
		return
	}
	b.kanban = !b.kanban
	boards := &s.editor.agents.boards
	boards.Kanban = b.kanban
	if b.kanban && !b.showsColumns(s.lastCols) {
		missing := minBoardCols - s.lastCols
		if s.lastCols < indentFrom-2*indentCols { // where the margins come, too, as it gets wider
			missing += 2 * indentCols
		}
		s.notice = fmt.Sprintf("the columns need a terminal that is %d wider; the list stays until then", missing)
	}
	if save, on := boards.SaveKanban, b.kanban; save != nil {
		go func() {
			defer crash.Recover()
			_ = save(on) // the choice holds for this session in any case
		}()
	}
}

func (s *editSession) stopFromBoardLocked(name string) {
	switch {
	case name == "":
		s.notice = "nobody is highlighted"
	case !s.editor.agents.stop(name):
		s.notice = name + " is not at work"
	default:
		s.notice = name + " stops"
	}
}

// openFromBoardLocked shows the conversation of an agent, from where esc comes
// back to the board.
func (s *editSession) openFromBoardLocked(name string) {
	switch {
	case name == "":
		s.notice = "no agent has this yet"
	case name == s.editor.agents.board.data.Lead:
		s.editor.agents.view = ""
	case s.editor.activity.runText(name) == "":
		s.notice = "the conversation of " + name + " is not kept here"
	default:
		s.editor.agents.view = name
	}
}

// to is who gets what is typed.
func (b *teamBoard) to() string {
	if b.data.Lead != "" {
		return "the lead"
	}
	return "kode"
}

// boardHint is what the keys do, the least important ones left out first.
func (s *editSession) boardHint(width int) string {
	b := s.editor.agents.board
	switch {
	case s.notice != "":
		return s.notice
	case b.err != nil:
		return "the board is not up to date: " + oneLine(b.err.Error())
	case len(s.clusters) > 0:
		return "enter to send to " + b.to() + " · esc back to the conversation"
	case b.reads:
		return "space to close · ↑/↓ for the next one · pgup/pgdn to scroll"
	}
	other := "ctrl+s for " + map[bool]string{true: "the list", false: "kanban"}[b.kanban]
	if len(b.data.Stages) > 0 || s.lastCols < minBoardCols && !b.kanban {
		other = "" // the columns are not for these tasks, or need more room
	}
	for _, parts := range [][]string{
		{nextPaneHint, "↑/↓ to choose", openItemHint, "space to read", other, "esc to go back", "? for all keys"},
		{nextPaneHint, openItemHint, "space to read", other, "esc to go back"},
		{nextPaneHint, openItemHint, other, "esc to go back"},
	} {
		line := strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), " · ")
		if visibleWidth(line) <= width {
			return line
		}
	}
	return fitHint(width, "", nextPaneHint, other, "esc to go back")
}
