package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The kinds of board: the command that shows each.
const (
	swarmBoardKind    = "swarm"
	teamworkBoardKind = "teamwork"
)

// teamBoards is where the input box gets the board of the session's team from.
func (a *app) teamBoards() ui.TeamBoards {
	return ui.TeamBoards{
		Brief: a.teamBrief, Footer: func() []string { return []string{a.swarm().footer(), a.teamwork().footer()} }, Load: a.teamBoard, Kanban: a.Config.Team.Board == config.BoardKanban,
		SaveKanban: func(on bool) error {
			_, err := config.SaveTeamBoard(filepath.Join(a.Workspace.HomeDir, "config.yaml"), on)
			return err
		},
	}
}

// teamBrief is how the team of the session stands, "" without one.
func (a *app) teamBrief() string {
	if run := a.teamwork().footer(); run != "" {
		return run
	}
	return a.swarm().brief()
}

// teamDoes is how the team at work stands and what one of it does right now, "" when
// none is at work.
func (a *app) teamDoes() string {
	if len(a.teamsAtWork(false)) == 0 {
		return ""
	}
	text := a.teamBrief()
	if name, doing := a.activity.BackgroundDoing(); doing != "" {
		text += " · " + name + ": " + doing
	}
	return text
}

// showBoard answers /swarm board and /teamwork board. Without the fullscreen
// display it returns text.
func (a *app) showBoard(ctx context.Context, kind string, text func() (string, error)) (slash.Result, error) {
	if a.openBoard != nil {
		if shown, err := a.openBoard(ctx, kind); shown || err != nil {
			return slash.Result{}, err
		}
	}
	out, err := text()
	return slash.Result{Output: out}, err
}

// teamBoard reads the board of kind, or for "" that of the team at work.
func (a *app) teamBoard(ctx context.Context, kind string) (ui.TeamBoard, error) {
	crew := a.swarm().Crew()
	if kind == teamworkBoardKind || kind == "" && (a.teamwork().at() != nil || crew == nil) {
		return a.teamwork().board(ctx)
	}
	if crew == nil {
		return ui.TeamBoard{}, errors.New("there is no team in this session · /swarm <goal> starts one")
	}
	s, err := crew.Snapshot(ctx)
	if err != nil {
		return ui.TeamBoard{}, err
	}
	b := swarmBoard(s)
	switch {
	case crew.Limited():
		b.Notice = "the team is paused at its limit: /swarm resume with a higher usd=, minutes= or tokens= goes on, /swarm stop ends it"
	case crew.Paused():
		b.Notice = "the team waits: /swarm resume lets it go on"
	case crew.Ended():
		b.Notice, b.Over = "the team has ended", true
	}
	return b, nil
}

// pageBoard is the board of the team that this session has or had, for another screen. live says
// that it is not over, and ok is false without one. What other sessions of the project did is not
// meant.
func (a *app) pageBoard(ctx context.Context) (b ui.PageBoard, live, ok bool) {
	crew, tw, kind := a.swarm().Crew(), a.teamwork(), swarmBoardKind
	switch {
	case tw.at() != nil || tw != nil && tw.began.Load() && (crew == nil || crew.Ended()):
		kind = teamworkBoardKind
	case crew == nil:
		return b, false, false
	}
	board, err := a.teamBoard(ctx, kind)
	if err != nil {
		return b, false, false
	}
	b = a.activity.PageBoard(board)
	return b, !b.Over && (b.Done < b.All || b.Working > 0), true
}

// swarmBoard draws up the board of a team.
func swarmBoard(s team.Snapshot) ui.TeamBoard {
	b := ui.TeamBoard{
		Title: "swarm · " + s.Run.Goal, Lead: team.Lead,
		Facts: append([]string{ofTeam(s.Used.CostUSD, s.Run.Limits.CostUSD, s.Used.InputTokens), usedOf(int(s.Worked.Minutes()), s.Run.Limits.Minutes) + " min"},
			tokenFacts(s.Used.InputTokens, s.Used.CachedTokens, s.Used.OutputTokens, s.Used.Counted(), s.Run.Limits.InputTokens)...),
		Brief: inShort(spent(s.Used.CostUSD, 0, s.Used.InputTokens), shareOf(s.Used.CostUSD, s.Run.Limits.CostUSD), shareOf(s.Worked.Minutes(), float64(s.Run.Limits.Minutes)), shareOf(float64(s.Used.Counted()), float64(s.Run.Limits.InputTokens))),
	}
	for _, t := range s.Tasks {
		b.Tasks = append(b.Tasks, ui.BoardTask{
			ID: strconv.Itoa(t.ID), Title: t.Title, Owner: t.Owner, Group: groupOf(t.State), Note: noteOf(t), Asks: asksOf(t), Detail: aboutTask(t), At: t.UpdatedAt,
		})
	}
	for i, m := range s.Members {
		tokens := m.Usage.InputTokens + m.Usage.OutputTokens
		b.Team = append(b.Team, ui.BoardMember{
			Name: m.Name, Look: i, State: memberState(m.State), Detail: aboutMember(m),
			Usage: ui.FormatTokens(tokens) + " tokens" + priced(m.Usage.CostUSD),
			Cost:  costOf(m.Usage.CostUSD, tokens),
		})
	}
	b.Cost = teamCostOf(s.Used.CostUSD, s.Used.InputTokens+s.Used.OutputTokens, b.Team)
	b.Log = swarmLog(s)
	return b
}

func costOf(usd float64, tokens int) *ui.PageCost {
	if usd == 0 && tokens > 0 {
		return &ui.PageCost{Unknown: true}
	}
	return &ui.PageCost{USD: usd}
}

func teamCostOf(usd float64, tokens int, members []ui.BoardMember) *ui.PageCost {
	if slices.ContainsFunc(members, func(m ui.BoardMember) bool { return m.Cost != nil && m.Cost.Unknown }) {
		return &ui.PageCost{Unknown: true}
	}
	return costOf(usd, tokens)
}

// tokenFacts are the tokens that a team sent and got, and how much of its limit
// they are: that counts a token from the cache as a tenth, so it is no number to set beside the others.
func tokenFacts(in, cached, out, counted, limit int) []string {
	sent := ui.FormatTokens(in) + " tokens in"
	if in > 0 && cached > 0 {
		sent += fmt.Sprintf(" (%d%% cached)", cached*100/in)
	}
	facts := []string{sent, ui.FormatTokens(out) + " out"}
	if limit > 0 {
		facts = append(facts, percent(shareOf(float64(counted), float64(limit)))+" of its tokens")
	}
	return facts
}

// inShort is what a small screen says of what a team took: the money, and how much is used up of the
// limit that it reaches first.
func inShort(money string, shares ...float64) []string {
	if most := slices.Max(shares); most > 0 {
		return []string{money, percent(most) + " of its limit"}
	}
	return []string{money}
}

// percent is a share in whole percent, and no less than that.
func percent(share float64) string { return fmt.Sprintf("%.0f%%", math.Ceil(share*100)) }

func shareOf(used, limit float64) float64 {
	if limit <= 0 {
		return 0
	}
	return used / limit
}

// spent is an amount of money and its limit. Tokens that cost nothing are those
// of a model without a known price.
func spent(used, limit float64, tokens int) string {
	if used == 0 && tokens > 0 {
		return "price unknown"
	}
	if limit > 0 {
		return fmt.Sprintf("$%.2f of $%.2f", used, limit)
	}
	return fmt.Sprintf("$%.2f", used)
}

// ofTeam is spent for the board, which counts what the team has used since it began. The session that has
// it, in the list of them all, costs more: what was said before, and what kode asks beside it.
func ofTeam(used, limit float64, tokens int) string { return "team " + spent(used, limit, tokens) }

func usedOf(used, limit int) string {
	if limit > 0 {
		return fmt.Sprintf("%d of %d", used, limit)
	}
	return strconv.Itoa(used)
}

func priced(usd float64) string {
	if usd <= 0 {
		return ""
	}
	return fmt.Sprintf(" · $%.2f", usd)
}

func groupOf(s team.TaskState) ui.BoardGroup {
	switch s {
	case team.TaskClaimed, team.TaskInProgress:
		return ui.BoardWorking
	case team.TaskBlocked, team.TaskFailed:
		return ui.BoardBlocked
	case team.TaskCompleted, team.TaskCancelled:
		return ui.BoardDone
	}
	return ui.BoardWaiting
}

func noteOf(t team.Task) string {
	switch t.State {
	case team.TaskPending:
		if len(t.DependsOn) > 0 {
			return "after " + joinInts(t.DependsOn)
		}
	case team.TaskReady:
		return "ready"
	case team.TaskBlocked:
		return cmp.Or(t.Note, "blocked")
	case team.TaskFailed, team.TaskCancelled:
		return strings.TrimSuffix(string(t.State)+": "+t.Note, ": ")
	}
	return ""
}

// asksOf is what its member needs before the task goes on, "" for any other one.
func asksOf(t team.Task) string {
	if t.State != team.TaskBlocked {
		return ""
	}
	return t.Note
}

func joinInts(ids []int) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.Itoa(id)
	}
	return strings.Join(out, ", ")
}

func aboutTask(t team.Task) string {
	lines := []string{strings.TrimSpace(t.Description)}
	if t.Owner != "" {
		lines = append(lines, "owner: "+t.Owner)
	}
	if len(t.DependsOn) > 0 {
		lines = append(lines, "after: "+joinInts(t.DependsOn))
	}
	for _, a := range t.Accept {
		lines = append(lines, "done when: "+a)
	}
	for _, e := range t.Evidence {
		lines = append(lines, "evidence: "+e)
	}
	if t.Note != "" {
		lines = append(lines, "note: "+t.Note)
	}
	return strings.Join(lines, "\n")
}

func memberState(s team.MemberState) string {
	switch s {
	case team.MemberIdle:
		return "idle"
	case team.MemberFailed:
		return "failed"
	case team.MemberStopped:
		return "ended"
	case team.MemberStarting, team.MemberStopping:
		return string(s)
	}
	return ""
}

func aboutMember(m team.Member) string {
	lines := []string{strings.TrimSpace(m.Spec.Role)}
	if len(m.Spec.Owns) > 0 {
		lines = append(lines, "may write: "+strings.Join(m.Spec.Owns, ", "))
	} else if !m.Spec.Worktree {
		lines = append(lines, "only reads")
	}
	if m.Spec.Model != "" {
		lines = append(lines, "model: "+m.Spec.Model)
	}
	if m.Detail != "" {
		lines = append(lines, m.Detail)
	}
	return strings.Join(lines, "\n")
}

// swarmLog is what the team said and did, in the order it happened.
func swarmLog(s team.Snapshot) []ui.BoardEntry {
	var out []ui.BoardEntry
	for _, e := range s.Events {
		if l := eventEntry(e); l.Tag != "" {
			l.Key, l.At = fmt.Sprintf("e%d", e.ID), e.At
			out = append(out, l)
		}
	}
	for _, m := range s.Messages {
		from, tag, text := m.From, string(m.Kind), m.Body
		if from == team.User {
			from = ui.BoardUser
		}
		switch m.Kind {
		case team.MsgText:
			tag = ""
		case team.MsgIdle:
			tag = "reports"
			if head, answer, ok := strings.Cut(text, ":\n"); ok && strings.HasPrefix(head, m.From+" ") {
				text = answer
				if task, about := strings.CutPrefix(head, m.From+" worked on "); about {
					tag += " on " + task
				}
			}
		case team.MsgTask:
			tag = "needs help"
		}
		out = append(out, ui.BoardEntry{Key: fmt.Sprintf("m%d", m.ID), At: m.At, From: from, To: m.To, Tag: tag, Text: text})
	}
	slices.SortStableFunc(out, func(a, b ui.BoardEntry) int { return a.At.Compare(b.At) })
	return out
}

// eventEntry is an event in words, or without a tag for one that the messages or
// the other panes show better.
func eventEntry(e team.Event) ui.BoardEntry {
	l := ui.BoardEntry{From: e.Agent, Text: e.Detail}
	task := "task " + strconv.Itoa(e.Task)
	switch e.Kind {
	case "task_created":
		l.Tag = "added " + task
	case "task_claimed":
		l.Tag = "took " + task
	case "task_completed":
		l.Tag, l.Good = task, true
	case "task_blocked", "task_failed":
		l.Stuck = e.Kind == "task_blocked"
		l.Tag, l.Bad = task+" "+strings.TrimPrefix(e.Kind, "task_"), true
	case "task_cancelled":
		l.Tag = "cancelled " + task
	case "member_started":
		l.Tag = "joined"
	case "member_owns":
		l.Tag = "may change more"
	case "member_failed":
		l.Tag, l.Bad = "failed", true
	case "member_stopped":
		l.Tag = "left"
	case "tasks_released":
		l.Tag = "gave back its tasks"
	case "run_paused":
		l.Tag, l.Bad = "paused the team", true
	case "limits_changed":
		l.Tag, l.From = "raised the limits", ui.BoardUser
	case "run_stopped", "run_over":
		l.Tag = "ended the team"
	}
	return l
}

// board is that of the run at work, or of the latest one.
func (t *teamworkUI) board(ctx context.Context) (ui.TeamBoard, error) {
	if t == nil {
		return ui.TeamBoard{}, errors.New("teams need an interactive session")
	}
	st, err := t.latest(ctx)
	if err != nil {
		return ui.TeamBoard{}, err
	}
	o, err := t.engine.Overview(ctx, st.ID)
	if err != nil {
		return ui.TeamBoard{}, err
	}
	b := teamworkBoard(o)
	if run := t.at(); run == nil || run.id != o.ID {
		switch {
		case t.elsewhere(o.Status):
			b.Notice = "at work in another kode"
		case over(o.State):
			b.Notice, b.Over = o.ID+" is "+string(o.State), true
		default:
			b.Notice = strings.TrimSuffix("not at work: "+o.Reason, ": ") + " · /teamwork resume, /teamwork status for the choices"
		}
	}
	return b, nil
}

func teamworkBoard(o teamwork.Overview) ui.TeamBoard {
	b := ui.TeamBoard{
		Title: "teamwork · " + o.Goal, Stages: teamwork.Stages,
		Facts: append([]string{ofTeam(o.Usage.CostUSD, o.Limits.USD, int(o.Usage.InputTokens)), usedOf(int(o.Active.Minutes()), o.Limits.Minutes) + " min"},
			tokenFacts(int(o.Usage.InputTokens), int(o.Usage.CachedTokens), int(o.Usage.OutputTokens), int(o.Usage.Counted()), int(o.Limits.Tokens))...),
		Brief: inShort(spent(o.Usage.CostUSD, 0, int(o.Usage.InputTokens)), shareOf(o.Usage.CostUSD, o.Limits.USD), shareOf(o.Active.Minutes(), float64(o.Limits.Minutes)), shareOf(float64(o.Usage.Counted()), float64(o.Limits.Tokens))),
	}
	for _, m := range planned(o.Milestones) {
		title := m.Goal
		if m.Round > 0 {
			title = fmt.Sprintf("repair %d · %s", m.Round, title)
		}
		row := ui.BoardTask{ID: m.ID, Title: title, Group: milestoneGroup(m.State), Detail: o.Notes[m.ID]}
		for _, p := range o.Progress[m.ID] {
			row.Cells = append(row.Cells, stageCell(p))
		}
		b.Tasks = append(b.Tasks, row)
		if row.Group == ui.BoardDone || row.Group == ui.BoardWaiting {
			continue
		}
		for _, task := range m.Tasks {
			if task.State == teamwork.TaskCancelled {
				continue // others do its work, and it is not done
			}
			key := m.ID + "." + task.ID
			b.Tasks = append(b.Tasks, ui.BoardTask{ID: task.ID, Title: task.Title, Owner: agentLabel(o.Workers[key]), Group: taskGroup(task.State), Detail: o.Notes[key], Under: true})
		}
	}
	names := map[string]bool{}
	for _, a := range o.Agents {
		names[agentLabel(a.Name)] = true
		tokens := int(a.Usage.InputTokens + a.Usage.OutputTokens)
		m := ui.BoardMember{Name: agentLabel(a.Name), Look: roleLook(a.Role), Usage: ui.FormatTokens(tokens) + " tokens" + priced(a.Usage.CostUSD),
			Cost: costOf(a.Usage.CostUSD, tokens), Detail: strings.ReplaceAll(string(a.Role), "_", " ")}
		if m.State = "ended"; a.Working {
			m.State, m.Usage, m.Cost = "", "", nil // it is counted when the agent has answered
		}
		b.Team = append(b.Team, m)
	}
	b.Cost = teamCostOf(o.Usage.CostUSD, int(o.Usage.InputTokens+o.Usage.OutputTokens), b.Team)
	for _, l := range o.Log {
		from := agentLabel(l.Agent)
		if worker := from + "-" + string(teamwork.RoleWorker); names[worker] {
			from = worker // the log has the task's name
		}
		switch l.Agent {
		case "":
			from = "kode"
		case "user":
			from = ui.BoardUser
		}
		b.Log = append(b.Log, ui.BoardEntry{Key: l.Key, At: l.At, From: from, Tag: l.What, Brief: l.Brief, Text: l.Text, Good: l.Good, Bad: l.Bad})
	}
	return b
}

// roleLook gives each role an axolotl of its own.
func roleLook(r teamwork.Role) int {
	return max(0, slices.Index([]teamwork.Role{teamwork.RoleOrchestrator, teamwork.RoleExplorer, teamwork.RoleAuditor, teamwork.RoleWorker,
		teamwork.RoleChallenger, teamwork.RoleSuccessAuditor, teamwork.RoleCritic}, r))
}

func milestoneGroup(s teamwork.MilestoneState) ui.BoardGroup {
	switch s {
	case teamwork.MilestonePassed, teamwork.MilestoneCancelled:
		return ui.BoardDone
	case teamwork.MilestoneBlocked, teamwork.MilestoneFailed:
		return ui.BoardBlocked
	case teamwork.MilestonePending, teamwork.MilestoneReady:
		return ui.BoardWaiting
	}
	return ui.BoardWorking
}

func taskGroup(s teamwork.TaskState) ui.BoardGroup {
	switch s {
	case teamwork.TaskDone:
		return ui.BoardDone
	case teamwork.TaskFailed:
		return ui.BoardBlocked
	case teamwork.TaskRunning:
		return ui.BoardWorking
	}
	return ui.BoardWaiting
}

func stageCell(p teamwork.Progress) string {
	switch p.State {
	case teamwork.StageNone:
		return "–"
	case teamwork.StageDue:
		return "·"
	case teamwork.StagePassed:
		return "✓"
	case teamwork.StageFailed:
		return strings.TrimSpace("✗ " + strconv.Itoa(max(1, p.Done)))
	}
	if p.All > 0 {
		return fmt.Sprintf("%d/%d", p.Done, p.All)
	}
	return "■"
}
