package ui

import (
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

	avatarCols   = 10
	avatarRows   = 3
	minCardCols  = 28
	maxCardCols  = 90
	minBoardCols = 100 // of the terminal, for the tasks in columns
	minLogRows   = 4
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
	f := boardFrame{teamBoard: b, st: st, now: now, width: cols - 1, height: height}
	f.live = act.agentRows()
	f.turn, f.took, f.failed = act.turnNow()
	lines := f.lines(cols)
	return strings.Join(lines[:min(len(lines), height)], "\r\n") + "\r\n"
}

func (f boardFrame) lines(cols int) []string {
	head := f.head()
	if !f.loaded {
		return append(head, f.st.Dim("  reading the board…"))
	}
	if f.reads {
		return append(head, f.reading(f.height-len(head))...)
	}
	team := f.team(max(3, f.height/4))
	rest := f.height - len(head) - len(team) - 1
	var detail []string
	if rest >= 16 {
		detail = f.detail(max(4, min(rest/4, 8)))
		rest -= len(detail)
	}
	most := rest - minLogRows - 1
	if f.pane != paneTasks {
		most = min(most, max(4, rest*6/10))
	}
	if most < 3 { // too low for both
		return slices.Concat(head, f.tasks(cols, max(2, rest)), []string{""}, team)
	}
	tasks := f.tasks(cols, most)
	rest -= len(tasks) + 1
	if free := rest - max(minLogRows, len(f.log())+1); detail != nil && free > 0 {
		rows := f.detailRows() // of the item in full
		grown := min(len(detail)+free, max(len(detail), rows))
		rest -= grown - len(detail)
		detail = f.detail(grown)
	}
	return slices.Concat(head, tasks, []string{""}, team, []string{""}, f.activity(rest), detail)
}

// head is the title and how the team stands.
func (f boardFrame) head() []string {
	title, facts := oneLine(f.data.Title), oneLine(strings.Join(f.data.Facts, " · "))
	notice := oneLine(f.data.Notice)
	if f.height >= boardMascotRows {
		if art := avatar(f.st, kodeLook, f.leadMood(), f.now); art != nil {
			w := f.width - avatarCols - 3
			text := []string{f.st.Bold(ellipsize(title, w)), f.st.Dim(ellipsize(facts, w)), f.leadLine(w)}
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
	room := f.width - uniseg.StringWidth(facts) - 2
	for i := len(f.data.Facts) - 1; i > 0 && room < f.width/2; i-- {
		facts = oneLine(strings.Join(f.data.Facts[:i], " · "))
		room = f.width - uniseg.StringWidth(facts) - 2
	}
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
		if n := len(f.data.Tasks); n > 0 && !slices.ContainsFunc(f.data.Tasks, func(t BoardTask) bool { return t.Group != BoardDone }) {
			at += " · the tasks are done, its answer comes next"
		}
		return tint(ellipsize(at, width))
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

// heading is the title of a pane, which stands out while it has the keys.
func (f boardFrame) heading(pane boardPane, title string, more ...string) string {
	out := "  " + f.st.Bold(title)
	if f.pane == pane {
		out = f.st.Accent("› " + title)
	}
	if len(more) > 0 {
		out += f.st.Dim(" · " + strings.Join(more, " · "))
	}
	return clipStyled(out, f.width)
}

// mark is what a line of a pane begins with. The highlight shows in the pane that
// has the keys.
func (f boardFrame) mark(pane boardPane, chosen bool) string {
	if chosen && f.pane == pane {
		return f.st.Accent("  › ")
	}
	return "    "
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

// tasks draws the tasks in at most room rows, the heading among them.
func (f boardFrame) tasks(cols, room int) []string {
	done := len(slices.DeleteFunc(slices.Clone(f.data.Tasks), func(t BoardTask) bool { return t.Group != BoardDone || t.Under }))
	all := len(slices.DeleteFunc(slices.Clone(f.data.Tasks), func(t BoardTask) bool { return t.Under }))
	title := "Tasks"
	if len(f.data.Stages) > 0 {
		title = "Milestones"
	}
	head := f.heading(paneTasks, title, fmt.Sprintf("%d/%d", done, all))
	switch {
	case all == 0:
		return []string{head, f.st.Dim("    none yet")}
	case f.showsColumns(cols):
		return append([]string{head}, f.kanbanLines(room-1)...)
	}
	var stages string
	if stages = f.stageHeads(); stages != "" {
		head += strings.Repeat(" ", max(1, f.width-visibleWidth(head)-visibleWidth(stages))) + f.st.Dim(stages)
	}
	lines := make([]string, len(f.data.Tasks))
	at := f.at(paneTasks)
	for i, t := range f.data.Tasks {
		lines[i] = f.taskLine(t, i == at, stages != "")
	}
	if len(lines) > room-1 {
		lines = window(f.st, lines, at, room-1)
	}
	return append([]string{clipStyled(head, f.width)}, lines...)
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
func (f boardFrame) taskLine(t BoardTask, chosen, staged bool) string {
	titleW, noteW := 0, 0
	for _, o := range f.data.Tasks {
		titleW, noteW = max(titleW, uniseg.StringWidth(o.ID+" "+oneLine(o.Title))), max(noteW, uniseg.StringWidth(oneLine(o.Note)))
	}
	titleW = min(titleW, max(f.width*45/100, f.width-14-f.ownerCols()-noteW))
	right := ""
	switch {
	case staged && !t.Under && begun(t.Cells):
		right = f.stageCells(t.Cells)
		titleW = f.width - visibleWidth(right) - 8
	case staged && t.Owner == "" && t.Note == "":
		titleW = f.width - 8
	}
	indent := ""
	if t.Under {
		indent, titleW = "    ", titleW-2
	}
	title := ellipsize(t.ID+" "+oneLine(t.Title), max(8, titleW))
	pad := strings.Repeat(" ", max(0, titleW-uniseg.StringWidth(title))+2)
	if chosen && f.pane == paneTasks {
		title = f.st.Accent(title)
	} else if t.Group == BoardDone {
		title = f.st.Dim(title)
	}
	line := f.mark(paneTasks, chosen) + indent + f.groupMark(t.Group) + " " + title + pad
	if right != "" {
		return clipStyled(line+right, f.width)
	}
	if t.Owner != "" {
		line += f.name(t.Owner) + strings.Repeat(" ", max(0, f.ownerCols()-uniseg.StringWidth(oneLine(t.Owner)))+2)
	}
	return clipStyled(strings.TrimRight(line+f.taskNote(t), " "), f.width)
}

// begun reports whether a milestone has been in any of its stages. The title of
// one that has not may take their columns.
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
	inner := (f.width-1)/int(boardGroups) - 3 // a space before each column, and its sides
	closed := room >= 4                       // else the last line of the frame would cost a task
	room--
	if closed {
		room--
	}
	chosen, ok := f.task()
	var cards [boardGroups][]string
	tallest := 0
	columns := f.columns()
	for g, tasks := range columns {
		cards[g] = f.kanbanCards(tasks, chosen.key(), inner-1, room)
		tallest = max(tallest, len(cards[g]))
	}
	out := slices.Repeat([]string{" "}, tallest+1)
	if closed {
		out = append(out, " ")
	}
	for g, tasks := range columns {
		tint := f.st.Dim
		switch {
		case ok && int(chosen.Group) == g && f.pane == paneTasks:
			tint = f.st.Accent
		case BoardGroup(g) == BoardBlocked && len(tasks) > 0:
			tint = f.st.Warn
		}
		title := " " + f.st.Bold(names[g]) + f.st.Dim(" · "+strconv.Itoa(len(tasks))) + " "
		out[0] += " " + tint(tl) + title + tint(strings.Repeat(h, max(0, inner-visibleWidth(title)))+tr)
		for y := range tallest {
			card := ""
			if y < len(cards[g]) {
				card = cards[g][y]
			}
			out[y+1] += " " + tint(v) + card + strings.Repeat(" ", max(0, inner-visibleWidth(card))) + tint(v)
		}
		if closed {
			out[tallest+1] += " " + tint(bl+strings.Repeat(h, inner)+br)
		}
	}
	return out
}

// kanbanCards draws the tasks of a column, two rows each, in about room rows: as
// many as fit, the chosen one among them.
func (f boardFrame) kanbanCards(tasks []BoardTask, chosen string, w, room int) []string {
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
		title := strings.Repeat(" ", idW-uniseg.StringWidth(t.ID)) + t.ID + " " + oneLine(t.Title)
		switch title = ellipsize(title, w-2); {
		case t.key() == chosen && f.pane == paneTasks:
			title = f.st.Accent("› " + title)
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
		out = append(out, title, clipStyled(under, w))
	}
	if left := len(tasks) - min(len(tasks), fit); left > 0 {
		out = append(out, f.st.Dim(fmt.Sprintf("  … %d more", left)))
	}
	return out
}

// team draws the members in about room rows. Each has its axolotl when they all
// fit; else those at work have one, as far as there is room, and the others are
// named in a line for each way to stand.
func (f boardFrame) team(room int) []string {
	members := f.members()
	working := 0
	var ended []string
	for _, m := range f.data.Team {
		switch m.State {
		case "ended":
			ended = slices.Insert(ended, 0, oneLine(m.Name)) // the latest first
		case "":
			working++
		}
	}
	out := []string{f.heading(paneTeam, "Team", fmt.Sprintf("%d of %d at work", working, len(members)))}
	if len(members) == 0 && len(ended) == 0 {
		return append(out, f.st.Dim("    nobody yet"))
	}
	out = append(out, f.memberRows(members, room-1)...)
	if len(ended) > 0 {
		out = append(out, f.st.Dim(ellipsize(fmt.Sprintf("    ended · %d: ", len(ended))+strings.Join(ended, ", "), f.width)))
	}
	return out
}

func (f boardFrame) memberRows(members []BoardMember, room int) []string {
	if cards := f.cards(members, true); cards != nil && len(cards) <= room {
		return cards
	}
	busy := slices.IndexFunc(members, func(m BoardMember) bool { return f.standing(m) != atWork })
	if busy < 0 {
		busy = len(members)
	}
	others := f.standingLines(members, busy)
	left := room - len(others)
	for _, gap := range []bool{true, false} {
		if cards := f.cards(members[:busy], gap); cards != nil && len(cards) <= left {
			if len(others) > 0 && len(cards) < left {
				cards = append(cards, "")
			}
			return append(cards, others...)
		}
	}
	if fit := (left - 1) / avatarRows * f.cardsPerRow(); fit > 0 && fit < busy { // and a line for the rest
		if cards := f.cards(members[:fit], false); cards != nil {
			return slices.Concat(cards, []string{f.namesLine("also at work", members, fit, busy)}, others)
		}
	}
	if len(members) <= room {
		busy, others, left = len(members), nil, room
	}
	lines := make([]string, 0, len(members))
	for i, m := range members[:busy] {
		lines = append(lines, f.memberLine(m, i == f.at(paneTeam)))
	}
	if left = max(1, left); len(lines) > left {
		lines = window(f.st, lines, max(0, min(f.at(paneTeam), busy-1)), left)
	}
	return append(lines, others...)
}

// standingLines names the members from the given one on, a line for each way to
// stand.
func (f boardFrame) standingLines(members []BoardMember, from int) (out []string) {
	for from < len(members) {
		how, to := f.standing(members[from]), from+1
		for to < len(members) && f.standing(members[to]) == how {
			to++
		}
		out = append(out, f.namesLine(how.String(), members, from, to))
		from = to
	}
	return out
}

// namesLine names some of the members, the highlighted one always among them.
func (f boardFrame) namesLine(title string, members []BoardMember, from, to int) string {
	head := fmt.Sprintf("    %s · %d: ", title, to-from)
	names := make([]string, 0, to-from)
	at := -1
	for i, m := range members[from:to] {
		name := f.st.Dim(oneLine(m.Name))
		if from+i == f.at(paneTeam) && f.pane == paneTeam {
			at, name = i, f.st.Accent("› ")+agentName(f.st, m.Look, oneLine(m.Name))
		}
		names = append(names, name)
	}
	line := func(first, last int) string {
		out := f.st.Dim(head)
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
	return clipStyled(line(first, last), f.width)
}

// state is what a member is at, in a word or as what it does now.
func (f boardFrame) state(m BoardMember) string {
	if m.State != "" {
		return m.State
	}
	if doing := f.doing(m.Name); doing != "" {
		return doing
	}
	return "working"
}

func (f boardFrame) usage(m BoardMember) string {
	if r, ok := f.liveRow(m.Name); ok && m.Usage == "" {
		return FormatTokens(r.tokens) + " tokens"
	}
	return oneLine(m.Usage)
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
	state := ellipsize(f.state(m), max(6, f.width-4-nameW-2-uniseg.StringWidth(usage)-2))
	stateW := max(uniseg.StringWidth(state), min(34, f.width/3))
	return clipStyled(f.mark(paneTeam, chosen)+agentName(f.st, m.Look, name)+strings.Repeat(" ", nameW-uniseg.StringWidth(name)+2)+
		state+strings.Repeat(" ", stateW-uniseg.StringWidth(state)+2)+f.st.Dim(usage), f.width)
}

func (f boardFrame) cardsPerRow() int { return max(1, (f.width-2)/minCardCols) }

// cards draws the members side by side, each beside its axolotl, with a gap
// between their rows or none. It returns nil when the page is too low or has no
// colors.
func (f boardFrame) cards(members []BoardMember, gap bool) []string {
	if f.height < boardAvatarRows || len(members) == 0 {
		return nil
	}
	per := f.cardsPerRow()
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
				name = f.st.Accent("› ") + agentName(f.st, m.Look, ellipsize(oneLine(m.Name), textW-2))
			}
			text := []string{name, "  " + ellipsize(f.state(m), textW-2), "  " + f.st.Dim(ellipsize(f.usage(m), textW-2))}
			for len(lines) < len(art) {
				lines = append(lines, "  ")
			}
			for y := range art {
				cell := art[y] + " " + text[min(y, len(text)-1)]
				lines[y] += cell + strings.Repeat(" ", max(0, cardW-visibleWidth(cell)))
			}
		}
		out = append(out, lines...)
	}
	return out
}

// activity draws the log, which fills room rows so that what is under it stays
// where it is.
func (f boardFrame) activity(room int) []string {
	log := f.log()
	more := []string{strconv.Itoa(len(log))}
	if f.only != "" {
		more = append(more, "only "+oneLine(f.only))
	}
	if f.sel[paneLog] == "" {
		more = append(more, "following")
	}
	out := []string{f.heading(paneLog, "Activity", more...)}
	fromW := 0
	for _, l := range log {
		fromW = max(fromW, uniseg.StringWidth(oneLine(l.From)))
	}
	fromW = min(fromW, 24)
	at, shown := f.at(paneLog), max(1, room-1)
	top := max(0, min(at-shown/2, len(log)-shown))
	for i := top; i < min(len(log), top+shown); i++ {
		out = append(out, f.logLine(log[i], fromW, i == at))
	}
	if len(log) == 0 {
		out = append(out, f.st.Dim("    nothing yet"))
	}
	for len(out) < room {
		out = append(out, "")
	}
	return out
}

func (f boardFrame) logLine(l BoardEntry, fromW int, chosen bool) string {
	from := ellipsize(oneLine(l.From), fromW)
	line := f.mark(paneLog, chosen) + f.st.Dim(l.At.Format("15:04")) + "  " + f.name(from) + strings.Repeat(" ", fromW-uniseg.StringWidth(from)+2)
	if l.To != "" {
		line += f.st.Dim("→ ") + f.name(oneLine(l.To)) + "  "
	}
	if l.Tag != "" {
		line += f.tag(l) + "  "
	}
	text := oneLine(l.Text)
	if chosen && f.pane == paneLog {
		text = f.st.Accent(text)
	}
	return clipStyled(line+text, f.width)
}

func (f boardFrame) tag(l BoardEntry) string {
	switch {
	case l.Good:
		return f.st.DiffAdd("✓ " + oneLine(l.Tag))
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
		title := t.ID + " " + oneLine(t.Title)
		if uniseg.StringWidth(title) > f.width-4 {
			return f.st.Bold(t.ID), oneLine(t.Title) + "\n\n" + t.Detail
		}
		return f.st.Bold(title), t.Detail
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

// detailRows is how many rows detail needs to leave nothing out.
func (f boardFrame) detailRows() int {
	_, text := f.about()
	return len(f.wrapped(text)) + 2
}

// detail is the highlighted item under the activity, in exactly room rows.
func (f boardFrame) detail(room int) []string {
	head, text := f.about()
	out := []string{f.st.Dim(strings.Repeat("─", f.width)), clipStyled("  "+head, f.width)}
	body := f.wrapped(text)
	if over := len(body) - (room - 2); over > 0 {
		body = append(body[:room-3], f.st.Dim(ellipsize(fmt.Sprintf("  … %d more lines · space to read", over+1), f.width)))
	}
	out = append(out, body...)
	for len(out) < room {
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
