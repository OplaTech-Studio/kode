package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// saw is a turn in which the model has called bash and read what came back.
func saw(output string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Content: "go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "1", Name: "bash", Arguments: `{"command":"ci status"}`}, {ID: "2", Name: "use_tool", Arguments: `{"name":"wake_me","arguments":{"reason":"` + output + `"}}`},
		}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: output},
		{Role: llm.RoleTool, ToolCallID: "2", Content: "woken after " + output},
		{Role: llm.RoleAssistant, Content: "still " + output},
	}
}

// What ends again and again in the same way wakes later and later, but never not at all.
func TestTurnsThatSeeNothingNewComeSlower(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	p := &pace{now: func() time.Time { return now }}
	wake := newBackgroundWake(func() []string { return []string{"the server has ended"} }, p)
	var waits []string
	for i := range 12 {
		began := now
		for {
			if _, ok := wake.Take(); ok {
				break
			}
			now = now.Add(time.Minute)
		}
		waits = append(waits, now.Sub(began).String())
		p.turnOver(saw(fmt.Sprintf("running for %d.%ds", i, i)))
	}
	if got, want := strings.Join(waits, " "), "0s 0s 0s 2m0s 4m0s 8m0s 16m0s 32m0s 1h0m0s 1h0m0s 1h0m0s 1h0m0s"; got != want {
		t.Errorf("waits %s, want %s", got, want)
	}
	if p.turnOver(saw("done")); p.gap() == 0 {
		t.Error("a turn that nobody woke counts")
	}
	p.woke("the server has ended")
	if p.turnOver(saw("done")); p.gap() != 0 {
		t.Errorf("something new, and still %s to wait", p.gap())
	}
	p.same = 9
	if p.userCame(); p.gap() != 0 {
		t.Errorf("the user is there, and still %s to wait", p.gap())
	}
}

// Each turn takes the next piece of a list. What the model does is another thing then, also when
// only a number tells one from the other, and the list is not to take all night for that.
func TestANumberedListIsWorkedThrough(t *testing.T) {
	t.Parallel()
	p := &pace{now: func() time.Time { return time.Unix(0, 0) }}
	for i := range 20 {
		p.woke("the next piece is due")
		p.turnOver([]llm.Message{
			{Role: llm.RoleUser, Content: "go"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "edit_file", Arguments: fmt.Sprintf(`{"path":"pieces/%04d.txt"}`, i)}}},
			{Role: llm.RoleTool, ToolCallID: "1", Content: fmt.Sprintf("updated pieces/%04d.txt", i)},
		})
		if p.gap() != 0 {
			t.Fatalf("after piece %d the next one waits %s", i, p.gap())
		}
	}
}

// A night in which one build after the other ends is no reason to wait, until there are
// very many.
func TestANightOfNewsGoesOn(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	p := &pace{now: func() time.Time { return now }}
	n := 0
	wake := newBackgroundWake(func() []string { n++; return []string{"build " + strings.Repeat("x", n) + " has ended"} }, p)
	for i := range manyTurns {
		if _, ok := wake.Take(); !ok {
			t.Fatalf("news %d had to wait", i+1)
		}
		p.turnOver(saw("ok"))
	}
	if _, ok := wake.Take(); ok || p.gap() != slowly {
		t.Errorf("turn %d waits %s, want %s", manyTurns+1, p.gap(), slowly)
	}
	now = now.Add(slowly)
	if _, ok := wake.Take(); !ok {
		t.Error("it never goes on")
	}
}

// A laptop is closed in a pause of an hour and opened in the morning. All that goes on by itself then
// has to go by the clock on the wall, and not by one that stood still meanwhile.
func TestAWaitKnowsThatTheComputerSlept(t *testing.T) {
	t.Parallel()
	evening := time.Now()
	morning := evening.Round(0).Add(8 * time.Hour)
	now := evening
	p := &pace{now: func() time.Time { return now }, same: samePatience + 9}
	news := newBackgroundWake(func() []string { return []string{"the build has ended"} }, p)
	p.woke("the build before")
	a := &app{LLMRouter: &llm.Router{}}
	goal := &goalLoop{app: a, ready: make(chan struct{}, 1)}
	goal.wait(time.Hour)
	broke := &goOn{app: a, ready: make(chan struct{}, 1)}
	broke.begin("one", "it broke off", time.Hour)
	for name, due := range map[string]time.Time{"a goal": goal.due, "a turn that broke off": broke.due, "news of the background": p.soonest()} {
		if strings.Contains(due.String(), " m=") {
			t.Errorf("%s goes by the clock that sleeps with the computer: %s", name, due)
		}
		if !evening.Before(due) || morning.Before(due) {
			t.Errorf("%s is due at %s, an hour after %s", name, due, evening)
		}
	}
	if _, ok := news.Take(); ok {
		t.Error("the news does not wait")
	}
	now = morning
	if _, ok := news.Take(); !ok {
		t.Error("the news still waits in the morning")
	}
}

// Who ends a wait is not woken by it.
func TestAWaitThatIsEndedWakesNobody(t *testing.T) {
	t.Parallel()
	woken := make(chan string, 2)
	_, stop := wakeAfter(20*time.Millisecond, func() { woken <- "the one that was ended" })
	stop()
	stop()
	_, _ = wakeAfter(40*time.Millisecond, func() { woken <- "the other" })
	if got := <-woken; got != "the other" {
		t.Errorf("%s wakes", got)
	}
}

// Between two results of sub-agents the session is asked whether there is more.
func TestWithoutNewsNothingWakes(t *testing.T) {
	t.Parallel()
	owed := true
	wake := newBackgroundWake(func() []string {
		if !owed {
			return nil
		}
		owed = false
		return []string{"task-1 is done"}
	}, &pace{now: time.Now})
	if _, ok := wake.Take(); !ok {
		t.Error("the result did not come")
	}
	if _, ok := wake.Take(); ok {
		t.Error("woken without a result")
	}
}
