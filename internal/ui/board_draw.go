package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rivo/uniseg"
)

const (
	// boardAvatarRows is the height of the page from which every member has its
	// axolotl, and boardMascotRows the one from which kode has its own on top.
	boardAvatarRows = 30
	boardMascotRows = 36

	avatarCols  = 10
	avatarRows  = 3
	minCardCols = 28
	maxCardCols = 90
	// minBoardCols is what a terminal of 100 columns leaves between its margins: from there on the
	// tasks may stand in columns.
	minBoardCols = 100 - 2*indentCols
	minLogRows   = 4
	underCols    = 4 // that a task stands in from its milestone
	// maxMiddleCols is up to where the texts of the activity stand below each
	// other.
	maxMiddleCols = 20
)

// boardFrame is what the board is drawn with.
type boardFrame struct {
	*teamBoard
	st            Styles
	live          []agentRow
	now           time.Time
	width, height int
	// turn is what kode itself is at, "" between two turns, and failed why its
	// last turn broke off.
	turn, failed string
	took         time.Duration
}

// showsColumns reports whether the tasks are drawn as a kanban board.
func (b *teamBoard) showsColumns(cols int) bool {
	return b.kanban && len(b.data.Stages) == 0 && cols >= minBoardCols
}

// text draws the board in at most height rows. act knows what kode and its agents
// are doing.
func (b *teamBoard) text(st Styles, act *Activity, now time.Time, cols, height int) string {
	f := boardFrame{teamBoard: b, st: st, now: now, width: min(cols-1, boardCols), height: height}
	f.live = act.agentRows()
	f.turn, f.took, f.failed = act.turnNow()
	b.hits = b.hits[:0]
	talk := f.talk(act)
	f.height -= len(talk)
	lines := f.lines(cols)
	lines = lines[:min(len(lines), f.height)]
	if len(talk) > 0 { // right over the box
		lines = append(append(lines, make([]string, f.height-len(lines))...), talk...)
	}
	return strings.Join(lines, "\r\n") + "\r\n"
}

func (f boardFrame) lines(cols int) []string {
	head := f.head()
	if !f.loaded {
		return append(head, f.st.Dim("  reading the board…"))
	}
	if f.reads {
		return append(head, f.reading(f.height-len(head))...)
	}
	head = slices.Concat(head[:len(head)-1], f.questions(max(2, f.height/4)), head[len(head)-1:])
	team := f.team(max(4, f.height/4+1))
	rest := f.height - len(head) - len(team)
	var detail []string
	if rest >= 16 {
		detail = f.detail()
		rest -= len(detail)
	}
	most := rest - minLogRows - 2
	if f.pane != paneTasks {
		most = min(most, max(5, rest*6/10))
	}
	if most < 4 { // too low for both
		tasks := f.tasks(cols, max(3, rest))
		f.place(len(head), len(tasks), len(team))
		return slices.Concat(head, tasks, team)
	}
	tasks := f.tasks(cols, most)
	log := f.activity(rest - len(tasks))
	f.place(len(head), len(tasks), len(team))
	return slices.Concat(head, tasks, team, log, detail)
}

// head is the title and how the team stands.
func (f boardFrame) head() []string {
	title, notice := gist(f.data.Title), oneLine(f.data.Notice)
	if f.height >= boardMascotRows {
		if art := avatar(f.st, kodeLook, f.leadMood(), f.now); art != nil {
			w := f.width - avatarCols - 3
			text := []string{f.st.Bold(ellipsize(title, w)), f.st.Dim(ellipsize(narrowFacts(f.data.Facts, w), w)), f.leadLine(w)}
			var out []string
			for i, row := range art {
				out = append(out, " "+row+"  "+text[i])
			}
			if notice != "" {
				out = append(out, f.st.Warn(ellipsize("  "+notice, f.width)))
			}
			return append(out, "")
		}
	}
	// The title keeps half the line, so the facts must fit in the other half.
	facts := narrowFacts(f.data.Facts, f.width/2)
	room := f.width - uniseg.StringWidth(facts) - 2
	title = ellipsize(title, max(10, room))
	out := []string{clipStyled(f.st.Bold(title)+strings.Repeat(" ", max(2, f.width-uniseg.StringWidth(title)-uniseg.StringWidth(facts)))+f.st.Dim(facts), f.width)}
	if notice != "" {
		out = append(out, f.st.Warn(ellipsize(notice, f.width)))
	}
	if lead := f.leadLine(f.width); lead != "" {
		out = append(out, lead)
	}
	return append(out, "")
}

// questions are what the members wait for the user with, in at most room rows: all of it, before anything
// else, as it is what keeps the work from going on.
func (f boardFrame) questions(room int) (out []string) {
	for _, t := range f.data.Tasks {
		if t.Asks == "" {
			continue
		}
		who := oneLine(cmp.Or(t.Owner, "task "+t.ID))
		rows := wrapWords(who+" asks: "+oneLine(t.Asks), max(10, f.width-2))
		for i, row := range rows {
			if rest, ok := strings.CutPrefix(row, who); i == 0 && ok {
				out = append(out, f.st.Warn("! ")+f.name(who)+rest)
				continue
			}
			out = append(out, "  "+row)
		}
	}
	if over := len(out) - room; over > 0 {
		out = append(out[:room-1], f.st.Dim(ellipsize(fmt.Sprintf("  … %d more lines · space reads a task in full", over+1), f.width)))
	}
	return out
}

// allDone reports whether the team has no task left.
func (f boardFrame) allDone() bool {
	return len(f.data.Tasks) > 0 && !slices.ContainsFunc(f.data.Tasks, func(t BoardTask) bool { return t.Group != BoardDone })
}

// leadLine says what kode itself is at, which the board hides: it may wait for a
// slow model, or its turn may have broken off, and then the team stands still.
func (f boardFrame) leadLine(width int) string {
	name := "kode"
	if f.data.Lead != "" {
		name = f.data.Lead
	}
	switch {
	case f.failed != "":
		return f.st.DiffDel(ellipsize(name+" · its turn broke off: "+f.failed+" · a message lets it go on", width))
	case f.turn != "":
		at, tint := name+" · "+oneLine(f.turn), f.st.Dim
		if f.took >= longWait {
			at, tint = at+" · "+formatElapsed(f.took), f.st.Warn
		}
		if f.allDone() {
			at += " · the tasks are done, its answer comes next"
		}
		return tint(ellipsize(at, width))
	case f.data.Lead != "" && f.data.Over && !f.allDone():
		return "" // that it has ended stands above
	case f.data.Lead != "" && (f.data.Over || f.allDone() && !slices.ContainsFunc(f.data.Team, func(m BoardMember) bool { return m.State == "" })):
		return f.st.Dim(ellipsize(name+" · all is done", width)) // it needs nothing of the user
	case f.data.Lead != "" && slices.ContainsFunc(f.data.Tasks, func(t BoardTask) bool { return t.Asks != "" }):
		return f.st.Warn(ellipsize(name+" · waits for your answer", width))
	case f.data.Lead != "":
		return f.st.Dim(ellipsize(name+" · waits for mail from the team, and for you", width))
	}
	return ""
}

func (f boardFrame) leadMood() mood {
	switch {
	case f.failed != "":
		return moodFailed
	case f.turn != "":
		return moodThinks
	}
	return moodIdle
}

// mark is what a line of a pane begins with. The highlight shows in the pane that
// has the keys.
func (f boardFrame) mark(pane boardPane, chosen bool) string {
	if chosen && f.pane == pane {
		return f.st.Accent("❯ ")
	}
	return "  "
}

// name writes the name of an agent in its color.
func (f boardFrame) name(name string) string {
	i := slices.IndexFunc(f.data.Team, func(m BoardMember) bool { return m.Name == name })
	if i < 0 {
		return agentName(f.st, kodeLook, name)
	}
	return agentName(f.st, f.data.Team[i].Look, name)
}

func (f boardFrame) liveRow(name string) (agentRow, bool) {
	i := slices.IndexFunc(f.live, func(r agentRow) bool { return r.name == name })
	if i < 0 {
		return agentRow{}, false
	}
	return f.live[i], true
}

// doing is what an agent does right now, "" when it does nothing.
func (f boardFrame) doing(name string) string {
	r, ok := f.liveRow(name)
	if !ok || !r.running || r.idle {
		return ""
	}
	if r.since >= longWait {
		return oneLine(r.doing) + " · " + formatElapsed(r.since)
	}
	return oneLine(r.doing)
}

// tasks draws the tasks in at most room rows, their frame among them.
func (f boardFrame) tasks(cols, room int) []string {
	done := len(slices.DeleteFunc(slices.Clone(f.data.Tasks), func(t BoardTask) bool { return t.Group != BoardDone || t.Under }))
	all := len(slices.DeleteFunc(slices.Clone(f.data.Tasks), func(t BoardTask) bool { return t.Under }))
	title, count := "Tasks", fmt.Sprintf("%d/%d", done, all)
	if len(f.data.Stages) > 0 {
		title = "Milestones"
	}
	switch {
	case all == 0:
		return f.box(paneTasks, title, "none yet", "", nil)
	case f.showsColumns(cols):
		return append([]string{"  " + f.title(paneTasks, title, count)}, f.kanbanLines(room-1)...)
	}
	in := f.inside()
	stages := in.stageHeads()
	titleW := in.titleCols(stages)
	lines := make([]string, len(f.data.Tasks))
	at := f.at(paneTasks)
	for i, t := range f.data.Tasks {
		lines[i] = in.taskLine(t, i == at, titleW, stages != "")
	}
	room -= 2
	if stages != "" {
		room--
	}
	room = max(1, room)
	top, first := windowTop(len(lines), at, room), 1
	if len(lines) > room {
		lines = window(f.st, lines, at, room)
	}
	if stages != "" {
		first++
	}
	for i := range lines {
		f.hit(paneTasks, first+i, 0, f.width, f.data.Tasks[top+i].key())
	}
	if stages != "" {
		lines = slices.Insert(lines, 0, strings.Repeat(" ", titleW+4)+f.st.Dim(stages))
	}
	return f.box(paneTasks, title, count, "", lines)
}

// titleCols is how wide the titles of the list are: what is beside them stands
// close to them.
func (f boardFrame) titleCols(stages string) int {
	w, noteW := 0, 0
	for _, t := range f.data.Tasks {
		cols := uniseg.StringWidth(t.ID + " " + label(t.Title))
		if t.Under {
			cols += underCols
		}
		w, noteW = max(w, cols), max(noteW, uniseg.StringWidth(oneLine(t.Note)))
	}
	if stages != "" {
		return min(w, max(8, f.width-4-uniseg.StringWidth(stages)))
	}
	return min(w, max(8, f.width*45/100, f.width-10-f.ownerCols()-noteW))
}

var groupMarks = [boardGroups]string{BoardWaiting: "□", BoardWorking: "■", BoardBlocked: "!", BoardDone: "✓"}

func (f boardFrame) groupMark(g BoardGroup) string {
	switch g {
	case BoardWorking:
		return f.st.Accent(groupMarks[g])
	case BoardBlocked:
		return f.st.Warn(groupMarks[g])
	case BoardDone:
		return f.st.DiffAdd(groupMarks[g])
	}
	return f.st.Dim(groupMarks[g])
}

// taskLine is a task as one line of the list.
func (f boardFrame) taskLine(t BoardTask, chosen bool, titleW int, staged bool) string {
	indent := ""
	if t.Under {
		indent = strings.Repeat(" ", underCols)
	}
	title := ellipsize(t.ID+" "+label(t.Title), titleW-len(indent))
	pad := strings.Repeat(" ", max(0, titleW-len(indent)-uniseg.StringWidth(title)))
	if chosen && f.pane == paneTasks {
		title = f.st.Accent(title)
	} else if t.Group == BoardDone {
		title = f.st.Dim(title)
	}
	line := f.mark(paneTasks, chosen) + indent + f.groupMark(t.Group) + " " + title + pad
	if staged && !t.Under && begun(t.Cells) {
		return clipStyled(line+f.stageCells(t.Cells), f.width)
	}
	line += "  "
	if t.Owner != "" {
		line += f.name(t.Owner) + strings.Repeat(" ", max(0, f.ownerCols()-uniseg.StringWidth(oneLine(t.Owner)))+2)
	}
	return clipStyled(strings.TrimRight(line+f.taskNote(t), " "), f.width)
}

// begun reports whether a milestone has been in any of its stages.
func begun(cells []string) bool {
	return slices.ContainsFunc(cells, func(c string) bool { return c != "·" && c != "–" && c != "" })
}

func (f boardFrame) ownerCols() (w int) {
	for _, t := range f.data.Tasks {
		w = max(w, uniseg.StringWidth(oneLine(t.Owner)))
	}
	return min(w, 24)
}

// taskNote says what holds a task up. What its agent does is under Team.
func (f boardFrame) taskNote(t BoardTask) string {
	note := oneLine(t.Note)
	if t.Asks != "" { // which stands over the tasks, in full
		note = "asks you"
	}
	if t.Group == BoardBlocked && note != "" {
		return f.st.Warn(note)
	}
	return f.st.Dim(note)
}

// stageHeads are the names of the stages over their columns, "" when there are
// none or no room for them.
func (f boardFrame) stageHeads() string {
	out := ""
	for _, name := range f.data.Stages {
		out += "  " + name
	}
	if uniseg.StringWidth(out) > f.width*6/10 {
		return ""
	}
	return out
}

func (f boardFrame) stageCells(cells []string) string {
	var b strings.Builder
	for i, name := range f.data.Stages {
		text := "·"
		if i < len(cells) {
			text = oneLine(cells[i])
		}
		w := uniseg.StringWidth(name)
		text = ellipsize(text, w)
		left := (w - uniseg.StringWidth(text)) / 2
		b.WriteString(strings.Repeat(" ", left+2) + f.cell(text) + strings.Repeat(" ", w-left-uniseg.StringWidth(text)))
	}
	return b.String()
}

func (f boardFrame) cell(text string) string {
	switch {
	case strings.HasPrefix(text, "✓"):
		return f.st.DiffAdd(text)
	case strings.HasPrefix(text, "✗"):
		return f.st.DiffDel(text)
	case text == "·" || text == "–":
		return f.st.Dim(text)
	}
	return f.st.Accent(text)
}

// kanbanLines draws the tasks in columns by how they stand, in at most room rows.
func (f boardFrame) kanbanLines(room int) []string {
	names := [boardGroups]string{BoardWaiting: "Waiting", BoardWorking: "Working", BoardBlocked: "Blocked", BoardDone: "Done"}
	tl, tr, bl, br, h, v := boxChars(f.st)
	groups := int(boardGroups)
	each, wider := (f.width-groups+1)/groups, (f.width-groups+1)%groups // a blank between two columns
	closed := room >= 4                                                 // else the last line of the frame would cost a task
	room--
	if closed {
		room--
	}
	chosen, ok := f.task()
	var cards [boardGroups][]string
	tallest := 0
	columns := f.columns()
	for g, tasks := range columns {
		cards[g] = f.kanbanCards(tasks, chosen.key(), each-3, room, boardHit{x0: g*(each+1) + min(g, wider), x1: (g+1)*(each+1) + min(g+1, wider) - 1})
		tallest = max(tallest, len(cards[g]))
	}
	out := make([]string, tallest+1, tallest+2)
	if closed {
		out = append(out, "")
	}
	for g, tasks := range columns {
		if g > 0 {
			for y := range out {
				out[y] += " "
			}
		}
		inner := each - 2
		if g < wider {
			inner++
		}
		tint := f.st.Dim
		switch {
		case ok && int(chosen.Group) == g && f.pane == paneTasks:
			tint = f.st.Accent
		case BoardGroup(g) == BoardBlocked && len(tasks) > 0:
			tint = f.st.Warn
		}
		title := " " + f.st.Bold(names[g]) + f.st.Dim(" · "+strconv.Itoa(len(tasks))) + " "
		out[0] += tint(tl) + title + tint(strings.Repeat(h, max(0, inner-visibleWidth(title)))+tr)
		for y := range tallest {
			card := ""
			if y < len(cards[g]) {
				card = cards[g][y]
			}
			out[y+1] += tint(v) + card + strings.Repeat(" ", max(0, inner-visibleWidth(card))) + tint(v)
		}
		if closed {
			out[tallest+1] += tint(bl + strings.Repeat(h, inner) + br)
		}
	}
	return out
}

// kanbanCards draws the tasks of a column, two rows each, in about room rows: as
// many as fit, the chosen one among them. column says where it stands.
func (f boardFrame) kanbanCards(tasks []BoardTask, chosen string, w, room int, column boardHit) []string {
	idW := 0 // of all columns, so that the titles stand below each other
	for _, t := range f.data.Tasks {
		idW = max(idW, uniseg.StringWidth(t.ID))
	}
	fit := max(1, room/2)
	at := max(0, slices.IndexFunc(tasks, func(t BoardTask) bool { return t.key() == chosen }))
	top := 0
	if len(tasks) > fit {
		fit = max(1, (room-1)/2) // and a line for the others
		top = max(0, min(at-fit/2, len(tasks)-fit))
	}
	var out []string
	for _, t := range tasks[top:min(len(tasks), top+fit)] {
		title := strings.Repeat(" ", idW-uniseg.StringWidth(t.ID)) + t.ID + " " + label(t.Title)
		switch title = ellipsize(title, w-2); {
		case t.key() == chosen && f.pane == paneTasks:
			title = f.st.Accent("❯ " + title)
		case t.Group == BoardDone:
			title = "  " + f.st.Dim(title)
		default:
			title = "  " + title
		}
		under := strings.Repeat(" ", idW+3)
		if t.Owner != "" {
			under += f.name(ellipsize(t.Owner, w-idW-3))
		}
		if note := f.taskNote(t); visibleWidth(note) > 0 {
			if t.Owner != "" {
				under += f.st.Dim(" · ")
			}
			under += note
		}
		for y := range 2 { // under the heading and the edge
			f.hit(paneTasks, len(out)+2+y, column.x0, column.x1, t.key())
		}
		out = append(out, title, clipStyled(under, w))
	}
	if left := len(tasks) - min(len(tasks), fit); left > 0 {
		out = append(out, f.st.Dim(fmt.Sprintf("  … %d more", left)))
	}
	return out
}

// team draws the members in about room rows, their frame among them. Each has its
// axolotl when they all fit; else those at work have one, as far as there is
// room, and the others are named in a line for each way to stand.
func (f boardFrame) team(room int) []string {
	members := f.members()
	working := 0
	for _, m := range members {
		if m.State == "" {
			working++
		}
	}
	ended, at := "", fmt.Sprintf("%d of %d at work", working, len(members))
	if n := len(slices.DeleteFunc(slices.Clone(f.data.Team), func(m BoardMember) bool { return m.State != "ended" })); n > 0 {
		ended = fmt.Sprintf("%d ended", n)
	}
	if len(members) == 0 || members[0].State == "ended" {
		at = "nobody at work"
	}
	return f.box(paneTeam, "Team", at, ended, f.inside().memberRows(members, max(1, room-2)))
}

func (f boardFrame) memberRows(members []BoardMember, room int) []string {
	if cards := f.cards(members, true, room); cards != nil {
		return cards
	}
	busy := slices.IndexFunc(members, func(m BoardMember) bool { return f.standing(m) != atWork })
	if busy < 0 {
		busy = len(members)
	}
	others := f.standingLines(members, busy, -1)
	left := room - len(others)
	for _, gap := range []bool{true, false} {
		if cards := f.cards(members[:busy], gap, left); cards != nil {
			if len(others) > 0 && len(cards) < left {
				cards = append(cards, "")
			}
			return append(cards, f.standingLines(members, busy, len(cards))...)
		}
	}
	if fit := (left - 1) / avatarRows * f.cardsPerRow(); fit > 0 && fit < busy { // and a line for the rest
		if cards := f.cards(members[:fit], false, left); cards != nil {
			return slices.Concat(cards, []string{f.namesLine(f.st.Dim("  also at work"), members, fit, busy, len(cards))}, f.standingLines(members, busy, len(cards)+1))
		}
	}
	if len(members) <= room {
		busy, left = len(members), room
	}
	lines := make([]string, 0, len(members))
	for i, m := range members[:busy] {
		lines = append(lines, f.memberLine(m, i == f.at(paneTeam)))
	}
	left = max(1, left)
	at := max(0, min(f.at(paneTeam), busy-1))
	top := windowTop(len(lines), at, left)
	if len(lines) > left {
		lines = window(f.st, lines, at, left)
	}
	for i := range lines {
		f.hit(paneTeam, i+1, 0, f.width+4, members[top+i].Name)
	}
	return append(lines, f.standingLines(members, busy, len(lines))...)
}

// standingLines names the members from the given one on, a line for each way to
// stand. They begin at row y of the box; -1 is for lines that are not shown.
func (f boardFrame) standingLines(members []BoardMember, from, y int) (out []string) {
	for from < len(members) {
		how, to := f.standing(members[from]), from+1
		for to < len(members) && f.standing(members[to]) == how {
			to++
		}
		at := y
		if y >= 0 {
			at += len(out)
		}
		out = append(out, f.namesLine("  "+f.toned(how, how.String(), f.st.Dim), members, from, to, at))
		from = to
	}
	return out
}

// namesLine names some of the members, the highlighted one always among them.
func (f boardFrame) namesLine(how string, members []BoardMember, from, to, y int) string {
	head := how + f.st.Dim(fmt.Sprintf(" · %d: ", to-from))
	names := make([]string, 0, to-from)
	at := -1
	for i, m := range members[from:to] {
		name := f.st.Dim(oneLine(m.Name))
		if from+i == f.at(paneTeam) && f.pane == paneTeam {
			at, name = i, f.st.Accent("❯ ")+agentName(f.st, m.Look, oneLine(m.Name))
		}
		names = append(names, name)
	}
	line := func(first, last int) string {
		out := head
		if first > 0 {
			out += f.st.Dim("… ")
		}
		out += strings.Join(names[first:last], f.st.Dim(", "))
		if last < len(names) {
			out += f.st.Dim(", …")
		}
		return out
	}
	first := 0
	for first < at && visibleWidth(line(first, at+1)) > f.width {
		first++ // until the highlighted one is in sight
	}
	last := first + 1
	for last < len(names) && visibleWidth(line(first, last+1)) <= f.width {
		last++
	}
	for i := first; i < last && y >= 0; i++ {
		x := visibleWidth(line(first, i+1)) - visibleWidth(names[i]) + 2
		if i+1 < len(names) {
			x -= 3 // the "…" for the others
		}
		f.hit(paneTeam, y+1, x, x+visibleWidth(names[i]), members[from+i].Name)
	}
	return clipStyled(line(first, last), f.width)
}

// state is what a member is at, in a word or as what it does now.
func (f boardFrame) state(m BoardMember) string {
	switch {
	case f.standing(m) == isBlocked:
		return isBlocked.String()
	case m.State != "":
		return m.State
	}
	if doing := f.doing(m.Name); doing != "" {
		return doing
	}
	return "working"
}

// toned has text stand out about who is kept from its work, and is as in does it for the others.
func (f boardFrame) toned(how standing, text string, as func(string) string) string {
	switch how {
	case hasFailed:
		return f.st.DiffDel(text)
	case isBlocked:
		return f.st.Warn(text)
	}
	return as(text)
}

func (f boardFrame) usage(m BoardMember) string {
	if r, ok := f.liveRow(m.Name); ok && m.Usage == "" {
		return FormatTokens(r.tokens) + " tokens"
	}
	return oneLine(m.Usage)
}

// cardUsage is the usage of a member on its card in w columns: the tokens are
// left out before the price, so that a narrow card never cuts the price.
func (f boardFrame) cardUsage(m BoardMember, w int) string {
	usage := f.usage(m)
	if uniseg.StringWidth(usage) <= w {
		return usage
	}
	if at := strings.LastIndex(usage, " · $"); at > 0 {
		if price := usage[at+3:]; uniseg.StringWidth(price) <= w {
			return price
		}
	}
	return ellipsize(usage, w)
}

func (f boardFrame) mood(m BoardMember) mood {
	switch m.State {
	case "":
		if r, ok := f.liveRow(m.Name); ok && r.doing != "thinking" {
			return moodTypes
		}
		return moodThinks
	case "failed":
		return moodFailed
	case "idle":
		if f.standing(m) == isBlocked {
			return moodStuck
		}
		return moodSleeps
	}
	return moodIdle
}

func (f boardFrame) memberLine(m BoardMember, chosen bool) string {
	nameW := 0
	for _, o := range f.members() {
		nameW = max(nameW, uniseg.StringWidth(oneLine(o.Name)))
	}
	nameW = min(nameW, 24)
	name := ellipsize(oneLine(m.Name), nameW)
	usage := f.usage(m)
	state := ellipsize(f.state(m), max(6, f.width-2-nameW-2-uniseg.StringWidth(usage)-2))
	stateW := max(uniseg.StringWidth(state), min(34, f.width/3))
	return clipStyled(f.mark(paneTeam, chosen)+agentName(f.st, m.Look, name)+strings.Repeat(" ", nameW-uniseg.StringWidth(name)+2)+
		f.toned(f.standing(m), state, f.st.Plain)+strings.Repeat(" ", stateW-uniseg.StringWidth(state)+2)+f.st.Dim(usage), f.width)
}

func (f boardFrame) cardsPerRow() int { return max(1, (f.width-2)/minCardCols) }

// cards draws the members side by side, each beside its axolotl, with a gap
// between their rows or none. It returns nil when they take more than room rows,
// the page is too low or has no colors.
func (f boardFrame) cards(members []BoardMember, gap bool, room int) []string {
	per := f.cardsPerRow()
	rows := (len(members) + per - 1) / per
	need := rows * avatarRows
	if gap {
		need += rows - 1
	}
	if f.height < boardAvatarRows || len(members) == 0 || need > room {
		return nil
	}
	cardW := min((f.width-2)/min(per, len(members)), maxCardCols)
	textW := cardW - avatarCols - 2
	var out []string
	for start := 0; start < len(members); start += per {
		if start > 0 && gap {
			out = append(out, "")
		}
		row := members[start:min(len(members), start+per)]
		var lines []string
		for i, m := range row {
			art := avatar(f.st, m.Look, f.mood(m), f.now)
			if art == nil {
				return nil
			}
			name := "  " + agentName(f.st, m.Look, ellipsize(oneLine(m.Name), textW-2))
			if start+i == f.at(paneTeam) && f.pane == paneTeam {
				name = f.st.Accent("❯ ") + agentName(f.st, m.Look, ellipsize(oneLine(m.Name), textW-2))
			}
			text := []string{name, "  " + f.toned(f.standing(m), ellipsize(f.state(m), textW-2), f.st.Plain), "  " + f.st.Dim(f.cardUsage(m, textW-2))}
			for len(lines) < len(art) {
				lines = append(lines, "  ")
			}
			for y := range art {
				f.hit(paneTeam, len(out)+1+y, 4+i*cardW, 4+(i+1)*cardW, m.Name) // in the box, after a mark
				cell := art[y] + " " + text[min(y, len(text)-1)]
				lines[y] += cell + strings.Repeat(" ", max(0, cardW-visibleWidth(cell)))
			}
		}
		out = append(out, lines...)
	}
	return out
}

// activity draws the log in a frame of room rows, so that what is under it stays
// where it is.
func (f boardFrame) activity(room int) []string {
	log := f.log()
	var how []string
	if f.only != "" {
		how = append(how, "only "+oneLine(f.only))
	}
	if f.sel[paneLog] == "" {
		how = append(how, "following")
	}
	fromW := 0
	for _, l := range log {
		fromW = max(fromW, uniseg.StringWidth(oneLine(l.From)))
	}
	fromW = min(fromW, 24)
	in, lines := f.inside(), make([]string, max(1, room-2))
	at := f.at(paneLog)
	top := max(0, min(at-len(lines)/2, len(log)-len(lines)))
	midW := 0
	for i := top; i < min(len(log), top+len(lines)); i++ {
		if w := visibleWidth(f.middle(log[i])); w <= maxMiddleCols { // a long one stands out on its own
			midW = max(midW, w)
		}
	}
	for i := top; i < min(len(log), top+len(lines)); i++ {
		lines[i-top] = in.logLine(log[i], fromW, midW, i == at)
		f.hit(paneLog, i-top+1, 0, f.width, log[i].Key)
	}
	if len(log) == 0 {
		lines[0] = f.st.Dim("  nothing yet")
	}
	return f.box(paneLog, "Activity", strconv.Itoa(len(log)), strings.Join(how, " · "), lines)
}

// logLine is an entry of the activity: when, who, what in the middle, and a few
// words.
func (f boardFrame) logLine(l BoardEntry, fromW, midW int, chosen bool) string {
	from, mid := ellipsize(oneLine(l.From), fromW), f.middle(l)
	cols := max(boardTextCols, f.width-boardTitleCols-30) // beside when, who and what
	text := cmp.Or(ellipsize(oneLine(l.Brief), cols), said(l.Text, cols))
	if chosen && f.pane == paneLog {
		text = f.st.Accent(text)
	}
	return clipStyled(f.mark(paneLog, chosen)+f.st.Dim(l.At.Format("15:04"))+"  "+f.name(from)+strings.Repeat(" ", fromW-uniseg.StringWidth(from)+2)+
		mid+strings.Repeat(" ", max(0, midW-visibleWidth(mid))+2)+text, f.width)
}

// middle is whom an entry is to and what it is.
func (f boardFrame) middle(l BoardEntry) string {
	var parts []string
	if l.To != "" {
		parts = append(parts, f.st.Dim("→ ")+f.name(oneLine(l.To)))
	}
	if l.Tag != "" {
		parts = append(parts, f.tag(l))
	}
	return strings.Join(parts, "  ")
}

func (f boardFrame) tag(l BoardEntry) string {
	switch {
	case l.Good:
		return f.st.DiffAdd("✓ " + oneLine(l.Tag))
	case l.Stuck:
		return f.st.Warn(groupMarks[BoardBlocked] + " " + oneLine(l.Tag))
	case l.Bad:
		return f.st.DiffDel("✗ " + oneLine(l.Tag))
	}
	return f.st.Dim(oneLine(l.Tag))
}

// about is the highlighted item in full: a line about it, and its text.
func (f boardFrame) about() (head, text string) {
	switch f.pane {
	case paneTasks:
		t, ok := f.task()
		if !ok {
			return "", ""
		}
		short := label(t.Title)
		if full := oneLine(t.Title); short != full {
			return f.st.Bold(t.ID + " " + short), full + "\n\n" + t.Detail
		}
		return f.st.Bold(t.ID + " " + short), t.Detail
	case paneTeam:
		m, ok := f.member()
		if !ok {
			return "", ""
		}
		return f.name(m.Name) + f.st.Dim(" · "+f.state(m)), m.Detail
	}
	l, ok := f.entry()
	if !ok {
		return "", ""
	}
	head = f.name(oneLine(l.From))
	if l.To != "" {
		head += f.st.Dim(" → ") + f.name(oneLine(l.To))
	}
	if l.Tag != "" {
		head += f.st.Dim(" · ") + f.tag(l)
	}
	return head + f.st.Dim(" · "+l.At.Format("15:04:05")), l.Text
}

func (f boardFrame) wrapped(text string) []string {
	var out []string
	for line := range strings.Lines(TermSafe(strings.ReplaceAll(text, "\t", "    "))) {
		for _, row := range wrapWords(strings.TrimRight(line, "\r\n"), max(10, f.width-4)) {
			out = append(out, "  "+row)
		}
	}
	return out
}

// detail is the beginning of the highlighted item, under the activity.
func (f boardFrame) detail() []string {
	head, text := f.about()
	out := []string{clipStyled("  "+head, f.width)}
	body := slices.DeleteFunc(f.wrapped(text), func(row string) bool { return strings.TrimSpace(row) == "" })
	if over := len(body) - (boardDetailRows - 1); over > 0 {
		body = append(body[:boardDetailRows-2], f.st.Dim(ellipsize(fmt.Sprintf("  … %d more lines · space to read", over+1), f.width)))
	}
	out = append(out, body...)
	for len(out) < boardDetailRows {
		out = append(out, "")
	}
	return out
}

// reading is the highlighted item over the whole page.
func (f boardFrame) reading(room int) []string {
	head, text := f.about()
	body := f.wrapped(text)
	b := f.teamBoard
	b.page = max(1, room-3)
	b.scroll = max(0, min(b.scroll, len(body)-b.page))
	out := []string{f.st.Dim(strings.Repeat("─", f.width)), clipStyled("  "+head, f.width), ""}
	out = append(out, body[b.scroll:min(len(body), b.scroll+b.page)]...)
	if left := len(body) - b.scroll - b.page; left > 0 {
		out[len(out)-1] = f.st.Dim(ellipsize(fmt.Sprintf("  … %d more lines · pgdn", left+1), f.width))
	}
	return out
}
