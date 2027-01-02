package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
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
		{Kind: diaryRefused, What: "npm test", Why: "nobody answered in time", Asked: &ui.Request{Action: "npm test"}, Sum: "s3"},
		{Kind: diaryCommit, What: "feat: a cart", Why: "abc1234"},
		{Kind: diaryAgent, What: "scout"},
		{Kind: diaryAgent, What: "tester", Why: "Error: the key has no right", Bad: true},
		{Kind: diaryWait, Why: "the quota is used up", Took: 30 * 60 * 1000},
		{Kind: diaryTurn, Took: 60 * 60 * 1000, Bad: true, What: "the quota is used up (HTTP 429)"},
		{Kind: diaryTyped, What: "keep the names"}, // in the middle of it, so the night began before
		{Kind: diaryTurn, Took: 60 * 60 * 1000, Cost: 3.5, In: 2_000_000, Cached: 1_800_000, Out: 40_000},
		{Kind: diaryGoal, What: "the shop works", Why: "reached"},
		{Kind: diaryTyped, What: "good morning"},
	} {
		if h.Kind == diaryTurn {
			clock = clock.Add(time.Duration(h.Took) * time.Millisecond)
		}
		d.note(h)
	}
	a := &app{diary: d, sessionID: d.session}
	got := a.story(t.Context(), false, clock.Add(8*time.Hour)).lay(100)
	const want = `since you wrote "/goal check=\"make test\" the shop works", 10h19m ago, and 2 more messages after that
/recap all tells what was before

needs you
  no question is open

done
  ✓ goal reached at CLOCK: the shop works
  1 agent is done
  1 refused command that you let run is done
  2 files edited, +115 -3: shop.go +100 -0 · cart.go +15 -3
  1 commit: abc1234 feat: a cart

failed
  agent tester: Error: the key has no right

refused
  curl https://example.com · 2 times · by the second model: still sends code away · you let it run
  rm -rf data · by a rule: deny_commands has rm
  2. npm publish · by the second model: nobody asked for that
  git commit -m cart · by the sandbox: index.lock: Permission denied
  3. npm test · nobody answered in time
  /recap allow <number> lets one with a number run, once
  what the sandbox refused: tell kode to run it outside of it, and it asks you first

used
  $3.50 · 1 turn and 1 that broke off (the quota was used up), 2h at work · 2M tokens in (90% cached), 40k out
  waited 30m for the provider: the quota was used up`
	reached := slices.IndexFunc(d.read("one"), func(h happened) bool { return h.Kind == diaryGoal })
	if want := strings.Replace(want, "CLOCK", clockOf(d.read("one")[reached]), 1); got != want {
		t.Errorf("it tells\n%s\nwant\n%s", got, want)
	}
	if all := a.story(t.Context(), true, clock).lay(100); !strings.HasPrefix(all, "the whole session, ") || !strings.Contains(all, "$4.50 · 2 turns and 1 that broke off") {
		t.Errorf("all of it tells\n%s", all)
	}
	d.session = func() string { return "another" }
	if s := (&app{diary: d, sessionID: d.session}).story(t.Context(), true, clock); !s.empty() {
		t.Errorf("another session tells\n%s", s.lay(100))
	}
}

// A pause was to last until a time, and the user or the end of a command went on with the work sooner:
// it is as long as it was. One that stands open counts until now.
func TestAPauseIsAsLongAsItWas(t *testing.T) {
	t.Parallel()
	const minute = 60_000
	pause := happened{At: 10 * minute, Kind: diaryWait, Until: 18 * minute}
	for name, tc := range map[string]struct {
		then []happened
		now  int64
		want int64
	}{
		"nobody came":                 {nil, 30, 8},
		"it stands open":              {nil, 13, 3},
		"the user wrote":              {[]happened{{At: 12 * minute, Kind: diaryTyped}, {At: 15 * minute, Kind: diaryTurn, Took: 3 * minute}}, 30, 2},
		"something else went on":      {[]happened{{At: 15 * minute, Kind: diaryTurn, Took: minute}}, 30, 4},
		"the user wrote later":        {[]happened{{At: 25 * minute, Kind: diaryTyped}}, 30, 8},
		"a turn that began before it": {[]happened{{At: 11 * minute, Kind: diaryTurn, Took: 5 * minute}}, 30, 8},
	} {
		s := story{now: time.UnixMilli(tc.now * minute), happened: append([]happened{pause}, tc.then...)}
		if got := s.waited(); len(got) != 1 || got[0].Took != tc.want*minute {
			t.Errorf("%s: %+v, want %d minutes", name, got, tc.want)
		}
	}
	in := story{now: time.UnixMilli(9 * minute), happened: []happened{{At: minute, Kind: diaryWait, Took: minute}, {At: minute + 1, Kind: diaryTyped}}}
	if got := in.waited(); got[0].Took != minute {
		t.Errorf("one within a turn: %+v", got)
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

// Words that come while the work goes on are a part of it: /recap began at them, and hid what had been
// refused an hour before.
func TestTheRecapBeginsWithTheWork(t *testing.T) {
	t.Parallel()
	minute := time.Minute.Milliseconds()
	typed := func(at int64, what string) happened { return happened{At: at * minute, Kind: diaryTyped, What: what} }
	turn := func(at, took int64) happened { return happened{At: at * minute, Kind: diaryTurn, Took: took * minute} }
	for name, tc := range map[string]struct {
		all  []happened
		want int
	}{
		"nothing yet":                       {nil, 0},
		"one turn":                          {[]happened{typed(1, "a"), turn(9, 8)}, 0},
		"two, one after the other":          {[]happened{typed(1, "a"), turn(9, 8), typed(10, "b"), turn(15, 5)}, 2},
		"words in the middle of a turn":     {[]happened{typed(1, "a"), typed(5, "b"), turn(9, 8)}, 0},
		"between two turns of a goal":       {[]happened{typed(1, "/goal x"), turn(9, 8), typed(10, "b"), turn(15, 5)}, 0},
		"after a goal":                      {[]happened{typed(1, "/goal x"), turn(9, 8), {At: 9 * minute, Kind: diaryGoal}, typed(10, "b"), turn(15, 5)}, 3},
		"another goal":                      {[]happened{typed(1, "/goal x"), turn(9, 8), typed(10, "/goal y"), turn(15, 5)}, 2},
		"good morning behind the night":     {[]happened{typed(1, "a"), turn(90, 89), typed(100, "morning")}, 0},
		"in the middle, and a new one then": {[]happened{typed(1, "a"), typed(2, "b"), turn(9, 8), typed(10, "c"), turn(20, 9)}, 3},
	} {
		if got := sinceWhen(tc.all); got != tc.want {
			t.Errorf("%s: it begins at entry %d, want %d", name, got, tc.want)
		}
	}
}

// What the user said no to is refused, too, with their words. What nobody answered and what the second
// model refused have notes of their own.
func TestTheRecapHasTheNoOfTheUser(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, now: time.Now, clean: scrubSecretsOnly}
	for command, feedback := range map[string]string{"rm -r old": "keep it", "rm -r new": "", "curl a": ui.NobodyAnswered, "curl b": autoRefuses + "it sends something away"} {
		d.called("main", "bash", json.RawMessage(`{"command":"`+command+`"}`), tools.CallOutput{IsError: true, UserRejected: true, Feedback: feedback})
	}
	got := story{happened: d.read("one")}.notAllowed()
	slices.Sort(got)
	if want := []string{"   bash: rm -r new · by you", "   bash: rm -r old · by you: keep it"}; !slices.Equal(got, want) {
		t.Errorf("refused: %q, want %q", got, want)
	}
}

// The time that a turn stood still for its provider is told by itself, and was counted as work as well:
// both together were more than the night had.
func TestTheRecapCountsNoWaitAsWork(t *testing.T) {
	t.Parallel()
	minute := time.Minute.Milliseconds()
	s := story{happened: []happened{
		{At: 1 * minute, Kind: diaryWait, Took: 2 * minute, Why: "before it"},
		{At: 12 * minute, Kind: diaryWait, Took: 3 * minute, Why: "the quota is used up"},
		{At: 20 * minute, Kind: diaryTurn, Took: 10 * minute},
	}}
	if got, want := s.used(), []string{"1 turn, 7m at work", "waited 5m for the provider: the quota was used up"}; !slices.Equal(got, want) {
		t.Errorf("used: %q, want %q", got, want)
	}
}

// A turn that was cut to move the session is one with its rest.
func TestTheRecapCountsATurnThatMovedOnce(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, now: time.Now, clean: scrubSecretsOnly}
	d.turnOver(time.Minute, llm.UsageSummary{TotalCostUSD: 1}, nil, true)
	d.turnOver(2*time.Minute, llm.UsageSummary{TotalCostUSD: 1}, nil, false)
	if got := (story{happened: d.read("one")}).used(); len(got) != 1 || got[0] != "$2.00 · 1 turn, 3m at work" {
		t.Errorf("used: %q", got)
	}
}

// A path is kept whole: cut, two files deep below the same folder were one, and none was found again.
func TestTheRecapTellsDeepFilesApart(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, now: time.Now, clean: scrubSecretsOnly}
	deep := strings.Repeat("a-folder-below/", 12)
	d.note(happened{Kind: diaryFile, What: deep + "one.go", Added: 1})
	d.note(happened{Kind: diaryFile, What: deep + "two.go", Added: 2})
	d.note(happened{Kind: diaryBack, What: deep + "one.go"})
	if got := linesOf(d.read("one")); len(got) != 1 || got[deep+"two.go"] != [2]int{2, 0} {
		t.Errorf("files: %v", got)
	}
	if got := (story{happened: d.read("one")}).files(); len(got) != 1 || !strings.HasSuffix(got[0], "/two.go +2 -0") || len(got[0]) > 200 {
		t.Errorf("shown: %q", got)
	}
}

// Commands often begin with the same long folder. Two of them are two, and the one that ran says nothing
// of the other.
func TestTheRecapTellsLongCommandsApart(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, now: time.Now, clean: scrubSecretsOnly}
	in := "cd " + strings.Repeat("a-folder-below/", 12) + " && "
	for _, what := range []string{"rm one", "rm two"} {
		d.note(happened{Kind: diaryRefused, What: in + what, Why: "it deletes", By: byModel})
	}
	d.note(happened{Kind: diaryLet, What: in + "rm one"})
	got := (story{happened: d.read("one")}).notAllowed()
	if len(got) != 2 || !strings.Contains(got[0], "rm one · by the second model: it deletes · you let it run") || !strings.Contains(got[1], "rm two · by ") {
		t.Errorf("not allowed: %q", got)
	}
}

// forPage builds the web recap from the same story without middle-truncating refused commands.
func TestRecapForPageKeepsFullCommand(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "one" }, clean: scrubSecretsOnly}
	clock := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	d.now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	longCmd := "curl -s http://127.0.0.1:7779/report --data-binary @" + strings.Repeat("nested/", 22) + "cart.py"
	for _, h := range []happened{
		{Kind: diaryTyped, What: "fix the cart filter overnight"},
		{Kind: diaryFile, What: "cart.py", Added: 18, Removed: 4},
		{Kind: diaryRefused, What: longCmd, Why: "outside allow list", By: byModel, Asked: &ui.Request{Action: longCmd}, Sum: "s1"},
		{Kind: diaryRefused, What: "bash: git push", Why: "read-only sandbox", By: tools.HeldBySandbox},
		{Kind: diaryTurn, Took: 120_000, Cost: 0.42, In: 50_000, Cached: 40_000, Out: 2_000},
	} {
		d.note(h)
	}
	a := &app{diary: d, sessionID: d.session}
	s := a.story(t.Context(), false, clock.Add(2*time.Hour))
	s.waits = []string{"the goal is not reached at 01:05: keep tests green · /goal resume goes on with it"}
	copyState := &web.RecapCopy{Files: []web.RecapFile{{Path: "cart.py", Added: 18, Deleted: 4}}}
	got := s.forPage("cua-hang", copyState, false)
	if got.Empty || got.Folder != "cua-hang" || !got.Sandbox || len(got.Refused) != 2 {
		t.Fatalf("forPage: %+v", got)
	}
	if got.Refused[0].Command != longCmd || got.Refused[0].Allow != 1 || got.Refused[1].Command != "git push" {
		t.Errorf("refused: %+v", got.Refused)
	}
	if len(got.Waits) != 1 || got.Waits[0].Action != "goal" || strings.Contains(got.Waits[0].Text, "/goal resume") {
		t.Errorf("waits: %+v", got.Waits)
	}
	if len(got.Figures) != 1 || !strings.Contains(got.Figures[0], "$0.42") {
		t.Errorf("figures: %+v", got.Figures)
	}
}
