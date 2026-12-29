package ui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A hint never cuts what a key does, and how to get out of a panel is the last to go.
func TestAHintKeepsWholePartsAndTheKeyThatLeaves(t *testing.T) {
	t.Parallel()
	parts := []string{"↑/↓ to navigate", "m set main", "s set strong", "f set fast", "b backup", "d remove", "/ filter", "enter select", "esc close"}
	for width := 16; width < 120; width++ {
		for most := 1; most <= 4; most++ {
			rows := hintRows(width, most, parts[0], parts...)
			if len(rows) > most {
				t.Fatalf("%d columns: %d rows of %d: %q", width, len(rows), most, rows)
			}
			var got []string
			for _, row := range rows {
				if visibleWidth(row) > width {
					t.Errorf("%q is wider than %d columns", row, width)
				}
				got = append(got, strings.Split(row, hintSep)...)
			}
			if !slices.Contains(got, "esc close") {
				t.Errorf("%d columns, %d rows: no way out in %q", width, most, rows)
			}
			for _, part := range got {
				if !slices.Contains(parts, part) && !slices.Contains(parts, strings.Replace(part, " ", " to ", 1)) {
					t.Errorf("%d columns, %d rows: %q is a piece of a part", width, most, part)
				}
			}
		}
	}
	if got := hintRows(27, 3, parts[0], parts...); strings.Join(got, "|") != "m set main · s set strong|f set fast · b backup|d remove · esc close" {
		t.Errorf("30 columns show %q", got)
	}
	if got := hintRows(27, 2, "", "type to filter", "enter to select", "esc to cancel"); strings.Join(got, "|") != "type to filter|enter select · esc cancel" {
		t.Errorf("fewer words come before fewer keys: %q", got)
	}
}

// A list has its title, the highlighted row and the way out in any window, and tells under
// itself what the highlighted row has no room for.
func TestAPickerFitsNarrowAndShortWindows(t *testing.T) {
	t.Parallel()
	keys := []PickKey{{Key: 'm', Label: "set main"}, {Key: 'd', Label: "remove"}}
	var items []PickItem
	for i := range 12 {
		items = append(items, PickItem{Label: fmt.Sprintf("model-%d", i), Note: "main · local-test · 128k context · $0.1/$0.35 per 1M", Keys: keys})
	}
	for _, cols := range []int{30, 40, 60, 80, 100} {
		for _, termRows := range []int{10, 12, 15, 30} {
			for _, at := range []int{0, 5, 11} {
				list := newPickList(items)
				list.cursor = at
				rows := pickerLines(NewStyles(true), "Select a model", list, cols, termRows)
				text := strings.Join(rows, "\n")
				if len(rows) >= termRows || !strings.Contains(rows[1], "Select a model") {
					t.Errorf("%dx%d: %d rows:\n%s", cols, termRows, len(rows), text)
				}
				for _, want := range []string{fmt.Sprintf("› model-%d ", at), "d remove", "esc close"} {
					if !strings.Contains(text, want) {
						t.Errorf("%dx%d: no %q in\n%s", cols, termRows, want, text)
					}
				}
				if termRows > 12 && !strings.Contains(strings.Join(strings.Fields(text), " "), "$0.1/$0.35 per 1M") {
					t.Errorf("%dx%d: the price cannot be read:\n%s", cols, termRows, text)
				}
			}
		}
	}
}
