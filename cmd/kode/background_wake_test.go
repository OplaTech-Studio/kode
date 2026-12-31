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
