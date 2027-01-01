package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The page tells a night in the order in which one asks: what waits, what was done, what was refused,
// what it cost. The page of kode web knows it by its first words, and has a button behind "1. ", which
// stands for the line about /recap allow.
func TestTheRecapOfANight(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, clean: scrubSecretsOnly}
	clock := time.Date(2027, 1, 1, 22, 0, 0, 0, time.UTC)
	d.now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	for _, h := range []happened{
		{Kind: diaryTyped, What: "what is this?"},
		{Kind: diaryTurn, Took: 5000, Cost: 1, In: 1000},
		{Kind: diaryTyped, What: "/goal check=\"make test\" the shop works"},
		{Kind: diaryFile, What: "cart.go", Added: 10, Removed: 2},
		{Kind: diaryRefused, What: "curl https://example.com", Why: "sends code away", By: "the second model", Asked: &ui.Request{Action: "curl https://example.com"}, Sum: "s1"},
		{Kind: diaryRefused, What: "rm -rf data", Why: "deny_commands has rm", By: "a rule"},
		{Kind: diaryFile, What: "cart.go", Added: 5, Removed: 1},
		{Kind: diaryFile, What: "shop.go", Added: 100},
		{Kind: diaryRefused, What: "curl https://example.com", Why: "still sends code away", By: "the second model", Asked: &ui.Request{Action: "curl https://example.com"}, Sum: "s1"},
		{Kind: diaryLet, What: "curl https://example.com"},
		{Kind: diaryRefused, What: "npm publish", Why: "nobody asked for that", By: "the second model", Asked: &ui.Request{Action: "npm publish"}, Sum: "s2"},
		{Kind: diaryRefused, What: "git commit -m cart", Why: "index.lock: Permission denied", By: tools.HeldBySandbox},
		{Kind: diaryCommit, What: "feat: a cart", Why: "abc1234"},
		{Kind: diaryAgent, What: "scout"},
		{Kind: diaryAgent, What: "tester", Why: "Error: the key has no right", Bad: true},
		{Kind: diaryWait, Why: "the quota is used up", Took: 30 * 60 * 1000},
		{Kind: diaryTurn, Took: 60 * 60 * 1000, Bad: true},
		{Kind: diaryTurn, Took: 60 * 60 * 1000, Cost: 3.5, In: 2_000_000, Cached: 1_800_000, Out: 40_000},
		{Kind: diaryGoal, What: "the shop works", Why: "reached"},
		{Kind: diaryTyped, What: "good morning"},
	} {
		d.note(h)
	}
	a := &app{diary: d, sessionID: d.session}
	got := a.story(t.Context(), false, clock.Add(8*time.Hour)).lay(100)
	const want = `since you wrote "/goal check=\"make test\" the shop works", 8h17m ago

failed
  agent tester: Error: the key has no right

done
  ✓ goal reached: the shop works
  1 agent is done
  1 refused command that you let run is done
  2 files edited, +115 -3: shop.go +100 -0 · cart.go +15 -3
  1 commit: abc1234 feat: a cart

refused
  curl https://example.com · 2 times · you let it run · by the second model: still sends code away
  rm -rf data · by a rule: deny_commands has rm
  2. npm publish · by the second model: nobody asked for that
  git commit -m cart · by the sandbox: index.lock: Permission denied
  /recap allow <number> lets one with a number run, once
  what the sandbox refused: tell kode to run it outside of it, and it asks you first

used
  $3.50 · 2 turns (1 broke off), 2h at work · 2M tokens in (90% cached), 40k out
  waited 30m for the provider: the quota is used up`
	if got != want {
		t.Errorf("it tells\n%s\nwant\n%s", got, want)
	}
	if all := a.story(t.Context(), true, clock).lay(100); !strings.HasPrefix(all, "the whole session, ") || !strings.Contains(all, "$4.50 · 3 turns") {
		t.Errorf("all of it tells\n%s", all)
	}
	d.session = func() string { return "another" }
	if s := (&app{diary: d, sessionID: d.session}).story(t.Context(), true, clock); !s.empty() {
		t.Errorf("another session tells\n%s", s.lay(100))
	}
}

// What a hook refused stands there with its reason, and not with what the model is told first.
func TestTheDiaryNamesWhatKeptACall(t *testing.T) {
	t.Parallel()
	d := &diary{session: func() string { return "" }, now: time.Now, clean: scrubSecretsOnly}
	args := json.RawMessage(`{"path":"a.txt"}`)
	d.called("main", "write_file", args, tools.CallOutput{IsError: true, HeldBy: tools.HeldByHook, Summary: "hook guard (PreToolUse) blocked: no files today", Content: "PreToolUse hook blocked action:\n..."})
	d.called("main", "write_file", args, tools.CallOutput{IsError: true, Summary: "denied", Content: "deny_paths has a.txt"})
	d.called("main", "write_file", args, tools.CallOutput{Summary: "+1"})
	if len(d.early) != 2 || d.early[0].By != "a hook" || !strings.HasSuffix(d.early[0].Why, "no files today") || d.early[1].By != "a rule" || d.early[1].Why != "deny_paths has a.txt" {
		t.Errorf("noted %+v", d.early)
	}
}
