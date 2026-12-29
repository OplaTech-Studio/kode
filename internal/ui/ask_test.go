package ui_test

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func newAskPrompter(t *testing.T, input string, noColor bool, cols int) (*ui.Prompter, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(input),
		Out:      &out,
		Styles:   ui.NewStyles(noColor),
		Terminal: mdFakeTTY{cols: cols},
	})
	p := ui.NewPrompter(ui.PrompterOptions{
		Editor: ed,
		Out:    &out,
		Styles: ui.NewStyles(noColor),
	})
	return p, &out
}

func TestAskUserMultiQuestionTabsNavigationAndSubmit(t *testing.T) {
	t.Parallel()

	// Tab 0 ("Route mới"): press Enter to pick option 1 ("/api/v1/tenants") -> auto-advances to Tab 1 ("Route cũ").
	// Tab 1 ("Route cũ"): press Down ("\x1b[B") to highlight option 2 ("Giữ song song"), press Enter -> auto-advances to Submit tab.
	// Submit tab: press Enter to confirm all answers.
	input := "\r\x1b[B\r\r"
	p, out := newAskPrompter(t, input, false, 90)

	res, err := p.AskUser(context.Background(), ui.AskPrompt{
		Questions: []ui.AskQuestion{
			{
				Header:   "Route mới",
				Question: "Path mới cho tenant endpoints?",
				Options: []ui.AskOption{
					{Label: "/api/v1/tenants (Recommended)", Description: "Chuẩn hóa dưới /api/v1."},
					{Label: "/v2/tenants", Description: "Tách hẳn namespace v2."},
				},
			},
			{
				Header:   "Route cũ",
				Question: "Các route dưới /admin/v1 xử lý thế nào?",
				Options: []ui.AskOption{
					{Label: "Xoá hẳn (Recommended)", Description: "Bỏ /admin/v1/tenants."},
					{Label: "Giữ song song", Description: "Giữ /admin/v1 cho operator."},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("AskUser: %v", err)
	}
	if res.Cancelled {
		t.Fatalf("expected submitted result, got Cancelled")
	}
	if len(res.Answers) != 2 {
		t.Fatalf("len(Answers) = %d, want 2", len(res.Answers))
	}
	if !slices.Equal(res.Answers[0].Selected, []string{"/api/v1/tenants (Recommended)"}) {
		t.Errorf("answer 0 = %+v", res.Answers[0])
	}
	if !slices.Equal(res.Answers[1].Selected, []string{"Giữ song song"}) {
		t.Errorf("answer 1 = %+v", res.Answers[1])
	}

	plain := stripANSI(out.String())
	for _, want := range []string{
		"Ask",
		"Route mới ✓",
		"Route cũ",
		"Submit",
		"Type something else",
		"↑/↓ to navigate",
		"←/→ to switch",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("rendered Ask UI missing %q:\n%s", want, plain)
		}
	}
}

func TestAskUserCustomTypeSomethingElseWithVietnameseUTF8(t *testing.T) {
	t.Parallel()

	// Single question with 2 options -> option 3 is "Type something else".
	// Press Down twice ("\x1b[B\x1b[B"), Enter to start typing, type Vietnamese text, Enter to submit.
	input := "\x1b[B\x1b[B\rGiữ tạm 30 ngày\r"
	p, _ := newAskPrompter(t, input, true, 80)

	res, err := p.AskUser(context.Background(), ui.AskPrompt{
		Questions: []ui.AskQuestion{
			{
				Header:   "Migration",
				Question: "Giữ route cũ bao lâu?",
				Options: []ui.AskOption{
					{Label: "Xoá ngay"},
					{Label: "Giữ vĩnh viễn"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("AskUser custom: %v", err)
	}
	if res.Cancelled || len(res.Answers) != 1 || res.Answers[0].Custom != "Giữ tạm 30 ngày" {
		t.Fatalf("custom answer = %+v, want Custom='Giữ tạm 30 ngày'", res)
	}
}

// Words that are typed over the question are the answer: the one with that text, or an own one.
func TestAskUserTakesWordsForTheAnswer(t *testing.T) {
	t.Parallel()
	for keys, want := range map[string]ui.AskAnswer{
		"giữ Vĩnh viễn\r": {Selected: []string{"Giữ vĩnh viễn"}},
		"khong\r":         {Custom: "khong"},
	} {
		p, out := newAskPrompter(t, keys, true, 80)
		res, err := p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{{
			Question: "Giữ route cũ bao lâu?", Options: []ui.AskOption{{Label: "Xoá ngay"}, {Label: "Giữ vĩnh viễn"}},
		}}})
		if err != nil || res.Cancelled || len(res.Answers) != 1 || !slices.Equal(res.Answers[0].Selected, want.Selected) || res.Answers[0].Custom != want.Custom {
			t.Errorf("%q: %+v, %v; want %+v\n%s", keys, res, err, want, out.String())
		}
	}
}

// Enter in the empty field of an own answer says that it is empty, and stays there.
func TestAskUserAsksForTheMissingWords(t *testing.T) {
	t.Parallel()
	p, out := newAskPrompter(t, "3\r\x1b[99~ab\r", true, 80)
	res, err := p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{{
		Question: "Which?", Options: []ui.AskOption{{Label: "a"}, {Label: "b"}},
	}}})
	if err != nil || len(res.Answers) != 1 || res.Answers[0].Custom != "ab" {
		t.Errorf("%+v, %v", res, err)
	}
	for _, want := range []string{"3. Type something else: ", "there is no answer yet: type one, or press esc for the list"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

func TestAskUserMultiSelectToggleAndLeftRightSwitch(t *testing.T) {
	t.Parallel()

	// Single multi-select question: Space toggles opt 1, Down, Down -> Space toggles opt 3, Enter confirms.
	input := " \x1b[B\x1b[B \r"
	p, out := newAskPrompter(t, input, true, 80)

	res, err := p.AskUser(context.Background(), ui.AskPrompt{
		Questions: []ui.AskQuestion{
			{
				Header:      "Checks",
				Question:    "Chọn các check cần chạy?",
				MultiSelect: true,
				Options: []ui.AskOption{
					{Label: "lint"},
					{Label: "unit"},
					{Label: "vuln"},
				},
			},
		},
	})
	if err != nil || res.Cancelled {
		t.Fatalf("AskUser multi-select = (%+v, %v)", res, err)
	}
	if !slices.Equal(res.Answers[0].Selected, []string{"lint", "vuln"}) {
		t.Fatalf("multi-select = %v, want [lint vuln]", res.Answers[0].Selected)
	}
	if strings.ContainsRune(out.String(), '\x1b') && strings.Contains(out.String(), "\x1b[3") {
		t.Errorf("NO_COLOR Ask UI emitted SGR color codes: %q", out.String())
	}
}

func TestAskUserEscapeCancelsAndCtrlCInterruptsAndSanitizesControls(t *testing.T) {
	t.Parallel()

	t.Run("Esc cancels cleanly without error", func(t *testing.T) {
		t.Parallel()
		p, out := newAskPrompter(t, "\x1b", true, 60)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{
			Questions: []ui.AskQuestion{
				{
					Header:   "Auth\x1b]52;c;pwn\x07",
					Question: "Choose \u202emode?",
					Options:  []ui.AskOption{{Label: "JWT"}, {Label: "Session"}},
				},
			},
		})
		if err != nil || !res.Cancelled {
			t.Fatalf("Esc AskUser = (%+v, %v), want Cancelled=true nil err", res, err)
		}
		if strings.Contains(out.String(), "\x1b]52") || strings.ContainsRune(out.String(), '\u202e') {
			t.Fatalf("untrusted escape/bidi leaked into Ask UI output: %q", out.String())
		}
	})

	t.Run("Ctrl+C cancels and returns ErrInputInterrupted", func(t *testing.T) {
		t.Parallel()
		p, _ := newAskPrompter(t, "\x03", true, 60)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{
			Questions: []ui.AskQuestion{
				{
					Header:   "Mode",
					Question: "Pick one?",
					Options:  []ui.AskOption{{Label: "A"}, {Label: "B"}},
				},
			},
		})
		if !errors.Is(err, ui.ErrInputInterrupted) || !res.Cancelled {
			t.Fatalf("Ctrl+C AskUser = (%+v, %v), want ErrInputInterrupted + Cancelled", res, err)
		}
	})
}

var (
	frameCSI    = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	frameMoveUp = regexp.MustCompile(`\x1b\[(\d+)A$`)
)

// checkInlineFrames splits the output of an inline dialog into the frames it
// drew and checks that every redraw moved up over exactly the rows the frame
// before it took, that no row is wider than the terminal, and that no frame is
// taller than it.
func checkInlineFrames(t *testing.T, out string, cols, rows int) {
	t.Helper()
	parts := strings.Split(out, "\r\x1b[J")
	if len(parts) < 3 {
		t.Fatalf("expected at least two frames, got %d parts:\n%q", len(parts), out)
	}
	// parts[0] precedes the first frame; the last part follows the final erase.
	for i := 1; i < len(parts)-1; i++ {
		body := parts[i]
		up := 0
		if m := frameMoveUp.FindStringSubmatch(body); m != nil {
			up, _ = strconv.Atoi(m[1])
			body = body[:len(body)-len(m[0])]
		}
		lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
		if up != len(lines)-1 {
			t.Errorf("frame %d drew %d rows but the next redraw moved up %d:\n%s", i, len(lines), up, strings.Join(lines, "\n"))
		}
		if len(lines) > rows { // one as tall can still be drawn again from its first row
			t.Errorf("frame %d is %d rows tall on a %d-row terminal", i, len(lines), rows)
		}
		for _, ln := range lines {
			if w := uniseg.StringWidth(frameCSI.ReplaceAllString(ln, "")); w >= cols {
				t.Errorf("frame %d row is %d columns wide on a %d-column terminal: %q", i, w, cols, ln)
			}
		}
	}
}

func newSizedAskPrompter(input string, noColor bool, cols, rows int) (*ui.Prompter, *bytes.Buffer) {
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(input),
		Out:      &out,
		Styles:   ui.NewStyles(noColor),
		Terminal: newFakeTTY(cols, rows),
	})
	return ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: &out, Styles: ui.NewStyles(noColor)}), &out
}

func TestAskUserFrameFitsTheTerminal(t *testing.T) {
	t.Parallel()

	longAnswer := strings.Repeat("abcdefghi ", 15) // 150 characters
	cases := []struct {
		name     string
		input    string
		question ui.AskQuestion
		check    func(t *testing.T, res ui.AskResult)
	}{
		{
			name: "long custom answer",
			// Enter on the third row opens the text field; Left moves the caret into the text.
			input: "\x1b[B\x1b[B\r" + longAnswer + "\x1b[D\x1b[D\x1b[D\r",
			question: ui.AskQuestion{
				Header: "Name", Question: "Pick a name?",
				Options: []ui.AskOption{{Label: "A"}, {Label: "B"}},
			},
			check: func(t *testing.T, res ui.AskResult) {
				if len(res.Answers) != 1 || res.Answers[0].Custom != strings.TrimSpace(longAnswer) {
					t.Fatalf("answers = %+v, want the whole custom text", res.Answers)
				}
			},
		},
		{
			name:  "label with a line break",
			input: "\x1b[B\x1b[A\r",
			question: ui.AskQuestion{
				Header: "Multi\nline", Question: "Which?",
				Options: []ui.AskOption{{Label: "first\nsecond\nthird"}, {Label: "B"}},
			},
			check: func(t *testing.T, res ui.AskResult) {
				if len(res.Answers) != 1 || len(res.Answers[0].Selected) != 1 {
					t.Fatalf("answers = %+v, want the first option", res.Answers)
				}
			},
		},
		{
			name:  "very long descriptions",
			input: "\x1b[B\x1b[B\x1b[A\r",
			question: ui.AskQuestion{
				Header: "Plan", Question: strings.Repeat("why ", 75),
				Options: []ui.AskOption{
					{Label: "A", Description: strings.Repeat("lorem ", 334)},
					{Label: "B", Description: strings.Repeat("ipsum ", 334)},
				},
			},
			check: func(t *testing.T, res ui.AskResult) {
				if len(res.Answers) != 1 || !slices.Equal(res.Answers[0].Selected, []string{"B"}) {
					t.Fatalf("answers = %+v, want B", res.Answers)
				}
			},
		},
	}
	for _, tc := range cases {
		for _, noColor := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " color", true: " no color"}[noColor], func(t *testing.T) {
				t.Parallel()
				for _, cols := range []int{40, 24, 16} {
					p, out := newSizedAskPrompter(tc.input, noColor, cols, 24)
					res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{tc.question}})
					if err != nil {
						t.Fatalf("AskUser: %v", err)
					}
					tc.check(t, res)
					checkInlineFrames(t, out.String(), cols, 24)
				}
			})
		}
	}
}

func TestAskUserDrawsCaretAtEditPosition(t *testing.T) {
	t.Parallel()

	// Enter on the third row opens the text field, two Lefts put the caret before "b".
	input := "\x1b[B\x1b[B\rabc\x1b[D\x1b[D\r"
	question := ui.AskQuestion{Question: "Name?", Options: []ui.AskOption{{Label: "A"}, {Label: "B"}}}

	t.Run("no color", func(t *testing.T) {
		t.Parallel()
		p, out := newSizedAskPrompter(input, true, 60, 24)
		if _, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{question}}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "3. Type something else: a_bc") {
			t.Fatalf("caret not drawn before the second character:\n%q", out.String())
		}
	})
	t.Run("color", func(t *testing.T) {
		t.Parallel()
		p, out := newSizedAskPrompter(input, false, 60, 24)
		if _, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{question}}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "a\x1b[7mb\x1b[0mc") {
			t.Fatalf("caret not drawn on the second character:\n%q", out.String())
		}
	})
}

func TestAskUserHintFitsEightyColumns(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	p := ui.NewPrompter(ui.PrompterOptions{
		In:       strings.NewReader("\x1b"),
		Out:      &out,
		Styles:   ui.NewStyles(true),
		Terminal: newFakeTTY(80, 24),
	})
	q := ui.AskQuestion{Header: "Pick", Question: "Which?", MultiSelect: true, Options: []ui.AskOption{{Label: "a"}, {Label: "b"}}}
	if _, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{q, q}}); err != nil {
		t.Fatalf("AskUser: %v", err)
	}
	if !strings.Contains(out.String(), "space to toggle · ←/→ to switch · enter to confirm · esc to cancel") {
		t.Errorf("the hint should drop navigation and keep every other key whole:\n%s", out.String())
	}
}

// askFrames splits the output of an Ask screen into the frames it drew, the
// way checkInlineFrames reads it: the first part precedes the first frame and
// the last part is the erase. The move-up escape in front of a frame is
// removed.
func askFrames(out string) []string {
	parts := strings.Split(out, "\r\x1b[J")
	if len(parts) < 2 {
		return nil
	}
	frames := make([]string, 0, len(parts)-1)
	for _, body := range parts[1:] {
		if m := frameMoveUp.FindStringSubmatch(body); m != nil {
			body = body[:len(body)-len(m[0])]
		}
		frames = append(frames, body)
	}
	return frames
}

// askFrameWith returns the first drawn frame that shows every one of want, so
// a test can check a state the user saw at some step without counting redraws.
func askFrameWith(t *testing.T, out string, want ...string) string {
	t.Helper()
	frames := askFrames(out)
	for i, f := range frames[:max(0, len(frames)-1)] {
		ok := true
		for _, w := range want {
			ok = ok && strings.Contains(f, w)
		}
		if ok {
			return frames[i]
		}
	}
	t.Fatalf("no frame shows %q; frames:\n%s", want, strings.Join(frames, "\n---\n"))
	return ""
}

// askFieldRow returns the row of a frame that draws the custom-text field.
func askFieldRow(t *testing.T, frame string) string {
	t.Helper()
	for _, row := range strings.Split(frame, "\r\n") {
		if strings.Contains(row, "› 3.") {
			return row
		}
	}
	t.Fatalf("no row for the custom answer in the frame:\n%s", frame)
	return ""
}

// TestAskUserRefusesAPromptWithNoQuestionsAndDialogsItCannotOpen: nothing is
// drawn when there is nothing to ask; a terminal that cannot go raw and a
// context that has ended are reported in place of a question.
func TestAskUserRefusesAPromptWithNoQuestionsAndDialogsItCannotOpen(t *testing.T) {
	t.Parallel()

	question := ui.AskQuestion{Header: "Pick", Question: "Which?", Options: []ui.AskOption{{Label: "A"}, {Label: "B"}}}

	t.Run("no questions at all", func(t *testing.T) {
		t.Parallel()
		p, out := newAskPrompter(t, "\r", false, 80)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{})
		if err != nil || !res.Cancelled || len(res.Answers) != 0 {
			t.Fatalf("AskUser = (%+v, %v), want Cancelled and no error", res, err)
		}
		if out.Len() != 0 {
			t.Errorf("an empty prompt drew %q", out.String())
		}
	})

	t.Run("a terminal that cannot go raw", func(t *testing.T) {
		t.Parallel()
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("\r"), Out: &out, Styles: ui.NewStyles(true),
			Terminal: noRawTTY{mdFakeTTY{cols: 80}},
		})
		p := ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: &out, Styles: ui.NewStyles(true)})
		res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{question}})
		if err == nil || !strings.Contains(err.Error(), "enable raw terminal") || !res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v), want the raw mode error", res, err)
		}
		if out.String() != "" {
			t.Errorf("the dialog drew %q although it could not open", out.String())
		}
	})

	t.Run("its context has already ended", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		p, out := newAskPrompter(t, "\r", true, 80)
		res, err := p.AskUser(ctx, ui.AskPrompt{Questions: []ui.AskQuestion{question}})
		if !errors.Is(err, context.Canceled) || !res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v), want Cancelled with context.Canceled", res, err)
		}
		if out.Len() != 0 {
			t.Errorf("the dialog drew %q although its context had ended", out.String())
		}
	})

	t.Run("its context ends as the first frame goes out", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var buf lockedBuffer
		out := &cancelWriter{w: &buf, cancel: cancel}
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("\r"), Out: out, Styles: ui.NewStyles(true),
			Terminal: mdFakeTTY{cols: 80},
		})
		p := ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: out, Styles: ui.NewStyles(true)})
		res, err := p.AskUser(ctx, ui.AskPrompt{Questions: []ui.AskQuestion{question}})
		if !errors.Is(err, context.Canceled) || !res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v), want Cancelled with context.Canceled", res, err)
		}
		drawn := buf.String()
		if !strings.Contains(stripANSI(drawn), "Which?") {
			t.Fatalf("no question was drawn before the context ended: %q", drawn)
		}
		if !strings.Contains(drawn, "\r\x1b[J\x1b[?25h") {
			t.Fatalf("the frame was left on screen with the cursor hidden: %q", drawn)
		}
	})
}

// TestAskUserEndsWithoutAnAnswerOnEndOfInputAndCtrlD: both leave the terminal
// usable and report a cancelled result, not an error.
func TestAskUserEndsWithoutAnAnswerOnEndOfInputAndCtrlD(t *testing.T) {
	t.Parallel()

	question := ui.AskQuestion{Header: "Pick", Question: "Which?", Options: []ui.AskOption{{Label: "A"}, {Label: "B"}}}
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"input ends after a key", "\x1b[B"},
		{"input ends at once", ""},
		{"ctrl+d", "\x04"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := newAskPrompter(t, tc.input, true, 80)
			res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{question}})
			if err != nil || !res.Cancelled || len(res.Answers) != 0 {
				t.Fatalf("AskUser = (%+v, %v), want Cancelled and no error", res, err)
			}
			if plain := stripANSI(out.String()); !strings.Contains(plain, "Which?") {
				t.Errorf("the question was never drawn:\n%s", plain)
			}
		})
	}
}

// TestAskUserMultiSelectTogglesWithDigitsSpaceAndEnter: a digit picks the
// option it names and toggles it, space toggles the highlighted one, and both
// undo a second press.
func TestAskUserMultiSelectTogglesWithDigitsSpaceAndEnter(t *testing.T) {
	t.Parallel()

	// Digits and spaces are separated by the right arrow, which does nothing on
	// a single question, so each is a key of its own.
	input := strings.Join([]string{
		"2",      // toggle "unit" on
		"2",      // toggle it off again
		" ",      // toggle the highlighted "unit" on
		" ",      // toggle it off again
		"\x1b[A", // up to "lint"
		" ",      // toggle "lint" on
		"3",      // toggle "vuln" on
		"\r",     // submit
	}, "\x1b[C")
	p, _ := newAskPrompter(t, input, true, 80)

	res, err := p.AskUser(context.Background(), ui.AskPrompt{
		Questions: []ui.AskQuestion{{
			Header: "Checks", Question: "Which checks?",
			MultiSelect: true,
			Options:     []ui.AskOption{{Label: "lint"}, {Label: "unit"}, {Label: "vuln"}},
		}},
	})
	if err != nil || res.Cancelled {
		t.Fatalf("AskUser = (%+v, %v)", res, err)
	}
	if !slices.Equal(res.Answers[0].Selected, []string{"lint", "vuln"}) {
		t.Fatalf("selected = %v, want [lint vuln]: the toggles that were pressed twice must have undone themselves", res.Answers[0].Selected)
	}
}

// Over a slow line quick presses arrive as one text, and each of them counts.
func TestAskUserCountsEachOfSeveralQuickDigits(t *testing.T) {
	t.Parallel()
	question := ui.AskQuestion{
		Header: "Checks", Question: "Which checks?", MultiSelect: true,
		Options: []ui.AskOption{{Label: "lint"}, {Label: "unit"}, {Label: "vuln"}},
	}
	p, _ := newAskPrompter(t, "13\r", true, 80)
	res, err := p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{question}})
	if err != nil || !slices.Equal(res.Answers[0].Selected, []string{"lint", "vuln"}) {
		t.Errorf("AskUser = %+v, %v", res, err)
	}
	// A single choice ends its question, and the rest must not answer the next.
	question.MultiSelect = false
	p, _ = newAskPrompter(t, "13\r\x1b[B\r\r", true, 80)
	res, err = p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{question, question}})
	if err != nil || !slices.Equal(res.Answers[0].Selected, []string{"lint"}) || !slices.Equal(res.Answers[1].Selected, []string{"unit"}) {
		t.Errorf("AskUser = %+v, %v", res, err)
	}
}

// What is ticked and what is written both count when more than one answer may be given.
func TestAskUserTakesTickedOptionsAndWords(t *testing.T) {
	t.Parallel()
	question := ui.AskQuestion{
		Header: "Checks", Question: "Which checks?", MultiSelect: true,
		Options: []ui.AskOption{{Label: "lint"}, {Label: "unit"}, {Label: "vuln"}},
	}
	for keys, want := range map[string]ui.AskAnswer{
		"13\x1b[B\rand logs\r":             {Selected: []string{"lint", "vuln"}, Custom: "and logs"},
		"1\x1b[A\rand logs\x1b\x1b[99~2\r": {Selected: []string{"lint", "unit"}},
		"\x1b[A\rand logs\r":               {Custom: "and logs"},
	} {
		p, out := newAskPrompter(t, keys, true, 80)
		res, err := p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{question}})
		if err != nil || len(res.Answers) != 1 || !slices.Equal(res.Answers[0].Selected, want.Selected) || res.Answers[0].Custom != want.Custom {
			t.Errorf("%q gives %+v, %v; want %+v", keys, res, err, want)
		}
		if !strings.Contains(out.String(), "Checks: "+want.Text()+"\r\n") {
			t.Errorf("%q: the summary does not say %q", keys, want.Text())
		}
	}
	question.MultiSelect = false
	p, _ := newAskPrompter(t, "\x1b[A\rother\r", true, 80)
	if res, err := p.AskUser(t.Context(), ui.AskPrompt{Questions: []ui.AskQuestion{question}}); err != nil || res.Answers[0].Text() != "other" {
		t.Errorf("a single answer = %+v, %v", res, err)
	}
}

// TestAskUserMovesBetweenTabsAndChecksTheSubmitTab: Tab and the arrows walk the
// question tabs and the Submit tab; the Submit tab names every question still
// open, ignores keys typed there, and Enter takes the user to the first one.
func TestAskUserMovesBetweenTabsAndChecksTheSubmitTab(t *testing.T) {
	t.Parallel()

	// Tab -> "Checks", Right -> Submit tab, "1" there, Enter -> first open
	// question, "2" -> "docs" and on to "Checks", Enter -> its first option and
	// on to Submit, Enter -> done.
	input := "\t\x1b[C1\r2\r\r"
	p, out := newSizedAskPrompter(input, true, 80, 24)

	res, err := p.AskUser(context.Background(), ui.AskPrompt{
		Questions: []ui.AskQuestion{
			{Header: "Scope", Question: "Which files?", Options: []ui.AskOption{{Label: "src"}, {Label: "docs"}}},
			{Header: "Checks", Question: "Which checks?", MultiSelect: true, Options: []ui.AskOption{{Label: "lint"}, {Label: "unit"}}},
		},
	})
	if err != nil || res.Cancelled {
		t.Fatalf("AskUser = (%+v, %v)", res, err)
	}
	if len(res.Answers) != 2 || !slices.Equal(res.Answers[0].Selected, []string{"docs"}) || !slices.Equal(res.Answers[1].Selected, []string{"lint"}) {
		t.Fatalf("answers = %+v, want docs and lint", res.Answers)
	}

	frames := askFrames(out.String())
	if len(frames) < 8 {
		t.Fatalf("expected the first frame, one per key and the erase, got %d:\n%s", len(frames), out.String())
	}
	// Frame 2 is the Submit tab: both questions are still open.
	for _, want := range []string{"Review your answers:", "! Scope", "! Checks", "(not answered yet)"} {
		if !strings.Contains(frames[2], want) {
			t.Errorf("the Submit tab does not show %q:\n%s", want, frames[2])
		}
	}
	if n := strings.Count(frames[2], "(not answered yet)"); n != 2 {
		t.Errorf("the Submit tab marks %d open questions, want 2:\n%s", n, frames[2])
	}
	// The "1" typed on the Submit tab answered nothing: the frame it drew is
	// the same one.
	if frames[3] != frames[2] {
		t.Errorf("a key typed on the Submit tab changed it:\n%s", frames[3])
	}
	// Enter on the Submit tab with open questions jumps back to the first one.
	jumped := askFrameWith(t, out.String(), "answer remaining question(s) before submitting")
	if !strings.Contains(jumped, "Which files?") {
		t.Errorf("Enter on the Submit tab did not go back to the first open question:\n%s", jumped)
	}
	// The second tab, where the cursor landed, is the multi-select one.
	askFrameWith(t, out.String(), "Which checks?", "space to toggle")
	// The Submit tab then holds both answers.
	askFrameWith(t, out.String(), "Review your answers:", "✓ Scope", "docs", "✓ Checks", "lint")
	checkInlineFrames(t, out.String(), 80, 24)
}

// askStep is one frame of an Ask session and the text it must show: n is the
// frame drawn after the n-th key, 0 being the frame before the first one.
type askStep struct {
	n    int
	text string
}

// checkAskSteps checks that each frame named by steps shows its text.
func checkAskSteps(t *testing.T, out string, steps []askStep) {
	t.Helper()
	frames := askFrames(out)
	for _, s := range steps {
		if s.n >= len(frames) {
			t.Fatalf("only %d frames, want frame %d with %q", len(frames), s.n, s.text)
		}
		if !strings.Contains(frames[s.n], s.text) {
			t.Errorf("frame %d does not show %q:\n%s", s.n, s.text, frames[s.n])
		}
	}
}

// checkAskFieldCut checks the field of a text wider than it: the ellipsis marks
// the end it had to cut, and the caret sits where the keys left it.
func checkAskFieldCut(t *testing.T, out string) {
	t.Helper()
	frames := askFrames(out)
	for _, w := range []struct {
		n        int
		prefix   string
		suffix   string
		contains string
	}{
		{17, "  › 3. Type something else: …", "_c", ""},    // typed at the end of a long text
		{18, "  › 3. Type something else: _z", "z…", ""},   // Home
		{19, "  › 3. Type something else: …z", "c_", "…z"}, // End
	} {
		if w.n >= len(frames) {
			t.Fatalf("only %d frames, want frame %d", len(frames), w.n)
		}
		row := askFieldRow(t, frames[w.n])
		if !strings.HasPrefix(row, w.prefix) || !strings.HasSuffix(row, w.suffix) || !strings.Contains(row, w.contains) {
			t.Errorf("frame %d draws the field as %q, want it starting %q and ending %q", w.n, row, w.prefix, w.suffix)
		}
	}
}

// checkAskFramesUnchanged checks that keys which mean nothing in a dialog drew
// the frame before them again.
func checkAskFramesUnchanged(t *testing.T, out string, from, to, as int) {
	t.Helper()
	frames := askFrames(out)
	if to >= len(frames) {
		t.Fatalf("only %d frames, want frame %d", len(frames), to)
	}
	for i := from; i <= to; i++ {
		if frames[i] != frames[as] {
			t.Errorf("frame %d differs from frame %d:\n%s", i, as, frames[i])
		}
	}
}

// TestAskUserEditsATypedAnswerInItsField: the field under "Type something
// else" takes text at the caret, and every editing key moves or cuts around
// it; Esc leaves the field without answering and Enter on it comes back.
func TestAskUserEditsATypedAnswerInItsField(t *testing.T) {
	t.Parallel()

	t.Run("the caret and the edits are what the answer finally holds", func(t *testing.T) {
		t.Parallel()
		// Down Down to "Type something else", Space opens the field, a first
		// Enter on the empty field stays, and so does the second. Then "abc"
		// is edited by Left, Right, Home, Right, Delete, End, Left, Ctrl+U, "b",
		// Backspace, a text too long for the field, Home, End, Ctrl+U, "xd", and
		// Up and Down that the field must ignore.
		input := "\x1b[B\x1b[B \r\rabc\x1b[D\x1b[C\x01\x1b[C\x1b[3~\x05\x1b[D\x15b\x7f" +
			strings.Repeat("z", 70) + "\x01\x05\x15xd\x1b[A\x1b[B\r"
		p, out := newAskPrompter(t, input, true, 60)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{{
			Header: "Name", Question: "Pick a name?",
			Options: []ui.AskOption{{Label: "A"}, {Label: "B"}},
		}}})
		if err != nil || res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v)", res, err)
		}
		if len(res.Answers) != 1 || res.Answers[0].Custom != "xd" {
			t.Fatalf("answers = %+v, want the custom text xd", res.Answers)
		}

		checkAskSteps(t, out.String(), []askStep{
			{3, "› 3. Type something else: _"},      // Space opened the empty field
			{4, "› 3. Type something else: _"},      // Enter on the empty field answered nothing
			{6, "› 3. Type something else: abc_"},   // typed
			{7, "› 3. Type something else: ab_c"},   // Left
			{8, "› 3. Type something else: abc_"},   // Right
			{9, "› 3. Type something else: _abc"},   // Home
			{10, "› 3. Type something else: a_bc"},  // Right
			{11, "› 3. Type something else: a_c"},   // Delete took the b
			{12, "› 3. Type something else: ac_"},   // End
			{13, "› 3. Type something else: a_c"},   // Left
			{14, "› 3. Type something else: _c"},    // Ctrl+U took the a, kept the c
			{15, "› 3. Type something else: b_c"},   // typed before the caret
			{16, "› 3. Type something else: _c"},    // Backspace took the b
			{17, "› 3. Type something else: …zzzz"}, // the text is wider than the field
			{18, "› 3. Type something else: _zzzz"}, // Home: the caret at its start
			{19, "› 3. Type something else: …zzzz"}, // End: the caret at its end
			{20, "› 3. Type something else: _"},     // Ctrl+U cleared it
			{21, "› 3. Type something else: xd_"},   // typed again
		})
		checkAskFieldCut(t, out.String())
		checkAskFramesUnchanged(t, out.String(), 22, 23, 21)
	})

	t.Run("esc leaves the field with its text and enter comes back to it", func(t *testing.T) {
		t.Parallel()
		// Down Down, Enter opens the field, "half", Esc leaves it, a number
		// without an answer does nothing in the list, Enter reopens the field, Enter answers.
		p, out := newAskPrompter(t, "\x1b[B\x1b[B\rhalf\x1b\x1b[99~9\r\r", true, 80)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{{
			Header: "Name", Question: "Pick a name?",
			Options: []ui.AskOption{{Label: "A"}, {Label: "B"}},
		}}})
		if err != nil || res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v)", res, err)
		}
		if len(res.Answers) != 1 || res.Answers[0].Custom != "half" {
			t.Fatalf("answers = %+v, want the text kept through Esc", res.Answers)
		}
		askFrameWith(t, out.String(), "› 3. Type something else: half")
	})

	t.Run("an answer given as text keeps its check when the cursor leaves", func(t *testing.T) {
		t.Parallel()
		// Answer the first question with typed text, Left to it, Up off the
		// custom row, Right to the second question, Enter on its first option,
		// Enter on the Submit tab.
		p, out := newAskPrompter(t, "\x1b[B\x1b[B\rchosen text\r"+"\x1b[D\x1b[A\x1b[C\r\r", true, 80)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{
			{Header: "Name", Question: "Pick a name?", Options: []ui.AskOption{{Label: "A"}, {Label: "B"}}},
			{Header: "Other", Question: "Pick another?", Options: []ui.AskOption{{Label: "C"}, {Label: "D"}}},
		}})
		if err != nil || res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v)", res, err)
		}
		if len(res.Answers) != 2 || res.Answers[0].Custom != "chosen text" || !slices.Equal(res.Answers[1].Selected, []string{"C"}) {
			t.Fatalf("answers = %+v, want the typed text and C", res.Answers)
		}
		askFrameWith(t, out.String(), "    3. ✓ chosen text")
	})
}

// TestAskUserScrollsALongOptionListOnAShortTerminal: when the question and its
// options do not fit, the question is cut and the option rows scroll with the
// cursor, every frame staying inside the terminal.
func TestAskUserScrollsALongOptionListOnAShortTerminal(t *testing.T) {
	t.Parallel()

	t.Run("a list taller than the terminal", func(t *testing.T) {
		t.Parallel()
		options := make([]ui.AskOption, 8)
		for i := range options {
			options[i] = ui.AskOption{Label: "opt" + strconv.Itoa(i+1)}
		}
		// Five Downs reach the sixth option, Enter takes it.
		p, out := newSizedAskPrompter(strings.Repeat("\x1b[B", 5)+"\r", true, 40, 12)
		res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{{
			Header:   "Plan",
			Question: strings.Repeat("which option ", 16),
			Options:  options,
		}}})
		if err != nil || res.Cancelled {
			t.Fatalf("AskUser = (%+v, %v)", res, err)
		}
		if len(res.Answers) != 1 || !slices.Equal(res.Answers[0].Selected, []string{"opt6"}) {
			t.Fatalf("answers = %+v, want opt6", res.Answers)
		}
		frames := askFrames(out.String())
		last := frames[max(0, len(frames)-2)]
		if !strings.Contains(last, "› 6. opt6") {
			t.Errorf("the highlighted option is not in view:\n%s", last)
		}
		if strings.Contains(last, "1. opt1") {
			t.Errorf("the list did not scroll: the first option is still shown:\n%s", last)
		}
		if !strings.Contains(last, "…") {
			t.Errorf("the question was not cut with an ellipsis:\n%s", last)
		}
		checkInlineFrames(t, out.String(), 40, 12)
	})
}
