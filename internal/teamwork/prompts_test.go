package teamwork

import (
	"strings"
	"testing"
)

// A plan of many small milestones spends a small budget on their reviews.
func TestThePlannerKnowsWhatIsLeft(t *testing.T) {
	t.Parallel()
	st := &state{Limits: Limits{USD: 0.5}, SpecVersion: 1, specs: map[int]Spec{1: {}},
		agents: []agentRow{{Usage: Usage{CostUSD: 0.2}}, {Usage: Usage{CostUSD: 0.05}}}}
	text := planPrompt(st, []string{"R1"})
	for _, want := range []string{"$0.25 is left", "about as much as the work in it", "one or two milestones"} {
		if !strings.Contains(text, want) {
			t.Errorf("the planner is not told %q:\n%s", want, text)
		}
	}
	st.Limits.USD = 0.1
	if text = planPrompt(st, nil); !strings.Contains(text, "$0.00 is left") {
		t.Errorf("over the limit:\n%s", text)
	}
}
