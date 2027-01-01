package ui

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestNoCompleteKeySequenceIsReadAsEsc(t *testing.T) {
	t.Parallel()

	want := map[string]keyKind{"\x1bOA": keyUp, "\x1bOB": keyDown, "\x1bOC": keyRight, "\x1bOD": keyLeft, "\x1bOH": keyHome, "\x1bOF": keyEnd, "\x1bOM": keyEnter}
	for final := byte(0x40); final <= 0x7e; final++ {
		for _, seq := range []string{"\x1bO" + string(final), "\x1b[15" + string(final)} {
			ed := NewEditor(EditorOptions{In: strings.NewReader(seq + "abc"), Out: io.Discard, Terminal: screenTTY{80, 24}})
			ev, err := ed.readKey()
			if kind, ok := want[seq]; err != nil || ev.kind == keyEscape || ok && ev.kind != kind {
				t.Errorf("%q is read as key %v (%v)", seq, ev.kind, err)
			}
		}
	}
	ed := NewEditor(EditorOptions{In: strings.NewReader("\x1bO"), Out: io.Discard, Terminal: screenTTY{80, 24}})
	if ev, err := ed.readKey(); err != nil || ev.kind != keyText || ev.text != "" {
		t.Errorf("Alt+O is read as %v (%v)", ev.kind, err)
	}
}

func TestPasteKeepsTextAfterABrokenEscapeSequence(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"title \x1b]0;abc\nline two\nline three": "title ]0;abc\nline two\nline three",
		"a\x1bệb":                                "aệb",
		"x \x1b[1\nnext":                         "x [1\nnext",
		"x \x1b[1ệ":                              "x [1ệ",
		"end \x1b":                               "end ",
		"\x1b\x1b[31mred":                        "red",
		"\x1b[1;31mred\x1b[0m":                   "red",
		"\x1b]0;title\aok":                       "ok",
		"\x1b]52;c;aGk=\x1b\\ok":                 "ok",
		"\x1b]8;;http://x\x1b[1mok":              "]8;;http://xok",
		"\x1b7saved":                             "saved",
		"a\x1b_Gf=100;aGk=\x1b\\b":               "ab",
		"a\x1bPq#0~~\x1b\\b\x1b^x\x1b\\c\x1bXx\x1b\\d": "abcd",
		"\x1bPlease go on": "Please go on",
	} {
		if got := sanitizeInputText(in, true); got != want {
			t.Errorf("%q is pasted as %q, want %q", in, got, want)
		}
	}
}

func TestLongAnswerPastedIntoAQuestionIsCut(t *testing.T) {
	t.Parallel()

	tab := &askTabState{}
	s := &askSession{tabs: []*askTabState{tab}, typing: true}
	_, _, _ = s.handleTypingEvent(inputEvent{kind: keyPaste, text: strings.Repeat("word ", 1000)})
	if n := len(tab.custom.String()); n != maxFieldBytes {
		t.Errorf("a pasted answer of 5000 bytes leaves %d bytes, want %d", n, maxFieldBytes)
	}
	if !strings.Contains(s.notice, "the rest was left out") {
		t.Error("nothing says that the answer was cut")
	}
}

func TestPlaceholderOfARecalledPasteKeepsItsText(t *testing.T) {
	t.Parallel()

	old, fresh := strings.Repeat("old line\n", 11)+"old end", strings.Repeat("new line\n", 11)+"new end"
	var saved []HistoryEntry
	ed := NewEditor(EditorOptions{
		In: strings.NewReader(pasteStartSeq + old + pasteEndSeq + "\r"), Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24},
		OnHistory: func(h HistoryEntry) { saved = append(saved, h) },
	})
	if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != old || len(saved) != 1 {
		t.Fatalf("first line = %q, %v, history %+v", line, err, saved)
	}
	// In the next session Up recalls the line, and another paste is added to it.
	next := NewEditor(EditorOptions{In: strings.NewReader("\x1b[A " + pasteStartSeq + fresh + pasteEndSeq + "\r"), Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}, History: saved})
	if line, err := next.ReadLine(t.Context(), "> "); err != nil || line != old+" "+fresh {
		t.Errorf("sent %q, %v", line, err)
	}
	// An image recalled without its data keeps its number, too.
	st := &editSession{editor: next, clusters: splitGraphemes("see [Image #1]")}
	st.attachImageLocked(llm.Image{})
	if st.images[0].placeholder != "[Image #2]" {
		t.Errorf("the new image is %s, like the recalled one", st.images[0].placeholder)
	}
}

// In classic mode the terminal marks no paste while a turn runs, so its lines
// wait in the box instead of being sent one by one.
func TestPasteDuringAClassicTurnWaitsInTheBox(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, during, then, want string
		bash                     bool
	}{
		{"several lines", "see this:\r!rm -rf build\rdone", "\r", "see this:\n!rm -rf build\ndone", false},
		{"ending in a line break", "one\rtwo\r", "x\r", "one\ntwo\nx", false},
		{"a command", "!rm -rf build\r", "x\r", "rm -rf build\nx", true},
		{"one message typed ahead", "go on\r", "", "go on", false},
		{"and as the terminal gives it then", "go on\n", "", "go on", false},
		{"several lines of that", "one\ntwo\n", "x\r", "one\ntwo\nx", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })
			ed := NewEditor(EditorOptions{In: pr, Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
			go func() { _, _ = io.WriteString(pw, "go\r") }()
			if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "go" {
				t.Fatalf("ReadLine = %q, %v", line, err)
			}
			go func() {
				_, _ = io.WriteString(pw, c.during)
				time.Sleep(6 * escTimeout)
				_, _ = io.WriteString(pw, c.then)
			}()
			time.Sleep(20 * time.Millisecond) // the turn
			line, err := ed.ReadLine(t.Context(), "> ")
			if err != nil || line != c.want || ed.TakeBash() != c.bash {
				t.Errorf("sent %q, %v; want %q", line, err, c.want)
			}
		})
	}
}

// What was typed while kode started is a message too, though Enter was \n then.
func TestAMessageTypedBeforeTheFirstPromptIsSent(t *testing.T) {
	t.Parallel()
	ed := NewEditor(EditorOptions{In: strings.NewReader("hello\nmore\r"), Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "hello" {
		t.Errorf("sent %q, %v", line, err)
	}
}

// What a terminal says of itself is not typed into the box. Its name goes to who asked.
func TestAnAnswerOfTheTerminalIsNoText(t *testing.T) {
	t.Parallel()
	var names []string
	in := "a\x1b_Gi=31;OK\x1b\\b\x1bP>|kitty(0.26.5)\x1b\\c\x1b]11;rgb:0/0/0\ad\x1bP1$r0m\x1b\\e\r"
	ed := NewEditor(EditorOptions{In: strings.NewReader(in), Out: io.Discard, Terminal: screenTTY{80, 24}, OnTerminal: func(name string) { names = append(names, name) }})
	if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "abcde" {
		t.Errorf("the box has %q (%v)", line, err)
	}
	if len(names) != 1 || names[0] != "kitty(0.26.5)" {
		t.Errorf("names = %q", names)
	}
	// However long an answer is, little of it is kept, and it ends where the terminal says.
	for _, filler := range []string{"x", "\x1b", "\x1bx\\"} {
		names = nil
		in := "a\x1bP>|kitty" + strings.Repeat(filler, 4*maxTerminalAnswer) + "x\x1b\\b\r"
		ed := NewEditor(EditorOptions{In: strings.NewReader(in), Out: io.Discard, Terminal: screenTTY{80, 24}, OnTerminal: func(name string) { names = append(names, name) }})
		if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != "ab" {
			t.Errorf("behind a long answer of %q the box has %q (%v)", filler, line, err)
		}
		if len(names) != 1 || !strings.HasPrefix(names[0], "kitty") || len(names[0]) > maxTerminalAnswer {
			t.Errorf("%d names from a long answer of %q, the first of %d bytes", len(names), filler, len(strings.Join(names, "")))
		}
	}
	// What was typed in one go after esc, or with Alt, loses no more than that key.
	for in, want := range map[string]string{
		"\x1bPlease fix the bug\r": "lease fix the bug", "\x1b]a\r": "a", "\x1b_name\r": "name", "\x1b^x\r": "x", "\x1bXy\r": "y", "\x1bP\r": "",
	} {
		ed := NewEditor(EditorOptions{In: strings.NewReader(in + "end\r"), Out: io.Discard, Terminal: screenTTY{80, 24}})
		line, err := ed.ReadLine(t.Context(), "> ")
		if want == "" {
			want = "end" // an empty box ignores enter
		}
		if err != nil || line != want {
			t.Errorf("%q gives %q (%v), want %q", in, line, err, want)
		}
	}
}
