package ui

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	saveTitleANSI    = "\x1b[22;2t"
	restoreTitleANSI = "\x1b[23;2t"

	// minSummaryCols is what stays for the summary of a row before it also says
	// what the session has used, its model and where it works.
	minSummaryCols = 44
	maxPlaceCols   = 28
	// rowGaps are the columns of a row before its name, after it and before its tail.
	rowGaps = 4 + 2 + 2

	groupPrefix = "group:"

	ctrlF = 0x06
	ctrlS = 0x13
)

func titleANSI(title string) string { return "\x1b]2;" + TermSafe(title) + "\x07" }

// signal sends the terminal something that draws nothing.
func (s *Screen) signal(seq string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = io.WriteString(s.out, seq)
}

// pinPage keeps the page in front also while there is no input box.
func (s *Screen) pinPage(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pagePinned = on
	if s.on {
		s.placePageLocked()
	}
}

// stateGroup is what the user calls one or more states of a session, on every screen and as the
// page on the phone does. many is the word behind more than one.
type stateGroup struct {
	one, many string
	states    []string
}

// viewGroups are the groups by state, in the order in which they matter.
var viewGroups = []stateGroup{
	{"needs you", "need you", []string{"needs_input"}},
	{"working", "working", []string{"working"}},
	{"queued", "queued", []string{"queued"}},
	{"stopped", "stopped", []string{"idle", "failed", "stopped"}},
	{"done", "done", []string{"completed"}},
}

func (g stateGroup) title() string { return strings.ToUpper(g.one[:1]) + g.one[1:] }

func stateRank(state string) int {
	return max(0, slices.IndexFunc(viewGroups, func(g stateGroup) bool { return slices.Contains(g.states, state) }))
}

// StateWord is what the user calls state, one of those of SessionRow.
func StateWord(state string) string { return viewGroups[stateRank(state)].one }

// CountStates says how many sessions are at what, such as "1 needs you · 2 done", with sep
// between them.
func CountStates(states []string, sep string) string {
	var parts []string
	for _, g := range viewGroups {
		n := 0
		for _, state := range states {
			if slices.Contains(g.states, state) {
				n++
			}
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, textutil.Plural(n, g.one, g.many)))
		}
	}
	return strings.Join(parts, sep)
}

// viewGroup is a heading and its sessions.
type viewGroup struct {
	title string
	rows  []SessionRow
}

// groups are the sessions that the filter lets through, by state or directory.
func (v *agentView) groups() []viewGroup {
	var out []viewGroup
	put := func(title string, r SessionRow) {
		i := slices.IndexFunc(out, func(g viewGroup) bool { return g.title == title })
		if i < 0 {
			i, out = len(out), append(out, viewGroup{title: title})
		}
		out[i].rows = append(out[i].rows, r)
	}
	rows := slices.Clone(v.rows)
	if !v.opts.ByDir {
		slices.SortStableFunc(rows, func(a, b SessionRow) int { return cmp.Compare(stateRank(a.State), stateRank(b.State)) })
	}
	for _, r := range rows {
		if !v.filter.matches(r) {
			continue
		}
		title := viewGroups[stateRank(r.State)].title()
		if v.opts.ByDir {
			title = r.Dir
		}
		put(title, r)
	}
	if v.opts.ByDir {
		slices.SortStableFunc(out, func(a, b viewGroup) int { return cmp.Compare(a.title, b.title) })
		for _, g := range out {
			slices.SortStableFunc(g.rows, func(a, b SessionRow) int {
				return cmp.Or(cmpTrueFirst(a.Pinned, b.Pinned), cmp.Compare(stateRank(a.State), stateRank(b.State)))
			})
		}
	}
	return out
}

func cmpTrueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

func (v *agentView) isFolded(g viewGroup) bool { return v.folded[g.title] && !v.filter.active() }

// stops are what the highlight can be on: the sessions, and the heading of a folded group, which
// opens it. With the panel open it is the sessions alone.
func (v *agentView) stops() []string {
	var out []string
	for _, g := range v.groups() {
		if v.isFolded(g) {
			if !v.peek {
				out = append(out, groupPrefix+g.title)
			}
			continue
		}
		for _, r := range g.rows {
			out = append(out, r.ID)
		}
	}
	return out
}

func (v *agentView) selected() (SessionRow, bool) {
	i := slices.IndexFunc(v.rows, func(r SessionRow) bool { return r.ID == v.sel })
	if i < 0 {
		return SessionRow{}, false
	}
	return v.rows[i], true
}

// fold folds the group that the highlight is in, or opens the one whose heading it is on.
func (v *agentView) fold() {
	for _, g := range v.groups() {
		if heading := groupPrefix + g.title; v.sel == heading {
			v.folded[g.title], v.sel = false, g.rows[0].ID
			return
		} else if slices.ContainsFunc(g.rows, func(r SessionRow) bool { return r.ID == v.sel }) {
			v.folded[g.title], v.sel, v.peek = true, heading, false
			return
		}
	}
}

// keepSelection moves the highlight to the first session when what it was on is
// not shown any more. The panel stays: what is typed in it is for that session.
func (v *agentView) keepSelection() {
	stops := v.stops()
	if slices.Contains(stops, v.sel) || v.peek && v.sel != "" {
		return
	}
	v.sel = ""
	for _, stop := range stops {
		if v.sel = stop; !strings.HasPrefix(stop, groupPrefix) {
			return
		}
	}
}

// moveKey moves the highlight.
func (v *agentView) moveKey(ev inputEvent, empty bool) bool {
	stops := v.stops()
	at, last := slices.Index(stops, v.sel), len(stops)-1
	switch {
	case ev.kind == keyUp:
		at--
	case ev.kind == keyDown:
		at++
	case ev.kind == keyPageUp:
		at -= 10
	case ev.kind == keyPageDown:
		at += 10
	case ev.kind == keyHome && empty, ev.kind == keyCtrlHome:
		at = 0
	case ev.kind == keyEnd && empty, ev.kind == keyCtrlEnd:
		at = last
	default:
		return false
	}
	if last >= 0 {
		v.sel = stops[max(0, min(at, last))]
	}
	return true
}

// neighbour is the session next to row that it can change places with.
func (v *agentView) neighbour(row SessionRow, up bool) (id string, ok bool) {
	for _, g := range v.groups() {
		at := slices.IndexFunc(g.rows, func(r SessionRow) bool { return r.ID == row.ID })
		if at < 0 {
			continue
		}
		if up {
			at--
		} else {
			at++
		}
		if at >= 0 && at < len(g.rows) && g.rows[at].Pinned == row.Pinned {
			return g.rows[at].ID, true
		}
	}
	return "", false
}

// text draws the list, and the panel under it, in at most height rows.
func (v *agentView) text(st Styles, cols, height int) string {
	width := cols - 1
	var panel []string
	if row, ok := v.selected(); ok && v.peek {
		v.about = row.Name
		panel = v.panelLines(st, row, width, max(4, height/2))
	} else if v.peek {
		panel = []string{"", st.Dim(strings.Repeat("─", width)), ellipsize("  "+oneLine(v.about)+" is not on the list any more", width)}
	}
	head := []string{v.headLine(st, width), ""}
	lines, at := v.listLines(st, width)
	if room := height - len(head) - len(panel); len(lines) > room {
		lines = window(st, lines, at, max(1, room))
	}
	return strings.Join(slices.Concat(head, lines, panel), "\r\n") + "\r\n"
}

// window cuts lines to room, with the one at in view, and says how many are
// left out.
func window(st Styles, lines []string, at, room int) []string {
	top := windowTop(len(lines), at, room)
	if room < 3 {
		return lines[at : at+1]
	}
	out := slices.Clone(lines[top : top+room])
	if top > 0 {
		out[0] = st.Dim(fmt.Sprintf("  … %d above", top+1))
	}
	if below := len(lines) - top - room; below > 0 {
		out[room-1] = st.Dim(fmt.Sprintf("  … %d more", below+1))
	}
	return out
}

// windowTop is the first of n lines that window shows.
func windowTop(n, at, room int) int {
	switch {
	case n <= room:
		return 0
	case room < 3:
		return at
	case at < room-1:
		return 0 // what matters most is first
	}
	return max(0, min(at-room/2, n-room))
}

func (v *agentView) headLine(st Styles, width int) string {
	states := make([]string, len(v.rows))
	for i, r := range v.rows {
		states[i] = r.State
	}
	left := CountStates(states, " · ")
	if left == "" {
		left = "no background sessions"
	}
	right := ellipsize("new: "+oneLine(v.opts.Next()), max(10, width-uniseg.StringWidth(left)-2))
	pad := width - uniseg.StringWidth(left) - uniseg.StringWidth(right)
	if pad < 2 {
		return st.Bold(ellipsize(left, width))
	}
	return st.Bold(left) + strings.Repeat(" ", pad) + st.Dim(right)
}

// listLines draws every group and returns the line of the highlight.
func (v *agentView) listLines(st Styles, width int) (lines []string, at int) {
	groups := v.groups()
	if len(groups) == 0 {
		text := "  Each line you send below starts a session that works in the background."
		if len(v.rows) > 0 {
			text = "  no session matches · esc clears the filter"
		}
		return []string{st.Dim(ellipsize(text, width))}, 0
	}
	longest := 0
	for _, r := range v.rows {
		longest = max(longest, uniseg.StringWidth(oneLine(r.Name)))
	}
	nameW := min(longest, max(12, width/3))
	more := v.moreColumns(width - rowGaps - nameW - minSummaryCols)
	restW := 0
	for _, r := range v.rows {
		restW = max(restW, uniseg.StringWidth(summaryOf(r))+uniseg.StringWidth(v.rowTail(r, more)))
	}
	nameW = min(longest, max(nameW, width-rowGaps-restW)) // the names get what nothing else needs
	for i, g := range groups {
		if i > 0 {
			lines = append(lines, "")
		}
		title := oneLine(g.title)
		if v.isFolded(g) {
			title += fmt.Sprintf(" · %d folded", len(g.rows))
		}
		if v.sel == groupPrefix+g.title {
			at = len(lines)
			lines = append(lines, st.Accent("❯ "+title))
		} else {
			lines = append(lines, "  "+st.Bold(title))
		}
		if v.isFolded(g) {
			continue
		}
		for _, r := range g.rows {
			if v.sel == r.ID {
				at = len(lines)
			}
			lines = append(lines, v.rowLine(st, r, more, nameW, width))
		}
	}
	return lines, at
}

// maxOwn is how long the end of a name is at most that tells it from another of the same name.
const maxOwn = 12

// NameApart parts a name from what kode has added to it, such as " · 23:45", because another session
// has the same one. Where there is too little room the name is cut, and never that.
func NameApart(name string) (rest, own string) {
	if at := strings.LastIndex(name, " · "); at > 0 && uniseg.StringWidth(name[at:]) <= maxOwn {
		return name[:at], name[at:]
	}
	return name, ""
}

// rowTail is the end of a row: its age, and before that as many as more of what
// the session has used, its model and where it works.
func (v *agentView) rowTail(r SessionRow, more int) string {
	tail := fmt.Sprintf("%3s", shortAge(v.now().Sub(r.Since))) // else the columns move as it grows
	if !r.Running {
		tail = "ended · " + tail
	}
	if r.Pinned {
		tail = "pinned · " + tail
	}
	for _, text := range []string{r.Usage, r.Model, ShortenPath(r.Dir, "", maxPlaceCols)}[:more] {
		tail = oneLine(text) + " · " + tail
	}
	return tail
}

// moreColumns is how many of them fit into free columns in every row, so that all
// rows show the same.
func (v *agentView) moreColumns(free int) int {
	for more := 3; more > 0; more-- {
		if !slices.ContainsFunc(v.rows, func(r SessionRow) bool { return uniseg.StringWidth(v.rowTail(r, more)) > free }) {
			return more
		}
	}
	return 0
}

// summaryOf is the line of a session, which says of one that failed or was stopped that what
// follows is the reason.
func summaryOf(r SessionRow) string {
	summary := oneLine(r.Summary)
	if word := StateWord(r.State); (r.State == "failed" || r.State == "stopped") && !strings.HasPrefix(summary, word) {
		return word + ": " + summary
	}
	return summary
}

func (v *agentView) rowLine(st Styles, r SessionRow, more, nameW, width int) string {
	name, own := NameApart(oneLine(r.Name))
	name = ellipsize(name, max(1, nameW-uniseg.StringWidth(own))) + own
	name += strings.Repeat(" ", nameW-uniseg.StringWidth(name))
	tail := v.rowTail(r, more)

	room := width - rowGaps - nameW - uniseg.StringWidth(tail)
	summary := ellipsize(summaryOf(r), max(1, room))
	pad := strings.Repeat(" ", max(2, room+2-uniseg.StringWidth(summary)))

	mark := "·"
	if r.State == "needs_input" || r.State == "working" {
		mark = "*"
	}
	if v.sel == r.ID {
		return clipStyled(st.Accent("❯ "+mark+" "+name)+"  "+summary+pad+st.Dim(tail), width)
	}
	switch r.State {
	case "needs_input":
		mark = st.Warn(mark)
	case "working":
		mark = st.Accent(mark)
	case "failed":
		mark = st.DiffDel(mark)
	}
	return clipStyled("  "+mark+" "+name+"  "+st.Dim(summary+pad+tail), width)
}

// shortAge is how long ago something was, in the largest unit that fits.
func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%dd", d/(24*time.Hour))
}

// panelLines is what the user sees of a session without opening it, in at most
// room rows.
func (v *agentView) panelLines(st Styles, r SessionRow, width, room int) []string {
	wrap := func(text string) []string {
		var out []string
		for line := range strings.Lines(TermSafe(text)) {
			for _, row := range wrapWords(strings.TrimRight(line, "\r\n"), max(10, width-4)) {
				out = append(out, "  "+row)
			}
		}
		return out
	}
	state := StateWord(r.State) + " · " + shortAge(v.now().Sub(r.Since))
	if !r.Running {
		state += " · its process has ended; a reply starts it again"
	}
	head := []string{"", st.Dim(strings.Repeat("─", width)), clipStyled("  "+st.Bold(oneLine(r.Name))+st.Dim(" · "+state), width)}
	var foot []string
	for _, fact := range r.Facts {
		foot = append(foot, st.Dim(ellipsize("  "+oneLine(fact), width)))
	}

	var body []string
	switch {
	case len(r.Questions) > 0:
		body = v.questionLines(st, r, wrap)
	case r.OnlyInside:
		body = append(wrap(r.Summary), st.Dim("  open the session to answer: enter"))
	case r.State == "completed" && strings.TrimSpace(r.Result) != "":
		body = wrap(r.Result)
	default:
		body = wrap(r.Summary)
	}
	if left := max(1, room-len(head)-len(foot)); len(body) > left {
		more := len(body) - left + 1
		body = append(body[:left-1:left-1], st.Dim(fmt.Sprintf("  … %d more lines; enter opens the session", more)))
	}
	return slices.Concat(head, body, foot)
}

// questionLines draws the first question that has no answer yet.
func (v *agentView) questionLines(st Styles, r SessionRow, wrap func(string) []string) []string {
	n := 0
	if v.givenFor == r.QuestionID {
		n = len(v.given)
	}
	if n >= len(r.Questions) {
		return []string{st.Dim("  your answer is on its way")}
	}
	q := r.Questions[n]
	var out []string
	if len(r.Questions) > 1 {
		out = append(out, st.Dim(fmt.Sprintf("  question %d of %d", n+1, len(r.Questions))))
	}
	out = append(out, wrap(q.Question)...)
	for i, o := range q.Options {
		text := fmt.Sprintf("  %d. %s", i+1, oneLine(o.Label))
		if o.Description != "" {
			text += " — " + oneLine(o.Description)
		}
		out = append(out, wrap(text)...)
	}
	if q.MultiSelect {
		out = append(out, st.Dim("  several numbers are fine, as in 1,3"))
	}
	return out
}

// viewFilter is what the box narrows the list to.
type viewFilter struct {
	parts []filterPart
	bad   string // a state that does not exist
}

type filterPart struct{ key, text string }

// stateWords are other words for the states.
var stateWords = map[string]string{
	"blocked": "needs_input", "waiting": "needs_input", "input": "needs_input", "needs-input": "needs_input",
	"running": "working", "error": "failed",
}

// statesCalled are the states that text begins the name of: the word of the user, or the one in
// the JSON.
func statesCalled(text string) (states []string) {
	for _, g := range viewGroups {
		for _, state := range g.states {
			if strings.HasPrefix(g.one, text) || strings.HasPrefix(state, text) {
				states = append(states, state)
			}
		}
	}
	return states
}

// parseViewFilter reads a line that begins with s:, n: or o:. Every part has to
// match; words after one belong to it.
func parseViewFilter(line string) viewFilter {
	var f viewFilter
	for i, word := range strings.Fields(line) {
		key, text, ok := strings.Cut(word, ":")
		if ok && (key == "s" || key == "n" || key == "o") {
			f.parts = append(f.parts, filterPart{key, strings.ToLower(text)})
			continue
		}
		if i == 0 {
			return viewFilter{}
		}
		last := &f.parts[len(f.parts)-1]
		last.text = strings.TrimSpace(last.text + " " + strings.ToLower(word))
	}
	for i, p := range f.parts {
		if p.key != "s" {
			continue
		}
		f.parts[i].text = cmp.Or(stateWords[p.text], p.text)
		if len(statesCalled(f.parts[i].text)) == 0 {
			f.bad = p.text
		}
	}
	return f
}

func (f viewFilter) active() bool { return len(f.parts) > 0 }

func (f viewFilter) hint() string {
	if f.bad != "" {
		return "no state " + TermSafe(f.bad) + ": needs you, working, queued, stopped or done"
	}
	return "n: name · s: state · o: answer · enter to open · esc to clear"
}

func (f viewFilter) matches(r SessionRow) bool {
	for _, p := range f.parts {
		var ok bool
		switch p.key {
		case "s":
			ok = slices.Contains(statesCalled(p.text), r.State)
		case "n":
			ok = strings.Contains(strings.ToLower(r.Name+"\n"+r.Prompt), p.text)
		case "o":
			ok = strings.Contains(strings.ToLower(r.Result+"\n"+r.Summary), p.text)
		}
		if !ok {
			return false
		}
	}
	return true
}
