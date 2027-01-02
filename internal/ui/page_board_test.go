package ui

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestTheBoardForAnotherScreen(t *testing.T) {
	t.Parallel()
	act := quietActivity()
	act.SubagentStart(ToolCall{}, "ada", "look", true)
	act.Start(ToolCall{Agent: "ada", Label: "Bash(go test ./...)", Count: 1})
	b := TeamBoard{
		Title: "swarm · fix\x1b[2J it · now", Facts: []string{"$0.10 of $1.00", "3 min"}, Brief: []string{"$0.10"}, Notice: "the team waits",
		Tasks: []BoardTask{
			{ID: "1", Title: "one", Owner: "ada", Group: BoardDone, At: time.Unix(5, 0)}, {ID: "2", Title: "two", Owner: "eve", Group: BoardBlocked, Note: "no key"},
			{ID: "3", Title: "three", Owner: "ada", Group: BoardWorking, Detail: strings.Repeat("x", 9000)}, {ID: "4", Title: "four", Group: BoardDone, At: time.Unix(9, 0)},
		},
		Team: []BoardMember{{Name: "old", State: "ended"}, {Name: "ada", Look: 1}, {Name: "bob", Look: 2, State: "failed"}, {Name: "eve", Look: 3, State: "idle"}, {Name: "joe", Look: 4, State: "idle"}},
	}
	for i := range 50 {
		b.Log = append(b.Log, BoardEntry{Key: fmt.Sprint(i), At: time.UnixMilli(int64(i)), From: []string{"ada", "eve"}[i/49], Text: "did \u202e it"})
	}
	p := act.PageBoard(b)
	if got := p.Line(); got != "Swarm · 2 of 4 done, 1 blocked" || p.Goal != `fix\x1b[2J it · now` || p.Working != 1 || p.StuckBy != "eve" || fmt.Sprint(p.Looks, p.Others) != "[1 2 3] 1" {
		t.Errorf("the team: %q of %+v", got, p.PageTeam)
	}
	if fmt.Sprint(p.Facts) != "[$0.10]" {
		t.Errorf("what it took: %q", p.Facts)
	}
	order, poses := "", ""
	for _, task := range p.Tasks {
		order += task.ID + " " + task.Group + ", "
	}
	for _, m := range p.Team {
		poses += fmt.Sprintf("%s %s %q %v, ", m.Name, m.Pose, m.State, m.Rests)
	}
	if order != "2 blocked, 3 working, 4 done, 1 done, " {
		t.Errorf("the tasks: %s", order)
	}
	if poses != `ada typing "Bash(go test ./...)" false, bob error "failed" false, eve stuck "blocked" false, joe sleeping "idle" true, old idle "ended" false, ` {
		t.Errorf("the team: %s", poses)
	}
	if len(p.Tasks[1].Detail) != pageBoardText || len(p.Log) != pageEntriesEach+1 || p.Log[0].At != 43 || p.Log[6].From != "eve" || strings.Contains(p.Log[0].Text, "\u202e") {
		t.Errorf("%d bytes of details, the log %+v", len(p.Tasks[1].Detail), p.Log)
	}
	for i := range 400 {
		b.Tasks = append(b.Tasks, BoardTask{ID: fmt.Sprint(i), Title: strings.Repeat("\"", 300), Group: BoardGroup(i % 4), Detail: strings.Repeat("\n", 9000) + "x"})
	}
	p = act.PageBoard(b)
	if raw, err := json.Marshal(p); err != nil || len(raw) > 500<<10 || p.More != 82 || p.All != 404 {
		t.Errorf("a large one has %d bytes, %v, and %d of %d are not there", len(raw), err, p.More, p.All)
	}
}

// A milestone is one card: how far it is in each stage in words, and who is at it.
func TestAMilestoneOnAnotherScreen(t *testing.T) {
	t.Parallel()
	b := TeamBoard{Title: "teamwork · a page", Stages: []string{"explore", "work", "checks", "critic", "audit"}, Tasks: []BoardTask{
		{ID: "M1", Title: "first", Group: BoardWorking, Cells: []string{"–", "1/3", "·", "✗ 2", "✓"}},
		{ID: "T1", Title: "done one", Owner: "M1-T1", Group: BoardDone, Under: true}, {ID: "T2", Title: "form", Owner: "M1-T2", Group: BoardWorking, Under: true},
		{ID: "M2", Title: "second", Group: BoardWaiting, Cells: []string{"·", "·"}},
		{ID: "M3", Title: "third", Group: BoardWorking, Cells: []string{"✓", "✓", "✓", "■"}},
	}, Team: []BoardMember{{Name: "m1-orchestrator", State: "ended"}, {Name: "m2-t1-explorer"}, {Name: "m3-auditor-r1", State: "ended"}, {Name: "m3-critic-r1"}}}
	p := (*Activity)(nil).PageBoard(b)
	if p.Line() != "Teamwork · 0 of 3 done" || len(p.Tasks) != 3 || p.Tasks[0].Owner != "M1-T2" || len(p.Tasks[0].Parts) != 2 || p.Tasks[0].Note != "work, 1 of 3" || p.Tasks[1].Stages != nil {
		t.Errorf("%q with %+v", p.Line(), p.Tasks)
	}
	if p.Tasks[1].Owner != "" || p.Tasks[2].Owner != "m3-critic-r1" {
		t.Errorf("%q waits and %q reviews", p.Tasks[1].Owner, p.Tasks[2].Owner)
	}
	if got := fmt.Sprint(p.Tasks[0].Stages); got != "[{work work, 1 of 3} {next checks to come} {bad critic failed, try 2} {done audit passed}]" {
		t.Errorf("the stages: %s", got)
	}
}

func TestTheAxolotlsForAnotherScreen(t *testing.T) {
	t.Parallel()
	all, err := AxolotlsForPage()
	if err != nil || len(all.Looks) != len(looks) || all.Looks[7]["P"] != "#8ec9f0" {
		t.Fatalf("%v, %+v", err, all.Looks)
	}
	for _, pose := range []mood{"typing_a", "typing_b", moodSleeps, moodStuck, moodFailed, moodIdle, "blink"} {
		rows := all.Frames[string(pose)]
		if len(rows) != 8 {
			t.Errorf("%s has %d rows", pose, len(rows))
		}
		for _, letter := range strings.Join(rows, "") {
			if letter != '.' && all.Ink[string(letter)] == "" {
				t.Errorf("%s has a %q without a color", pose, letter)
			}
		}
	}
	for _, face := range []string{"idle", "blink", "happy", "alert", "sleeping", "typing_a", "typing_b"} {
		rows := all.Large[face]
		if len(rows) != 16 {
			t.Errorf("large %s has %d rows, want 16", face, len(rows))
		}
		for y, row := range rows {
			if len(row) != 32 {
				t.Errorf("large %s row %d has %d cols, want 32", face, y, len(row))
			}
			for _, letter := range row {
				if letter != '.' && all.Ink[string(letter)] == "" {
					t.Errorf("large %s has a %q without a color", face, letter)
				}
			}
		}
	}
}

// Team and agent costs marshal as JSON numbers when priced, as "unknown" when unpriced, and
// round-trip cleanly through board.json.
func TestPageBoardCostIsANumberOrUnknown(t *testing.T) {
	t.Parallel()
	b := TeamBoard{
		Title: "swarm · check pricing",
		Cost:  &PageCost{USD: 0.84},
		Team: []BoardMember{
			{Name: "ada", Look: 0, Cost: &PageCost{USD: 0.28}},
			{Name: "bob", Look: 1, Cost: &PageCost{USD: 0}},
			{Name: "chi", Look: 2, Cost: &PageCost{Unknown: true}},
			{Name: "dan", Look: 3}, // running agent whose usage is not counted yet
		},
	}
	p := (*Activity)(nil).PageBoard(b)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`"costUsd":0.84`, `"name":"ada","look":0,"pose":"thinking","state":"working","costUsd":0.28`, `"name":"bob","look":1,"pose":"thinking","state":"working","costUsd":0`, `"name":"chi","look":2,"pose":"thinking","state":"working","costUsd":"unknown"`} {
		if !strings.Contains(text, want) {
			t.Errorf("encoded %s\nwant %s", text, want)
		}
	}
	if strings.Contains(text, `"name":"dan","look":3,"pose":"thinking","state":"working","costUsd"`) {
		t.Errorf("uncached running agent should omit costUsd: %s", text)
	}

	var decoded PageBoard
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CostUSD == nil || decoded.CostUSD.Unknown || decoded.CostUSD.USD != 0.84 {
		t.Errorf("decoded team cost = %+v, want 0.84", decoded.CostUSD)
	}
	if len(decoded.Team) != 4 || decoded.Team[0].CostUSD.USD != 0.28 || decoded.Team[1].CostUSD.USD != 0 || !decoded.Team[2].CostUSD.Unknown || decoded.Team[3].CostUSD != nil {
		t.Errorf("decoded agent costs = %+v", decoded.Team)
	}

	unknown := (*Activity)(nil).PageBoard(TeamBoard{Title: "swarm · local", Cost: &PageCost{Unknown: true}})
	raw, err = json.Marshal(unknown)
	if err != nil || !strings.Contains(string(raw), `"costUsd":"unknown"`) {
		t.Fatalf("unknown team cost: %s, %v", raw, err)
	}
	decoded = PageBoard{}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.CostUSD == nil || !decoded.CostUSD.Unknown {
		t.Errorf("decoded unknown = %+v, %v", decoded.CostUSD, err)
	}

	for name, bad := range map[string]PageCost{"nan": {USD: math.NaN()}, "inf": {USD: math.Inf(1)}, "neg": {USD: -0.5}} {
		if raw, err := json.Marshal(bad); err != nil || string(raw) != `"unknown"` {
			t.Errorf("%s: got %s, %v; want \"unknown\"", name, raw, err)
		}
	}
}
