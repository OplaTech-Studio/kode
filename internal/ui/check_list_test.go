package ui

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func checkItems() []CheckItem {
	return []CheckItem{
		{Name: "Skills", Heading: true}, {Name: "deploy", About: "Ships it", CanMark: true}, {Name: "tidy", About: "Tidies up", CanMark: true},
		{Name: "taken", About: "kode has it", CanMark: true, Closed: true}, {Name: "Servers", Heading: true}, {Name: "notes", About: "npx notes"},
	}
}

var checkTexts = CheckTexts{Title: func(items []CheckItem) string {
	n := 0
	for _, it := range items {
		if it.Chosen {
			n++
		}
	}
	return "Import · " + strconv.Itoa(n) + " chosen"
}, Mark: "tells the model", MarkedNote: "told"}

func TestCheckListKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, keys, want string }{ // want: the chosen ones, with a + when marked
		{"nothing", "\r", ""},
		{"the cursor begins below the heading", " \r", "deploy"},
		{"space takes back", "  \r", ""},
		{"down goes past a heading", "\x1b[B\x1b[B\x1b[B \r", "notes"},
		{"up goes around", "\x1b[A \r", "notes"},
		{"a mark chooses, too", "\t\r", "deploy+"},
		{"a mark goes with the choice", "\t \r", ""},
		{"no mark for what has none", "\x1b[A\t\r", ""},
		{"a closed row stays closed", "\x1b[B\x1b[B \t\r", ""},
		{"all", "\x01\r", "deploy tidy notes"},
		{"all and none", "\x01\x01\r", ""},
		{"letters filter, and all is what shows", "tid\x01\r", "tidy"},
		{"what was chosen before a filter stays", " tid \r", "deploy tidy"},
		{"a filter without a match", "zzz \x01\t\r", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 90, 24)
			items := checkItems()
			done := make(chan bool, 1)
			go func() {
				ok, err := r.p.PickMany(r.ctx, items, checkTexts)
				done <- ok && err == nil
			}()
			r.waitScreen(t, "the list", shows("Import · 0 chosen"))
			if !decide(t, r, tc.keys, done) {
				t.Fatal("the list was left")
			}
			var got []string
			for _, it := range items {
				if it.Chosen {
					got = append(got, it.Name+map[bool]string{true: "+"}[it.Marked])
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("chosen %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckListShowsWhatIsChosen(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 24)
	done := make(chan bool, 1)
	go func() {
		ok, _ := r.p.PickMany(r.ctx, checkItems(), checkTexts)
		done <- ok
	}()
	r.waitScreen(t, "the list", shows("Import · 0 chosen"))
	r.typeKeys(t, " \x1b[B\t")
	rows := r.waitScreen(t, "the choice", shows("Import · 2 chosen"))
	for _, want := range []string{"[x] deploy", "[x] tidy", "told · Tidies up", " -  taken", "[ ] notes", "space chooses", "ctrl+a all or none", "esc to"} {
		if !slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, want) }) {
			t.Errorf("does not show %q:\n%s", want, strings.Join(rows, "\n"))
		}
	}
	// A heading without a row below it goes, too.
	r.typeKeys(t, "notes")
	rows = r.waitScreen(t, "the filter", shows("filter: notes"))
	if all := strings.Join(rows, "\n"); strings.Contains(all, "Skills") || !strings.Contains(all, "Servers") {
		t.Errorf("filtered:\n%s", all)
	}
	if decide(t, r, "\x1b", done) {
		t.Error("esc counts as enter")
	}
}
