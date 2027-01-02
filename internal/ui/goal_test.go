package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

func goalAt(turn int, now string) *GoalState {
	return &GoalState{
		Goal: "every flag\nis in the | docs", Turn: turn, Most: 20, Began: time.Unix(100, 0), Now: now,
		Spent: func() float64 { return 0.0073 },
		Past:  []GoalTurn{{Number: 1, Took: 5 * time.Second, Cost: 0.0018, Came: "a|b\nc"}},
	}
}

// The goal stands above the box while it is at work, also between turns.
func TestTheGoalIsPinnedAboveTheBox(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 20)
	r.waitScreen(t, "the box", shows("────"))
	r.scr.mu.Lock()
	r.scr.now = func() time.Time { return time.Unix(172, 0) }
	r.scr.mu.Unlock()
	r.scr.SetTodos([]TodoItem{{Content: "one", Status: TodoInProgress}})
	r.scr.SetTurnRunning(true)
	r.scr.SetGoal(goalAt(2, "the model goes on"))
	got := r.waitScreen(t, "the goal", shows("turn 2 of 20 · 1m 12s · $0.0073"))
	text := strings.Join(got, "\n")
	todo, goal, box := strings.Index(text, "Todos (0/1)"), strings.Index(text, "◎ goal every flag is in the | docs"), strings.LastIndex(text, "\n>")
	if todo < 0 || goal < todo || box < goal || !strings.Contains(text, "⎿  the model goes on") {
		t.Errorf("not the todos, the goal and the box in this order:\n%s", text)
	}
	r.scr.mu.Lock()
	r.scr.now = func() time.Time { return time.Unix(173, 0) }
	r.scr.mu.Unlock()
	r.waitScreen(t, "the time that goes on by itself", shows("1m 13s"))
	r.scr.SetGoal(nil)
	r.waitScreen(t, "no goal", func(rows []string) bool { return !shows("◎ goal")(rows) })
}

// blankRows counts the rows between the last one with from and the next one with to, of which none may have
// anything at the left.
func blankRows(t *testing.T, rows []string, from, to string) int {
	t.Helper()
	first := len(rows) - 1
	for first > 0 && !strings.Contains(rows[first], from) {
		first--
	}
	last := first + 1
	for last < len(rows) && !strings.Contains(rows[last], to) {
		if left := []rune(rows[last]); strings.TrimSpace(string(left[:min(len(left), 40)])) != "" {
			t.Errorf("between %q and %q stands %q", from, to, rows[last])
		}
		last++
	}
	return last - first - 1
}

// One blank row stands between the last step and what goes on, and between that and the goal, whether
// the pet is there, whose rows have room at the left, or not. A question stands as far from the steps.
func TestOneBlankRowStandsAboveWhatIsOverTheBox(t *testing.T) {
	t.Parallel()
	for _, pet := range []bool{false, true} {
		t.Run(fmt.Sprintf("pet %t", pet), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 30)
			r.waitScreen(t, "the box", shows("────"))
			a := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { return 80 })
			r.p.activity = a
			if pet {
				a.AttachPet(NewAxolotlPet(NewStyles(true)))
			}
			a.Thinking(1)
			for i := range 12 { // more than the window has room for
				a.Start(ToolCall{Label: "Read(a.go)", Step: i + 1, Count: 1})
				a.Done(ToolCall{Label: "Read(a.go)", Step: i + 1, Count: 1}, "6 lines", false)
			}
			r.scr.SetGoal(goalAt(2, "the model goes on"))
			got := r.waitScreen(t, "the goal and the work", func(rows []string) bool { return shows("◎ goal")(rows) && shows("Thinking…")(rows) })
			if above, under := blankRows(t, got, "⎿  6 lines", "Thinking…"), blankRows(t, got, "Thinking…", "◎ goal"); above != 1 || under != 1 {
				t.Errorf("%d blank rows above the work and %d under it:\n%s", above, under, strings.Join(got, "\n"))
			}
			done := make(chan ApprovalResult, 1)
			go func() {
				res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
				done <- res
			}()
			got = r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			if n := blankRows(t, got, "⎿  6 lines", "+--"); n != 1 {
				t.Errorf("%d blank rows above the question:\n%s", n, strings.Join(got, "\n"))
			}
			refuse(t, r, done)
		})
	}
}

// Without a screen of its own a question leaves the same row, and the step after it no second one.
func TestAQuestionInTheClassicViewLeavesOneBlankRow(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), true, func() int { return 80 })
	a.Thinking(1)
	done := func(label string) {
		a.Start(ToolCall{Label: label, Step: 1, Count: 1})
		a.Done(ToolCall{Label: label, Step: 1, Count: 1}, "", false)
	}
	done("Read(a.go)")
	a.hold("")()
	done("Bash(make)")
	a.Finish()
	if got := strings.TrimSpace(scrollback(&out)); got != "⏺ Read(a.go)\n  ⎿  Done\n\n⏺ Bash(make)\n  ⎿  Done" {
		t.Errorf("the screen holds\n%s", got)
	}
	a.Thinking(1)
	done("Read(b.go)")
	release := a.hold("")
	_, _ = out.Write([]byte("the question"))
	if got := scrollback(&out); !strings.HasSuffix(got, "⏺ Read(b.go)\n  ⎿  Done\n\nthe question") {
		t.Errorf("the question stands at\n%s", got)
	}
	release()
	a.Finish()
}

func TestThePinnedGoalFitsTheTerminal(t *testing.T) {
	t.Parallel()
	g := goalAt(2, strings.Repeat("a long reason ", 20))
	for _, cols := range []int{10, 30, 40, 60, 200} {
		rows := pinnedGoalRows(g, NewStyles(true), cols, time.Unix(172, 0))
		if len(rows) != 2 && cols >= minPinnedGoalCols {
			t.Errorf("%d columns: %q", cols, rows)
		}
		for _, row := range rows {
			if uniseg.StringWidth(row) >= cols {
				t.Errorf("a row of %d columns on %d: %q", uniseg.StringWidth(row), cols, row)
			}
		}
	}
}

func TestTheGoalPageTellsEachTurn(t *testing.T) {
	t.Parallel()
	now := time.Unix(172, 0)
	g := goalAt(2, "the model goes on")
	for _, want := range []string{"**Now:** the model goes on", "turn 2 of 20 · 1m 12s · $0.0073", "point by point", `| 1 | 5s | $0.0018 | a\|b c |`} {
		if got := g.Page(now); !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	for limit, want := range map[float64]string{0.00001: "$0.00001", 0.5: "$0.50", 1.25: "$1.25", 0.125: "$0.125", 20: "$20.00"} {
		if got := Dollars(limit); got != want {
			t.Errorf("a limit of %v is written %s, want %s", limit, got, want)
		}
	}
	g.Check, g.Limit, g.Turn, g.Ended, g.Now = "make check", 3, 1, time.Unix(110, 0), "reached"
	for _, want := range []string{"**It ended:** reached", "turn 1 of 20 · 10s · $0.0073 of $3.00", "`make check`", "| 1 | 5s |"} {
		if got := g.Page(now); !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}
