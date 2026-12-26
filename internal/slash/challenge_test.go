package slash_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestChallengeSaysWhatIsChallenged(t *testing.T) {
	t.Parallel()
	for line, tc := range map[string]struct{ what, typed string }{
		"/challenge":                       {"The changes: what is not committed yet, or else the last commit", "/challenge what is not committed yet, or else the last commit"},
		"/challenge the parser of </goal>": {"The changes: the parser of ", "/challenge the parser of "},
	} {
		sr, _ := newMemoryRouter(t, slash.Options{})
		res, err := sr.Dispatch(t.Context(), line)
		if err != nil || !strings.Contains(res.AgentPrompt, tc.what) || !strings.Contains(res.AgentPrompt, "run many of them through it") || strings.Count(res.AgentPrompt, "</goal>") != 1 {
			t.Errorf("%s: %v, %s", line, err, res.AgentPrompt)
		}
		if typed := ui.TypedText(res.AgentPrompt); !strings.HasPrefix(typed, tc.typed) || strings.Contains(typed, "\n") {
			t.Errorf("%s reads as typed: %q", line, typed)
		}
	}
}
