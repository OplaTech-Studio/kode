package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTheWordsBeforeTheGoalLimitTheTeam(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig().Team
	for _, tc := range []struct {
		args, goal string
		want       func(l *team.Limits)
		err        string
	}{
		{"review the code", "review the code", func(*team.Limits) {}, ""},
		{"members=2 usd=1.5 minutes=30 review x=1", "review x=1", func(l *team.Limits) { l.Members, l.CostUSD, l.Minutes = 2, 1.5, 30 }, ""},
		{"members=none review", "", nil, "want a whole number of at least 1"},
		{"members=0.5 review", "", nil, "want a whole number of at least 1"},
		{"minutes=0.5 review", "", nil, "want a whole number of at least 1"},
		{"minutes=0 review", "", nil, "want a whole number of at least 1"},
		{"usd=NaN review", "", nil, "want a number above 0"},
		{"usd=0.25 review", "review", func(l *team.Limits) { l.CostUSD = 0.25 }, ""},
		{"usd=-1 review", "", nil, "want a number above 0"},
		{"members=2 tokens=20000000", "", func(l *team.Limits) { l.Members, l.InputTokens = 2, 20000000 }, ""},
		{"tokens=0 review", "", nil, "want a whole number of at least 1"},
	} {
		want := team.Limits{Members: cfg.MaxMembers, Messages: cfg.MaxMessages, InputTokens: cfg.MaxInputTokens, Minutes: cfg.MaxMinutes}
		got, goal, err := parseTeamLimits(tc.args, want)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: %v, want %q", tc.args, err, tc.err)
			}
			continue
		}
		tc.want(&want)
		if err != nil || got != want || goal != tc.goal {
			t.Errorf("%q: %+v, %q, %v; want %+v", tc.args, got, goal, err, want)
		}
	}
}

// teamModel plays a lead that starts two readers, each with a task, and the
// readers, who complete it.
type teamModel struct {
	mu    sync.Mutex
	asked map[string][]modelRequest // by member; "lead" is the session
	// play answers instead when it returns calls or a text.
	play func(who string, last string) (calls, text string)
}

type modelRequest struct {
	last  string
	tools []string
	turns int // the messages the request carried, the conversation kept with it
}

var memberName = regexp.MustCompile(`custom_agent_instructions name="([^"]+)"`)

func toolCallJSON(index int, name string, args any) string {
	raw, _ := json.Marshal(args)
	quoted, _ := json.Marshal(string(raw))
	return fmt.Sprintf(`{"index":%d,"id":"c%d-%d","type":"function","function":{"name":%q,"arguments":%s}}`, index, time.Now().UnixNano(), index, name, quoted)
}

func (m *teamModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct{ Role, Content string }
		Tools    []struct{ Function struct{ Name string } }
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return // whoever asked was stopped meanwhile
	}
	last := req.Messages[len(req.Messages)-1]
	who := "lead"
	if found := memberName.FindStringSubmatch(req.Messages[0].Content); found != nil {
		who = found[1]
	}
	seen := modelRequest{last: last.Content, turns: len(req.Messages)}
	for _, tool := range req.Tools {
		seen.tools = append(seen.tools, tool.Function.Name)
	}
	m.mu.Lock()
	m.asked[who] = append(m.asked[who], seen)
	m.mu.Unlock()
	heard, _, _ := strings.Cut(last.Content, "\n\n<from_kode>")
	calls, text := "", who+" heard: "+heard[max(0, len(heard)-60):]
	if m.play != nil {
		if c, said := m.play(who, last.Content); c+said != "" {
			calls, text, last.Role = c, cmp.Or(said, text), "played"
		}
	}
	switch {
	case last.Role == "played":
	case last.Role == "tool":
		text = who + " ends its turn"
	case strings.Contains(last.Content, "I want a team"):
		calls = toolCallJSON(0, "task_create", map[string]any{"tasks": []map[string]any{{"title": "Look one", "description": "x"}, {"title": "Look two", "description": "y"}}}) + "," +
			toolCallJSON(1, "team_spawn", map[string]any{"members": []map[string]any{{"name": "one", "role": "You look.", "owns": []string{}}, {"name": "two", "role": "You look.", "owns": []string{}}}})
	case who != "lead" && strings.Contains(last.Content, "of the team's board is yours"):
		var id int
		_, _ = fmt.Sscanf(last.Content[strings.LastIndex(last.Content, "Task ")+5:], "%d", &id)
		calls = toolCallJSON(0, "task_complete", map[string]any{"id": id, "evidence": []string{"a.go:1"}})
	}
	delta := `{"content":` + quoteJSON(text) + `}`
	if calls != "" {
		delta = `{"tool_calls":[` + calls + `]}`
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, `data: {"choices":[{"delta":`+delta+`,"finish_reason":"stop"}]}`+"\n\n"+
		`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5}}`+"\n\ndata: [DONE]\n\n")
}

func quoteJSON(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func (m *teamModel) requests(who string) []modelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.asked[who])
}

// wait returns the requests of who once there are n.
func (m *teamModel) wait(t *testing.T, who string, n int) []modelRequest {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got := m.requests(who); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s made %d requests, want %d: %+v", who, len(m.requests(who)), n, m.requests(who))
		}
	}
}

func TestATeamWorksBesideTheSessionAndWakesIt(t *testing.T) {
	t.Parallel()
	model := &teamModel{asked: map[string][]modelRequest{}}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	inR, inW := io.Pipe()
	var out lockedTestBuf
	done := make(chan error, 1)
	go func() {
		done <- runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, Terminal: ui.Terminal(fakeAppTTY{}), OutputTerminal: true}, inR, &out, &bytes.Buffer{})
	}()
	send := func(line string) { _, _ = io.WriteString(inW, line+"\r") }

	send("hello")
	first := model.wait(t, "lead", 1)[0]
	if slices.Contains(first.tools, "team_spawn") {
		t.Error("a session without a team pays for its tools")
	}
	waitForLockedBuf(t, &out, "lead heard: hello")
	send("/swarm look at this")
	lead := model.wait(t, "lead", 4) // hello, the goal, after the tools, and the mail
	if !slices.Contains(lead[1].tools, "team_spawn") || slices.Contains(lead[1].tools, "task_claim") {
		t.Errorf("the lead is offered %q", lead[1].tools)
	}
	if mail := lead[3].last; strings.Count(mail, "<team_message>") != 2 || !strings.Contains(mail, "worked on task 1") || !strings.Contains(mail, "worked on task 2") {
		t.Errorf("the lead is woken with\n%s", mail)
	}
	for _, says := range []string{"AddTasks(Look one, Look two)", "Added 2 tasks", "Start(one, two)", "Started 2 members: one, two · they only read", "have nothing to do"} {
		waitForPlain(t, &out, says)
	}
	members := append(model.requests("one"), model.requests("two")...)
	for _, r := range members {
		if !slices.Contains(r.tools, "task_complete") || slices.Contains(r.tools, "team_spawn") || slices.Contains(r.tools, "task") || slices.Contains(r.tools, "write_file") {
			t.Errorf("a member is offered %q", r.tools)
		}
	}
	if len(members) != 4 {
		t.Errorf("the members made %d requests, want 2 for each task", len(members))
	}

	// What the user types in the view of a member goes to that one alone.
	_, _ = io.WriteString(inW, "\x1b[B\r")
	waitForLockedBuf(t, &out, "Message one")
	send("and the tests?")
	if got := model.wait(t, "one", 3); !strings.HasSuffix(got[2].last, "and the tests?") {
		t.Errorf("one is asked %q", got[2].last)
	}
	if n := len(model.requests("two")); n != 2 {
		t.Errorf("two made %d requests", n)
	}
	model.wait(t, "lead", 5) // one has answered
	_, _ = io.WriteString(inW, "\x1b\x1b[99~")
	send("/swarm board")
	waitForLockedBuf(t, &out, "swarm · look at this")
	waitForLockedBuf(t, &out, "Message the lead")
	_, _ = io.WriteString(inW, "\x1b\x1b[99~")
	send("/swarm stop")
	waitForLockedBuf(t, &out, "the team has ended")
	send("/cost")
	waitForPlain(t, &out, "for the members of a team, in 5")
	send("/quit")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAMemberMayChangeWhatItWasGivenLater(t *testing.T) {
	t.Parallel()
	h := &teamHost{}
	h.Owns("a", []string{"view.go"})
	h.Owns("b", []string{"b/"})
	refused := h.refusedTo("a")
	if refused("view.go") != "" || refused("draw.go") == "" || h.refusedTo("nobody")("view.go") == "" {
		t.Error("the paths of the start do not hold")
	}
	if why := h.refusedTo("nobody")("/reports/found.md"); why != "" {
		t.Errorf("a member that owns nothing may not write a report where the user added a directory: %s", why)
	}
	h.Owns("a", []string{"view.go", "draw.go"})
	if refused("draw.go") != "" || refused("b/x.go") == "" || h.refusedTo("b")("draw.go") == "" {
		t.Error("a was given draw.go, and only a")
	}
}

// The lead may be at a turn that takes for ever: the user need not wait for its end to stop
// what the team spends.
func TestATeamIsStoppedAtOnceDuringATurnOfItsLead(t *testing.T) {
	t.Parallel()
	hold := make(chan struct{})
	r := newSwarmRig(t, "fullscreen", func(who, last string) (calls, text string) {
		if who == "lead" && strings.Contains(last, "think for long") || who != "lead" && taskOf(last) == 0 {
			<-hold
		}
		if id := taskOf(last); who != "lead" && id > 0 {
			return toolCallJSON(0, "task_list", map[string]any{}), ""
		}
		return "", ""
	})
	t.Cleanup(func() { close(hold) }) // before the server waits for its answers
	interrupt := make(chan os.Signal, 1)
	send, out, end := openSession(t, cliOptions{CWD: r.dir, HomeDir: r.home, InterruptCh: interrupt, Interrupt: func() { interrupt <- os.Interrupt }})
	send("/swarm look at this\r")
	r.model.wait(t, "one", 2)
	n := len(r.model.wait(t, "lead", 2))
	send("think for long\r")
	r.model.wait(t, "lead", n+1)
	send("/swarm stop\r")
	waitForPlain(t, out, "the team has ended")
	end()
}

func TestTheUserPausesTheTeamAndResumeGoesOn(t *testing.T) {
	t.Parallel()
	var resumed atomic.Bool
	hold := make(chan struct{})
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who == "lead" {
			return "", ""
		}
		if id := taskOf(last); id > 0 && resumed.Load() {
			return toolCallJSON(0, "task_complete", map[string]any{"id": id, "evidence": []string{"a.go:1"}}), ""
		}
		if id := taskOf(last); id > 0 {
			return toolCallJSON(0, "task_list", map[string]any{}), "" // one step, then the next request
		}
		<-hold // at work when the user pauses it
		return "", ""
	})
	send, out, end := r.open("")
	send("/swarm look at this\r")
	busy := r.model.wait(t, "one", 2)[1]
	busyTwo := r.model.wait(t, "two", 2)[1]
	send("/swarm pause\r")
	waitForPlain(t, out, membersStop)
	waitForPlain(t, out, "the team is paused")
	asked := func() int { return len(r.model.requests("one")) + len(r.model.requests("two")) }
	before := asked()
	time.Sleep(100 * time.Millisecond)
	if after := asked(); after != before {
		t.Errorf("the members made %d requests after the pause", after-before)
	}
	send("/swarm status\r")
	waitForPlain(t, out, "one [idle")
	waitForPlain(t, out, "two [idle")
	waitForPlain(t, out, "1. Look one [in_progress")
	waitForPlain(t, out, "2. Look two [in_progress")
	send("/swarm pause\r")
	waitForPlain(t, out, "the team waits already")
	kept, keptTwo := len(r.model.requests("one")), len(r.model.requests("two"))
	resumed.Store(true)
	close(hold)
	send("/swarm resume\r")
	waitForPlain(t, out, "the team goes on")
	// The tasks are unowned, so either member may finish them; whoever goes on
	// still has the conversation it was at when it was interrupted.
	moved := false
	for deadline := time.Now().Add(15 * time.Second); !moved && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for who, cut := range map[string]struct {
			from int
			busy modelRequest
		}{"one": {kept, busy}, "two": {keptTwo, busyTwo}} {
			got := r.model.requests(who)[cut.from:]
			if len(got) == 0 {
				continue
			}
			moved = true
			if got[0].turns <= cut.busy.turns || !strings.Contains(got[0].last, "stopped before it finished") {
				t.Errorf("%s went on with %+v, its interrupted request had %d messages", who, got[0], cut.busy.turns)
			}
		}
	}
	if !moved {
		t.Error("neither member went on after the resume")
	}
	done := func() bool {
		seen := plainOutput(out.String())
		return strings.Contains(seen, "1. Look one [completed") && strings.Contains(seen, "2. Look two [completed")
	}
	for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the tasks are not completed after the resume")
		}
		send("/swarm status\r")
	}
	end()
}

// taskOf is the number of the task that the prompt at the end of last gives to
// the member, or 0.
func taskOf(last string) int {
	if i := strings.LastIndex(last, "Task "); i >= 0 && strings.Contains(last, "of the team's board is yours") {
		var id int
		_, _ = fmt.Sscanf(last[i+5:], "%d", &id)
		return id
	}
	return 0
}

func TestTheSwarmHelpNamesPause(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", nil)
	send, out, end := r.open("")
	send("/swarm status\r")
	waitForPlain(t, out, "no team in this session")
	waitForPlain(t, out, "usage: /swarm")
	send("/swarm pause\r")
	waitForPlain(t, out, "no team is at work")
	end()
}
