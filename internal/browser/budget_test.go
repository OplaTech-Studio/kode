package browser

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestBudgetStandsStillWhilePaused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ask, work, cancel := withBudget(context.Background(), 10*time.Second)
		defer cancel()
		time.Sleep(4 * time.Second)
		resume := pauseBudget(ask)
		time.Sleep(time.Hour)
		resume()
		time.Sleep(6*time.Second - time.Nanosecond)
		synctest.Wait()
		if err := work.Err(); err != nil {
			t.Fatalf("ended before the limit was used up: %v", context.Cause(work))
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !errors.Is(context.Cause(work), context.DeadlineExceeded) {
			t.Fatalf("cause after the limit = %v, want DeadlineExceeded", context.Cause(work))
		}
		pauseBudget(ask)() // used up: nothing to pause or restart
		if ask.Err() != nil {
			t.Fatalf("the prompt context ended with the limit: %v", ask.Err())
		}
		pauseBudget(context.Background())() // no budget
	})
}

func TestBudgetEndsWithTheCallerWhilePaused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parent, stop := context.WithCancel(context.Background())
		ask, work, cancel := withBudget(parent, time.Second)
		defer cancel()
		defer pauseBudget(ask)()
		stop()
		if !errors.Is(ask.Err(), context.Canceled) || !errors.Is(context.Cause(work), context.Canceled) {
			t.Fatalf("after the caller cancelled: ask = %v, work = %v", ask.Err(), context.Cause(work))
		}
	})
}

// A later step of the same call gets a limit of its own on the same clock.
func TestBudgetNextLimitIsHeldByAnOpenPrompt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ask, first, cancel := withBudget(context.Background(), time.Second)
		defer cancel()
		time.Sleep(2 * time.Second)
		resume := pauseBudget(ask)
		next, cancelNext := nextLimit(ask, 10*time.Second)
		defer cancelNext()
		time.Sleep(time.Hour)
		resume()
		time.Sleep(10*time.Second - time.Nanosecond)
		synctest.Wait()
		if !errors.Is(context.Cause(first), context.DeadlineExceeded) || next.Err() != nil {
			t.Fatalf("first step = %v, next step = %v before its limit", context.Cause(first), context.Cause(next))
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !errors.Is(context.Cause(next), context.DeadlineExceeded) {
			t.Fatalf("cause after the next limit = %v, want DeadlineExceeded", context.Cause(next))
		}
	})
}
