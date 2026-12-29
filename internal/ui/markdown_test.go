package ui_test

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func stripANSI(s string) string {
	return ansiRE.ReplaceAllString(s, "")
}

func renderMD(text string, noColor bool, width int, chunkSize int) string {
	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(noColor))
	r.SetInteractive(func() int { return width })
	s := r.BeginStream()
	if chunkSize <= 0 {
		_ = s.WriteText(text)
	} else {
		for i := 0; i < len(text); i += chunkSize {
			end := min(len(text), i+chunkSize)
			_ = s.WriteText(text[i:end])
		}
	}
	_ = s.Finish()
	return buf.String()
}

func TestMarkdownRendererCoversConstructsAndChunkSplits(t *testing.T) {
	t.Parallel()

	sample := strings.Join([]string{
		"# Top Heading",
		"",
		"Normal paragraph with **bold text**, *italic*, `inline_code`, and snake_case_name plus [docs](https://example.com).",
		"",
		"## Sub Heading",
		"",
		"- First item with **emphasis** that wraps cleanly across narrow columns without breaking words",
		"- Second item",
		"  - Nested bullet",
		"1. Numbered step one",
		"",
		"> Quoted architectural note about streaming.",
		"",
		"---",
		"",
		"```go",
		"package main",
		"",
		"func main() {",
		"\t// comment line",
		"\tmsg := \"hello\"",
		"\t_ = msg",
		"}",
		"```",
		"",
		"| Name | Status |",
		"| --- | --- |",
		"| gopls | ready |",
		"| vtsls | lazy |",
	}, "\n")

	wholeColor := renderMD(sample, false, 72, 0)
	chunkedColor := renderMD(sample, false, 72, 3)
	if wholeColor != chunkedColor {
		t.Fatalf("chunked streaming output diverged from whole output:\n--- whole ---\n%q\n--- chunked ---\n%q", wholeColor, chunkedColor)
	}

	// Single-byte chunks (splitting multi-byte UTF-8 and markdown tokens) must also match exactly.
	utf8Sample := "Tiếng Việt **in đậm** và `mã_nguồn`.\n```go\n\tx := \"chào\"\n```\n"
	if a, b := renderMD(utf8Sample, false, 60, 0), renderMD(utf8Sample, false, 60, 1); a != b {
		t.Fatalf("1-byte chunked Vietnamese markdown diverged:\nwhole=%q\n1byte=%q", a, b)
	}

	plain := stripANSI(wholeColor)

	// Starts with Claude Code-style ⏺ marker.
	if !strings.HasPrefix(plain, "⏺ ") {
		t.Errorf("expected answer block to start with ⏺ marker, got:\n%q", plain[:min(len(plain), 40)])
	}
	// Headings rendered cleanly without raw "## ".
	if strings.Contains(plain, "# Top Heading") || strings.Contains(plain, "## Sub Heading") {
		t.Errorf("raw heading hashes leaked into output:\n%s", plain)
	}
	if !strings.Contains(plain, "Top Heading") || !strings.Contains(plain, "Sub Heading") {
		t.Errorf("heading text missing:\n%s", plain)
	}
	// Inline markdown parsed without raw ** markers and without corrupting snake_case_name.
	if strings.Contains(plain, "**bold text**") || !strings.Contains(plain, "bold text") {
		t.Errorf("bold syntax not rendered:\n%s", plain)
	}
	if !strings.Contains(plain, "snake_case_name") {
		t.Errorf("snake_case_name corrupted by italic parser:\n%s", plain)
	}
	if !strings.Contains(plain, "docs (https://example.com)") {
		t.Errorf("markdown link not rendered:\n%s", plain)
	}
	// Bold and italic SGR codes appear in colored mode.
	if !strings.Contains(wholeColor, "\x1b[1m") || !strings.Contains(wholeColor, "\x1b[3m") {
		t.Errorf("expected bold and italic ANSI SGR codes in colored markdown output")
	}
	// Lists & blockquote markers rendered cleanly.
	if !strings.Contains(plain, "• First item") || !strings.Contains(plain, "1. Numbered step one") {
		t.Errorf("list markers missing:\n%s", plain)
	}
	if !strings.Contains(plain, "│ Quoted architectural note") {
		t.Errorf("blockquote bar missing:\n%s", plain)
	}
	// Code block has no frame, 4-space tab expansion, and syntax highlighting in color mode.
	if strings.Contains(plain, "╭") || strings.Contains(plain, "╰") || strings.Contains(plain, "│ package") {
		t.Errorf("code block drawn with a frame:\n%s", plain)
	}
	if !strings.Contains(plain, "\n      // comment line\n") {
		t.Errorf("expected tab expanded to 4 spaces inside code block:\n%s", plain)
	}
	if strings.Contains(plain, "```") {
		t.Errorf("raw code fence leaked:\n%s", plain)
	}
	// Table rendered with Unicode box borders and aligned cells.
	for _, want := range []string{"┌", "┼", "└", "│ Name", "│ gopls", "│ vtsls"} {
		if !strings.Contains(plain, want) {
			t.Errorf("table missing %q:\n%s", want, plain)
		}
	}
}

func TestMarkdownRendererNoColorNarrowTerminalAndSanitization(t *testing.T) {
	t.Parallel()

	text := "Paragraph with **bold**, `code`, and malicious \x1b]52;c;ZXZpbA==\x07\u202e text that wraps cleanly at narrow width.\n\n" +
		"| ColumnOne | ColumnTwo |\n| --- | --- |\n| alpha_value | beta_value |\n"

	out := renderMD(text, true, 44, 5)
	if strings.ContainsRune(out, '\x1b') {
		t.Fatalf("NO_COLOR markdown must contain zero ESC bytes:\n%q", out)
	}
	if strings.ContainsRune(out, '\u202e') {
		t.Fatalf("raw bidi override leaked in markdown output:\n%q", out)
	}
	if !strings.Contains(out, `\x1b]52;c;ZXZpbA==\x07`) {
		t.Fatalf("expected sanitized OSC escape text in output:\n%q", out)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := uniseg.StringWidth(line); w > 44 {
			t.Errorf("line %d width %d exceeds narrow terminal width 44: %q", i+1, w, line)
		}
	}
	// Words must not be split mid-word when they fit on the next line.
	if strings.Contains(out, "malicio\n") || strings.Contains(out, "Paragra\n") {
		t.Errorf("word was split mid-word:\n%s", out)
	}
}

func TestShortenPathLeftTruncationAndTilde(t *testing.T) {
	t.Parallel()

	if got := ui.ShortenPath("/Users/alice/GolandProjects/kode", "/Users/alice", 40); got != "~/GolandProjects/kode" {
		t.Errorf("ShortenPath full = %q, want ~/GolandProjects/kode", got)
	}
	narrow := ui.ShortenPath("/Users/alice/workspace/deep/nested/kode", "/Users/alice", 18)
	if !strings.HasPrefix(narrow, "…/") || !strings.HasSuffix(narrow, "/kode") || uniseg.StringWidth(narrow) > 18 {
		t.Errorf("ShortenPath narrow = %q (width %d), want left-truncated ending in /kode <= 18 cols", narrow, uniseg.StringWidth(narrow))
	}
}

func TestToolStatusMarkersAndFriendlyAPIErrors(t *testing.T) {
	t.Parallel()

	var okBuf, errBuf bytes.Buffer
	ui.NewRenderer(&okBuf, ui.NewStyles(true)).ToolStatus("main", "edit_file main.go", "+2 -1", false)
	ui.NewRenderer(&errBuf, ui.NewStyles(true)).ToolStatus("main", "edit_file main.go", "old_text not found", true)

	if got, want := okBuf.String(), "⏺ Update(main.go)\n  ⎿  Updated main.go with 2 additions and 1 removal\n"; got != want {
		t.Errorf("ok status = %q, want %q", got, want)
	}
	if got, want := errBuf.String(), "⏺ Update(main.go)\n  ⎿  Error: old_text not found\n"; got != want {
		t.Errorf("err status = %q, want %q: the failure must read as one in NO_COLOR", got, want)
	}

	var apiErrBuf bytes.Buffer
	ui.NewRenderer(&apiErrBuf, ui.NewStyles(true)).Error(`upstream http status 429: {"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`)
	if got := apiErrBuf.String(); got != "  ✗ API 429: rate limit exceeded\n\n" {
		t.Errorf("friendly API error = %q, want the ✗ block and its blank line", got)
	}
}

type mdFakeTTY struct{ cols int }

func (f mdFakeTTY) IsTerminal() bool         { return true }
func (f mdFakeTTY) MakeRaw() (func(), error) { return func() {}, nil }
func (f mdFakeTTY) Size() (int, int, error)  { return f.cols, 24, nil }
func (f mdFakeTTY) FlushInput() int          { return 0 }

func TestEditorCtrlLMenuAlignmentAndShadedPrompt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader("\x0c/p\r"),
		Out:      &out,
		Styles:   ui.NewStyles(false),
		Terminal: mdFakeTTY{cols: 80},
		Commands: func() []ui.SlashItem {
			return []ui.SlashItem{
				{Name: "permissions", ArgHint: "[cycle]", Description: "Show or cycle permission mode"},
				{Name: "mascot", ArgHint: "[description|reset]", Description: "Redraw mascot"},
			}
		},
	})
	line, err := ed.ReadLine(context.Background(), "> ")
	// Enter on a partial name runs the highlighted command.
	if err != nil || line != "/permissions" {
		t.Fatalf("ReadLine = (%q, %v), want (/permissions, nil)", line, err)
	}
	raw := out.String()
	if !strings.Contains(raw, "\x1b[2J\x1b[H") {
		t.Errorf("expected Ctrl+L to clear screen (\\x1b[2J\\x1b[H)")
	}
	// The menu lists names only, aligned to one column; argument hints show
	// dim after the cursor once a name is typed.
	if !strings.Contains(stripANSI(raw), "› /permissions      Show or cycle permission mode") {
		t.Errorf("expected aligned slash menu with › selector, got:\n%s", stripANSI(raw))
	}
	if !strings.Contains(raw, "\x1b[48;5;236;38;5;252m") {
		t.Errorf("expected shaded user prompt on submit when color is enabled")
	}
}

func TestCodeInAListFitsANarrowTerminal(t *testing.T) {
	t.Parallel()
	indent := strings.Repeat(" ", 12)
	for _, row := range strings.Split(renderMD("- item\n"+indent+"```\n"+indent+strings.Repeat("x", 60)+"\n"+indent+"```\n", true, 24, 0), "\n") {
		if w := uniseg.StringWidth(row); w > 23 {
			t.Errorf("a row of %d columns: %q", w, row)
		}
	}
}

// A pipe in code is no column, and what is too much for the header is still shown.
func TestTableKeepsEveryWord(t *testing.T) {
	t.Parallel()
	src := "| Command | For | Note |\n|---|---|---|\n| `a|b` | dùng | x |\n| ``c`|d`` | `e\\|f` | y |\n| p | q | r | s |\n| a ` b | c | d |\n"
	got := regexp.MustCompile(` +`).ReplaceAllString(renderMD(src, true, 80, 0), " ")
	for _, row := range []string{"a|b │ dùng │ x", "c`|d │ e|f │ y", "p │ q │ r | s", "a ` b │ c │ d"} {
		if !strings.Contains(got, row) {
			t.Errorf("no row %q in\n%s", row, got)
		}
	}
}
