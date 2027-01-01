package httpclient

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A computer that sleeps stops its timers and not the clock on the wall. What was to go on in the
// night goes on as soon as it wakes.
func TestAWaitIsOverWhenTheComputerWakes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var slept atomic.Int64
		began := time.Now()
		wall := func() time.Time { return time.Now().Round(0).Add(time.Duration(slept.Load())) }
		ended := make(chan time.Duration, 1)
		go func() {
			if !waitUntil(t.Context().Done(), began.Add(time.Hour), wall) {
				t.Error("nobody has ended the wait, and it says so")
			}
			ended <- time.Since(began)
		}()
		time.Sleep(5*time.Minute + time.Millisecond)
		synctest.Wait()
		slept.Store(int64(8 * time.Hour))
		if took := <-ended; took > 5*time.Minute+2*clockLook {
			t.Errorf("it goes on %s after the computer woke", took-5*time.Minute)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		back := func() time.Time { // as when a clock that was wrong is put right
			if time.Since(began) > time.Minute {
				return time.Now().Round(0).Add(-8 * time.Hour)
			}
			return time.Now().Round(0)
		}
		if !waitUntil(t.Context().Done(), began.Add(time.Hour), back) || time.Since(began) != time.Hour {
			t.Errorf("with a clock that was set back it waits %s", time.Since(began))
		}
	})
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		if err := SleepUntil(t.Context(), began.Add(90*time.Minute)); err != nil || time.Since(began) != 90*time.Minute {
			t.Errorf("it waited %s, %v", time.Since(began), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := SleepUntil(ctx, time.Now().Add(time.Hour)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("it ends with %v", err)
		}
	})
}
