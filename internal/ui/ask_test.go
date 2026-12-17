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
		if len(lines) > rows-1 {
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
				p, out := newSizedAskPrompter(tc.input, noColor, 40, 24)
				res, err := p.AskUser(context.Background(), ui.AskPrompt{Questions: []ui.AskQuestion{tc.question}})
				if err != nil {
					t.Fatalf("AskUser: %v", err)
				}
				tc.check(t, res)
				checkInlineFrames(t, out.String(), 40, 24)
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
		if !strings.Contains(out.String(), "3. a_bc") {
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
