package ui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// GoalState is how a goal stands: for the rows above the input box while it is at work,
// and for /goal. It does not change once it is shown.
type GoalState struct {
	Goal, Check  string // the check is a command, "" when the model has to show that the goal holds
	Turn, Most   int    // the turn at work, and how many there may be, 0 for any number
	Began, Ended time.Time
	Spent        func() float64
	Limit        float64 // 0 for none
	Now          string  // what happens now, or how it ended
	Past         []GoalTurn
}

// GoalTurn is a turn that is over.
type GoalTurn struct {
	Number int // the same for each attempt at a turn that breaks off
	Took   time.Duration
	Cost   float64
	Came   string // what came of it
}

// Dollars is an amount that the user has set, with all the digits that they gave it.
func Dollars(usd float64) string {
	amount := strconv.FormatFloat(usd, 'f', -1, 64)
	if _, cents, _ := strings.Cut(amount, "."); len(cents) < 2 {
		amount = strconv.FormatFloat(usd, 'f', 2, 64)
	}
	return "$" + amount
}

// TurnOf says which turn of a goal it is, and of how many where the user has set that.
func TurnOf(turn, most int) string {
	if most == 0 {
		return fmt.Sprintf("turn %d", turn)
	}
	return fmt.Sprintf("turn %d of %d", turn, most)
}

// Totals is how far the goal is, how long it took and what it cost.
func (g *GoalState) Totals(now time.Time) string {
	if !g.Ended.IsZero() {
		now = g.Ended
	}
	parts := []string{TurnOf(g.Turn, g.Most), formatDuration(now.Sub(g.Began))}
	switch cost := g.Spent(); {
	case g.Limit > 0:
		parts = append(parts, fmt.Sprintf("$%.4f of %s", cost, Dollars(g.Limit)))
	case cost > 0:
		parts = append(parts, fmt.Sprintf("$%.4f", cost))
	}
	return strings.Join(parts, " · ")
}

// Page is all there is to know about the goal, as Markdown.
func (g *GoalState) Page(now time.Time) string {
	cell := func(s string) string { return strings.ReplaceAll(oneLine(s), "|", `\|`) }
	counts := "when the model has gone through it point by point, in a turn of its own"
	if g.Check != "" {
		counts = "when this command passes: `" + g.Check + "`"
	}
	is, took := "Now", "So far"
	if !g.Ended.IsZero() {
		is, took = "It ended", "It took"
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "%s\n\n- **%s:** %s\n- **%s:** %s\n- **It counts:** %s\n", g.Goal, is, g.Now, took, g.Totals(now), counts)
	if len(g.Past) == 0 {
		return b.String()
	}
	b.WriteString("\n| Turn | Took | Cost | What came of it |\n|---|---|---|---|\n")
	for _, t := range g.Past {
		_, _ = fmt.Fprintf(&b, "| %d | %s | $%.4f | %s |\n", t.Number, formatDuration(t.Took), t.Cost, cell(t.Came))
	}
	return b.String()
}

const minPinnedGoalCols = 30

// pinnedGoalRows are the goal with how far it is, and what happens now.
func pinnedGoalRows(g *GoalState, styles Styles, cols int, now time.Time) []string {
	if g == nil || cols < minPinnedGoalCols {
		return nil
	}
	const mark = "◎ goal "
	width, far := cols-3, g.Totals(now)
	room := width - uniseg.StringWidth(mark) - uniseg.StringWidth(far) - 2
	if room < 12 {
		room, far = width-uniseg.StringWidth(mark), ""
	}
	goal := ellipsize(TermSafe(oneLine(g.Goal)), room)
	pad := strings.Repeat(" ", max(0, width-uniseg.StringWidth(mark)-uniseg.StringWidth(goal)-uniseg.StringWidth(far)))
	return []string{
		"  " + styles.Accent(mark) + styles.Bold(goal) + pad + styles.Dim(far),
		"  " + styles.Dim(ellipsize("⎿  "+TermSafe(oneLine(g.Now)), width)),
	}
}

// SetGoal pins the goal above the input box; nil takes it away.
func (s *Screen) SetGoal(g *GoalState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil && g != nil {
		go s.goalClock()
	}
	s.goal = g
	if s.on {
		s.scheduleLocked()
	}
}

// goalClock draws the rows of the goal again each second, for the time in them, until
// there is none. While the goal waits nothing else may be drawn.
func (s *Screen) goalClock() {
	defer crash.Recover()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		<-tick.C
		s.mu.Lock()
		over := s.goal == nil
		if !over && s.on {
			s.scheduleLocked()
		}
		s.mu.Unlock()
		if over {
			return
		}
	}
}

// SetGoal pins the goal above the input box in fullscreen; nil takes it away.
func (a *Activity) SetGoal(g *GoalState) {
	if s, ok := a.r.statusOut().(*Screen); ok {
		s.SetGoal(g)
	}
}
