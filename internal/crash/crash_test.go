package crash

import "testing"

func TestRecoverRunsHookThenRepanics(t *testing.T) {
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
