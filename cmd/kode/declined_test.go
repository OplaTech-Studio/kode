package main

import "testing"

// A question that was closed reads the same whether esc or Ctrl+C closed it; a refused plan
// keeps the words of the user.
func TestWhatIsSaidOfACallThatTheUserDeclined(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ tool, note, want string }{
		{"ask_user", "", "Not answered"},
		{"ask_user", "closed without an answer", "Not answered"},
		{"plan_submit", "", "Not answered"},
		{"plan_submit", "smaller steps\nplease", "Declined: smaller steps"},
		{"bash", " ", "Declined: not done"},
		{"bash", "use make", "Declined: use make"},
	} {
		if got := declinedSummary(tc.tool, tc.note); got != tc.want {
			t.Errorf("%s with the note %q: %q, want %q", tc.tool, tc.note, got, tc.want)
		}
	}
}
