package ui

import (
	"strings"
	"testing"
)

// Whatever the window, a dialog says what it asks about, what can be answered and which
// key refuses, and the answer under the cursor can be read to its end.
func TestADialogKeepsItsTitleAndAnswersInAShortWindow(t *testing.T) {
	t.Parallel()
	styles := NewStyles(true)
	d := &approvalDialog{
		title: "Bash command",
		body: func(width int) []string {
			return commandRows("python3 train.py --epochs 10 --rate 0.01\nls", width, styles)
		},
		notes:    []string{`Asking because: "python3" may change something, and it is not allowed yet`},
		question: "Do you want to proceed?",
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			{label: "Yes, and don't ask again for commands starting with `python3` in this project", choice: ChoiceYes},
			{label: "No, and tell kode what to do differently", choice: ChoiceNo, feedback: true},
		},
	}
	for _, cols := range []int{30, 40, 60, 80, 100} {
		for _, termRows := range []int{10, 12, 15, 30} {
			for cursor := range d.options {
				checkTightDialog(t, d, cols, termRows, cursor)
			}
			rows, _, _ := d.lines(styles, cols, termRows, &dialogState{typing: true})
			if box := strings.Join(rows, "\n"); len(rows) > termRows || !strings.Contains(box, "Bash command") || !strings.Contains(box, "esc to decline") {
				t.Errorf("%dx%d, typing a note:\n%s", cols, termRows, box)
			}
		}
	}
}

// What a lasting permission covers stands at the end of its answer: that is to be read
// even in the smallest window, before the reasons and again after v, which leads back.
func TestATightDialogShowsWhatAPermissionCovers(t *testing.T) {
	t.Parallel()
	styles := NewStyles(true)
	d := &approvalDialog{
		title:    "Bash command",
		body:     func(width int) []string { return commandRows("ls -la && sleep 2", width, styles) },
		notes:    []string{`Asking because: "sleep" may change something, and it is not allowed yet`},
		question: "Do you want to proceed?",
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			{label: "Yes, and don't ask again for `sleep` commands in this project", choice: ChoiceYes},
			{label: "No, and tell kode what to do differently", choice: ChoiceNo, feedback: true},
		},
	}
	show := func(cols, rows int, st *dialogState) (string, int) {
		lines, hidden, next := d.lines(styles, cols, rows, st)
		if hidden == 0 {
			t.Errorf("%dx%d: v would do nothing", cols, rows)
		}
		return strings.Join(strings.Fields(strings.ReplaceAll(strings.Join(lines, "\n"), "|", " ")), " "), next
	}
	for _, size := range [][2]int{{30, 10}, {40, 12}} {
		first, next := show(size[0], size[1], &dialogState{})
		if !strings.Contains(first, "`sleep` commands in this project") || strings.Contains(first, "line 1 of") {
			t.Errorf("%v: %s", size, first)
		}
		if size[0] == 30 {
			continue // the reasons take more than one page there
		}
		if whole, last := show(size[0], size[1], &dialogState{viewed: true, from: next}); last != 0 ||
			!strings.Contains(whole, "it is not allowed yet") || !strings.Contains(whole, "`sleep` commands in this project") || !strings.Contains(whole, "(v to go back)") {
			t.Errorf("%v after v: %s", size, whole)
		}
	}
}

func checkTightDialog(t *testing.T, d *approvalDialog, cols, termRows, cursor int) {
	t.Helper()
	st := &dialogState{cursor: cursor}
	rows, hidden, next := d.lines(NewStyles(true), cols, termRows, st)
	box := strings.Join(rows, "\n")
	if len(rows) > termRows || !strings.HasPrefix(rows[0], "+--") || !strings.HasPrefix(rows[len(rows)-1], "+--") {
		t.Errorf("%dx%d: a box of %d rows:\n%s", cols, termRows, len(rows), box)
	}
	for _, row := range rows {
		if visibleWidth(row) >= cols {
			t.Errorf("%dx%d: %q is wider than the window", cols, termRows, row)
		}
	}
	words := strings.Join(strings.Fields(strings.ReplaceAll(box, "|", " ")), " ")
	for _, want := range []string{"Bash command", "1. Yes", "2. Yes, and", "3. No, and", "(esc)", d.options[cursor].label} {
		if !strings.Contains(words, want) {
			t.Errorf("%dx%d, on answer %d: no %q in\n%s", cols, termRows, cursor+1, want, box)
		}
	}
	if hidden == 0 {
		return
	}
	if !strings.Contains(box, "(v") {
		t.Errorf("%dx%d: nothing tells of %d hidden rows:\n%s", cols, termRows, hidden, box)
	}
	seen := box
	for st.cursor = d.start; hidden > 0 && !strings.Contains(seen, "Asking because"); { // v goes through all of it
		st.from, st.viewed = next, true
		if rows, hidden, next = d.lines(NewStyles(true), cols, termRows, st); len(rows) > termRows || next == 0 {
			seen += strings.Join(rows, "\n")
			break
		}
		seen += strings.Join(rows, "\n")
	}
	if !strings.Contains(seen, "Asking because") {
		t.Errorf("%dx%d: v never shows why kode asks:\n%s", cols, termRows, seen)
	}
}
