package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

// teamRig is a box whose session has a team: ann and bo, with ann at work.
type teamRig struct {
	*agentRig
	mu     sync.Mutex
	data   TeamBoard
	failed error
	kinds  []string
	saved  []bool
}

func (r *teamRig) change(do func(b *TeamBoard)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	do(&r.data)
}

func clockAt(minute int) time.Time { return time.Date(2026, 12, 25, 10, minute, 0, 0, time.Local) }

func teamData() TeamBoard {
	return TeamBoard{
		Title: "swarm · mend the shop", Facts: []string{"1/4 done", "$0.10 of $1.00"}, Lead: "lead",
		Tasks: []BoardTask{
			{ID: "1", Title: "read the cart", Owner: "ann", Group: BoardDone, Detail: "evidence: cart.go:7"},
			{ID: "2", Title: "mend the cart", Owner: "ann", Group: BoardWorking, Detail: "done when: the total is right"},
			{ID: "3", Title: "try the payment", Owner: "bo", Group: BoardBlocked, Note: "needs a key"},
			{ID: "4", Title: "write it down", Group: BoardWaiting, Note: "after 2, 3"},
		},
		Team: []BoardMember{{Name: "ann", Look: 0, Usage: "12k tokens"}, {Name: "bo", Look: 1, State: "idle", Detail: "you try things"}},
		Log: []BoardEntry{
			{Key: "e1", At: clockAt(1), From: "ann", Tag: "took task 1"},
			{Key: "m1", At: clockAt(2), From: "ann", To: "bo", Tag: "finding", Text: "the total is a float\nin cart.go"},
			{Key: "e2", At: clockAt(3), From: "bo", Tag: "task 3 blocked", Text: "needs a key", Bad: true},
		},
	}
}

func newTeamRig(t *testing.T) *teamRig {
	t.Helper()
	r := &teamRig{agentRig: newAgentRig(t), data: teamData()}
	r.tty.resize(110, 40)
	r.scr.resized()
	r.a.SubagentStart(ToolCall{Label: "ann"}, "ann", "Task 2 is yours", true)
	r.ed.SetTeamBoards(r.ctx, TeamBoards{
		Brief: func() string { return "swarm 1/4" },
		Load: func(_ context.Context, kind string) (TeamBoard, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.kinds = append(r.kinds, kind)
			b := r.data
			b.Log = slices.Clone(b.Log)
			return b, r.failed
		},
		SaveKanban: func(on bool) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.saved = append(r.saved, on)
			return nil
		},
	})
	r.ed.RefreshFooter()
	return r
}

func (r *teamRig) open(t *testing.T) {
	t.Helper()
	if err := r.ed.OpenTeamBoard(r.ctx, "swarm"); err != nil {
		t.Fatal(err)
	}
	r.waitText(t, "Message the lead")
	r.waitText(t, "❯ Tasks · 1/4")
}

func TestTheBoardIsInTheListOfAgents(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.waitText(t, "↓ for the team")
	r.typeKeys(t, down)
	rows := strings.Join(r.waitScreen(t, "the list", shows("board")), "\n")
	if !strings.Contains(rows, "swarm 1/4") || strings.Contains(rows, "❯ board") {
		t.Errorf("the list has the board, and highlights who works:\n%s", rows)
	}
	r.typeKeys(t, up+"x") // the board cannot be stopped
	r.settle(t)
	if got := r.asked(); len(got) != 0 {
		t.Errorf("x on the board asked for %q", got)
	}
	r.typeKeys(t, esc)
	r.waitGone(t, "swarm 1/4")
	r.typeKeys(t, strings.Repeat("\x7f", 1)+down+up+"\r")
	for _, want := range []string{"mend the shop", "$0.10 of $1.00", "2 mend the cart", "after 2, 3", "bo", "the total is a float"} {
		r.waitText(t, want)
	}
	r.waitGone(t, "what kode said")
	r.typeKeys(t, esc)
	r.waitText(t, "what kode said")
	r.waitGone(t, "mend the shop")
}

func TestWhatIsTypedOnTheBoardGoesToTheLead(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	r.typeKeys(t, "look at the tests")
	r.waitText(t, "enter to send to the lead")
	r.typeKeys(t, "\r")
	r.waitText(t, "Message the lead")
	if r.queued() != 1 || len(r.asked()) != 0 {
		t.Errorf("queued for kode: %d, told an agent: %q", r.queued(), r.asked())
	}
	r.typeKeys(t, "/help\r") // a command shows in the conversation
	r.waitText(t, "what kode said")
}

// The board hides the conversation, so what is said to kode from it, and the answer, are
// shown on it: with an item read over the whole page, too.
func TestTheBoardShowsTheAnswer(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.a.Answered("The team is at work. More later.")
	r.a.noteTurn("", true) // it waits for mail
	r.open(t)
	r.waitText(t, "lead: The team is at work · esc shows all of it")
	r.typeKeys(t, "\t ") // reads a member
	r.waitText(t, "space to close")
	r.typeKeys(t, "how far\\")
	r.typeKeys(t, "\r")
	r.waitGone(t, "the answer comes here")
	r.typeKeys(t, "are you?\r")
	r.waitText(t, "> how far are you?")
	r.waitText(t, "lead has it, and the answer comes here")
	r.a.Answered("**15 of 16** are done:\n\n- one\n- two\n- three\n- four\n- five\n- six\n- seven\n- eight\n- nine\n- ten\n- eleven\n- twelve\n- thirteen")
	r.ed.RefreshFooter()
	rows := strings.Join(r.waitScreen(t, "the answer", shows("⏺ 15 of 16 are done:")), "\n")
	for _, want := range []string{"> how far are you?", "more lines · esc shows all of it", "Message the lead"} {
		if !strings.Contains(rows, want) {
			t.Errorf("no %q in\n%s", want, rows)
		}
	}
	r.typeKeys(t, " ")
	r.waitText(t, "+ Tasks · 1/4") // there is still room for the board
	r.typeKeys(t, "/help\r")
	r.waitText(t, "what kode said")
}

// During a turn a command waits for its end. The board is of most use before it.
func TestTheBoardOpensDuringATurn(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	for _, line := range []string{"/swarm boards", "/swarm board the game"} {
		r.typeKeys(t, line+"\r")
		r.settle(t)
	}
	if r.queued() != 2 {
		t.Fatalf("%d lines wait for the end of the turn, want 2", r.queued())
	}
	r.typeKeys(t, "/teamwork board\r")
	r.waitText(t, "Message the lead")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queued() != 2 || !slices.Contains(r.kinds, "teamwork") {
		t.Errorf("queued %d, boards read %q", r.queued(), r.kinds)
	}
}

// Without a team there is no board: the user stays where they are and hears why.
func TestTheBoardStaysClosedWithoutATeam(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.mu.Lock()
	r.failed = errors.New("there is no team in this session")
	r.mu.Unlock()
	r.typeKeys(t, "/swarm board\r")
	r.waitText(t, "there is no team in this session")
	r.waitText(t, "what kode said")
	if r.queued() != 0 {
		t.Errorf("%d lines wait, want none", r.queued())
	}
}

func TestTheKeysOfTheBoard(t *testing.T) {
	t.Parallel()
	const tab, ctrlX = "\t", "\x18"
	r := newTeamRig(t)
	r.open(t)
	r.waitText(t, "❯ ■ 2 mend the cart") // what goes on, not what is done
	r.waitText(t, "done when: the total is right")
	r.typeKeys(t, down+down)
	r.waitText(t, "❯ □ 4 write it down")
	r.typeKeys(t, "\r")
	r.waitText(t, "no agent has this yet")
	r.typeKeys(t, tab)
	r.waitText(t, "❯ Team")
	r.typeKeys(t, down)
	r.waitText(t, "you try things")
	r.typeKeys(t, "\r")
	r.waitText(t, "the conversation of bo is not kept here")
	r.typeKeys(t, ctrlX+up)
	r.typeKeys(t, "\r")
	r.waitText(t, "Task 2 is yours")
	r.waitText(t, "esc back to the board")
	r.typeKeys(t, "be quick\r")
	r.waitText(t, "> be quick")
	r.typeKeys(t, esc)
	r.waitText(t, "❯ Team")
	if got := r.asked(); !slices.Equal(got, []string{"stop bo", "tell ann: be quick"}) {
		t.Errorf("the box asked for %q", got)
	}

	r.typeKeys(t, tab+up+up)
	r.waitText(t, "Activity · 3")
	r.waitGone(t, "following")
	r.waitText(t, "ann · took task 1")
	r.typeKeys(t, "\x06")
	r.waitText(t, "only ann")
	r.waitGone(t, "✗ task 3 blocked")
	r.typeKeys(t, "\x06")
	r.waitText(t, "✗ task 3 blocked")
	r.typeKeys(t, tab)
	r.waitText(t, "❯ Tasks")
	r.typeKeys(t, "?")
	r.waitText(t, "show the tasks as a list or as a kanban board")
}

func TestTheActivityFollowsUntilTheUserLooksAtSomething(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	r.typeKeys(t, "\t\t")
	r.waitText(t, "Activity · 3")
	r.waitText(t, "following")
	add := func(key, text string) {
		r.change(func(b *TeamBoard) {
			b.Log = append(b.Log, BoardEntry{Key: key, At: clockAt(4), From: "ann", To: "lead", Tag: "reports", Text: text})
		})
	}
	add("m2", "the first report")
	r.waitText(t, "Activity · 4")
	r.waitText(t, "following")
	r.waitScreen(t, "the new entry in full", func(rows []string) bool {
		return strings.Count(strings.Join(rows, "\n"), "the first report") == 2
	})
	r.typeKeys(t, up)
	r.waitText(t, "bo · ✗ task 3 blocked")
	add("m3", "the second report")
	r.waitText(t, "Activity · 5")
	r.waitText(t, "bo · ✗ task 3 blocked")
	r.waitGone(t, "following")
	r.typeKeys(t, "\x1b[F") // end
	r.waitText(t, "following")
}

func TestALongMessageIsReadOverThePage(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	var long []string
	for i := range 90 {
		long = append(long, fmt.Sprintf("line %d of it", i))
	}
	r.change(func(b *TeamBoard) { b.Log[2].Text = strings.Join(long, "\n") })
	r.open(t)
	r.typeKeys(t, "\t\t")
	r.waitText(t, "more lines · space to read")
	r.typeKeys(t, " ")
	r.waitText(t, "line 20 of it")
	r.waitGone(t, "Tasks")
	r.typeKeys(t, "\x1b[6~\x1b[6~\x1b[6~\x1b[6~")
	r.waitText(t, "line 89 of it")
	r.typeKeys(t, "\x1b[5~")
	r.waitGone(t, "line 89 of it")
	r.typeKeys(t, up)
	r.waitText(t, "the total is a float")
	r.typeKeys(t, esc)
	r.waitText(t, "Tasks · 1/4")
	if r.queued() != 0 {
		t.Error("a key went into the box")
	}
}

func TestTheTasksAsAKanbanBoard(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	r.typeKeys(t, "\x13")
	r.waitText(t, "Waiting · 1")
	rows := r.rowsWith(t, "❯ 2 mend the cart")
	head := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "Waiting · 1") })
	for name, title := range map[string]string{"Waiting": "4 write", "Working": "2 mend", "Blocked": "3 try", "Done": "1 read"} {
		if !strings.HasPrefix(under(rows[head], name, rows[head+1]), " "+title) {
			t.Errorf("%s is not under %s:\n%s", title, name, strings.Join(rows, "\n"))
		}
	}
	r.typeKeys(t, "\x1b[C")
	r.waitText(t, "❯ 3 try the payment")
	r.typeKeys(t, "\x1b[C\x1b[C")
	r.waitText(t, "❯ 1 read the cart")
	r.typeKeys(t, "\x1b[D\x1b[D\x1b[D\x1b[D"+down)
	r.waitText(t, "❯ 4 write it down")

	r.tty.resize(90, 40)
	r.scr.resized()
	r.waitText(t, "❯ □ 4 write it down") // the list
	r.typeKeys(t, "\x13")
	r.waitText(t, "space to read · esc to go back") // and no word of columns, for which there is no room
	r.typeKeys(t, "\x13")
	r.waitText(t, "the columns need a terminal that is 6 wider")
	r.typeKeys(t, esc)
	r.waitText(t, "what kode said")
	r.tty.resize(110, 40)
	r.scr.resized()
	r.open(t)
	r.waitText(t, "Waiting · 1") // as it was chosen last
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.saved, []bool{true, false, true}) {
		t.Errorf("saved %v", r.saved)
	}
}

func TestTheFramesOfTheColumnsAreStraight(t *testing.T) {
	t.Parallel()
	sides := func(row string) (at []int) {
		x := 0
		for _, g := range splitGraphemes(row) {
			if strings.Contains("╭╮│╰╯", g) {
				at = append(at, x)
			}
			x += uniseg.StringWidth(g)
		}
		return at
	}
	for name, data := range map[string]TeamBoard{"a small team": teamData(), "a crowd": crowded(false)} {
		for _, size := range [][2]int{{100, 14}, {110, 40}, {133, 30}, {239, 60}} {
			b := &teamBoard{data: data, loaded: true, kanban: true}
			out := sgr.ReplaceAllString(b.text(NewStyles(false), quietActivity(), clockAt(9), size[0], size[1]), "")
			_, columns, _ := strings.Cut(out, "Tasks ·")
			columns, _, _ = strings.Cut(columns, "\r\n╭ Team ·")
			rows := strings.Split(columns, "\r\n")[1:]
			want := sides(rows[0])
			if len(want) != 2*int(boardGroups) {
				t.Errorf("%s at %v has no frames:\n%s", name, size, columns)
			}
			if size[1] > 14 && !strings.Contains(rows[len(rows)-1], "╰") { // a low page may show a task instead
				t.Errorf("%s at %v: the frames are open at the bottom:\n%s", name, size, columns)
			}
			for _, row := range rows {
				if got := sides(row); !slices.Equal(got, want) {
					t.Errorf("%s at %v: the sides stand at %v, not at %v:\n%s", name, size, got, want, row)
				}
			}
		}
	}
}

// A click has to hit what stands under the mouse.
func TestWhatIsOnTheBoardCanBeClicked(t *testing.T) {
	t.Parallel()
	for name, data := range map[string]TeamBoard{"a small team": teamData(), "milestones": stagedData(), "a crowd": crowded(false), "a big team": bigTeam(5, 12, 19)} {
		for _, size := range [][2]int{{84, 24}, {100, 34}, {110, 50}, {239, 60}} {
			for _, kanban := range []bool{false, true} {
				t.Run(fmt.Sprint(name, size, kanban), func(t *testing.T) {
					t.Parallel()
					clickAll(t, &teamBoard{data: data, loaded: true, kanban: kanban}, size[0], size[1])
				})
			}
		}
	}
}

// clickAll draws the board and clicks on all that it says can be clicked.
func clickAll(t *testing.T, b *teamBoard, cols, height int) {
	t.Helper()
	rows := strings.Split(sgr.ReplaceAllString(b.text(NewStyles(false), quietActivity(), clockAt(9), cols, height), ""), "\r\n")
	seen := map[boardPane]bool{}
	for _, h := range b.hits {
		if h.y >= len(rows) {
			continue // of a box that the page is too low for
		}
		seen[h.pane] = true
		want, up := shownFor(b, h, cols)
		at := ""
		for y := max(0, h.y-up); y <= h.y; y++ {
			at += columnsOf(rows[y], h.x0, h.x1) + "\n"
		}
		if !strings.Contains(at, want) && !strings.Contains(at, "…") {
			t.Errorf("%q is not at %d,%d: %q", want, h.x0, h.y, at)
		}
		found, _ := b.click(h.x0, h.y)
		if got := b.keys(h.pane)[b.at(h.pane)]; !found || b.pane != h.pane || got != h.key {
			t.Errorf("a click on %q chose %q", h.key, got)
		}
	}
	if !seen[paneTasks] || !seen[paneTeam] || len(b.data.Log) > 0 && height > 24 && !seen[paneLog] {
		t.Errorf("only %v can be clicked:\n%s", seen, strings.Join(rows, "\n"))
	}
}

// shownFor is the text by which one knows what h hits, at most up rows above it.
func shownFor(b *teamBoard, h boardHit, cols int) (want string, up int) {
	switch h.pane {
	case paneTasks:
		want, _, _ = strings.Cut(h.key, "\x00")
		if b.showsColumns(cols) {
			up = 1 // the second row of it names the owner
		}
		return want, up
	case paneLog:
		i := slices.IndexFunc(b.data.Log, func(l BoardEntry) bool { return l.Key == h.key })
		return b.data.Log[i].At.Format("15:04"), 0
	}
	return h.key, avatarRows - 1
}

// columnsOf is what stands in row from column x0 to x1.
func columnsOf(row string, x0, x1 int) string {
	x, out := 0, ""
	for _, g := range splitGraphemes(row) {
		if x >= x0 && x < x1 {
			out += g
		}
		x += uniseg.StringWidth(g)
	}
	return out
}

func TestAClickOnTheBoardChoosesAndOpens(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	click := func(text string) {
		t.Helper()
		rows := r.rowsWith(t, text)
		y := slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, text) })
		before, _, _ := strings.Cut(rows[y], text)
		x := uniseg.StringWidth(before) + 1
		r.typeKeys(t, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", x, y+1, x, y+1))
	}
	click("3 try the payment")
	r.waitText(t, "❯ ! 3 try the payment")
	click("the total is a float")
	r.waitText(t, "❯ Activity")
	click("4 write it down")
	r.waitText(t, "❯ □ 4 write it down")
	click("4 write it down")
	r.waitText(t, "no agent has this yet")
	if r.queued() != 0 {
		t.Error("a click went into the box")
	}
}

func (r *fullscreenRig) rowsWith(t *testing.T, text string) []string {
	t.Helper()
	return r.waitScreen(t, text, shows(text))
}

func TestAQuestionShowsOverTheBoard(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "ann", Command: "make all"})
	}()
	r.waitText(t, "Do you want to proceed?")
	r.waitGone(t, "mend the shop")
	refuse(t, r.fullscreenRig, done)
	r.waitText(t, "mend the shop")
}

func TestABoardThatCannotBeRead(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.open(t)
	r.mu.Lock()
	r.failed = errors.New("the disk\nis gone")
	r.mu.Unlock()
	r.waitText(t, "the board is not up to date: the disk is gone")
	r.waitText(t, "2 mend the cart")
	r.typeKeys(t, esc)
	r.waitText(t, "what kode said")
	if err := r.ed.OpenTeamBoard(r.ctx, "swarm"); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("opening it says %v", err)
	}
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	if r.ed.agents.view != "" || r.ed.agents.board != nil {
		t.Error("a board without data is shown")
	}
}

// The board hides the line that says what a turn is at. When the model does not
// answer, or cannot be reached, the user has to see why nothing goes on.
func TestTheBoardSaysWhatTheLeadIsAt(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	clock := time.Now()
	var tell sync.Mutex
	now := func() time.Time { tell.Lock(); defer tell.Unlock(); return clock }
	pass := func(d time.Duration) { tell.Lock(); defer tell.Unlock(); clock = clock.Add(d) }
	r.a.mu.Lock()
	r.a.now = now
	r.a.mu.Unlock()
	r.a.Thinking(2)
	r.open(t)
	r.waitText(t, "lead · thinking")
	pass(125 * time.Second)
	r.waitText(t, "lead · thinking · 2m05s")
	r.waitText(t, "thinking · 2m05s") // and so does ann
	r.a.Thinking(0)
	r.a.Detail("retrying in 3s (2/3)")
	r.waitText(t, "lead · retrying in 3s (2/3) · 2m05s")
	r.a.Streaming()
	r.waitText(t, "lead · answers")
	r.waitGone(t, "retrying")
	r.a.Start(ToolCall{Label: "bash go test ./...", Step: 3, Count: 1})
	r.waitText(t, "lead · Bash(go test ./...)")
	r.change(func(b *TeamBoard) { b.Tasks = []BoardTask{{ID: "1", Title: "the cart", Group: BoardDone}} })
	r.waitText(t, "lead · Bash(go test ./...) · the tasks are done, its answer comes next")

	r.a.Finish()
	r.a.TurnFailed("cannot reach the server\n(i/o timeout)")
	r.waitText(t, "lead · its turn broke off: cannot reach the server (i/o timeout) · a message lets it go on")
	r.a.Thinking(1)
	r.waitGone(t, "broke off")
	r.a.Finish()
	r.a.Detail("semantic_search: indexing 9/9 files") // of a member
	r.waitText(t, "lead · waits for mail from the team, and for you")
	r.change(func(b *TeamBoard) { // nobody is at work any more
		b.Team = slices.Clone(b.Team)
		for i := range b.Team {
			b.Team[i].State = "idle"
		}
	})
	r.waitGone(t, "waits for mail")
	r.waitText(t, "lead · all is done") // and it needs nothing of the user
	r.change(func(b *TeamBoard) { b.Lead = "" })
	r.waitGone(t, "waits for mail") // kode, that only watches a teamwork run
}

func stagedData() TeamBoard {
	b := teamData()
	b.Lead, b.Stages = "", []string{"explore", "work", "checks", "critic", "challenger", "auditor"}
	b.Tasks = []BoardTask{
		{ID: "M1", Title: "the cart", Group: BoardWorking, Cells: []string{"✓", "1/2", "·", "✗ 3", "■", "–"}},
		{ID: "T1", Title: "add up", Owner: "ann", Group: BoardWorking, Under: true},
		{ID: "M2", Title: "the checkout", Group: BoardWaiting},
	}
	return b
}

func TestTheStagesOfMilestones(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.data = stagedData()
	if err := r.ed.OpenTeamBoard(r.ctx, "teamwork"); err != nil {
		t.Fatal(err)
	}
	rows := r.rowsWith(t, "Milestones · 0/2")
	r.waitText(t, "Message kode")
	head := rows[slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "challenger") })]
	line := rows[slices.IndexFunc(rows, func(s string) bool { return strings.Contains(s, "M1 the cart") })]
	for stage, cell := range map[string]string{"explore": "✓", "work": "1/2", "critic": "✗ 3", "challenger": "■", "auditor": "–"} {
		got := strings.TrimSpace(strings.Join(splitGraphemes(under(head, stage, line))[:len(stage)], ""))
		if got != cell {
			t.Errorf("under %s is %q, want %q", stage, got, cell)
		}
	}
	r.typeKeys(t, "\x13")
	r.waitText(t, "this one view")
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.saved) != 0 {
		t.Errorf("saved %v", r.saved)
	}
}

// under is what row shows from the column on in which title begins in head.
func under(head, title, row string) string {
	before, _, _ := strings.Cut(head, title)
	return strings.Join(splitGraphemes(row + strings.Repeat(" ", 200))[uniseg.StringWidth(before):], "")
}

// crowded is a board with more of everything than fits, and names that no
// terminal should see as they are.
func crowded(staged bool) TeamBoard {
	b := teamData()
	if staged {
		b = stagedData()
	}
	b.Notice = "it waits\x1b[2J for you"
	for i := range 30 {
		b.Tasks = append(b.Tasks, BoardTask{ID: fmt.Sprint(10 + i), Title: strings.Repeat("làm việc 語 ", 8), Owner: fmt.Sprintf("a-rather-long-name-%d", i), Group: BoardGroup(i % int(boardGroups)), Note: "wait\x1b]0;x\x07 for it", Detail: strings.Repeat("một dòng dài ", 60)})
		b.Team = append(b.Team, BoardMember{Name: fmt.Sprintf("a-rather-long-name-%d", i), Look: i, State: []string{"", "idle", "failed", "ended"}[i%4], Usage: "1.2M tokens · $12.30"})
		b.Log = append(b.Log, BoardEntry{Key: fmt.Sprint("x", i), At: clockAt(5), From: "ann", To: "bo", Tag: "finding", Text: strings.Repeat("語 a\tb ", 40)})
	}
	return b
}

func quietActivity() *Activity {
	return NewActivity(NewRenderer(io.Discard, NewStyles(true)), false, nil)
}

func TestTheBoardFitsEveryTerminal(t *testing.T) {
	t.Parallel()
	act := quietActivity()
	act.TurnFailed("cannot\x1b[2J reach\n" + strings.Repeat("the server ", 30))
	for i, data := range []TeamBoard{{}, teamData(), stagedData(), crowded(false), crowded(true)} {
		for _, cols := range []int{20, 84, 133} {
			for _, height := range []int{4, 9, 16, 30, 60} {
				for state := range 8 {
					b := &teamBoard{data: data, loaded: true, kanban: state&1 != 0, reads: state == 7, pane: boardPane(state % int(boardPanes))}
					out := b.text(NewStyles(false), act, clockAt(9), cols, height)
					lines := strings.Split(strings.TrimSuffix(out, "\r\n"), "\r\n")
					if len(lines) > height {
						t.Fatalf("board %d, %dx%d, state %d: %d lines", i, cols, height, state, len(lines))
					}
					for _, line := range lines {
						plain := sgr.ReplaceAllString(line, "")
						if uniseg.StringWidth(plain) > cols-1 || strings.ContainsAny(plain, "\x1b\x07\t\n") {
							t.Fatalf("board %d, %dx%d, state %d: %d columns: %q", i, cols, height, state, uniseg.StringWidth(plain), plain)
						}
					}
				}
			}
		}
	}
}

func TestEveryAgentHasAnAxolotlOfItsOwn(t *testing.T) {
	t.Parallel()
	st := NewStyles(false)
	seen := map[string]int{}
	for l := kodeLook; l < len(looks); l++ {
		art := avatar(st, l, moodThinks, clockAt(0))
		if len(art) != 3 {
			t.Fatalf("look %d has %d rows", l, len(art))
		}
		for _, row := range art {
			if w := uniseg.StringWidth(sgr.ReplaceAllString(row, "")); w != avatarCols {
				t.Errorf("look %d is %d columns wide", l, w)
			}
		}
		if other, dup := seen[strings.Join(art, "\n")]; dup {
			t.Errorf("looks %d and %d are the same", l, other)
		}
		seen[strings.Join(art, "\n")] = l
	}
	moods := map[string]mood{}
	for _, m := range []mood{moodThinks, moodTypes, moodSleeps, moodStuck, moodFailed} {
		art := strings.Join(avatar(st, 0, m, clockAt(0)), "\n")
		if other, dup := moods[art]; dup {
			t.Errorf("%s looks like %s", m, other)
		}
		moods[art] = m
	}
	if a, b := avatar(st, 3, moodTypes, clockAt(0)), avatar(st, 3, moodTypes, clockAt(0).Add(petTypingStep)); slices.Equal(a, b) {
		t.Error("one at work does not move")
	}
	if avatar(NewStyles(true), 0, moodIdle, clockAt(0)) != nil {
		t.Error("an axolotl without colors")
	}
	b := &teamBoard{data: teamData(), loaded: true}
	for height, want := range map[int]bool{boardAvatarRows - 1: false, boardAvatarRows: true} {
		if got := strings.Contains(b.text(st, quietActivity(), clockAt(0), 110, height), "▀"); got != want {
			t.Errorf("axolotls on a page of %d rows: %v", height, got)
		}
	}
}

// The board says how it stands in short lines. What is left out is a key away.
func TestTheBoardIsShortAndTheRestIsRead(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.ed.footer = func() (string, Tone, string) { return "auto", ToneAuto, "a-model · teamwork 0/2 · 1 bg" }
	r.tty.resize(239, 50)
	r.scr.resized()
	r.data = stagedData()
	r.data.Title = "teamwork · build a shop that sells hats. It must have: 1. A cart that ENDS"
	r.data.Tasks[0].Title = "the cart and its sums: a table of all lines, with a total for each of them, and the END"
	r.data.Tasks[0].Detail = strings.Repeat("a requirement\n", 12) + "the last requirement"
	r.data.Tasks[1].Title = "add up the lines, then write the tests for them and look at END"
	r.data.Log = append(r.data.Log, BoardEntry{Key: "z", At: clockAt(9), From: "kode", Tag: "M1 check", Good: true, Brief: "R1", Text: "go test ./... · exit code 0 END"})
	r.ed.mu.Lock()
	r.ed.agents.boards.Footer = func() []string { return []string{"", "teamwork 0/2"} }
	r.ed.mu.Unlock()
	if err := r.ed.OpenTeamBoard(r.ctx, "teamwork"); err != nil {
		t.Fatal(err)
	}
	rows := r.rowsWith(t, "more lines · space to read")
	all := strings.Join(rows, "\n")
	for _, want := range []string{"teamwork · build a shop that sells hats ", "the cart and its sums ", "add up the lines… ", "✓ M1 check", "R1 ", "a-model · 1 bg"} {
		if !strings.Contains(all+" ", want) {
			t.Errorf("%q is missing:\n%s", want, all)
		}
	}
	// The title in full is in the detail of what is highlighted, and nowhere else.
	if strings.Contains(all, "teamwork 0/2") || strings.Contains(all, "exit code") || strings.Count(all, "END") != 1 {
		t.Errorf("too much is on the board:\n%s", all)
	}
	for _, row := range rows[:len(rows)-6] {
		if w := uniseg.StringWidth(strings.TrimRight(row, " ")); w > boardCols {
			t.Errorf("a row of %d columns: %s", w, row)
		}
	}
	r.typeKeys(t, " ")
	r.waitText(t, "the last requirement")
}

// factsLine is the facts line of the head of the board, from the price on.
func factsLine(t *testing.T, data TeamBoard, cols, height int) []string {
	t.Helper()
	b := &teamBoard{data: data, loaded: true}
	out := sgr.ReplaceAllString(b.text(NewStyles(false), quietActivity(), clockAt(0), cols, height), "")
	for _, row := range strings.Split(out, "\r\n") {
		_, after, ok := strings.Cut(row, "$0.22")
		if !ok {
			continue
		}
		line := strings.TrimRight("$0.22"+after, " ")
		if strings.Contains(line, "…") {
			t.Errorf("%d columns of %d rows: a fact is cut in the middle: %q", cols, height, line)
		}
		return strings.Split(line, " · ")
	}
	t.Fatalf("%d columns of %d rows: the facts line is gone:\n%s", cols, height, out)
	return nil
}

// The facts line at the top leaves out whole facts when the terminal is narrow:
// the tokens written first, then how much was cached, then the tokens read; the
// price and the time stay longest. No fact is ever cut in the middle.
func TestTheFactsLineLeavesOutWholeFacts(t *testing.T) {
	t.Parallel()
	data := teamData()
	data.Facts = []string{"$0.22", "0 of 240 min", "299.6k tokens in (94% cached)", "6.4k out", "1% of its tokens"}
	price, time, sent, out, limit := data.Facts[0], data.Facts[1], data.Facts[2], data.Facts[3], data.Facts[4]
	for _, tc := range []struct {
		cols, height int
		want         []string
	}{
		{160, 40, data.Facts},
		{110, 40, []string{price, time, sent, out, limit}},
		{95, 40, []string{price, time, sent, limit}},
		{81, 40, []string{price, time, "299.6k tokens in", limit}},
		{70, 40, []string{price, time, limit}},
		{51, 40, []string{price, time}},
	} {
		if got := factsLine(t, data, tc.cols, tc.height); !slices.Equal(got, tc.want) {
			t.Errorf("%d columns of %d rows: facts = %q, want %q", tc.cols, tc.height, got, tc.want)
		}
	}
	// Without the mascot the head is one line with the title, and no narrower
	// terminal cuts a fact either.
	for _, tc := range []struct {
		cols int
		want []string
	}{
		{60, []string{price, time}},
		{78, []string{price, time}},
		{110, []string{price, time, limit}},
	} {
		if got := factsLine(t, data, tc.cols, 30); !slices.Equal(got, tc.want) {
			t.Errorf("%d columns of 30 rows: facts = %q, want %q", tc.cols, got, tc.want)
		}
	}
}

// A member's card keeps the price whole when its usage does not fit: the tokens
// are left out first.
func TestAMemberCardKeepsItsPriceWhole(t *testing.T) {
	t.Parallel()
	data := teamData()
	const usage = "31.5k tokens · $0.22"
	data.Team = []BoardMember{
		{Name: "ann", Look: 0, Usage: usage},
		{Name: "bo", Look: 1, State: "idle", Usage: usage},
		{Name: "cy", Look: 2, State: "idle", Usage: usage},
	}
	for _, tc := range []struct {
		cols    int
		tokens  string
		onCards bool
	}{
		{110, usage, true},
		{104, "$0.22", false},
		{100, "$0.22", false},
	} {
		b := &teamBoard{data: data, loaded: true}
		out := sgr.ReplaceAllString(b.text(NewStyles(false), quietActivity(), clockAt(0), tc.cols, 30), "")
		_, team, _ := strings.Cut(out, "Team ·")
		team, _, _ = strings.Cut(team, "Activity")
		if got := strings.Count(team, tc.tokens); got != len(data.Team) {
			t.Errorf("%d columns: %q on %d cards, want %d:\n%s", tc.cols, tc.tokens, got, len(data.Team), team)
		}
		if !tc.onCards && strings.Contains(team, "31.5k") {
			t.Errorf("%d columns: the tokens are still there:\n%s", tc.cols, team)
		}
		if strings.Contains(team, "$0…") || strings.Contains(team, "$0.…") || strings.Contains(team, "$…") {
			t.Errorf("%d columns: a price is cut:\n%s", tc.cols, team)
		}
	}
}

// Who waits for somebody does not sleep.
func TestAMemberWithABlockedTaskLooksStuck(t *testing.T) {
	t.Parallel()
	st := NewStyles(false)
	b := &teamBoard{data: teamData(), loaded: true}
	b.data.Team = append(b.data.Team, BoardMember{Name: "cy", Look: 2, State: "idle"})
	out := b.text(st, quietActivity(), clockAt(0), 140, 60)
	if !strings.Contains(out, st.Warn("blocked")) || strings.Count(out, "idle") != 1 {
		t.Errorf("bo waits for a key and cy for work:\n%s", sgr.ReplaceAllString(out, ""))
	}
	for name, look := range map[string]int{"stuck": 1, "sleeping": 2} {
		for _, row := range avatar(st, look, mood(name), clockAt(0)) {
			if !strings.Contains(out, row) {
				t.Errorf("look %d is not %s", look, name)
			}
		}
	}
}

func TestShortenedTexts(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"mend the cart": "mend the cart",
		"Tổng kết, hạn mức và CSV: GET /tong-ket?thang=YYYY-MM và nhiều nữa": "Tổng kết, hạn mức và CSV",
		"Journey 1: onboarding, /setup, /model, provider switch mid-session": "Journey 1: onboarding…",
		"one long title that has no place at all where it could be cut off":  "one long title that has no place at all where i…",
	} {
		if got := label(in); got != want {
			t.Errorf("label(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Attempt 0 waits 0s. Is that meant?": "Attempt 0 waits 0s. Is that meant?", "It adds\nfloats.": "It adds",
		"Edits (task 3) has started. Reading the tools, the paths and the hooks of the package": "Edits (task 3) has started…",
		"one sentence that goes on and on for longer than there is room on the board":           "one sentence that goes on and on for longer than there is r…",
	} {
		if got := said(in, boardTextCols); got != want {
			t.Errorf("said(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Build a web app. It has: 1. Lists": "Build a web app", "Look at v. 2 of the file. Then stop": "Look at v. 2 of the file",
		"see e.g. Go for it": "see e.g. Go for it", "a line\nand more": "a line", "": "", "It needs 1. Something else": "It needs 1. Something else",
	} {
		if got := gist(in); got != want {
			t.Errorf("gist(%q) = %q, want %q", in, got, want)
		}
	}
}

// bigTeam has twenty members, of whom the given ones work and m7 is stuck.
func bigTeam(working ...int) TeamBoard {
	b := TeamBoard{Title: "swarm", Facts: []string{"$0.00"}}
	for i := range 20 {
		m, group := BoardMember{Name: fmt.Sprintf("m%d", i), Look: i, State: "idle", Usage: "1M tokens"}, BoardDone
		if slices.Contains(working, i) {
			m.State, group = "", BoardWorking
		} else if i == 7 {
			group = BoardBlocked
		}
		b.Team = append(b.Team, m)
		b.Tasks = append(b.Tasks, BoardTask{ID: strconv.Itoa(i), Title: "a task", Owner: m.Name, Group: group})
	}
	return b
}

func TestWhoWorksHasTheAxolotls(t *testing.T) {
	t.Parallel()
	everybody := make([]int, 20)
	for i := range everybody {
		everybody[i] = i
	}
	for name, tc := range map[string]struct {
		board        teamBoard
		cols, height int
		axolotls     int
		want         []string
	}{
		"some work":               {teamBoard{data: bigTeam(5, 12, 19)}, 239, 44, 3, []string{"blocked · 1: m7", "idle · 16: m0, m1, m2, m3, m4, m6, m8"}},
		"all work":                {teamBoard{data: bigTeam(everybody...)}, 239, 70, 20, []string{"20 of 20 at work"}},
		"more than there is room": {teamBoard{data: bigTeam(everybody...)}, 110, 36, 6, []string{"also at work · 14: m6, m7"}},
		"an idle one is chosen":   {teamBoard{data: bigTeam(5), pane: paneTeam, sel: [boardPanes]string{paneTeam: "m19"}}, 90, 36, 1, []string{"idle · 18: … ", "❯ m19"}},
		"a low page":              {teamBoard{data: bigTeam(5, 12, 19)}, 84, 24, 0, []string{"m5 ", "blocked · 1: m7", "idle · 16: m0"}},
		"nobody works":            {teamBoard{data: bigTeam()}, 150, 40, 0, []string{"0 of 20 at work", "idle · 19: m0"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.board.loaded, tc.board.kanban = true, true
			out := sgr.ReplaceAllString(tc.board.text(NewStyles(false), quietActivity(), clockAt(0), tc.cols, tc.height), "")
			_, team, _ := strings.Cut(out, "Team ·")
			team, _, _ = strings.Cut(team, "Activity")
			if got := strings.Count(team, "▀▄▄▀▀▀▀▄▄▀"); got != tc.axolotls {
				t.Errorf("%d axolotls, want %d:\n%s", got, tc.axolotls, team)
			}
			for _, want := range tc.want {
				if !strings.Contains("Team ·"+team, want) {
					t.Errorf("%q is missing:\n%s", want, team)
				}
			}
		})
	}
	// The highlight goes through everybody, those at work first.
	b := &teamBoard{data: bigTeam(5, 12), pane: paneTeam}
	if keys := b.keys(paneTeam); len(keys) != 20 || !slices.Equal(keys[:4], []string{"m5", "m12", "m7", "m0"}) {
		t.Errorf("the order is %q", keys)
	}
}

// A board that stays open for days after its team has ended costs next to nothing.
func TestABoardWithoutWorkIsReadLessOften(t *testing.T) {
	t.Parallel()
	idle, working := BoardMember{Name: "a", State: "ended"}, BoardMember{Name: "b"}
	for name, tc := range map[string]struct {
		board TeamBoard
		want  time.Duration
	}{
		"at work":              {TeamBoard{Team: []BoardMember{idle, working}}, boardRefresh},
		"between two agents":   {TeamBoard{Team: []BoardMember{idle}}, boardRefresh},
		"over":                 {TeamBoard{Notice: "tw-1 is completed", Team: []BoardMember{idle}}, restingRefresh},
		"at work in another":   {TeamBoard{Notice: "at work in another kode", Team: []BoardMember{working}}, boardRefresh},
		"nothing was read yet": {TeamBoard{}, boardRefresh},
	} {
		if got := tc.board.refresh(); got != tc.want {
			t.Errorf("%s: read every %v", name, got)
		}
	}
}

// A team that is over keeps its members to look at, and nobody waits for it any more.
func TestTheBoardOfATeamThatIsOver(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	r.gone = "ann"
	r.open(t)
	r.a.SubagentEnd("ann", "", "")
	r.a.Finish()
	r.change(func(b *TeamBoard) {
		b.Notice, b.Over = "the team has ended", true
		for i := range b.Team {
			b.Team[i].State = "ended"
		}
	})
	r.waitText(t, "Team · nobody at work")
	r.waitGone(t, "lead · ")
	r.waitText(t, "2 ended")
	r.waitText(t, "12k tokens")
	r.typeKeys(t, "\t\r")
	r.waitText(t, "esc back to the board · ann has ended")
	r.typeKeys(t, "one more line\r")
	r.waitText(t, "not sent, as ann has ended · esc takes the text to the lead")
	r.typeKeys(t, esc)
	r.waitText(t, "enter to send to the lead")
	r.waitText(t, "> one more line")
}

// A narrow footer says how the team stands in fewer words before it leaves that out.
func TestTheFooterSaysHowTheTeamStandsAsLongAsItCan(t *testing.T) {
	t.Parallel()
	s := &editSession{editor: NewEditor(EditorOptions{In: strings.NewReader(""), Out: io.Discard})}
	s.editor.footer = func() (string, Tone, string) { return "default", ToneNormal, "goal, turn 2 · team: 1 of 4 working" }
	for cols, want := range map[int]string{
		80: "default · goal, turn 2 · team: 1 of 4 working",
		60: "default · goal, turn 2 · team 1 of 4",
		44: "default",
	} {
		if got := promptSGR.ReplaceAllString(s.footerLine("? for shortcuts", cols), ""); !strings.HasPrefix(got, "? for shortcuts  ") || !strings.HasSuffix(got, "  "+want) {
			t.Errorf("at %d columns the footer is %q", cols, got)
		}
	}
}

// A terminal of 100 columns is wide enough for the tasks in columns, as is said of them: 96 are left
// between its margins. In a small one the keys still say what they do.
func TestTheColumnsFitInAHundred(t *testing.T) {
	t.Parallel()
	r := newTeamRig(t)
	full := func() (int, int, error) { return 100, 32, nil }
	m := NewMargin(full)
	m.setIndent(true)
	cols, rows, _ := m.Size()
	r.tty.resize(cols, rows)
	r.scr.resized()
	r.open(t)
	r.typeKeys(t, "\x13")
	r.waitText(t, "Waiting · 1")

	r.typeKeys(t, "\x13")
	r.tty.resize(56, 20)
	r.scr.resized()
	r.waitText(t, "· esc to go back")
}

// What a member asks is what keeps the team from going on. It was cut off in a small window and in the
// columns, with empty rows below it, and its state was yellow here, red there and dim in a third place.
func TestWhatAMemberAsksStandsFirstAndInFull(t *testing.T) {
	t.Parallel()
	const asks = "on which device do we try it first, the iPhone or the Android phone that lies in the drawer?"
	for _, tc := range []struct {
		name       string
		cols, rows int
		kanban     bool
	}{{"small", 56, 20, false}, {"list", 96, 32, false}, {"columns", 156, 45, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := teamData()
			b.Tasks = slices.Clone(b.Tasks)
			b.Tasks[2].Note, b.Tasks[2].Asks = asks, asks
			b.Log = slices.Clone(b.Log)
			b.Log[2].Stuck = true
			st := NewStyles(true)
			act := NewActivity(NewRenderer(io.Discard, st), false, nil)
			board := &teamBoard{data: b, loaded: true, kanban: tc.kanban, pane: paneTasks}
			drawn := board.text(st, act, clockAt(5), tc.cols, tc.rows-4)
			plain := strings.Split(promptSGR.ReplaceAllString(drawn, ""), "\r\n")
			text := strings.Join(strings.Fields(strings.Join(plain, " ")), " ")
			if !strings.Contains(text, "! bo asks: "+asks) || !strings.Contains(text, "lead · waits for your answer") {
				t.Errorf("the board is\n%s", strings.Join(plain, "\n"))
			}
			first := slices.IndexFunc(plain, func(row string) bool { return strings.Contains(row, "bo asks: ") })
			if tasks := slices.IndexFunc(plain, func(row string) bool { return strings.Contains(row, "Tasks · ") }); first < 0 || first > tasks {
				t.Errorf("it stands in row %d, the tasks in %d", first, tasks)
			}
			for _, row := range strings.Split(drawn, "\r\n") {
				if strings.Contains(row, "task 3 blocked") && !strings.Contains(row, st.Warn("! task 3 blocked")) ||
					strings.Contains(row, "blocked · 1") && !strings.Contains(row, st.Warn("blocked")) {
					t.Errorf("blocked has another color in %q", row)
				}
				if _, question, ok := strings.Cut(row, " asks: "); ok && strings.Contains(question, "\x1b[") {
					t.Errorf("the question has not the full contrast: %q", row)
				}
			}
			if len(plain) > tc.rows-4+1 {
				t.Errorf("%d rows, and there are %d", len(plain)-1, tc.rows-4)
			}
		})
	}
}
