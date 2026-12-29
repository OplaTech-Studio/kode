package ui

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Each case types keys into the box as the terminal sends them, with Enter at the end.
func TestKeysActOnWordsAndLines(t *testing.T) {
	t.Parallel()
	const (
		left, right = "\x1bb", "\x1bf" // Option with an arrow
		up, down    = "\x1b[A", "\x1b[B"
		line        = "\x1b\r"
	)
	three := "one two" + line + "three" + line + "four"
	const three0 = "one two\nthree\nfour"
	for name, tc := range map[string]struct{ keys, want string }{
		"option and left":                {"fix the bug" + left + "big ", "fix the big bug"},
		"option and right":               {"fix the bug\x01" + right + right + " big", "fix the big bug"},
		"option and backspace":           {"fix the bug\x1b\x7fcar", "fix the car"},
		"option and backspace, reported": {"fix the bug\x1b[127;3ucar", "fix the car"},
		"option and an arrow, reported":  {"fix the bug\x1b[1;3Dbig ", "fix the big bug"},
		"control and an arrow":           {"fix the bug\x1b[1;5D\x1b[1;5Dred \x1b[1;5C!", "fix red the! bug"},
		"escape and an arrow, together":  {"fix the bug\x1b\x1b[Dbig \x1b\x1b[C!", "fix the big bug!"},
		"option and backspace, as ^H":    {"fix the bug\x1b\x08car", "fix the car"},
		"ctrl+y after ctrl+c in bash":    {"!ls -la\x03\x19 -h", "ls -la -h"},
		"option and another letter":      {"fix\x1bp it", "fix it"},
		"shift and an arrow":             {"fix\x1b[1;2D it", "fix it"},

		"option and delete":            {"fix the old bug\x1bb\x1bb\x1bd\x1b[C", "fix the  bug"},
		"control and delete":           {three + "\x01\x1b[3;5~\x1b[3;3~ten", "one two\nthree\nten"},
		"undo what ctrl+u took":        {three + "\x15\x1f", three0},
		"undo what came at once":       {"fix the bug\x1fgo", "go"},
		"undo a paste":                 {"see \x1b[200~" + strings.Repeat("a\n", 20) + "b\x1b[201~\x1f!", "see !"},
		"undo a row of backspaces":     {"fix it\x7f\x7f\x7f\x7f\x1f", "fix it"},
		"undo in an empty box":         {"\x1f\x1fok", "ok"},
		"undo keeps to where it was":   {"one two\x01\x1bd\x1f!", "!one two"},
		"undo, reported":               {"one two\x15\x1b[122;9u\x17\x1b[47;5u", "one two"},
		"undo of what an input method": {"vie\x7f\x7fie\xcc\x82\x1f", "vie"},
		"cmd and backspace, reported":  {three + "\x1b[127;9ufive", "one two\nthree\nfive"},
		"cmd and an arrow, reported":   {three + "\x1b[1;9D- \x1b[1;9C!", "one two\nthree\n- four!"},
		"ctrl+u in the last line":      {three + "\x15five", "one two\nthree\nfive"},
		"ctrl+u twice":                 {three + "\x15\x15!", "one two\nthree!"},
		"ctrl+k in the first line":     {three + up + up + "\x0b", "one \nthree\nfour"},
		"ctrl+k at the end of a line":  {three + up + "\x05\x0b", "one two\nthreefour"},
		"start of the line":            {three + "\x01- ", "one two\nthree\n- four"},
		"end of the line":              {three + "\x01" + up + "\x05!", "one two\nthree!\nfour"},
		"up and down":                  {three + up + "X" + down + "Y", "one two\nthreXe\nfourY"},

		"ctrl+y after ctrl+u":       {"one two\x15three \x19", "three one two"},
		"ctrl+y after ctrl+w":       {"one two\x17\x01\x19 ", "two one "},
		"ctrl+y after ctrl+c":       {three + "\x03\x19!", "one two\nthree\nfour!"},
		"ctrl+y with nothing taken": {"one\x19", "one"},
		"ctrl+y brings a paste":     {"\x1b[200~" + strings.Repeat("a\n", 20) + "b\x1b[201~\x03\x19", strings.Repeat("a\n", 20) + "b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ed := NewEditor(EditorOptions{In: strings.NewReader(tc.keys + "\r"), Out: io.Discard, Terminal: screenTTY{80, 24}})
			if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != tc.want {
				t.Errorf("%q gives %q (%v), want %q", tc.keys, got, err, tc.want)
			}
		})
	}
}

// While one types, a word is a step.
func TestUndoGoesBackByWords(t *testing.T) {
	t.Parallel()
	for keys, want := range map[string]string{"fix the bug\x1f": "fix the ", "fix the bug\x1f\x1f": "fix ", "a\x7fb c\x1f": "b "} {
		in := iotest.OneByteReader(strings.NewReader(keys + "\r"))
		ed := NewEditor(EditorOptions{In: in, Out: io.Discard, Terminal: screenTTY{80, 24}})
		if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != want {
			t.Errorf("%q gives %q (%v), want %q", keys, got, err, want)
		}
	}
}

// The word that ends most programs in a terminal is no message for the model.
func TestExitAloneLeaves(t *testing.T) {
	t.Parallel()
	for typed, want := range map[string]string{"exit": "/quit", " Quit ": "/quit", "exit the loop early": "exit the loop early", "!exit": "exit" /* for the shell */} {
		ed := NewEditor(EditorOptions{In: strings.NewReader(typed + "\r"), Out: io.Discard, Terminal: screenTTY{80, 24}, Commands: func() []SlashItem { return []SlashItem{{Name: "quit"}} }})
		if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != want {
			t.Errorf("%q sends %q (%v), want %q", typed, got, err, want)
		}
	}
}

// Above the first line and below the last one is the history, and a line that is
// wrapped has rows of its own.
func TestUpLeavesTheTextAtItsFirstRow(t *testing.T) {
	t.Parallel()
	const up, down = "\x1b[A", "\x1b[B"
	long := strings.Repeat("word ", 20) + "end"
	for keys, want := range map[string]string{
		"a\x1b\rb" + up + up:             "sent",
		"a\x1b\rb" + up + up + down:      "a\nb",
		long + up + "!":                  "",
		long + up + up + up + down + ".": long + ".",
	} {
		ed := NewEditor(EditorOptions{In: strings.NewReader("sent\r" + keys + "\r"), Out: io.Discard, Terminal: screenTTY{50, 24}})
		if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
			t.Fatal(err)
		}
		got, err := ed.ReadLine(context.Background(), "> ")
		if want == "" { // in the middle of the text
			if want = got; !strings.Contains(got, "!") || strings.HasSuffix(got, "!") || len(got) != len(long)+1 {
				want = "the text with a mark in its first row"
			}
		}
		if err != nil || got != want {
			t.Errorf("%q gives %q (%v), want %q", keys, got, err, want)
		}
	}
}

// A message that comes back does not take the place of the one that is being written.
func TestADraftLeavesWhatIsTyped(t *testing.T) {
	t.Parallel()
	pic := llm.Image{MediaType: "image/png", Data: []byte("p")}
	ed := NewEditor(EditorOptions{In: strings.NewReader("\r\x19\r"), Out: io.Discard, Terminal: screenTTY{80, 24}})
	ed.SetDraft("next one", nil)
	ed.SetDraft("[Image #1] what is this?", []llm.Image{pic})
	line, err := ed.ReadLine(t.Context(), "> ")
	if got := ed.TakeImages(); err != nil || line != "next one" || len(got) != 0 {
		t.Errorf("sent %q with %d pictures (%v)", line, len(got), err)
	}
	line, err = ed.ReadLine(t.Context(), "> ")
	if got := ed.TakeImages(); err != nil || line != "[Image #1] what is this?" || len(got) != 1 {
		t.Errorf("ctrl+y brings %q with %d pictures (%v)", line, len(got), err)
	}
}
