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
				if hint := stripSGR(rows[len(rows)-1]); !strings.Contains(hint, "esc c") && !strings.Contains(hint, "esc to c") {
					t.Errorf("%s at %d columns the hint is %q", name, cols, hint)
				}
				list.filter(nil)
			}
		}
	}
}

// A paste goes into the filter also where letters are keys of a row, and the "/" that
// opens the filter is no part of it.
func TestAPasteIntoAListWithKeysOfItsOwnFilters(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]int{"/": 2, "/beta": 1, "d": 0} {
		l := newPickList([]PickItem{{Label: "beta", Keys: []PickKey{{Key: 'd', Label: "remove"}}}, {Label: "one"}})
		if _, chosen := l.press(inputEvent{kind: keyPaste, text: text}); chosen || !l.filtering || len(l.view) != want {
			t.Errorf("%q: chosen %v, filtering %v, %d rows, want %d", text, chosen, l.filtering, len(l.view), want)
		}
	}
}

func TestAListIsFilteredWithoutAccents(t *testing.T) {
	items := []PickItem{{Label: "sửa lỗi đăng nhập"}, {Label: "phiên về kim cương", Detail: "hôm qua"}, {Label: "sua loi khac"}}
	for query, want := range map[string][]int{"": {0, 1, 2}, "dang nhap": {0}, "SUA": {0, 2}, "Kim Cương": {1}, "hom qua": {1}, "sửa": {0, 2}, "zebra": {}} {
		if got := filterPickItems(items, query); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
	}
}
