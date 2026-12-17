// Package crash restores the terminal before a panic in any goroutine kills
// the process. The REPL registers the restore once; background goroutines run
// `defer crash.Recover()` as their first statement.
package crash

import (
	"sync"
	"sync/atomic"
)

var (
	hook atomic.Pointer[func()]
	once sync.Once
)

// SetHook registers the function that puts the terminal back. Passing nil
// clears it.
func SetHook(f func()) {
	if f == nil {
		hook.Store(nil)
		return
	}
	hook.Store(&f)
}

// Recover runs the hook at most once per process, then re-panics so the crash
// is still reported. It must be deferred directly.
func Recover() {
	r := recover()
	if r == nil {
		return
	}
	once.Do(func() {
		if f := hook.Load(); f != nil {
			(*f)()
		}
	})
	panic(r)
}
