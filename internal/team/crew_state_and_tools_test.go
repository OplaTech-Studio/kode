package team_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/team"
)

func TestCrewReportsBoardStatusAndSnapshot(t *testing.T) {
	t.Parallel()

	r := newCrewRig(t, team.Limits{CostUSD: 5, InputTokens: 1000, Minutes: 10}, nil)
	ctx := t.Context()
	if r.crew.Run().ID != runID {
		t.Fatalf("Crew.Run() = %q, want %q", r.crew.Run().ID, runID)
	}
	emptyBoard, err := r.crew.Board(ctx)
	must(t, err)
	if emptyBoard != "no tasks yet" {
		t.Errorf("empty board = %q", emptyBoard)
	}
	emptyStatus, err := r.crew.Status(ctx)
	must(t, err)
	if !strings.Contains(emptyStatus, "no members yet") || !strings.Contains(emptyStatus, "pauses at ") {
		t.Errorf("empty status = %q", emptyStatus)
	}
	if tasks, err := r.crew.Tasks(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("initial crew.Tasks = %v, %v", tasks, err)
	}

	must(t, r.store.PutMember(ctx, runID, "writer", team.MemberSpec{Role: "writes the schema", Worktree: true}))
	must(t, r.store.SetMember(ctx, runID, "writer", team.MemberIdle, "waiting on schema"))
	must(t, r.store.AddUsage(ctx, runID, "writer", team.Usage{InputTokens: 1000, CachedTokens: 100, OutputTokens: 50, CostUSD: 0.25}))
	must(t, r.store.AddTime(ctx, runID, 2*time.Minute))

	first := addTask(t, r.store, team.NewTask{Title: "schema", Description: "write it", Owner: "writer", Accept: []string{"migrations load"}})
	addTask(t, r.store, team.NewTask{Title: "handler", DependsOn: []int{first}, Owner: "writer"})
	must(t, r.store.UpdateTask(ctx, runID, first, "writer", team.TaskChange{State: team.TaskInProgress, Note: "writing it"}))

	run, err := r.store.LatestRun(ctx, "s1")
	must(t, err)
	must(t, r.store.Send(ctx, run, team.Message{From: "writer", To: team.Lead, Kind: team.MsgText, Body: "schema started", Key: "start-1"}))

	board, err := r.crew.Board(ctx)
	must(t, err)
	for _, want := range []string{"1. schema [in_progress, writer] writing it", "2. handler [pending, writer, waits for 1]"} {
		if !strings.Contains(board, want) {
			t.Errorf("board = %q, missing %q", board, want)
		}
	}
	status, err := r.crew.Status(ctx)
	must(t, err)
	for _, want := range []string{"writer [idle]", "waiting on schema", "$0.2500", "$5.00", "minutes of work"} {
		if !strings.Contains(status, want) {
			t.Errorf("status = %q, missing %q", status, want)
		}
	}
	snap, err := r.crew.Snapshot(ctx)
	must(t, err)
	if snap.Run.ID != runID || len(snap.Tasks) != 2 || len(snap.Members) != 1 || len(snap.Messages) != 1 || len(snap.Events) == 0 {
		t.Fatalf("snapshot = run %q, %d tasks, %d members, %d messages, %d events",
			snap.Run.ID, len(snap.Tasks), len(snap.Members), len(snap.Messages), len(snap.Events))
	}
	if snap.Used.InputTokens != 1000 || snap.Worked != 2*time.Minute || snap.Messages[0].Body != "schema started" {
		t.Errorf("snapshot usage %+v, worked %v, messages %+v", snap.Used, snap.Worked, snap.Messages)
	}
	tasks, err := r.crew.Tasks(ctx)
	must(t, err)
	if len(tasks) != 2 {
		t.Fatalf("crew.Tasks returned %d, want 2", len(tasks))
	}
}

func TestSendRefusalsAndMessageHistory(t *testing.T) {
	t.Parallel()

	s, _ := newBoard(t, team.Limits{Messages: 2})
	ctx := t.Context()
	run, err := s.LatestRun(ctx, "s1")
	must(t, err)
	wantErr(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Body: "  "}), "empty")
	wantErr(t, s.Send(ctx, run, team.Message{From: "a", To: "a", Body: "hi"}), "to yourself")
	wantErr(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Body: strings.Repeat("x", 17<<10)}), "over the limit")
	wantErr(t, s.Send(ctx, run, team.Message{From: "a", To: "ghost", Body: "hi"}), team.ErrNotFound.Error())
	must(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Kind: team.MsgText, Body: "first", Key: "k1"}))
	must(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Kind: team.MsgText, Body: "duplicate", Key: "k1"}))
	must(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Kind: team.MsgText, Body: "second", Key: "k2"}))
	wantErr(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Kind: team.MsgText, Body: "third"}), "written all of its 2 messages")
	must(t, s.Send(ctx, run, team.Message{From: "a", To: "b", Kind: team.MsgIdle, Body: "kode note", Key: "k3"}))

	messages, err := s.Messages(ctx, runID, 10)
	must(t, err)
	var bodies []string
	for _, m := range messages {
		bodies = append(bodies, m.Body)
	}
	if !slices.Contains(bodies, "first") || !slices.Contains(bodies, "second") || !slices.Contains(bodies, "kode note") ||
		slices.Contains(bodies, "duplicate") || len(messages) != 3 {
		t.Fatalf("Messages = %+v, want first, second and the kode note once", messages)
	}
}

type deferredTools struct{ noTools }

func (deferredTools) DeferredSpecs() []llm.ToolSpec {
	return []llm.ToolSpec{{Name: "later"}}
}

func TestLeadToolsOfferListAndRunTeamTools(t *testing.T) {
	t.Parallel()

	r := newCrewRig(t, team.Limits{}, nil)
	var nilCrew *team.Crew
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	ids := make([]string, 0, len(lead.Specs()))
	for _, spec := range lead.Specs() {
		ids = append(ids, spec.Name)
	}
	for _, want := range []string{"team_spawn", "task_create", "team_status", "team_message"} {
		if !slices.Contains(ids, want) {
			t.Errorf("lead specs = %v, missing %s", ids, want)
		}
	}
	if got := (&team.LeadTools{ToolExecutor: deferredTools{}, Crew: func() *team.Crew { return r.crew }}).DeferredSpecs(); len(got) != 1 || got[0].Name != "later" {
		t.Errorf("DeferredSpecs forwarded = %v, want later", got)
	}
	if got := (&team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}).DeferredSpecs(); got != nil {
		t.Errorf("DeferredSpecs without a deferring executor = %v, want nil", got)
	}

	risk, label := lead.Risk("team_message", json.RawMessage(`{"to":"a"}`))
	if risk != agent.ToolRiskEditFile || label != "team_message: a" {
		t.Errorf("Risk(team_message) = %v, %q", risk, label)
	}
	risk, label = lead.Risk("other", json.RawMessage(`{"to":"a"}`))
	if risk != agent.ToolRiskReadOnly || label != "other" {
		t.Errorf("Risk(other) = %v, %q", risk, label)
	}
	res, err := lead.Execute(context.Background(), "team_status", json.RawMessage(`{}`))
	must(t, err)
	if res.IsError || !strings.Contains(res.Content, "no members yet") {
		t.Errorf("team_status = %+v", res)
	}
	res, err = lead.Execute(context.Background(), "other", nil)
	must(t, err)
	if !res.IsError || res.Content != "no tool other" {
		t.Errorf("delegated call = %+v", res)
	}

	withoutCrew := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return nilCrew }}
	if base := withoutCrew.Specs(); len(base) != 0 {
		t.Errorf("specs without crew = %v, want the wrapped ones", base)
	}
	if risk, _ := withoutCrew.Risk("team_status", nil); risk != agent.ToolRiskReadOnly {
		t.Errorf("Risk without crew = %v, want delegated read-only", risk)
	}
	res, err = withoutCrew.Execute(context.Background(), "team_status", nil)
	must(t, err)
	if !res.IsError || !strings.Contains(res.Content, "no team") {
		t.Errorf("team tool without crew = %+v", res)
	}
}

func TestTeamCallLabelsAndUnknownTool(t *testing.T) {
	t.Parallel()

	args := map[string]any{
		"to":      "security",
		"command": "go test",
		"id":      3,
		"tasks":   []map[string]string{{"title": "schema"}, {"title": "tests"}},
		"members": []map[string]string{{"name": "bob"}},
	}
	if label, ok := team.Label("team_message", json.RawMessage(`{"to":"a"}`)); !ok || label != "team_message: a" {
		t.Errorf("Label(team_message) = %q, %v", label, ok)
	}
	if label, ok := team.Label("task_list", json.RawMessage(`{}`)); !ok || label != "task_list" {
		t.Errorf("Label(task_list) = %q, %v", label, ok)
	}
	if label, ok := team.Label("other_tool", nil); ok || label != "" {
		t.Errorf("Label(other_tool) = %q, %v; want empty and false", label, ok)
	}
	raw, err := json.Marshal(args)
	must(t, err)
	for _, name := range []string{"team_message", "team_spawn", "task_create", "task_get", "team_result"} {
		label, ok := team.Label(name, raw)
		if !ok || !strings.HasPrefix(label, name+": ") {
			t.Errorf("Label(%s) = %q, %v", name, label, ok)
		}
	}
}

func TestStoreRefusesMissingAndCompletedWork(t *testing.T) {
	t.Parallel()

	s, _ := newBoard(t, team.Limits{})
	ctx := t.Context()
	_, err := s.CreateTask(ctx, runID, team.Lead, team.NewTask{Title: "  "})
	wantErr(t, err, "needs a title")
	_, err = s.CreateTask(ctx, runID, team.Lead, team.NewTask{Title: "x", Owner: "ghost"})
	wantErr(t, err, `no member "ghost"`)
	wantErr(t, s.Claim(ctx, runID, 99, "a"), "no task 99")
	free := addTask(t, s, team.NewTask{Title: "free"})
	wantErr(t, s.CompleteTask(ctx, runID, free, "a", []string{"x"}, ""), "belongs to nobody")
	must(t, s.Claim(ctx, runID, free, "a"))
	wantErr(t, s.Claim(ctx, runID, free, "a"), "is yours already")
	wantErr(t, s.UpdateTask(ctx, runID, 99, team.Lead, team.TaskChange{State: team.TaskBlocked}), "no task 99")
	must(t, s.CompleteTask(ctx, runID, free, "a", []string{"done"}, ""))
	wantErr(t, s.CompleteTask(ctx, runID, free, "a", []string{"again"}, ""), "is completed already")
	wantErr(t, s.UpdateTask(ctx, runID, free, team.Lead, team.TaskChange{State: team.TaskBlocked}), "is completed")
	wantErr(t, s.CompleteTask(ctx, runID, 99, team.Lead, []string{"done"}, ""), "no task 99")
	wantErr(t, s.CreateRun(ctx, team.Run{ID: "run2", SessionID: "s1", Kind: "swarm", Goal: "again"}), "team already")
}

func TestSpawnThroughTheLeadReportsWhoStarted(t *testing.T) {
	t.Parallel()

	r := newCrewRig(t, team.Limits{}, func(name string, _ []llm.Message) (llm.Message, error) {
		return say(name + " ready")
	})
	lead := &team.LeadTools{ToolExecutor: noTools{}, Crew: func() *team.Crew { return r.crew }}
	badFirst := `{"members":[{"name":"bad name","role":"x","owns":[]}]}`
	res, err := lead.Execute(context.Background(), "team_spawn", json.RawMessage(badFirst))
	must(t, err)
	if !res.IsError || strings.Contains(res.Content, "started before it") {
		t.Errorf("first spawn failure = %+v, want no started note", res)
	}
	badSecond := `{"members":[{"name":"good","role":"x","owns":[]},{"name":"bad name","role":"x","owns":[]}]}`
	res, err = lead.Execute(context.Background(), "team_spawn", json.RawMessage(badSecond))
	must(t, err)
	if !res.IsError || !strings.Contains(res.Content, "started before it: good") {
		t.Errorf("second spawn failure = %+v, want the started note", res)
	}
}

type failingDB struct{}

func (failingDB) DB(context.Context) (*sql.DB, error) { return nil, errUnavailable }

func TestStoreReportsAnUnavailableDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := team.NewStore(failingDB{}, time.Now, func(s string) string { return s })
	run := team.Run{ID: runID, SessionID: "s1", Kind: "swarm", Goal: "review"}
	for name, err := range map[string]error{
		"CreateRun":    s.CreateRun(ctx, run),
		"LatestRun":    func() error { _, err := s.LatestRun(ctx, "s1"); return err }(),
		"Worked":       func() error { _, err := s.Worked(ctx, runID); return err }(),
		"Used":         func() error { _, err := s.Used(ctx, runID); return err }(),
		"Tasks":        func() error { _, err := s.Tasks(ctx, runID); return err }(),
		"Members":      func() error { _, err := s.Members(ctx, runID); return err }(),
		"Messages":     func() error { _, err := s.Messages(ctx, runID, 10); return err }(),
		"Events":       func() error { _, err := s.Events(ctx, runID, 10); return err }(),
		"Send":         s.Send(ctx, run, team.Message{From: "a", To: "b", Body: "hi"}),
		"PutMember":    s.PutMember(ctx, runID, "a", team.MemberSpec{Role: "r"}),
		"SetOwns":      s.SetOwns(ctx, runID, "a", team.MemberSpec{Role: "r"}),
		"SetLimits":    s.SetLimits(ctx, runID, team.Limits{}),
		"LogPause":     s.LogPause(ctx, runID, "why"),
		"EndRun":       s.EndRun(ctx, runID, team.RunStopped, "why"),
		"AddUsage":     s.AddUsage(ctx, runID, "a", team.Usage{}),
		"AddTime":      s.AddTime(ctx, runID, time.Second),
		"CompleteTask": s.CompleteTask(ctx, runID, 1, team.Lead, []string{"x"}, ""),
		"UpdateTask":   s.UpdateTask(ctx, runID, 1, team.Lead, team.TaskChange{State: team.TaskBlocked}),
	} {
		if !errors.Is(err, errUnavailable) && (err == nil || !strings.Contains(err.Error(), "state.db is unavailable")) {
			t.Errorf("%s error = %v, want the database failure", name, err)
		}
	}
	if _, err := team.NewCrew(ctx, s, nil, run); err == nil || !strings.Contains(err.Error(), "state.db is unavailable") {
		t.Errorf("NewCrew with unavailable database = %v", err)
	}
}

var errUnavailable = errors.New("state.db is unavailable")
