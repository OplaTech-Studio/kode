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
	})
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
