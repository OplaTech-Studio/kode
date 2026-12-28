package main

import "testing"

func TestWhatEndsAgainAndAgainWakesAFewTimesOnly(t *testing.T) {
	t.Parallel()
	left := 2 * maxWakes
	wake := newBackgroundWake(func() []string {
		if left == 0 {
			return nil
		}
		left--
		return []string{"the server has ended"}
	}, func() bool { return false })
	turns := 0
	for range 2 * maxWakes {
		if line, ok := wake.Take(); ok && line.fromTeam {
			turns++
		}
	}
	if turns != maxWakes || left != maxWakes {
		t.Errorf("%d turns without a word of the user, want %d; %d pieces of news left", turns, maxWakes, left)
	}
	wake.inRow = 0 // the user wrote something
	if _, ok := wake.Take(); !ok {
		t.Error("not woken again after a message of the user")
	}
}

// The model was told that the result of each sub-agent comes by itself. Between two of them
// the session is asked whether there is more.
func TestEveryResultOfASubagentWakes(t *testing.T) {
	t.Parallel()
	owed := false
	wake := newBackgroundWake(func() []string {
		if !owed {
			return nil
		}
		owed = false
		return []string{"task-1 is done"}
	}, func() bool { return owed })
	for i := range 3 * maxWakes {
		owed = true
		if _, ok := wake.Take(); !ok {
			t.Fatalf("result %d did not come", i+1)
		}
		if _, ok := wake.Take(); ok {
			t.Fatal("woken without a result")
		}
	}
}
