package main

import "testing"

// Until the commands are there, as while a SessionStart hook runs, a line waits like any other.
func TestACommandBeforeTheSessionIsReadyWaits(t *testing.T) {
	t.Parallel()
	r := &repl{app: &app{}}
	if r.answerBeside(t.Context(), "/cost") {
		t.Error("/cost is answered without anything to answer it")
	}
}
