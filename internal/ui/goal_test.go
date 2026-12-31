package ui

import (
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
