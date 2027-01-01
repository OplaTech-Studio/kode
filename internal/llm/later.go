package llm

import (
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// lookAgain is how soon after a computer has woken up Later sees that.
const lookAgain = 20 * time.Second

// Later tells on over when wait has passed by the clock on the wall. A timer stands still while the computer sleeps: with a pause of an hour a
// laptop that was closed for the night would wait on in the morning. stop ends the wait.
func Later(wait time.Duration) (over <-chan time.Time, stop func()) {
	return later(wait, lookAgain, time.Now)
}

func later(wait, look time.Duration, clock func() time.Time) (<-chan time.Time, func()) {
	due := clock().Round(0).Add(wait) // without the reading of the clock that sleeps
	over, ended := make(chan time.Time, 1), make(chan struct{})
	go func() {
		defer crash.Recover()
		for {
			now := clock().Round(0)
			left := due.Sub(now)
			if left <= 0 {
				over <- now
				return
			}
			select {
			case <-time.After(min(left, look)):
			case <-ended:
				return
			}
		}
	}()
	return over, sync.OnceFunc(func() { close(ended) })
}
