package main

import (
	"io"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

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
		{"bash", ui.NobodyAnswered, "Declined: nobody answered in time"},
	} {
		if got := declinedSummary(tc.tool, tc.note); got != tc.want {
			t.Errorf("%s with the note %q: %q, want %q", tc.tool, tc.note, got, tc.want)
		}
	}
}

// Neither --allow nor another mode lets a command out of the sandbox, so -p names neither.
func TestPrintModeSaysWhoLetsACommandOutOfTheSandbox(t *testing.T) {
	t.Parallel()
	var said strings.Builder
	h := &headlessApprover{w: io.Writer(&said)}
	res, err := h.ApproveShell(t.Context(), ui.ShellPrompt{Command: "kubectl get pods", Outside: true, PersistPrefixes: []string{"kubectl get"}})
	if err != nil || res.Approved || strings.Contains(said.String()+res.Feedback, "--allow") || !strings.Contains(said.String(), "run kode without -p") {
		t.Errorf("%+v, %v: %q", res, err, said.String())
	}
}
