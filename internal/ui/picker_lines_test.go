package ui

import (
	"slices"
	"strings"
	"testing"
)

// A filter shortens a list, but the rows stay in their places, and at every width the
// hint still says how to leave and the head what was typed.
func TestAListKeepsItsHeightAndItsWayOut(t *testing.T) {
	t.Parallel()
	plain := []PickItem{{Label: "OpenAI"}, {Label: "OpenRouter"}, {Label: "Anthropic"}, {Label: "Ollama"}}
	withKeys := slices.Clone(plain)
	withKeys[0].Keys = []PickKey{{Key: 'd', Label: "remove"}}
	for name, items := range map[string][]PickItem{"plain": plain, "with keys": withKeys} {
		for _, cols := range []int{100, 60, 40, 30} {
			list := newPickList(items)
			all := pickerLines(NewStyles(true), "Choose a provider", list, cols, 24)
			for _, query := range []string{"op", "xyz"} {
				list.filter([]rune(query))
				rows := pickerLines(NewStyles(true), "Choose a provider", list, cols, 24)
				if len(rows) != len(all) {
					t.Errorf("%s at %d columns: %d rows, and %d with the filter %q", name, cols, len(all), len(rows), query)
				}
				if head := clipStyled(rows[1], cols-1); !strings.HasSuffix(stripSGR(head), query) {
					t.Errorf("%s at %d columns the head is %q", name, cols, head)
				}
				if hint := stripSGR(rows[len(rows)-1]); !strings.Contains(hint, "esc c") && !strings.Contains(hint, "esc to cancel") {
					t.Errorf("%s at %d columns the hint is %q", name, cols, hint)
				}
				list.filter(nil)
			}
		}
	}
}
