package ui_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

type headlessTTY struct{}

func (headlessTTY) IsTerminal() bool                  { return false }
func (headlessTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (headlessTTY) Size() (cols, rows int, err error) { return 80, 24, nil }
func (headlessTTY) FlushInput() int                   { return 0 }

func newPicker(input string, tty ui.Terminal) (*ui.Prompter, *bytes.Buffer) {
	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(input),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: tty,
	})
	return ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: &out, Styles: ui.NewStyles(false)}), &out
}

func TestPickReturnsTheChosenRow(t *testing.T) {
	t.Parallel()

	items := []ui.PickItem{
		{Detail: "2m ago", Label: "fix the login bug"},
		{Detail: "3h ago", Label: "add\nretries\x1b]52;c;x\x07"},
		{Detail: "yesterday", Label: "write docs"},
	}
	cases := []struct {
		name    string
		input   string
		wantIdx int
		wantOK  bool
		wantErr error
	}{
		{"arrows", "\x1b[B\x1b[B\x1b[A\r", 1, true, nil},
		{"typing filters and enter picks the first match", "docs\r", 2, true, nil},
		{"filter matches the detail column too", "3h\r", 1, true, nil},
		{"backspace widens the filter again", "docsx\x7f\x7f\x7f\x7f\x7f\x1b[B\r", 1, true, nil},
		{"enter with no match does nothing until esc", "zzz\r\x1b", 0, false, nil},
		{"up wraps to the last row", "\x1b[A\r", 2, true, nil},
		{"esc cancels", "\x1b", 0, false, nil},
		{"ctrl+c interrupts", "\x03", 0, false, ui.ErrInputInterrupted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := newPicker(tc.input, newFakeTTY(60, 24))
			idx, ok, err := p.Pick(context.Background(), "Resume a session", items)
			if idx != tc.wantIdx || ok != tc.wantOK || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Pick = (%d, %v, %v), want (%d, %v, %v)", idx, ok, err, tc.wantIdx, tc.wantOK, tc.wantErr)
			}
			if strings.Contains(out.String(), "\x1b]52") || strings.Contains(out.String(), "add\n") {
				t.Fatalf("label not flattened and escaped:\n%q", out.String())
			}
			checkInlineFrames(t, out.String(), 60, 24)
		})
	}
}

func TestPickScrollsAndCutsRowsToTheTerminal(t *testing.T) {
	t.Parallel()

	var items []ui.PickItem
	for i := range 30 {
		items = append(items, ui.PickItem{Detail: fmt.Sprintf("%dh ago", i), Label: strings.Repeat("long first message ", 6)})
	}
	// Twenty Downs move the cursor past the first screen.
	p, out := newPicker(strings.Repeat("\x1b[B", 20)+"\r", newFakeTTY(40, 12))
	idx, ok, err := p.Pick(context.Background(), "Resume a session", items)
	if idx != 20 || !ok || err != nil {
		t.Fatalf("Pick = (%d, %v, %v), want (20, true, nil)", idx, ok, err)
	}
	checkInlineFrames(t, out.String(), 40, 12)
	if !strings.Contains(out.String(), "20h ago") || !strings.Contains(out.String(), "…") {
		t.Fatalf("cursor row not scrolled into view or labels not cut:\n%q", out.String())
	}
}

func TestPickWithoutATerminalPicksNothing(t *testing.T) {
	t.Parallel()

	p, out := newPicker("\r", headlessTTY{})
	if idx, ok, err := p.Pick(context.Background(), "Resume a session", []ui.PickItem{{Label: "a"}}); ok || err != nil || idx != 0 {
		t.Fatalf("headless Pick = (%d, %v, %v), want (0, false, nil)", idx, ok, err)
	}
	if out.Len() != 0 {
		t.Fatalf("headless Pick drew %q", out.String())
	}
}

func TestPickKeepsDetailColumnsAligned(t *testing.T) {
	t.Parallel()

	items := []ui.PickItem{
		{Detail: "just now    4 msgs", Label: "first"},
		{Detail: "46m ago    22 msgs", Label: "second"},
	}
	p, out := newPicker("\x1b", newFakeTTY(80, 24))
	if _, ok, err := p.Pick(context.Background(), "Resume a session", items); ok || err != nil {
		t.Fatalf("Pick = (%v, %v), want a cancel", ok, err)
	}
	if !strings.Contains(out.String(), "just now    4 msgs  first") || !strings.Contains(out.String(), "46m ago    22 msgs") {
		t.Fatalf("detail padding collapsed:\n%q", out.String())
	}
}

func TestPickStartsOnTheCurrentRowAndAlignsNotes(t *testing.T) {
	t.Parallel()

	items := []ui.PickItem{
		{Label: "gpt-4.1", Note: "1M context"},
		{Label: "gpt-5", Note: "400k context", Current: true},
	}
	p, out := newPicker("\r", newFakeTTY(80, 24))
	if idx, ok, err := p.Pick(context.Background(), "Select a model", items); idx != 1 || !ok || err != nil {
		t.Fatalf("Pick = (%d, %v, %v), want the current row (1) on Enter", idx, ok, err)
	}
	plain := stripANSI(out.String())
	if !strings.Contains(plain, "❯ gpt-5    400k context  (current)") || !strings.Contains(plain, "gpt-4.1  1M context") {
		t.Fatalf("rows not aligned or current not marked:\n%q", plain)
	}
}

func TestPickSaysNoMatchesAndFitsItsHint(t *testing.T) {
	t.Parallel()

	var items []ui.PickItem
	for i := range 30 {
		items = append(items, ui.PickItem{Label: fmt.Sprintf("model-%d", i)})
	}
	p, out := newPicker("zzz\x1b", newFakeTTY(60, 12))
	if _, ok, _ := p.Pick(context.Background(), "Select a model", items); ok {
		t.Fatal("Pick picked a row on esc")
	}
	plain := stripANSI(out.String())
	if !strings.Contains(plain, "no matches") || strings.Contains(plain, "session") {
		t.Errorf("an empty filter should say \"no matches\" for any list:\n%s", plain)
	}
	// 60 columns cannot hold every key: the navigation hint goes first, the
	// keys to pick and cancel stay whole.
	if !strings.Contains(plain, "1/30 · type to filter · enter to select · esc to cancel") || strings.Contains(plain, "navigate") {
		t.Errorf("hint not fitted to 60 columns:\n%s", plain)
	}
}

func TestPickKeyActsOnTheHighlightedRowWhileTheFilterIsEmpty(t *testing.T) {
	t.Parallel()

	keys := []ui.PickKey{{Key: 'd', Label: "remove"}, {Key: 'f', Label: "set fast"}}
	items := []ui.PickItem{
		{Label: "gpt-4.1", Keys: keys},
		{Label: "deepseek-coder", Keys: keys},
		{Label: "+ Add model…"},
	}
	cases := []struct {
		name    string
		input   string
		wantIdx int
		wantKey rune
		wantOK  bool
	}{
		{"d on the second row", "\x1b[Bd", 1, 'd', true},
		{"f on the first row", "f", 0, 'f', true},
		{"enter has no key", "\r", 0, 0, true},
		{"once a filter is typed the letters filter", "co\x1b[Hd\r", 1, 0, true},
		{"after a slash the first letter filters too", "/dee\r", 1, 0, true},
		{"a key pressed twice at once acts once", "dd", 0, 'd', true},
		{"a paste is text for the filter", "\x1b[200~deepseek\n\x1b[201~\r", 1, 0, true},
		{"a slash taken back gives the keys back", "/\x7f\x1b[Bd", 1, 'd', true},
		{"a row without the key ignores it", "\x1b[B\x1b[Bd\r", 2, 0, true},
		{"esc cancels", "\x1b", 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := newPicker(tc.input, newFakeTTY(80, 24))
			idx, key, ok, err := p.PickKey(context.Background(), "Select a model", items)
			if idx != tc.wantIdx || key != tc.wantKey || ok != tc.wantOK || err != nil {
				t.Fatalf("PickKey = (%d, %q, %v, %v), want (%d, %q, %v)", idx, key, ok, err, tc.wantIdx, tc.wantKey, tc.wantOK)
			}
			checkInlineFrames(t, out.String(), 80, 24)
		})
	}

	t.Run("the cursor starts where the list was left", func(t *testing.T) {
		t.Parallel()
		p, _ := newPicker("\r", newFakeTTY(80, 24))
		if idx, _, _, _ := p.PickKey(context.Background(), "Select a model", []ui.PickItem{{Label: "a", Current: true}, {Label: "b", Start: true}}); idx != 1 {
			t.Errorf("picked row %d", idx)
		}
	})
	t.Run("the footer names the highlighted row's keys", func(t *testing.T) {
		t.Parallel()
		p, out := newPicker("\x1b[B\x1b[B\x1b", newFakeTTY(100, 24))
		_, _, _, _ = p.PickKey(context.Background(), "Select a model", items)
		frames := strings.Split(out.String(), "\r\x1b[J")
		if first := stripANSI(frames[1]); !strings.Contains(first, "↑/↓ to navigate · d remove · f set fast · / to filter") {
			t.Errorf("first frame hint:\n%s", first)
		}
		if last := stripANSI(frames[len(frames)-2]); strings.Contains(last, "to remove") {
			t.Errorf("the add row offers no keys, yet the hint names them:\n%s", last)
		}
	})
	t.Run("a narrow footer keeps the keys", func(t *testing.T) {
		t.Parallel()
		p, out := newPicker("\x1b", newFakeTTY(44, 24))
		_, _, _, _ = p.PickKey(context.Background(), "Select a model", items)
		plain := stripANSI(out.String())
		if !strings.Contains(plain, "d remove · f set fast") {
			t.Errorf("keys cut from a 44-column hint:\n%s", plain)
		}
		checkInlineFrames(t, out.String(), 44, 24)
	})
}

func TestConfirmAndAskLine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input   string
		want    bool
		wantErr error
	}{
		{"y", true, nil}, {"Y", true, nil}, {"1", true, nil}, {"\r", true, nil}, {"\x1b[B\r", false, nil},
		{"n", false, nil}, {"2", false, nil}, {"\x1b", false, nil},
		{"\x03", false, ui.ErrInputInterrupted}, {"\x04", false, ui.ErrInputInterrupted},
	} {
		p, out := newPicker(tc.input, newFakeTTY(80, 24))
		got, err := p.Confirm(context.Background(), "remove gpt-5 from your models?")
		if got != tc.want || !errors.Is(err, tc.wantErr) {
			t.Errorf("Confirm(%q) = (%v, %v), want (%v, %v)", tc.input, got, err, tc.want, tc.wantErr)
		}
		if plain := stripANSI(out.String()); !strings.Contains(plain, "remove gpt-5 from your models?") || !strings.Contains(plain, "2. No (esc)") {
			t.Errorf("question not shown: %q", out.String())
		}
	}

	p, _ := newPicker("\r256k\r\x1b", newFakeTTY(80, 24))
	for _, want := range []struct {
		val string
		ok  bool
	}{{"128k", true}, {"256k", true}, {"", false}} {
		val, ok, err := p.AskLine(context.Background(), "context window", "128k")
		if val != want.val || ok != want.ok || err != nil {
			t.Errorf("AskLine = (%q, %v, %v), want (%q, %v)", val, ok, err, want.val, want.ok)
		}
	}

	headless, out := newPicker("y\rname\r", headlessTTY{})
	if yes, err := headless.Confirm(context.Background(), "ok?"); yes || err != nil {
		t.Errorf("headless Confirm = (%v, %v)", yes, err)
	}
	if _, ok, err := headless.AskLine(context.Background(), "name", ""); ok || err != nil {
		t.Errorf("headless AskLine = (%v, %v)", ok, err)
	}
	if out.Len() != 0 {
		t.Errorf("headless dialogs drew %q", out.String())
	}
}
