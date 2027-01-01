package llm

import (
	"sync/atomic"
	"testing"
	"time"
)

// The computer sleeps for a night in a pause of an hour: the timer has hardly moved when it wakes
// up, and the clock on the wall has.
func TestLaterKnowsThatTheComputerSlept(t *testing.T) {
	t.Parallel()
	began, asked := time.Now(), atomic.Int32{}
	over, stop := later(time.Hour, time.Millisecond, func() time.Time {
		if asked.Add(1) > 3 {
			return began.Add(8 * time.Hour)
		}
		return began
	})
	defer stop()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Error("it still waits in the morning")
	}
	over, stop = later(time.Hour, time.Millisecond, time.Now)
	time.Sleep(20 * time.Millisecond)
	stop()
	stop()
	select {
	case <-over:
		t.Error("an hour is over at once")
	default:
	}
}
