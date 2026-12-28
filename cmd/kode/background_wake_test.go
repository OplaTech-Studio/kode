package main

import "testing"

func TestWhatEndsAgainAndAgainWakesAFewTimesOnly(t *testing.T) {
	t.Parallel()
	left, told := 2*maxWakes, 0
	wake := newBackgroundWake(func() []string {
		if left == 0 {
			return nil
		}
		left--
		return []string{"the server has ended"}
	}, func() bool { return false }, func(string) { told++ })
	turns := 0
	for range 2 * maxWakes {
		if line, ok := wake.Take(); ok && line.fromTeam {
			turns++
		}
	}
	if told != 1 {
		t.Errorf("the user is told %d times that it stops", told)
	}
	if turns != maxWakes || left != maxWakes {
		t.Errorf("%d turns without a word of the user, want %d; %d pieces of news left", turns, maxWakes, left)
	}
	wake.inRow = 0 // the user wrote something
	if _, ok := wake.Take(); !ok {
		t.Error("not woken again after a message of the user")
	}
}

// The model was told that the result of each sub-agent comes by itself.
func TestEveryResultOfASubagentWakes(t *testing.T) {
	t.Parallel()
	left := 3 * maxWakes
	wake := newBackgroundWake(func() []string { left--; return []string{"task-1 is done"} }, func() bool { return left > 0 }, func(text string) { t.Error(text) })
	for left > 0 {
		if _, ok := wake.Take(); !ok {
			t.Fatalf("%d results did not come", left)
		}
	}
}
