package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTheBoardOfASwarm(t *testing.T) {
	t.Parallel()
	at := func(s int) time.Time { return time.Unix(int64(1000+s), 0) }
	b := swarmBoard(team.Snapshot{
		Run:    team.Run{Goal: "mend the shop", Limits: team.Limits{CostUSD: 1, InputTokens: 2_000_000}},
		Used:   team.Usage{InputTokens: 100_000, CachedTokens: 90_000, OutputTokens: 3000, CostUSD: 0.05},
		Worked: 4 * time.Minute,
		Tasks: []team.Task{
			{ID: 1, Title: "read", Owner: "ann", State: team.TaskCompleted, Description: "read it", Accept: []string{"a line"}, Evidence: []string{"cart.go:7"}},
			{ID: 2, Title: "mend", Owner: "ann", State: team.TaskInProgress},
			{ID: 3, Title: "try", Owner: "bo", State: team.TaskBlocked, Note: "needs a key"},
			{ID: 4, Title: "write", State: team.TaskPending, DependsOn: []int{2, 3}},
			{ID: 5, Title: "ship", State: team.TaskCancelled, Note: "not now"},
		},
		Members: []team.Member{
			{Name: "ann", State: team.MemberWorking, Spec: team.MemberSpec{Role: "you mend", Worktree: true, Owns: []string{"cart"}}},
			{Name: "bo", State: team.MemberIdle, Usage: team.Usage{InputTokens: 9000, CostUSD: 0.02}},
			{Name: "cy", State: team.MemberStopped},
		},
		Events: []team.Event{
			{ID: 1, At: at(1), Kind: "task_claimed", Agent: "ann", Task: 1},
			{ID: 2, At: at(2), Kind: "message_sent", Agent: "ann"},
			{ID: 3, At: at(4), Kind: "task_completed", Agent: "ann", Task: 1, Detail: "cart.go:7"},
			{ID: 4, At: at(6), Kind: "task_blocked", Agent: "bo", Task: 3, Detail: "needs a key"},
			{ID: 5, At: at(7), Kind: "member_idle", Agent: "bo"},
		},
		Messages: []team.Message{
			{ID: 1, At: at(3), From: "ann", To: "bo", Kind: team.MsgFinding, Body: "a float"},
			{ID: 2, At: at(5), From: "ann", To: team.Lead, Kind: team.MsgIdle, Body: "ann worked on task 1:\nIt adds\nfloats."},
			{ID: 3, At: at(8), From: team.User, To: "bo", Kind: team.MsgText, Body: "wait: for me"},
		},
	})
	if got := strings.Join(b.Facts, " · "); got != "team $0.05 of $1.00 · 4 min · 100k tokens in (90% cached) · 3k out · 1% of its tokens" {
		t.Errorf("facts: %s", got)
	}
	if got := strings.Join(b.Brief, " · "); got != "$0.05 · 5% of its limit" {
		t.Errorf("in short: %s", got)
	}
	if got := strings.Join(inShort("$0.00", 0, 0), " · "); got != "$0.00" {
		t.Errorf("without a limit: %s", got)
	}
	if got := spent(0, 1, 5) + ", " + spent(0, 1, 0) + ", " + spent(0, 0, 0); got != "price unknown, $0.00 of $1.00, $0.00" {
		t.Errorf("money: %s", got)
	}
	var tasks []string
	for _, task := range b.Tasks {
		tasks = append(tasks, strings.Join([]string{task.ID, string("wrbd"[task.Group]), task.Note}, " "))
	}
	if want := []string{"1 d ", "2 r ", "3 b needs a key", "4 w after 2, 3", "5 d cancelled: not now"}; !slices.Equal(tasks, want) {
		t.Errorf("tasks %q, want %q", tasks, want)
	}
	stuck := slices.IndexFunc(b.Log, func(l ui.BoardEntry) bool { return l.Stuck })
	if b.Tasks[2].Asks != "needs a key" || b.Tasks[4].Asks != "" || stuck < 0 || b.Log[stuck].Tag != "task 3 blocked" {
		t.Errorf("what it waits for the user with: %+v, entry %d", b.Tasks, stuck)
	}
	if d := b.Tasks[0].Detail; !strings.Contains(d, "done when: a line") || !strings.Contains(d, "evidence: cart.go:7") {
		t.Errorf("detail %q", d)
	}
	var states []string
	for _, m := range b.Team {
		states = append(states, m.Name+" "+m.State+" "+m.Usage)
	}
	if want := []string{"ann  0 tokens", "bo idle 9k tokens · $0.02", "cy ended 0 tokens"}; !slices.Equal(states, want) {
		t.Errorf("team %q, want %q", states, want)
	}
	if !strings.Contains(b.Team[0].Detail, "may write: cart") || !strings.Contains(b.Team[1].Detail, "only reads") {
		t.Errorf("members: %+v", b.Team)
	}
	var log []string
	for _, l := range b.Log {
		log = append(log, strings.Join([]string{l.Key, l.From, l.To, l.Tag, l.Text}, "|"))
	}
	want := []string{"e1|ann||took task 1|", "m1|ann|bo|finding|a float", "e3|ann||task 1|cart.go:7", "m2|ann|lead|reports on task 1|It adds\nfloats.",
		"e4|bo||task 3 blocked|needs a key", "m3|" + ui.BoardUser + "|bo||wait: for me"}
	if !slices.Equal(log, want) {
		t.Errorf("log %q, want %q", log, want)
	}
}

func TestTheBoardOfATeamworkRun(t *testing.T) {
	t.Parallel()
	o := teamwork.Overview{
		Status: teamwork.Status{ID: "tw-1", Goal: "a shop", Limits: teamwork.Limits{USD: 5, Tokens: 5_000_000, Minutes: 60}, Milestones: []teamwork.MilestoneStatus{
			{ID: "M1", Goal: "the cart", State: teamwork.MilestonePassed, Tasks: []teamwork.TaskStatus{{ID: "T1", Title: "add up", State: teamwork.TaskDone}}},
			{ID: "M2", Goal: "the checkout", State: teamwork.MilestoneRepairing, Round: 1, Tasks: []teamwork.TaskStatus{
				{ID: "T0", Title: "pay all at once", State: teamwork.TaskCancelled}, {ID: "T1", Title: "pay", State: teamwork.TaskRunning}}},
		}},
		Progress: map[string][]teamwork.Progress{"M2": {{}, {State: teamwork.StageRunning, Done: 1, All: 2}, {State: teamwork.StageDue}, {State: teamwork.StageFailed, Done: 3}, {State: teamwork.StagePassed}, {State: teamwork.StageRunning}}},
		Workers:  map[string]string{"M2.T1": "M2.T1.worker"},
		Notes:    map[string]string{"M2.T1": "pay it"},
		Agents: []teamwork.AgentStatus{{Name: "plan.v1", Role: teamwork.RoleOrchestrator, Outcome: "done"},
			{Name: "M2.T1.worker", Role: teamwork.RoleWorker, Working: true}},
		Log: []teamwork.LogEntry{{Key: "e1", Agent: "user", What: "approved the specification"}, {Key: "e2", What: "started"}, {Key: "e3", Agent: "M2.T1", What: "began"}},
	}
	b := teamworkBoard(o)
	if len(b.Tasks) != 3 || b.Tasks[1].Title != "repair 1 · the checkout" || !slices.Equal(b.Tasks[1].Cells, []string{"–", "1/2", "·", "✗ 3", "✓", "■"}) {
		t.Fatalf("milestones: %+v", b.Tasks)
	}
	if task := b.Tasks[2]; !task.Under || task.Owner != "m2-t1-worker" || task.Detail != "pay it" || task.Group != ui.BoardWorking {
		t.Errorf("the task under it: %+v", task)
	}
	if b.Team[0].State != "ended" || b.Team[1].State != "" || b.Team[0].Look == b.Team[1].Look {
		t.Errorf("team: %+v", b.Team)
	}
	for i, want := range []string{ui.BoardUser, "kode", "m2-t1-worker"} {
		if b.Log[i].From != want {
			t.Errorf("entry %d is from %q, want %q", i, b.Log[i].From, want)
		}
	}
}

// Without the fullscreen display, or a team, the command says so in text.
func TestTheCommandsForTheBoard(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	a := tw.app
	if _, err := tw.command(t.Context(), "board"); err == nil || !strings.Contains(err.Error(), "no teamwork run in this repository") {
		t.Errorf("without a run: %v", err)
	}
	if res, err := tw.command(t.Context(), "board game for two"); err != nil || !strings.Contains(res.AgentPrompt, "board game for two") {
		t.Errorf("a goal that begins like the command: %+v, %v", res, err)
	}
	a.teamworkRef.Store(tw)
	if _, err := a.teamBoard(t.Context(), swarmBoardKind); err == nil || !strings.Contains(err.Error(), "no team in this session") {
		t.Errorf("without a team: %v", err)
	}
	if got := a.teamBrief() + a.teamDoes(); got != "" {
		t.Errorf("without any of them the brief is %q", got)
	}
	id, err := tw.engine.Create(t.Context(), smallSpec)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := tw.command(t.Context(), "board"); err != nil || !strings.Contains(res.Output, id) {
		t.Errorf("as text: %+v, %v", res, err)
	}
	tw.run = &teamworkRun{id: id, passed: " 0/2"}
	for name, own := range map[string]bool{id + "-result": true, id + "x-result": false, "team-1-result": false} {
		if got := a.teamIn(name); (got != "") != own {
			t.Errorf("the worktree %s is said to be of %q", name, got)
		}
	}
	if got := a.teamDoes(); got != "teamwork 0/2" {
		t.Errorf("at work: %q", got)
	}
	tw.run = nil
	b, err := a.teamBoard(t.Context(), "")
	if err != nil || b.Title != "teamwork · Build a shop" || !strings.Contains(b.Notice, "/teamwork resume") {
		t.Errorf("the latest run: %+v, %v", b, err)
	}
}

// Team and member costs carry numeric USD when priced and Unknown when tokens were used with no price.
func TestTeamBoardCostMatchesPricing(t *testing.T) {
	t.Parallel()
	priced := swarmBoard(team.Snapshot{
		Run:  team.Run{Goal: "priced"},
		Used: team.Usage{InputTokens: 10000, OutputTokens: 500, CostUSD: 0.05},
		Members: []team.Member{
			{Name: "ann", Usage: team.Usage{InputTokens: 9000, CostUSD: 0.05}},
			{Name: "bo"},
		},
	})
	if priced.Cost == nil || priced.Cost.Unknown || priced.Cost.USD != 0.05 {
		t.Errorf("priced swarm cost = %+v, want 0.05", priced.Cost)
	}
	if priced.Team[0].Cost == nil || priced.Team[0].Cost.USD != 0.05 || priced.Team[1].Cost == nil || priced.Team[1].Cost.USD != 0 || priced.Team[1].Cost.Unknown {
		t.Errorf("priced swarm member costs = %+v, %+v", priced.Team[0].Cost, priced.Team[1].Cost)
	}

	empty := swarmBoard(team.Snapshot{Run: team.Run{Goal: "empty"}})
	if empty.Cost == nil || empty.Cost.Unknown || empty.Cost.USD != 0 {
		t.Errorf("empty swarm cost = %+v, want known 0", empty.Cost)
	}

	unpriced := swarmBoard(team.Snapshot{
		Run:  team.Run{Goal: "local"},
		Used: team.Usage{InputTokens: 5000, CostUSD: 0},
		Members: []team.Member{
			{Name: "ann", Usage: team.Usage{InputTokens: 5000, CostUSD: 0}},
		},
	})
	if unpriced.Cost == nil || !unpriced.Cost.Unknown || unpriced.Team[0].Cost == nil || !unpriced.Team[0].Cost.Unknown {
		t.Errorf("unpriced swarm: team=%+v member=%+v", unpriced.Cost, unpriced.Team[0].Cost)
	}

	mixed := swarmBoard(team.Snapshot{
		Run:  team.Run{Goal: "mixed"},
		Used: team.Usage{InputTokens: 14000, CostUSD: 0.02},
		Members: []team.Member{
			{Name: "ann", Usage: team.Usage{InputTokens: 9000, CostUSD: 0.02}},
			{Name: "bo", Usage: team.Usage{InputTokens: 5000, CostUSD: 0}},
		},
	})
	if mixed.Cost == nil || !mixed.Cost.Unknown || mixed.Team[0].Cost.USD != 0.02 || !mixed.Team[1].Cost.Unknown {
		t.Errorf("mixed swarm: team=%+v ann=%+v bo=%+v", mixed.Cost, mixed.Team[0].Cost, mixed.Team[1].Cost)
	}

	tw := teamworkBoard(teamwork.Overview{
		Status: teamwork.Status{ID: "tw-1", Goal: "shop", Usage: teamwork.Usage{InputTokens: 8000, OutputTokens: 200, CostUSD: 0.12}},
		Agents: []teamwork.AgentStatus{
			{Name: "plan.v1", Role: teamwork.RoleOrchestrator, Usage: teamwork.Usage{InputTokens: 8000, OutputTokens: 200, CostUSD: 0.12}},
			{Name: "M1.T1.worker", Role: teamwork.RoleWorker, Working: true},
		},
	})
	if tw.Cost == nil || tw.Cost.Unknown || tw.Cost.USD != 0.12 || tw.Team[0].Cost == nil || tw.Team[0].Cost.USD != 0.12 || tw.Team[1].Cost != nil {
		t.Errorf("priced teamwork: team=%+v agents=%+v %+v", tw.Cost, tw.Team[0].Cost, tw.Team[1].Cost)
	}

	twUnpriced := teamworkBoard(teamwork.Overview{
		Status: teamwork.Status{ID: "tw-2", Goal: "local", Usage: teamwork.Usage{InputTokens: 4000}},
		Agents: []teamwork.AgentStatus{
			{Name: "plan.v1", Role: teamwork.RoleOrchestrator, Usage: teamwork.Usage{InputTokens: 4000}},
		},
	})
	if twUnpriced.Cost == nil || !twUnpriced.Cost.Unknown || twUnpriced.Team[0].Cost == nil || !twUnpriced.Team[0].Cost.Unknown {
		t.Errorf("unpriced teamwork: team=%+v agent=%+v", twUnpriced.Cost, twUnpriced.Team[0].Cost)
	}
}
