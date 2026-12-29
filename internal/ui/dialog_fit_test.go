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
		notes:    []string{`Asking because: "python3" may change something, and no rule allows it yet`},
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
