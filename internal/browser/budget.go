package browser

import (
	"context"
	"time"
)

type budgetKey struct{}

// callBudget is the time one tool call may spend on browser work.
type callBudget struct {
	timer *time.Timer
	ends  time.Time
}

// withBudget is context.WithTimeout with a clock that stands still while a
// person answers an approval prompt. work ends, with cause DeadlineExceeded,
// once limit is used up. ask has no deadline: it is the context for the call's
// prompts and carries the clock for pauseBudget.
func withBudget(parent context.Context, limit time.Duration) (ask, work context.Context, cancel context.CancelFunc) {
	b := &callBudget{ends: time.Now().Add(limit)}
	ask = context.WithValue(parent, budgetKey{}, b)
	work, end := context.WithCancelCause(ask)
	b.timer = time.AfterFunc(limit, func() { end(context.DeadlineExceeded) })
	return ask, work, func() {
		b.timer.Stop()
		end(context.Canceled)
	}
}

// pauseBudget stops the clock of ctx's budget until resume is called. Without a
// budget, or with one used up, it does nothing. The prompts of one call come
// one at a time (activeBrowserOp.promptMu), so pauses do not overlap.
func pauseBudget(ctx context.Context) (resume func()) {
	b, _ := ctx.Value(budgetKey{}).(*callBudget)
	if b == nil || !b.timer.Stop() {
		return func() {}
	}
	left := time.Until(b.ends)
	return func() {
		b.ends = time.Now().Add(left)
		b.timer.Reset(left)
	}
}
