package ui

import (
	"strings"
	"testing"
	"time"
)

const (
	leftKey  = "\x1b[D"
	rightKey = "\x1b[C"
	newLine  = "\x1b[13;2u"
)

// The keys of a comment, as the terminal sends them, what they make of its text and
// where the box draws the caret.
func TestACommentIsEditedAtItsCaret(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 70) + " tail"
	for name, tc := range map[string]struct{ typed, want, row string }{
		"left":                         {"ac" + leftKey + "b", "abc", "│ ab_c"},
		"left at the start":            {"b" + leftKey + leftKey + "a", "ab", "│ a_b"},
		"right":                        {"ab" + leftKey + leftKey + rightKey + "x", "axb", "│ ax_b"},
		"right at the end":             {"a" + rightKey + "b", "ab", "│ ab_"},
		"home and end":                 {"b\x1b[Ha\x1b[Fc", "abc", "│ abc_"},
		"ctrl+a and ctrl+e":            {"b\x01a\x05c", "abc", "│ abc_"},
		"backspace before the caret":   {"axb" + leftKey + "\x7f", "ab", "│ a_b"},
		"delete":                       {"axb\x01" + rightKey + "\x1b[3~", "ab", "│ a_b"},
		"delete at the end":            {"ab\x1b[3~", "ab", "│ ab_"},
		"a word":                       {"one two  \x17x", "one x", "│ one x_"},
		"all before the caret":         {"one two" + leftKey + "\x15", "o", "│ _o"},
		"all behind the caret":         {"one two\x01" + rightKey + "\x0b", "o", "│ o_"},
		"left into the line before":    {"one" + newLine + "two\x01" + rightKey + "X", "oXne\ntwo", "│ oX_ne"},
		"left over a line break":       {"one" + newLine + leftKey + "X", "oneX", "│ oneX_"},
		"up":                           {"one" + newLine + "two" + up + "X", "oneX\ntwo", "│ oneX_"},
		"up into a shorter line":       {"a" + newLine + "long" + up + "X", "aX\nlong", "│ aX_"},
		"up, then down":                {"one" + newLine + "two" + leftKey + up + down + "X", "one\ntwXo", "│ twX_o"},
		"up in the first line":         {"one" + up + "X", "oneX", "│ oneX_"},
		"down in the last line":        {"one" + down + "X", "oneX", "│ oneX_"},
		"up in a line that is wrapped": {long + up + "X", "xxxxX" + long[4:], "│ xxxxX_x"},
		"an accent by itself":          {"o\u0301" + leftKey + "c", "co\u0301", "│ c_o\u0301"},
		"a letter with its accent":     {"co" + "\u0301" + "\x7f" + "ó", "có", "│ có_"},
		"what reorders or controls":    {"a\u202eb\u2066c\u200fd\u0085e", "abcde", "│ abcde_"},
		"blanks of a paste":            {pasteStartSeq + "a\u00a0b\u202fc\u200bd\te\x07\u202e" + pasteEndSeq, "a b cd e", "│ a b cd e_"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := newFakeArtifact("doc", samplePlan)
			v := newTestView(t, src, false, 80, 30)
			_, _ = keys(v, eventsOf(t, []string{"c", tc.typed})...)
			if box := rendered(v); !strings.Contains(box, tc.row) {
				t.Errorf("the box lacks %q:\n%s", tc.row, box)
			}
			_, _ = keys(v, key(keyEnter))
			if got := src.snapshot(); len(got) != 1 || got[0].Body != tc.want {
				t.Errorf("%q makes %+v, want %q", tc.typed, got, tc.want)
			}
		})
	}
}

// The box shows the line of the caret, also when the comment is longer than the box.
func TestALongCommentShowsWhereTheCaretIs(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("doc", samplePlan), false, 80, 30)
	_, _ = keys(v, eventsOf(t, []string{"c", strings.Join(strings.Split("abcdefghij", ""), newLine)})...)
	if box := rendered(v); !strings.Contains(box, "│ j_") || strings.Contains(box, "│ d\n") {
		t.Errorf("at the end:\n%s", box)
	}
	_, _ = keys(v, key(keyHome))
	if box := rendered(v); !strings.Contains(box, "│ _a") || strings.Contains(box, "│ g\n") {
		t.Errorf("at the start:\n%s", box)
	}
}

// In a comment on a plan that waits, ← moves the caret; it leaves the plan open only
// while nothing is being typed.
func TestTheLeftKeyStaysInACommentOnAPlan(t *testing.T) {
	t.Parallel()
	r, w := newFullscreenRig(t, 100, 24), &waits{}
	r.ed.onWait = w.onWait
	left := make(chan struct{}, 4)
	r.ed.onLeave, r.ed.leavesOpen = func() string { left <- struct{}{}; return "" }, true
	src := newFakeArtifact("plan", samplePlan)
	done := startView(t, r.p, r.ctx, src, true)
	r.waitScreen(t, "the viewer", shows("← leaves it for later"))
	r.settle(t) // a key from before it reads any would be of a message
	r.typeKeys(t, "cac"+leftKey+"b\r")
	r.waitScreen(t, "the comment", shows("comment saved"))
	if got := src.snapshot(); len(got) != 1 || got[0].Body != "abc" || len(left) != 0 {
		t.Fatalf("comments %+v, left %d times", got, len(left))
	}
	r.typeKeys(t, leftKey)
	select {
	case <-left:
	case <-time.After(3 * time.Second):
		t.Fatal("← does not leave the plan open any more")
	}
	r.typeKeys(t, "a\r")
	if res := waitView(t, done); res.err != nil || res.dec.Action != ArtifactApprove {
		t.Fatalf("ViewArtifact = %+v", res)
	}
}

// The note of a dialog and an answer in words have the same keys.
func TestOtherInputsHaveACaretToo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]string{
		"the note of a dialog": "tw" + leftKey + leftKey + "one \x05o", "an answer in words": "tw" + leftKey + leftKey + "one \x05o",
		"the reason of a rejection": "x one" + "\x01\x1b[3~\x1b[3~\x05 twoo\x7f", "a line asked for": "one three\x17two",
	} {
		if got := smallInputs[name](t, []string{tc}); got != "one two" {
			t.Errorf("%s: %q makes %q", name, tc, got)
		}
	}
}

// What is searched as it is typed takes pasted text and the keys that delete, as the box
// does: a paste into the search of the history once went into the message under it.
func TestASearchTakesPastesAndTheKeysThatDelete(t *testing.T) {
	t.Parallel()
	query := []rune("một ")
	for _, step := range []struct {
		ev   inputEvent
		want string
	}{
		{inputEvent{kind: keyPaste, text: "hai\tba\x1b\n"}, "một hai ba"},
		{inputEvent{kind: keyCtrlW}, "một hai "},
		{inputEvent{kind: keyBackspace}, "một hai"},
		{inputEvent{kind: keyCtrlU}, ""},
	} {
		if query = typedQuery(query, step.ev); string(query) != step.want {
			t.Errorf("%+v leaves %q, want %q", step.ev, string(query), step.want)
		}
	}

	r := newFullscreenRig(t, 80, 16)
	r.ed.mu.Lock()
	for _, line := range []string{"beta one", "alpha"} {
		r.ed.recordHistoryLocked(line, false, nil)
	}
	r.ed.mu.Unlock()
	r.typeKeys(t, "\x12"+pasteStartSeq+"beta"+pasteEndSeq)
	r.waitScreen(t, "what was pasted found", func(rows []string) bool { return shows("> beta one")(rows) && shows("search history: beta")(rows) })
}
