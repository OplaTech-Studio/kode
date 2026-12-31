package ui_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeTTY struct {
	cols atomic.Int32
	rows atomic.Int32
	// unread stands for bytes waiting in the OS terminal input queue.
	unread atomic.Int32
}

func newFakeTTY(cols, rows int) *fakeTTY {
	f := &fakeTTY{}
	f.cols.Store(int32(cols))
	f.rows.Store(int32(rows))
	return f
}

func (f *fakeTTY) IsTerminal() bool         { return true }
func (f *fakeTTY) MakeRaw() (func(), error) { return func() {}, nil }
func (f *fakeTTY) Size() (cols, rows int, err error) {
	return int(f.cols.Load()), int(f.rows.Load()), nil
}
func (f *fakeTTY) FlushInput() int { return int(f.unread.Swap(0)) }

func TestEditorGraphemeClustersAndWideCharacters(t *testing.T) {
	t.Parallel()

	// Decomposed Vietnamese "ớ" = "o" + U+031B (horn) + U+0301 (acute), followed by wide CJK "漢" (2 cells).
	// One Backspace (\x7f) after "漢" deletes "漢"; one more Backspace must delete the entire "o\u031b\u0301" cluster!
	input := "ta" + "o\u031b\u0301" + "漢" + "\x7f\x7f" + "ốt\r"
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(input),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(80, 24),
	})

	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	if line != "taốt" {
		t.Errorf("ReadLine = %q, want %q (one backspace must remove full combining grapheme cluster)", line, "taốt")
	}
}

func TestEditorBracketedPastePreservesNewlinesAndStripsControls(t *testing.T) {
	t.Parallel()

	// Pasted block contains CRLF newlines and an embedded ESC sequence, then Enter submits.
	pasted := "\x1b[200~func main() {\r\n\tfmt.Println(\"ok\x1b]52;c;bad\x07\")\r\n}\x1b[201~\r"
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(pasted),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(80, 24),
	})

	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("ReadLine bracketed paste: %v", err)
	}
	if strings.ContainsRune(line, '\x1b') || strings.ContainsRune(line, '\x07') {
		t.Fatalf("control chars survived bracketed paste: %q", line)
	}
	want := "func main() {\n\tfmt.Println(\"ok\")\n}"
	if line != want {
		t.Errorf("pasted = %q, want %q", line, want)
	}
}

func TestEditorSlashMenuAutocompleteAndHistory(t *testing.T) {
	t.Parallel()

	commands := func() []ui.SlashItem {
		return []ui.SlashItem{
			{Name: "clear", Description: "Clear conversation"},
			{Name: "cost", Description: "Show session token usage"},
			{Name: "doctor", Description: "Run diagnostics"},
			{Name: "model", ArgHint: "<name>", Description: "Show or switch model"},
		}
	}

	// Turn 1: type "/co" (only /cost matches), Tab completes "/cost ", Enter submits.
	// Turn 2: type "/mo", press Tab (has ArgHint -> completes "/model "), type "gpt-4.1", Enter submits.
	// Turn 3: type "draft", press Up twice -> "/cost", press Down twice -> back to "draft", Enter submits.
	script := "/co\t\r" +
		"/mo\tgpt-4.1\r" +
		"draft\x1b[A\x1b[A\x1b[B\x1b[B\r"

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(script),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(80, 24),
		Commands: commands,
	})

	got1, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if got1 != "/cost " {
		t.Errorf("turn 1 = %q, want \"/cost \" (Tab completes with a trailing space)", got1)
	}

	got2, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if got2 != "/model gpt-4.1" {
		t.Errorf("turn 2 = %q, want '/model gpt-4.1'", got2)
	}

	got3, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if got3 != "draft" {
		t.Errorf("turn 3 = %q, want 'draft' restored from history navigation", got3)
	}
}

func TestEditorResizeCtrlCAndCtrlD(t *testing.T) {
	t.Parallel()

	t.Run("Ctrl+D on empty buffer returns io.EOF", func(t *testing.T) {
		t.Parallel()
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("\x04"),
			Out:      &bytes.Buffer{},
			Styles:   ui.NewStyles(false),
			Terminal: newFakeTTY(80, 24),
		})
		_, err := ed.ReadLine(context.Background(), "> ")
		if !errors.Is(err, io.EOF) {
			t.Fatalf("expected io.EOF on Ctrl+D, got %v", err)
		}
	})

	t.Run("Ctrl+C clears non-empty draft and resize redraws cleanly", func(t *testing.T) {
		t.Parallel()
		tty := newFakeTTY(40, 20)
		resizeCh := make(chan struct{}, 1)
		tty.cols.Store(20)
		resizeCh <- struct{}{}

		// Type "discard-me", press Ctrl+C (\x03) -> clears draft, then type "kept" + Enter.
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("discard-me\x03kept\r"),
			Out:      &bytes.Buffer{},
			Styles:   ui.NewStyles(false),
			Terminal: tty,
			ResizeCh: resizeCh,
		})
		got, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("ReadLine: %v", err)
		}
		if got != "kept" {
			t.Errorf("got %q, want 'kept'", got)
		}
	})
}

func TestEditorPasteOverLimitStillFindsEndMarker(t *testing.T) {
	t.Parallel()

	// Past the 1 MiB cap the buffer stopped growing, so the end marker was never
	// seen and every later key, Enter and Ctrl+C included, became paste body.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ed := ui.NewEditor(ui.EditorOptions{In: pr, Out: io.Discard, Terminal: newFakeTTY(80, 24)})
	go func() {
		_, _ = io.WriteString(pw, "\x1b[200~"+strings.Repeat("a", (1<<20)+100)+"\x1b[201~\r")
	}()

	done := make(chan string, 1)
	go func() {
		line, _ := ed.ReadLine(context.Background(), "> ")
		done <- line
	}()
	select {
	case line := <-done:
		if len(line) != 1<<20 || strings.Contains(line, "[201~") {
			t.Errorf("len(line) = %d, want the paste capped at 1 MiB without the end marker", len(line))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ReadLine still blocked: the end marker and Enter were swallowed")
	}
}

func TestEditorReturnsWhenContextCanceledWhileWaitingForInput(t *testing.T) {
	t.Parallel()

	// SIGTERM cancels the context; a read blocked on the terminal must not keep
	// kode alive until the next key press.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ed := ui.NewEditor(ui.EditorOptions{In: pr, Out: io.Discard, Terminal: newFakeTTY(80, 24)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ed.ReadLine(ctx, "> ")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("ReadLine error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadLine still blocked after the context was canceled")
	}

	// Input typed later still reaches the next ReadLine.
	go func() { _, _ = io.WriteString(pw, "next\r") }()
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "next" {
		t.Errorf("next ReadLine = %q, %v; want \"next\"", line, err)
	}
}

func TestEditorCollapsesLongPasteAndExpandsOnSubmit(t *testing.T) {
	t.Parallel()

	var lines []string
	for i := range 50 {
		lines = append(lines, fmt.Sprintf("line %02d", i))
	}
	content := strings.Join(lines, "\n")
	// Paste, type a question after it, submit; then recall it from history.
	input := "\x1b[200~" + content + "\x1b[201~" + " why?\r" + "\x1b[A\r"
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(input), Out: &out, Terminal: newFakeTTY(80, 24)})

	first, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	if first != content+" why?" {
		t.Errorf("submitted = %q..., want the full paste followed by the typed text", first[:min(40, len(first))])
	}
	if !strings.Contains(out.String(), "[Pasted text #1 +50 lines]") || strings.Contains(out.String(), "line 40") {
		t.Errorf("terminal output should show a placeholder instead of the pasted lines, got %q", out.String())
	}

	recalled, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || recalled != first {
		t.Errorf("history recall = %d bytes, %v; want the same expanded text", len(recalled), err)
	}
}

// One long line is no "1 lines", and its length says more.
func TestAPasteOfOneLineIsCountedInCharacters(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader("\x1b[200~" + strings.Repeat("ấ", 3000) + "\x1b[201~\r"), Out: &out, Terminal: newFakeTTY(80, 24)})
	if line, err := ed.ReadLine(t.Context(), "> "); err != nil || line != strings.Repeat("ấ", 3000) || !strings.Contains(out.String(), "[Pasted text #1 +3000 characters]") {
		t.Errorf("%d bytes, %v, shown as %q", len(line), err, out.String())
	}
}

func TestEditorDoesNotExpandForgedPastePlaceholder(t *testing.T) {
	t.Parallel()

	// After a real paste #1, text that merely reads "[Pasted text #1 +50 lines]"
	// (typed, or copied from a web page) must not pull the earlier paste, which
	// may hold a secret, into a new message.
	secret := strings.Repeat("SECRET-LINE\n", 50)
	input := "\x1b[200~" + secret + "\x1b[201~\r" + "[Pasted text #1 +50 lines]\r"
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24)})

	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatalf("first ReadLine: %v", err)
	}
	forged, err := ed.ReadLine(context.Background(), "> ")
	if err != nil {
		t.Fatalf("second ReadLine: %v", err)
	}
	if strings.Contains(forged, "SECRET") {
		t.Errorf("typed placeholder expanded to the earlier paste: %q...", forged[:min(40, len(forged))])
	}
}

func TestEditorKeepsShortPasteInline(t *testing.T) {
	t.Parallel()

	// Below 8 lines and 2 KiB the paste stays visible and editable in place.
	content := "a\nb\nc\nd\ne\nf\ng"
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader("\x1b[200~" + content + "\x1b[201~\r"), Out: &out, Terminal: newFakeTTY(80, 24)})
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != content {
		t.Fatalf("ReadLine = %q, %v; want %q", line, err, content)
	}
	if strings.Contains(out.String(), "[Pasted text") {
		t.Errorf("a 7-line paste was collapsed: %q", out.String())
	}
}

func TestEditorShowsModeStatusAndTintsPrompt(t *testing.T) {
	t.Parallel()

	for _, noColor := range []bool{false, true} {
		t.Run(fmt.Sprintf("noColor=%v", noColor), func(t *testing.T) {
			t.Parallel()
			accept := false
			var out bytes.Buffer
			ed := ui.NewEditor(ui.EditorOptions{
				In:       strings.NewReader("\x1b[Zhi\r"),
				Out:      &out,
				Styles:   ui.NewStyles(noColor),
				Terminal: newFakeTTY(80, 24),
				OnShiftTab: func() string {
					accept = true
					return "[acceptEdits] > "
				},
				Status: func() (string, ui.Tone) {
					if accept {
						return "⏵⏵ accept edits on (shift+tab to cycle)", ui.ToneAccept
					}
					return "", ui.ToneNormal
				},
			})
			if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != "hi" {
				t.Fatalf("ReadLine = (%q, %v)", got, err)
			}
			rendered := out.String()
			if !strings.Contains(rendered, "accept edits on (shift+tab to cycle)") {
				t.Errorf("Shift+Tab did not show the mode status:\n%q", rendered)
			}
			tinted := strings.Contains(rendered, "\x1b[35m[acceptEdits] > ")
			if tinted == noColor {
				t.Errorf("prompt tint = %v with noColor=%v:\n%q", tinted, noColor, rendered)
			}
			if noColor && strings.Contains(rendered, "\x1b[3") {
				t.Errorf("NO_COLOR output has color codes:\n%q", rendered)
			}
			final := rendered[strings.LastIndex(rendered, "\x1b[J"):]
			if strings.Contains(final, "accept edits on") {
				t.Errorf("status line left in the transcript after submit:\n%q", final)
			}
		})
	}
}

// countingReader records how many bytes were taken from the underlying source.
type countingReader struct {
	r     io.Reader
	taken atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.taken.Add(int64(n))
	return n, err
}

func TestEditorDoesNotReadAheadBetweenReads(t *testing.T) {
	t.Parallel()

	// Keys typed while nothing is reading must stay in the terminal's own queue,
	// where an approval prompt can flush them; reading ahead would move them
	// into kode's buffers where a flush can race with the reader.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	src := &countingReader{r: pr}
	ed := ui.NewEditor(ui.EditorOptions{In: src, Out: io.Discard, Terminal: newFakeTTY(80, 24)})

	go func() { _, _ = io.WriteString(pw, "a\r") }()
	if line, err := ed.ReadLine(context.Background(), "> "); err != nil || line != "a" {
		t.Fatalf("ReadLine = %q, %v", line, err)
	}
	before := src.taken.Load()

	go func() { _, _ = io.WriteString(pw, "y") }()
	time.Sleep(100 * time.Millisecond)
	if got := src.taken.Load(); got != before {
		t.Fatalf("editor read %d bytes ahead while nothing was reading", got-before)
	}
}

func TestEditorPrintsNoPromptWhenInputIsNotATerminal(t *testing.T) {
	t.Parallel()

	// Piped input ("printf '/doctor\n' | kode") is a script, not a person: a
	// prompt would only end up mixed into the output.
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader("/doctor\n"), Out: &out, Terminal: nonTTY{}})
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "/doctor" {
		t.Fatalf("ReadLine = %q, %v", line, err)
	}
	if out.Len() != 0 {
		t.Errorf("output = %q, want nothing for piped input", out.String())
	}
}

func TestEditorDrawsPetAboveThePromptAndClearsItOnSubmit(t *testing.T) {
	t.Parallel()

	const color = "\x1b[38;2;"
	run := func(cols int) string {
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("hi\r"),
			Out:      &out,
			Terminal: newFakeTTY(cols, 24),
			Pet:      ui.NewAxolotlPet(ui.NewStyles(false)),
		})
		if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
			t.Fatalf("ReadLine: %v", err)
		}
		return out.String()
	}

	wide := run(100)
	frames := strings.Split(wide, "\r\x1b[J")
	if !strings.Contains(frames[1], color) {
		t.Errorf("first frame has no pet at 100 columns: %q", frames[1])
	}
	// The submitted line must not leave the pet in the scrollback.
	if last := frames[len(frames)-1]; strings.Contains(last, color) {
		t.Errorf("final frame after submit still draws the pet: %q", last)
	}
	if narrow := run(50); strings.Contains(narrow, color) {
		t.Error("pet drawn in a 50-column terminal, want it hidden below 60")
	}
}

func TestEditorFramesTheInputWithRulesAndClearsThemOnSubmit(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader("hi\r"),
		Out:      &out,
		Terminal: newFakeTTY(80, 24),
		Status:   func() (string, ui.Tone) { return "⏵⏵ accept edits on (shift+tab to cycle)", ui.ToneNormal },
	})
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	frames := strings.Split(out.String(), "\r\x1b[J")
	first := frames[1]
	if strings.Count(first, "───") < 2 || !strings.Contains(first, "accept edits on") {
		t.Errorf("input is not framed by two rules with the status below: %q", first)
	}
	if strings.Index(first, "> ") < strings.Index(first, "───") || strings.LastIndex(first, "───") > strings.Index(first, "accept edits") {
		t.Errorf("want rule, prompt, rule, status in that order: %q", first)
	}
	if last := frames[len(frames)-1]; strings.Contains(last, "───") || strings.Contains(last, "accept edits") {
		t.Errorf("submitted line keeps the input box in the scrollback: %q", last)
	}
}

func TestEditorHighlightsAKnownSlashCommand(t *testing.T) {
	t.Parallel()

	const accent = "\x1b[38;2;94;219;184m"
	commands := func() []ui.SlashItem {
		return []ui.SlashItem{{Name: "resume"}, {Name: "greet-user", Project: true}}
	}
	// One bracketed paste puts the whole line in, so the "/" menu (closed once
	// the line has a space) never changes the frame.
	render := func(t *testing.T, line string, noColor bool, cmds func() []ui.SlashItem) string {
		t.Helper()
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("\x1b[200~" + line + "\x1b[201~\r"),
			Out:      &out,
			Styles:   ui.NewStyles(noColor),
			Terminal: newFakeTTY(80, 24),
			Commands: cmds,
		})
		if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	cases := []struct {
		line, styled string
	}{
		{"/RESUME 2", "/RESUME"},
		{"/greet-user bob", "/greet-user"},
		{"/resum x", ""},
		{"/nope x", ""},
		{"/usr/bin/foo x", ""},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			t.Parallel()
			got := render(t, tc.line, false, commands)
			if tc.styled != "" {
				if !strings.Contains(got, accent+tc.styled+"\x1b[0m"+strings.TrimPrefix(tc.line, tc.styled)) {
					t.Fatalf("%q not drawn in the accent color:\n%q", tc.styled, got)
				}
			} else if strings.Contains(got, accent) {
				t.Fatalf("%q is no known command but was styled:\n%q", tc.line, got)
			}
			// The styling takes no columns: without it the frames, cursor
			// moves included, are the same.
			plain := render(t, tc.line, false, nil)
			if strip := strings.ReplaceAll(strings.ReplaceAll(got, accent, ""), "\x1b[0m", ""); strip != strings.ReplaceAll(plain, "\x1b[0m", "") {
				t.Fatalf("styling changed the layout:\nstyled %q\nplain  %q", got, plain)
			}
			if noColor := render(t, tc.line, true, commands); strings.Contains(noColor, "\x1b[38;") {
				t.Fatalf("NO_COLOR output carries a color: %q", noColor)
			}
		})
	}
}

func TestEditorSlashMenuMarksProjectSkillsInTheNameColumn(t *testing.T) {
	t.Parallel()

	commands := func() []ui.SlashItem {
		return []ui.SlashItem{
			{Name: "greet-user", Project: true, Description: "Greet the user warmly by name and offer help with anything at all"},
			{Name: "grep", Description: "Search"},
		}
	}
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader("/g\x1b\r"),
		Out:      &out,
		Styles:   ui.NewStyles(true),
		Terminal: newFakeTTY(50, 24),
		Commands: commands,
	})
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "❯ /greet-user (project)") {
		t.Fatalf("project marker not next to the name:\n%q", got)
	}
	for _, row := range strings.Split(got, "\r\n") {
		row = strings.TrimRight(frameCSI.ReplaceAllString(row, ""), " ")
		if strings.Contains(row, "Greet the user") {
			if !strings.HasSuffix(row, "…") {
				t.Errorf("long description not cut with an ellipsis: %q", row)
			}
			if w := uniseg.StringWidth(row); w >= 50 {
				t.Errorf("menu row is %d columns on a 50-column terminal: %q", w, row)
			}
		}
	}
}

// Whoever presses "?" reads all that a key does, at any width.
func TestTheKeyListCutsNothing(t *testing.T) {
	t.Parallel()
	keys := slices.Concat(ui.HelpKeys, ui.FullscreenHelpKeys)
	for _, width := range []int{29, 39, 59, 79, 95} {
		list := ui.FormatKeyList(keys, width, 0, "")
		words := strings.Join(strings.Fields(list), " ")
		for _, k := range ui.FullscreenHelpKeys {
			if !strings.Contains(words, k.Does) || !strings.Contains(words, k.Keys) {
				t.Errorf("%d columns: %q is not whole in\n%s", width, k.Does, list)
			}
		}
		for row := range strings.SplitSeq(list, "\n") {
			if uniseg.StringWidth(row) > width {
				t.Errorf("%d columns: the row %q is wider", width, row)
			}
		}
	}
}

// A list that is longer than its place says so, and ends between two keys.
func TestALongKeyListSaysWhereTheRestIs(t *testing.T) {
	t.Parallel()
	keys := []ui.HelpKey{{Keys: "a", Does: "one"}, {Keys: "b", Does: "two words that take two rows of it"}, {Keys: "c", Does: "three"}, {Keys: "d", Does: "four"}}
	for most, want := range map[int]string{
		5: "  a  one\n  b  two words that take two rows\n     of it\n  c  three\n  d  four",
		4: "  a  one\n  b  two words that take two rows\n     of it\n  … 2 more · /help lists all",
		3: "  a  one\n  … 3 more · /help lists all",
		1: "  … 4 more · /help lists all",
	} {
		if got := ui.FormatKeyList(keys, 34, most, "/help lists all"); got != want {
			t.Errorf("in %d rows:\n%s\nwant\n%s", most, got, want)
		}
	}
}

func TestFormatHelpAlignsByDisplayWidth(t *testing.T) {
	t.Parallel()

	items := []ui.SlashItem{
		{Name: "漢字", Description: "wide name"},
		{Name: "tóm-tắt", Project: true, ArgHint: "[file]", Description: "accented project skill"},
		{Name: "an-extremely-long-skill-name-that-goes-on", Description: "capped"},
		{Name: "doc", Description: strings.Repeat("words wrap here ", 10)},
	}
	got, _, _ := strings.Cut(ui.FormatHelp(items, nil, 60), "\n\nkeys:")
	lines := strings.Split(got, "\n")
	descCol := -1
	for _, ln := range lines {
		if w := uniseg.StringWidth(ln); w > 60 {
			t.Errorf("line is %d columns, want at most 60: %q", w, ln)
		}
		if !strings.HasPrefix(ln, "  /") {
			continue
		}
		for _, desc := range []string{"wide name", "accented project skill", "capped", "words wrap"} {
			if i := strings.Index(ln, desc); i >= 0 {
				col := uniseg.StringWidth(ln[:i])
				if descCol < 0 {
					descCol = col
				} else if col != descCol {
					t.Errorf("%q starts at column %d, want %d:\n%s", desc, col, descCol, got)
				}
			}
		}
	}
	if descCol != 2+30 {
		t.Errorf("description column = %d, want the capped name column at 32:\n%s", descCol, got)
	}
	if !strings.Contains(got, "/tóm-tắt (project) [file]") || !strings.Contains(got, "  /an-extremely-long-skill-name-that-goes-on\n") {
		t.Errorf("project marker missing or a name cut:\n%s", got)
	}
	if len(lines) <= len(items) {
		t.Fatalf("long description did not wrap:\n%s", got)
	}
	last := lines[len(lines)-1]
	if strings.TrimSpace(last[:descCol]) != "" || uniseg.StringWidth(last) <= descCol {
		t.Errorf("wrapped line not indented to the description column: %q", last)
	}
}

func TestEditorIgnoresEnterOnAnEmptyPrompt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader("\r\r   \rhi\r"),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(80, 24),
	})
	line, err := ed.ReadLine(context.Background(), "> ")
	// A whitespace-only line is not submitted either; its spaces stay in the input.
	if err != nil || strings.TrimSpace(line) != "hi" {
		t.Fatalf("ReadLine = (%q, %v), want \"hi\": empty Enters must not submit", line, err)
	}
}

func newMenuEditor(input string, items []ui.SlashItem) (*ui.Editor, *bytes.Buffer) {
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(input),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(100, 30),
		Commands: func() []ui.SlashItem { return items },
	})
	return ed, &out
}

func TestEditorSlashMenuReachesEveryCommandAndRunsTheHighlightedOne(t *testing.T) {
	t.Parallel()

	var items []ui.SlashItem
	for i := range 12 {
		items = append(items, ui.SlashItem{Name: fmt.Sprintf("cmd%02d", i), Description: "does thing"})
	}
	items = append(items, ui.SlashItem{Name: "resume", ArgHint: "[id]", Description: "restore a session"})

	cases := []struct {
		name, input, want string
	}{
		{"rows past the visible window stay reachable", "/" + strings.Repeat("\x1b[B", 10) + "\t\r", "/cmd10 "},
		{"enter on a partial name runs the highlighted command", "/re\r", "/resume"},
		{"a typed exact name runs as typed", "/cmd03\r", "/cmd03"},
		{"a name that only contains the text is sent as typed", "/sume\r", "/sume"},
		{"a contained name runs once picked with the arrows", "/sume\x1b[B\r", "/resume"},
		{"enter under a bare slash runs the highlighted command", "/\r", "/cmd00"},
		{"and the one that the arrows moved to", "/\x1b[B\x1b[B\r", "/cmd02"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ed, out := newMenuEditor(tc.input, items)
			got, err := ed.ReadLine(context.Background(), "> ")
			if err != nil || got != tc.want {
				t.Fatalf("ReadLine = (%q, %v), want %q", got, err, tc.want)
			}
			if tc.name == "rows past the visible window stay reachable" && !strings.Contains(stripANSI(out.String()), "11/13") {
				t.Fatalf("scrolled menu should show its position, got:\n%s", stripANSI(out.String()))
			}
		})
	}
}

func TestEditorShowsTheArgumentHintWithoutTypingIt(t *testing.T) {
	t.Parallel()

	ed, out := newMenuEditor("/mo\tgpt\r", []ui.SlashItem{{Name: "model", ArgHint: "[name]", Description: "switch model"}})
	got, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || got != "/model gpt" {
		t.Fatalf("ReadLine = (%q, %v), want \"/model gpt\"", got, err)
	}
	if !strings.Contains(stripANSI(out.String()), "> /model [name]") {
		t.Fatalf("after Tab the dim argument hint should follow the cursor, got:\n%s", stripANSI(out.String()))
	}
}

func TestEditorLineBreakKeys(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, input, want string
	}{
		{"kitty shift+enter", "a\x1b[13;2ub\r", "a\nb"},
		{"xterm modifyOtherKeys shift+enter", "a\x1b[27;2;13~b\r", "a\nb"},
		{"alt+enter", "a\x1b\rb\r", "a\nb"},
		{"backslash then enter", "a\\\rb\r", "a\nb"},
		{"kitty plain enter still submits", "ab\x1b[13u", "ab"},
		{"kitty esc and ctrl+u keep working", "x\x1b[27u\x1b[117;5uok\r", "ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ed, out := newMenuEditor(tc.input, nil)
			got, err := ed.ReadLine(context.Background(), "> ")
			if err != nil || got != tc.want {
				t.Fatalf("ReadLine = (%q, %v), want %q", got, err, tc.want)
			}
			raw := out.String()
			if !strings.Contains(raw, "\x1b[>1u") || !strings.HasSuffix(raw, "\x1b7\x1b[<u\x1b8\x1b[>4m\x1b[?2004l") {
				t.Fatalf("modified-key reporting must be turned on for the prompt and off after it:\n%q", raw)
			}
		})
	}

	ed, _ := newMenuEditor("\x1b[99;5u", nil)
	if _, err := ed.ReadLine(context.Background(), "> "); !errors.Is(err, ui.ErrInputInterrupted) {
		t.Fatalf("kitty ctrl+c on an empty prompt = %v, want ErrInputInterrupted", err)
	}
}

func TestEditorMultiLineInputLinesUpUnderThePrompt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader("first\\\rsecond\r"),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: newFakeTTY(80, 24),
	})
	got, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || got != "first\nsecond" {
		t.Fatalf("ReadLine = (%q, %v)", got, err)
	}
	plain := stripANSI(out.String())
	if !strings.Contains(plain, "> first\r\n  second") {
		t.Fatalf("second line should start under the text after the prompt:\n%q", plain)
	}
	if !strings.Contains(plain, " > first \r\n   second ") {
		t.Fatalf("the submitted message should keep that alignment:\n%q", plain)
	}
}

func TestEditorModePlaceholderFooterAndShortcutList(t *testing.T) {
	t.Parallel()

	newEd := func(input string, cols int) (*ui.Editor, *bytes.Buffer) {
		var out bytes.Buffer
		return ui.NewEditor(ui.EditorOptions{
			In:          strings.NewReader(input),
			Out:         &out,
			Styles:      ui.NewStyles(false),
			Terminal:    newFakeTTY(cols, 24),
			Status:      func() (string, ui.Tone) { return "? for shortcuts", ui.ToneAuto },
			Footer:      func() (string, ui.Tone, string) { return "auto", ui.ToneAuto, "gpt-4.1" },
			Placeholder: func() string { return "Auto mode: edits & sandboxed commands auto-approved" },
		}), &out
	}

	// Backspace separates "?" from the next typed text, as two real keystrokes would be.
	ed, out := newEd("?\x7fx\r", 100)
	got, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || got != "x" {
		t.Fatalf("ReadLine = (%q, %v): \"?\" on an empty input opens the list, the next key closes it and types", got, err)
	}
	plain := stripANSI(out.String())
	for _, want := range []string{
		"> Auto mode: edits & sandboxed commands auto-approved",
		"? for shortcuts",
		"auto · gpt-4.1",
		"shift+enter / alt+enter",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}
	if !strings.Contains(out.String(), "\x1b[33mauto\x1b[0m") {
		t.Errorf("auto mode label should be drawn in its tone color:\n%q", out.String())
	}

	// A narrow terminal drops the model first, keeping the mode visible.
	ed, out = newEd("\r\x03", 30)
	_, _ = ed.ReadLine(context.Background(), "> ")
	if plain := stripANSI(out.String()); strings.Contains(plain, "gpt-4.1") || !strings.Contains(plain, "auto") {
		t.Errorf("narrow footer should keep the mode and drop the model:\n%s", plain)
	}

	// "?" inside text is just a character.
	ed, _ = newEd("why?\r", 100)
	if got, _ := ed.ReadLine(context.Background(), "> "); got != "why?" {
		t.Errorf("ReadLine = %q, want \"why?\"", got)
	}
}

func TestEditorHistorySurvivesSessionsAndCtrlRSearchesIt(t *testing.T) {
	t.Parallel()

	seed := []ui.HistoryEntry{{Text: "fix a"}, {Text: "git status"}, {Text: "fix b"}}
	cases := []struct{ name, input, want string }{
		{"up recalls a prompt from an earlier session", "\x1b[A\r", "fix b"},
		{"ctrl+r finds the newest match and enter keeps it to edit", "\x12fix\r!\r", "fix b!"},
		{"ctrl+r again goes to an older match", "\x12fix\x12\r\r", "fix a"},
		{"ctrl+c cancels and restores the draft", "draft\x12git\x03\r", "draft"},
		{"no match leaves the draft", "keep\x12zzz\x03\r", "keep"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			var recorded []ui.HistoryEntry
			ed := ui.NewEditor(ui.EditorOptions{
				In:        strings.NewReader(tc.input),
				Out:       &out,
				Styles:    ui.NewStyles(false),
				Terminal:  newFakeTTY(100, 24),
				History:   seed,
				OnHistory: func(e ui.HistoryEntry) { recorded = append(recorded, e) },
			})
			got, err := ed.ReadLine(context.Background(), "> ")
			if err != nil || got != tc.want {
				t.Fatalf("ReadLine = (%q, %v), want %q", got, err, tc.want)
			}
			// Sending the newest prompt again adds no duplicate.
			if tc.want == seed[len(seed)-1].Text {
				if len(recorded) != 0 {
					t.Fatalf("a repeat of the last prompt was recorded again: %+v", recorded)
				}
				return
			}
			if len(recorded) != 1 || recorded[0].Text != tc.want {
				t.Fatalf("OnHistory got %+v, want the sent prompt", recorded)
			}
		})
	}
}

func TestEditorCtrlVAttachesClipboardImagesInPlaceholderOrder(t *testing.T) {
	t.Parallel()

	n := 0
	paste := func(context.Context) (llm.Image, error) {
		n++
		return llm.Image{MediaType: "image/png", Data: []byte{byte(n)}}, nil
	}
	var saved []ui.HistoryEntry
	// Ctrl+V twice, then the kitty CSI-u form of Ctrl+V, then type.
	input := "\x16 and \x16\x1b[118;5u what?\r" + "\x1b[A\r"
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24),
		PasteImage: paste,
		OnHistory:  func(h ui.HistoryEntry) { saved = append(saved, h) },
	})

	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "[Image #1] and [Image #2][Image #3] what?" {
		t.Fatalf("ReadLine = %q, %v; want three placeholders", line, err)
	}
	imgs := ed.TakeImages()
	if len(imgs) != 3 || imgs[0].Data[0] != 1 || imgs[1].Data[0] != 2 || imgs[2].Data[0] != 3 {
		t.Fatalf("TakeImages = %+v, want images 1, 2, 3 in order", imgs)
	}
	if again := ed.TakeImages(); len(again) != 0 {
		t.Errorf("second TakeImages = %d images, want none", len(again))
	}
	if len(saved) != 1 || saved[0].Text != line || len(saved[0].Pastes) != 0 {
		t.Errorf("history entry = %+v, want only the placeholder text", saved)
	}

	// The history keeps no images, and a recalled line must not claim one.
	recalled, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || strings.Contains(recalled, "[Image") {
		t.Fatalf("recall = %q, %v", recalled, err)
	}
	if imgs := ed.TakeImages(); len(imgs) != 0 {
		t.Errorf("recalled prompt brought back %d images, want none", len(imgs))
	}
}

func TestEditorDropsAnImageWhosePlaceholderWasDeleted(t *testing.T) {
	t.Parallel()

	n := 0
	paste := func(context.Context) (llm.Image, error) {
		n++
		return llm.Image{MediaType: "image/png", Data: []byte{byte(n)}}, nil
	}
	// Attach two images; one backspace takes "[Image #2]".
	input := "\x16\x16\x7fx\r"
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24), PasteImage: paste})

	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "[Image #1]x" {
		t.Fatalf("ReadLine = %q, %v", line, err)
	}
	if imgs := ed.TakeImages(); len(imgs) != 1 || imgs[0].Data[0] != 1 {
		t.Errorf("TakeImages = %+v, want only image 1", imgs)
	}
}

func TestEditorShowsAClipboardErrorAndKeepsTheInput(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader("hi\x16!\r"), Out: &out, Terminal: newFakeTTY(80, 24),
		PasteImage: func(context.Context) (llm.Image, error) { return llm.Image{}, errors.New("no image on the clipboard") },
	})
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "hi!" {
		t.Fatalf("ReadLine = %q, %v; want the typed text untouched", line, err)
	}
	if !strings.Contains(out.String(), "no image on the clipboard") {
		t.Errorf("notice not drawn: %q", out.String())
	}
	if imgs := ed.TakeImages(); len(imgs) != 0 {
		t.Errorf("TakeImages = %d images, want none", len(imgs))
	}
}

func TestEditorAttachesAPastedImagePath(t *testing.T) {
	t.Parallel()

	const want = "/tmp/shots/my shot.png"
	for name, pasted := range map[string]string{
		"escaped spaces": `/tmp/shots/my\ shot.png`,
		"single quoted":  `'/tmp/shots/my shot.png'`,
		"double quoted":  `"/tmp/shots/my shot.png" `,
		"file url":       "file:///tmp/shots/my%20shot.png",
		"typed at once":  "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := "\x1b[200~" + pasted + "\x1b[201~ what?\r"
			if pasted == "" {
				// A terminal without bracketed paste sends a drop as typed text.
				input = `/tmp/shots/my\ shot.png` + "\r"
			}
			var got []string
			ed := ui.NewEditor(ui.EditorOptions{
				In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24),
				AttachPath: func(path string) (llm.Image, bool) {
					got = append(got, path)
					return llm.Image{MediaType: "image/png", Data: []byte("png")}, path == want
				},
			})
			line, err := ed.ReadLine(context.Background(), "> ")
			if err != nil || !strings.HasPrefix(line, "[Image #1]") {
				t.Fatalf("ReadLine = %q, %v; want the placeholder; AttachPath got %q", line, err, got)
			}
			if imgs := ed.TakeImages(); len(imgs) != 1 {
				t.Errorf("TakeImages = %d images, want 1", len(imgs))
			}
		})
	}
}

func TestEditorPastesTextWhenThePathIsNotAnImage(t *testing.T) {
	t.Parallel()

	for _, pasted := range []string{"/tmp/notes.txt", "/tmp/fake.png", "look at /tmp/a.png", "relative/a.png"} {
		calls := 0
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("\x1b[200~" + pasted + "\x1b[201~\r"), Out: io.Discard, Terminal: newFakeTTY(80, 24),
			// The caller refuses /tmp/fake.png (not an image, or too large).
			AttachPath: func(string) (llm.Image, bool) { calls++; return llm.Image{}, false },
		})
		line, err := ed.ReadLine(context.Background(), "> ")
		if err != nil || line != pasted {
			t.Errorf("ReadLine = %q, %v; want the paste as text %q", line, err, pasted)
		}
		if imgs := ed.TakeImages(); len(imgs) != 0 {
			t.Errorf("%q attached %d images", pasted, len(imgs))
		}
		if wantCalls := map[bool]int{true: 1, false: 0}[pasted == "/tmp/fake.png"]; calls != wantCalls {
			t.Errorf("%q: AttachPath called %d times, want %d", pasted, calls, wantCalls)
		}
	}
}

// frameStart is where a redraw begins: an optional move up to the frame's
// first row, then clearing the screen below the cursor.
var frameStart = regexp.MustCompile(`(\x1b\[\d+A)?\r\x1b\[J`)

// frames splits editor output into the frames it drew, without the key modes
// turned off after the last one.
func frames(out string) []string {
	out = strings.TrimSuffix(out, "\x1b7\x1b[<u\x1b8\x1b[>4m\x1b[?2004l")
	return frameStart.Split(out, -1)[1:]
}

func TestEditorSubmittedLineWrapsOnWordsUnderThePrompt(t *testing.T) {
	t.Parallel()

	const cols = 40
	text := "please refactor the retry loop so that backoff grows exponentially and caps"
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader(text + "\r"), Out: &out, Styles: ui.NewStyles(false), Terminal: newFakeTTY(cols, 24),
	})
	if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != text {
		t.Fatalf("ReadLine = (%q, %v)", got, err)
	}
	fs := frames(out.String())
	echo := strings.TrimSuffix(fs[len(fs)-1], "\r\n")
	rows := strings.Split(echo, "\r\n")
	if len(rows) < 2 {
		t.Fatalf("a line wider than the terminal should wrap, got %q", echo)
	}
	var words []string
	for i, r := range rows {
		if !strings.HasPrefix(r, "\x1b[") || !strings.HasSuffix(r, "\x1b[0m") {
			t.Errorf("row %d is not shaded on its own: %q", i, r)
		}
		plain := stripANSI(r)
		if w := uniseg.StringWidth(plain); w > cols-1 {
			t.Errorf("row %d is %d columns, want at most %d: %q", i, w, cols-1, plain)
		}
		want := " > "
		if i > 0 {
			want = "   "
		}
		if !strings.HasPrefix(plain, want) || strings.HasPrefix(plain, want+" ") {
			t.Errorf("row %d should start with %q then the text: %q", i, want, plain)
		}
		words = append(words, strings.Fields(strings.TrimPrefix(plain, " > "))...)
	}
	if strings.Join(words, " ") != text {
		t.Errorf("wrapping split a word: %q", words)
	}
}

func TestEditorInputBoxWrapsOnWordsWithExactCursor(t *testing.T) {
	t.Parallel()

	// 20 columns draw within 19: "> hello world " fills 14, so "foobar" moves
	// to the next row under the text, and "baz" follows it there.
	cases := []struct {
		name, keys, cursor string
	}{
		{"cursor at the end", "", "\x1b[1A\r\x1b[12C"},
		{"cursor moved back over a word", "\x1b[D\x1b[D\x1b[D", "\x1b[1A\r\x1b[9C"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			ed := ui.NewEditor(ui.EditorOptions{
				In: strings.NewReader("hello world foobar baz" + tc.keys + "\r"), Out: &out,
				Styles: ui.NewStyles(true), Terminal: newFakeTTY(20, 24),
			})
			if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
				t.Fatal(err)
			}
			fs := frames(out.String())
			live := fs[len(fs)-2]
			rows := strings.Split(live, "\r\n")
			// rule, two input rows, rule
			if len(rows) != 4 || rows[1] != "> hello world " || rows[2] != "  foobar baz" {
				t.Fatalf("input rows = %q", rows)
			}
			if !strings.HasSuffix(live, tc.cursor) {
				t.Errorf("cursor move = %q, want suffix %q", live[strings.LastIndex(live, "─")+3:], tc.cursor)
			}
		})
	}
}

func TestEditorCtrlCClearsPastesAndImagesWithTheText(t *testing.T) {
	t.Parallel()

	paste := func(context.Context) (llm.Image, error) {
		return llm.Image{MediaType: "image/png", Data: []byte{1}}, nil
	}
	long := strings.Repeat("line\n", 20)
	// Paste a long text and an image, clear with Ctrl+C, then type their
	// placeholders by hand: they must stay plain text.
	input := "\x1b[200~" + long + "\x1b[201~\x16\x03" + "[Pasted text #1 +20 lines][Image #1]\r"
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24), PasteImage: paste,
	})
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "[Pasted text #1 +20 lines][Image #1]" {
		t.Fatalf("ReadLine = (%q, %v), want the placeholders as typed text", line, err)
	}
	if imgs := ed.TakeImages(); len(imgs) != 0 {
		t.Errorf("TakeImages = %d images, want none after ctrl+c", len(imgs))
	}
}

func TestEditorHistoryKeepsOnlyLivePastesWithinTheSizeCap(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("line\n", 20)
	huge := strings.Repeat("x", 70<<10)
	var saved []ui.HistoryEntry
	// 1: a paste whose placeholder is deleted (ctrl+u) before sending.
	// 2: a paste over the 64 KiB cap. 3: up recalls the last kept prompt.
	input := "\x1b[200~" + long + "\x1b[201~\x15sent\r" +
		"\x1b[200~" + huge + "\x1b[201~\r" +
		"\x1b[A\r"
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader(input), Out: io.Discard, Terminal: newFakeTTY(80, 24),
		OnHistory: func(h ui.HistoryEntry) { saved = append(saved, h) },
	})
	for range 2 {
		if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
			t.Fatal(err)
		}
	}
	if len(saved) != 1 || saved[0].Text != "sent" || saved[0].Pastes != nil {
		t.Fatalf("history = %+v, want only \"sent\" without the deleted paste", saved)
	}
	if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != "sent" {
		t.Errorf("up recalled %q (%v), want \"sent\": the oversized prompt is not kept", ellipsizeTest(got), err)
	}
}

func ellipsizeTest(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

func TestEditorEmptyCtrlCAndCtrlDLeaveNoPromptRow(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"\x03", "\x04"} {
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(key), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24)})
		if _, err := ed.ReadLine(context.Background(), "> "); err == nil {
			t.Fatalf("%q: want an error", key)
		}
		fs := frames(out.String())
		if last := stripANSI(fs[len(fs)-1]); strings.Contains(last, ">") || strings.Contains(last, "\n") {
			t.Errorf("%q: the box should be erased without a prompt row, last frame %q", key, last)
		}
	}
}

func TestEditorNoticeShowsUnderTheNextBoxUntilAKey(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader("x\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24)})
	ed.SetNotice("press ctrl+c again to exit")
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatal(err)
	}
	fs := frames(out.String())
	if !strings.Contains(fs[0], "press ctrl+c again to exit") {
		t.Errorf("first frame lacks the notice: %q", fs[0])
	}
	if strings.Contains(fs[1], "press ctrl+c") {
		t.Errorf("the notice should go with the next key: %q", fs[1])
	}
	if strings.Contains(fs[len(fs)-1], "press ctrl+c") {
		t.Errorf("the notice stayed in the scrollback: %q", fs[len(fs)-1])
	}
}

func TestEditorKittyKeypadKeys(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, input, want string }{
		{"keypad enter sends", "ab\x1b[57414u", "ab"},
		{"modified keypad enter breaks the line", "a\x1b[57414;2ub\x1b[57414u", "a\nb"},
		{"keypad arrows move", "ab\x1b[57417u\x1b[57417uX\x1b[57418u\x1b[57419u\x1b[57420u\r", "Xab"},
		{"keypad home and end", "ab\x1b[57423uX\x1b[57424uY\r", "XabY"},
		{"keypad delete", "ab\x1b[57423u\x1b[57426u\r", "b"},
		{"keypad digits and operators type", "\x1b[57400u\x1b[57413u\x1b[57401u\x1b[57409u\r", "1+2."},
		{"other functional keys are dropped", "a\x1b[57376u\x1b[57421u\x1b[57441;2ub\r", "ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ed, _ := newMenuEditor(tc.input, nil)
			if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != tc.want {
				t.Fatalf("ReadLine = (%q, %v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestEditorEnterNeverRunsAContainedNameByAccident(t *testing.T) {
	t.Parallel()

	items := []ui.SlashItem{{Name: "clear"}, {Name: "cost"}, {Name: "help"}}
	for input, want := range map[string]string{
		"/a\r":           "/a",
		"/e\r":           "/e",
		"/he\r":          "/help",
		"/e\x1b[B\r":     "/help",
		"/co\x7f\x7fh\r": "/help",
	} {
		ed, _ := newMenuEditor(input, items)
		if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != want {
			t.Errorf("%q: ReadLine = (%q, %v), want %q", input, got, err, want)
		}
	}
}

func TestEditorCtrlRWithNoMatchShowsTheDraft(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader("draft\x12zzz\r\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24),
		History: []ui.HistoryEntry{{Text: "fix a"}, {Text: "fix b"}},
	})
	if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != "draft" {
		t.Fatalf("ReadLine = (%q, %v), want the draft back when nothing matches", got, err)
	}
	plain := out.String()
	if !strings.Contains(plain, "search history · ctrl+r older") {
		t.Errorf("an empty query should read \"search history\" alone:\n%q", plain)
	}
	if !strings.Contains(plain, "> draft\r\n") || !strings.Contains(plain, "search history: zzz · no match") {
		t.Errorf("no match should show the draft and say so:\n%q", plain)
	}
}

func TestEditorMenuScrollsOnlyWhenTheHighlightLeavesTheWindow(t *testing.T) {
	t.Parallel()

	var items []ui.SlashItem
	for i := range 13 {
		items = append(items, ui.SlashItem{Name: fmt.Sprintf("cmd%02d", i)})
	}
	// Up from the first row wraps to the last; one more up stays in the window.
	ed, out := newMenuEditor("/\x1b[A\x1b[A", items)
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatal(err)
	}
	fs := frames(out.String())
	live := stripANSI(fs[len(fs)-2])
	if !strings.Contains(live, "❯ /cmd11") || !strings.Contains(live, "/cmd12") || strings.Contains(live, "/cmd04") {
		t.Errorf("the window should stay on cmd05..cmd12 with cmd11 highlighted:\n%s", live)
	}
}

func TestEditorFooterHintsAndPlaceholderFitNarrowTerminals(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader("x\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(60, 24),
		Status: func() (string, ui.Tone) { return "? for shortcuts", ui.ToneNormal },
		Placeholder: func() string {
			return "auto mode: edits and commands run without asking (shift+tab to cycle)\nauto mode: edits and commands run without asking"
		},
	})
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatal(err)
	}
	fs := frames(out.String())
	if !strings.Contains(fs[0], "> auto mode: edits and commands run without asking\r\n") {
		t.Errorf("the placeholder should take a shorter sentence before it cuts one:\n%q", fs[0])
	}
	if !strings.Contains(fs[0], "? for shortcuts") || strings.Contains(fs[1], "? for shortcuts") {
		t.Errorf("\"? for shortcuts\" belongs to the empty input only:\n%q\n%q", fs[0], fs[1])
	}
}

func TestEditorSubmitShowsAndRecordsACommandLinePrompt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var saved []ui.HistoryEntry
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader("\x1b[A\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24),
		OnHistory: func(h ui.HistoryEntry) { saved = append(saved, h) },
	})
	ed.Submit("> ", "explain main.go")
	if !strings.Contains(out.String(), "> explain main.go") {
		t.Errorf("Submit output = %q", out.String())
	}
	if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != "explain main.go" {
		t.Errorf("up = (%q, %v), want the submitted prompt", got, err)
	}
	if len(saved) != 1 {
		t.Errorf("history = %+v", saved)
	}
}

func TestEditorRestoreTerminalUndoesAnOpenPrompt(t *testing.T) {
	t.Parallel()

	tty := &restoreTTY{fakeTTY: newFakeTTY(80, 24)}
	var out lockedBuffer
	kb := newKeyboard()
	ed := ui.NewEditor(ui.EditorOptions{In: kb, Out: &out, Styles: ui.NewStyles(true), Terminal: tty})
	ed.RestoreTerminal() // no prompt open: nothing to undo
	if out.String() != "" || tty.restored.Load() != 0 {
		t.Fatalf("RestoreTerminal without a prompt wrote %q", out.String())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ed.ReadLine(context.Background(), "> ")
	}()
	for !strings.Contains(out.String(), "\x1b[>1u") {
		time.Sleep(time.Millisecond)
	}
	ed.RestoreTerminal()
	if tty.restored.Load() != 1 || !strings.Contains(out.String(), "\x1b7\x1b[<u\x1b8\x1b[>4m\x1b[?2004l") {
		t.Errorf("RestoreTerminal should leave raw mode and turn the key modes off: %q", out.String())
	}
	kb.keys <- []byte("\x04")
	<-done
}

type restoreTTY struct {
	*fakeTTY
	restored atomic.Int32
}

func (r *restoreTTY) MakeRaw() (func(), error) {
	return func() { r.restored.Add(1) }, nil
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestEditorHistorySearchShowsUnderTheKeyList: ctrl+r with the "?" list open
// still says that the history is searched, under the list.
func TestEditorHistorySearchShowsUnderTheKeyList(t *testing.T) {
	t.Parallel()

	ed, out := newMenuEditor("?\x12he\x1b[C\r", nil)
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	for _, frame := range strings.Split(out.String(), "\x1b[J") {
		if strings.Contains(frame, "ctrl+o") && strings.Contains(frame, "search history") {
			return
		}
	}
	t.Errorf("no frame shows the key list and the search together:\n%q", out.String())
}

// TestEditorTakesAPlaceholderInOneStep: a long paste is sent whole or not at all.
// No key leaves a part of its placeholder, which would read as if it were there.
func TestEditorTakesAPlaceholderInOneStep(t *testing.T) {
	t.Parallel()

	const left, right, bs, del, ctrlW, ctrlA = "\x1b[D", "\x1b[C", "\x7f", "\x1b[3~", "\x17", "\x01"
	long := strings.TrimSuffix(strings.Repeat("dòng dài\n", 30), "\n")
	paste := "\x1b[200~" + long + "\x1b[201~"
	for name, tc := range map[string]struct{ keys, want string }{
		"backspace after it":              {"see " + paste + bs + "x\r", "see x"},
		"delete before it":                {paste + ctrlA + del + "x\r", "x"},
		"ctrl+w after it":                 {"see this " + paste + ctrlW + "x\r", "see this x"},
		"ctrl+w after it and a space":     {"see " + paste + " " + ctrlW + "x\r", "see x"},
		"ctrl+w stops at it":              {paste + "abc" + ctrlW + "x\r", long + "x"},
		"left goes over it":               {"a" + paste + left + "b\r", "ab" + long},
		"right goes over it":              {paste + "a" + ctrlA + right + "b\r", long + "ba"},
		"backspace takes the last of two": {paste + paste + bs + "\r", long},
		"a line that reads like one":      {"[Pasted text #9 +3 lines]" + bs + "\r", "[Pasted text #9 +3 lines"},
	} {
		ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(tc.keys), Out: io.Discard, Styles: ui.NewStyles(false), Terminal: newFakeTTY(100, 30)})
		if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != tc.want {
			t.Errorf("%s: sent %q, %v; want %q", name, got, err, tc.want)
		}
	}

	// With the paste gone the box is empty: Enter sends nothing.
	ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(paste + bs + "\r\rhi\r"), Out: io.Discard, Styles: ui.NewStyles(false), Terminal: newFakeTTY(100, 30)})
	if got, err := ed.ReadLine(context.Background(), "> "); err != nil || got != "hi" {
		t.Errorf("after the paste was deleted Enter sent %q, %v", got, err)
	}
}
