package crash

import (
	"sync"
	"testing"
)

// resetOnce gives each run of a test a fresh process-wide "at most once"
// guard, so the test also holds with -count>1.
func resetOnce(t *testing.T) {
	t.Helper()
	once = sync.Once{}
	t.Cleanup(func() { once = sync.Once{} })
}

func TestRecoverRunsHookThenRepanics(t *testing.T) {
	resetOnce(t)
	ran := 0
	SetHook(func() { ran++ })
	defer SetHook(nil)
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("panic value = %v, want boom", r)
			}
		}()
		defer Recover()
		panic("boom")
	}()
	if ran != 1 {
		t.Fatalf("hook ran %d times, want 1", ran)
	}
}

func TestRecoverRunsTheHookOnlyOncePerProcess(t *testing.T) {
	resetOnce(t)
	ran := 0
	SetHook(func() { ran++ })
	defer SetHook(nil)
	for range 2 {
		func() {
			defer func() { _ = recover() }()
			defer Recover()
			panic("boom")
		}()
	}
	if ran != 1 {
		t.Fatalf("hook ran %d times over two panics, want 1", ran)
	}
}
