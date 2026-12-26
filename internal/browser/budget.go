package browser

import (
	"context"
	"sync"
	"time"
)

type budgetKey struct{}

// callBudget is the clock of one tool call's browser work. It stands still
// while a person answers an approval prompt.
type callBudget struct {
	mu    sync.Mutex
	timer *time.Timer // ends the current limit
	ends  time.Time
	left  time.Duration // of the current limit, while a prompt holds it
	held  bool          // a prompt is open
}

// withBudget is context.WithTimeout with a clock that stands still while a
// person answers an approval prompt. work ends, with cause DeadlineExceeded,
// once limit is used up. ask has no deadline: it is the context for the call's
// prompts and carries the clock for pauseBudget and nextLimit.
func withBudget(parent context.Context, limit time.Duration) (ask, work context.Context, cancel context.CancelFunc) {
	ask = context.WithValue(parent, budgetKey{}, &callBudget{})
	work, cancel = nextLimit(ask, limit)
	return ask, work, cancel
}

// nextLimit gives the next step of the call that made ask a limit of its own
// on the same clock, so a prompt that is open, or opens later, holds it too.
func nextLimit(ask context.Context, limit time.Duration) (work context.Context, cancel context.CancelFunc) {
	b, _ := ask.Value(budgetKey{}).(*callBudget)
	work, end := context.WithCancelCause(ask)
	timer := time.AfterFunc(limit, func() { end(context.DeadlineExceeded) })
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timer, b.ends, b.left = timer, time.Now().Add(limit), 0
	if b.held {
		b.stop()
	}
	return work, func() {
		timer.Stop()
		end(context.Canceled)
	}
}

// stop holds the current limit, unless it is used up. The caller holds b.mu.
func (b *callBudget) stop() {
	if b.timer.Stop() {
		// A limit stopped just as it ran out still ends once resumed.
		b.left = max(time.Until(b.ends), time.Nanosecond)
	}
}

// pauseBudget stops the clock of ctx's budget until resume is called. Without a
// budget it does nothing. The prompts of one call come one at a time
// (activeBrowserOp.promptMu), so pauses do not overlap.
func pauseBudget(ctx context.Context) (resume func()) {
	b, _ := ctx.Value(budgetKey{}).(*callBudget)
	if b == nil {
		return func() { /* there is no budget to hold */ }
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held = true
	b.stop()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.held = false
		if b.left > 0 {
			b.ends = time.Now().Add(b.left)
			b.timer.Reset(b.left)
			b.left = 0
		}
	}
}
