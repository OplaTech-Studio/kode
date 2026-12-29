package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// typedReads runs what an input does with the keys that arrive, one read each.
type typedReads func(t *testing.T, reads []string) string

// editorOn is an editor at a terminal where each of reads arrives by itself.
func editorOn(reads ...string) *Editor {
	return NewEditor(EditorOptions{
		In: &chunks{parts: reads}, Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{cols: 80, rows: 40},
		History: []HistoryEntry{{Text: "có"}, {Text: "ó"}},
	})
}

func prompterOn(reads ...string) *Prompter {
	return NewPrompter(PrompterOptions{Editor: editorOn(reads...), Out: io.Discard, Styles: NewStyles(true)})
}

// around puts the keys that open an input before reads, and those that end it after.
func around(before string, reads []string, after ...string) []string {
	return append(append([]string{before}, reads...), after...)
}

// eventsOf are the keys that the terminal's bytes are read as.
func eventsOf(t *testing.T, reads []string) []inputEvent {
	t.Helper()
	ed := editorOn(reads...)
	var evs []inputEvent
	for {
		ev, err := ed.readKey()
		if errors.Is(err, io.EOF) {
			return evs
		}
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
}

// smallInputs is every place in kode that takes typed text, with what it makes of it.
var smallInputs = map[string]typedReads{
	"the prompt": func(t *testing.T, reads []string) string {
		line, err := editorOn(append(reads, "\r")...).ReadLine(t.Context(), "> ")
		return orFail(t, line, err)
	},
	"the search of the history": func(t *testing.T, reads []string) string {
		line, err := editorOn(around("\x12", reads, "\r", "\r")...).ReadLine(t.Context(), "> ")
		return orFail(t, line, err)
	},
	"a line asked for": func(t *testing.T, reads []string) string {
		line, _, err := prompterOn(append(reads, "\r")...).AskLine(t.Context(), "Name", "")
		return orFail(t, line, err)
	},
	"a secret": func(t *testing.T, reads []string) string {
		line, _, err := editorOn(append(reads, "\r")...).ReadSecretLine(t.Context(), func() string { return "Key: " })
		return orFail(t, line, err)
	},
	"an answer in words": func(t *testing.T, reads []string) string {
		res, err := prompterOn(around("3", reads, "\r")...).AskUser(t.Context(), AskPrompt{Questions: []AskQuestion{
			{Question: "Which?", Options: []AskOption{{Label: "a"}, {Label: "b"}}},
		}})
		if err != nil || len(res.Answers) != 1 {
			t.Fatalf("AskUser = %+v, %v", res, err)
		}
		return res.Answers[0].Custom
	},
	"the note of a dialog": func(t *testing.T, reads []string) string {
		dec, err := prompterOn(around("6", reads, "\r")...).ViewArtifact(t.Context(), newFakeArtifact("plan", samplePlan), true)
		return orFail(t, dec.Reason, err)
	},
	"the filter of a list": func(t *testing.T, reads []string) string {
		items := []PickItem{{Label: "ó"}, {Label: "có"}}
		at, ok, err := prompterOn(append(reads, "\r")...).Pick(t.Context(), "Pick", items)
		if err != nil || !ok {
			t.Fatalf("Pick = %d, %v, %v", at, ok, err)
		}
		return items[at].Label
	},
	"the search of the memory graph": func(t *testing.T, reads []string) string {
		v := newTestGraphView(t, &fakeGraphSource{g: memoryFixture()}, MemoryGraphQuery{})
		for _, ev := range eventsOf(t, around("/", reads, "\r")) {
			v.handle(ev)
		}
		return v.search
	},
	"a comment": func(t *testing.T, reads []string) string {
		src := newFakeArtifact("doc", samplePlan)
		_, err := keys(newTestView(t, src, false, 80, 30), eventsOf(t, around("c", reads, "\r"))...)
		return orFail(t, src.snapshot()[0].Body, err)
	},
	"a comment that is edited": func(t *testing.T, reads []string) string {
		src := newFakeArtifact("doc", samplePlan)
		src.comments = []ArtifactComment{{ID: "a", Revision: 1, LineStart: 1, LineEnd: 1, Body: "x", Author: "user"}}
		_, err := keys(newTestView(t, src, false, 80, 30), eventsOf(t, append([]string{"\r", "e", "\x7f"}, append(reads, "\r")...))...)
		return orFail(t, src.snapshot()[0].Body, err)
	},
	"the reason of a rejection": func(t *testing.T, reads []string) string {
		v := newTestView(t, newFakeArtifact("plan", samplePlan), true, 80, 30)
		_, err := keys(v, eventsOf(t, around("r", reads, "\r"))...)
		return orFail(t, v.decision.Reason, err)
	},
}

func orFail(t *testing.T, text string, err error) string {
	t.Helper()
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	return text
}

// An input method for Vietnamese replaces letters that are typed already: it sends a
// backspace for each and the new ones. OpenKey types a blank that nobody sees before
// that, and one more backspace for it.
func TestAnInputMethodReplacesLettersInEveryInput(t *testing.T) {
	t.Parallel()
	const del = "\x7f"
	for name, reads := range map[string][]string{
		"only backspaces":        {"c", "o", del, "ó"},
		"a blank first":          {"c", "o", "\u202f", del, del, "ó"},
		"all of it in one read":  {"co\u202f" + del + del + "ó"},
		"a blank with a letter":  {"c", "o\u202f", del + del, "ó"},
		"a blank without width":  {"c", "o", "\u200b", del, del, "ó"},
		"a byte order mark":      {"c", "o", "\ufeff", del, del, "ó"},
		"as reports of the keys": {"c", "o", "\x1b[8239u", "\x1b[127u", "\x1b[127u", "ó"},
	} {
		for input, read := range smallInputs {
			t.Run(name+"/"+input, func(t *testing.T) {
				t.Parallel()
				if got := read(t, append([]string(nil), reads...)); got != "có" {
					t.Errorf("%q is read as %q, want %q", reads, got, "có")
				}
			})
		}
	}
}

// Nothing that cannot be seen stays when an input method takes no backspace for it.
func TestABlankThatCannotBeSeenIsASpace(t *testing.T) {
	t.Parallel()
	for input, read := range smallInputs {
		if strings.Contains(input, "search") || strings.Contains(input, "list") {
			continue // what they give back is what they found
		}
		if got := read(t, []string{"a", "\u202f", "b"}); got != "a b" {
			t.Errorf("%s: %q", input, got)
		}
	}
	// The name of a screenshot has one, and a path that lost it names no file.
	if evs := eventsOf(t, []string{"/tmp/9.31\u202fAM.png"}); len(evs) != 1 || evs[0].text != "/tmp/9.31\u202fAM.png" {
		t.Errorf("a path typed in one go is read as %+v", evs)
	}
}
