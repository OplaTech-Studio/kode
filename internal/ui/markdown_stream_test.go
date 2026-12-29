package ui_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestMarkdownBlocksGetExactlyOneBlankLineBetweenThem(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"",
		"",
		"Intro paragraph",
		"continues here.",
		"# Heading",
		"Text right under it.",
		"- one",
		"- two",
		"```go",
		"x := 1",
		"",
		"```",
		"| a | b |",
		"| - | - |",
		"| 1 | 2 |",
		"> quoted",
		"> still quoted",
		"",
		"",
		"",
		"Second paragraph.",
		"## Another",
		"## Heading pair",
		"",
		"",
	}, "\n")
	want := strings.Join([]string{
		"⏺ Intro paragraph",
		"  continues here.",
		"",
		"  Heading",
		"",
		"  Text right under it.",
		"",
		"  • one",
		"  • two",
		"",
		"  x := 1",
		"",
		"",
		"  ┌─────┬─────┐",
		"  │ a   │ b   │",
		"  ├─────┼─────┤",
		"  │ 1   │ 2   │",
		"  └─────┴─────┘",
		"",
		"  │ quoted",
		"  │ still quoted",
		"",
		"  Second paragraph.",
		"",
		"  Another",
		"",
		"  Heading pair",
		"",
	}, "\n")

	for _, chunk := range []int{0, 1, 3, 7} {
		if got := renderMD(src, true, 58, chunk); got != want {
			t.Errorf("chunk size %d:\n%s\nwant:\n%s", chunk, got, want)
		}
	}
}

func TestMarkdownCRLFStreamClosesCodeFences(t *testing.T) {
	t.Parallel()

	src := "Intro\r\n```go\r\nx := 1\r\n```\r\nafter the block\r\n"
	for _, chunk := range []int{0, 1, 2, 5} {
		out := renderMD(src, true, 60, chunk)
		if strings.Contains(out, `\x0d`) {
			t.Errorf("chunk %d: carriage return shown as an escape:\n%s", chunk, out)
		}
		if !strings.Contains(out, "\n  x := 1\n") {
			t.Errorf("chunk %d: code line not clean:\n%s", chunk, out)
		}
		if !strings.Contains(out, "\n  after the block\n") {
			t.Errorf("chunk %d: text after the closing fence stayed inside the block:\n%s", chunk, out)
		}
	}

	// A lone carriage return is still escaped, also when it ends a chunk.
	for _, chunk := range []int{0, 2} {
		if out := renderMD("a\rb", true, 60, chunk); !strings.Contains(out, `a\x0db`) {
			t.Errorf("chunk %d: lone CR = %q, want it escaped", chunk, out)
		}
	}
	var raw bytes.Buffer
	s := ui.NewRenderer(&raw, ui.NewStyles(true)).BeginStream()
	_ = s.WriteText("line one\r")
	_ = s.WriteText("\nline two\r")
	_ = s.Finish()
	if got := raw.String(); got != "line one\nline two\\x0d\n" {
		t.Errorf("raw stream = %q", got)
	}
}

func TestMarkdownEmphasisNeedsFlankingDelimiters(t *testing.T) {
	t.Parallel()

	literal := "Match **/*.go and src/*/x/*.go, then a * b * c and 2*3*4."
	if out := renderMD(literal, true, 100, 0); !strings.Contains(out, literal) {
		t.Errorf("globs or operators changed:\n%s", out)
	}
	if out := renderMD(literal, false, 100, 0); strings.Contains(out, "\x1b[3m") || strings.Contains(out, "\x1b[1m") {
		t.Errorf("globs or operators were styled: %q", out)
	}

	styled := renderMD("An *italic* word, **bold** text and _under_ plus snake_case_name. Tệp **“Bảng giá”** giảm **-5%**.", false, 100, 0)
	for _, want := range []string{"\x1b[1m“Bảng\x1b[0m \x1b[1mgiá”\x1b[0m", "\x1b[1m-5%\x1b[0m", "\x1b[3mitalic\x1b[0m", "\x1b[1mbold\x1b[0m", "\x1b[3munder\x1b[0m", "snake_case_name"} {
		if !strings.Contains(styled, want) {
			t.Errorf("missing %q in %q", want, styled)
		}
	}
}

// Strong text may begin with a sign; a glob has two stars too, but nothing ends it.
func TestStrongTextMayBeginWithASign(t *testing.T) {
	t.Parallel()

	const text = "Type **/model** or edit **.env**, **+5%** and **~57%** of **<50ms**; match **/*.go and **/*.js, 2 ** 3."
	for _, chunk := range []int{0, 1, 7} {
		out := renderMD(text, false, 200, chunk)
		for _, want := range []string{"/model", ".env", "+5%", "~57%", "<50ms"} {
			if !strings.Contains(out, "\x1b[1m"+want+"\x1b[0m") {
				t.Errorf("in pieces of %d %q is not strong: %q", chunk, want, out)
			}
		}
		if !strings.Contains(out, "match **/*.go and **/*.js, 2 ** 3.") {
			t.Errorf("in pieces of %d a glob changed: %q", chunk, out)
		}
	}
}

// A table that is too wide for the window loses the blanks around its cells first and its
// lines then, but no number is ever cut and each can be told by its column.
func TestMarkdownWideTableStaysReadableInANarrowWindow(t *testing.T) {
	t.Parallel()

	src := "| Hàng | z₁ | z₂ | z₃ | e^(z₁−c) | e^(z₂−c) | e^(z₃−c) | Tổng | P₁ | P₂ | P₃ |\n|---|---|---|---|---|---|---|---|---|---|---|\n" +
		"| 1 | 1.0 | 2.0 | 3.0 | 0.135 | 0.368 | 1.000 | 1.503 | 0.090 | 0.245 | 0.665 |\n"
	for cols, want := range map[int]string{
		120: "│ 1    │ 1.0 │ 2.0 │ 3.0 │ 0.135    │ 0.368    │ 1.000    │ 1.503 │ 0.090 │ 0.245 │ 0.665 │",
		80:  "│1   │1.0│2.0│3.0│0.135   │0.368   │1.000   │1.503│0.090│0.245│0.665│",
		60:  "- Hàng: 1 · z₁: 1.0 · z₂: 2.0 · z₃: 3.0 · e^(z₁−c): 0.135",
	} {
		out := renderMD(src, true, cols, 0)
		if !strings.Contains(out, want) {
			t.Errorf("%d columns: no %q in\n%s", cols, want, out)
		}
		assertMaxWidth(t, out, cols)
	}
}

func TestMarkdownCodeBlockHasNoFrameOrLabel(t *testing.T) {
	t.Parallel()

	for _, noColor := range []bool{true, false} {
		out := renderMD("Intro\n```"+strings.Repeat("x", 120)+"\ncode\n```\nafter\n", noColor, 40, 0)
		if strings.ContainsAny(out, "╭╰│") || strings.Contains(out, "xxx") {
			t.Errorf("noColor=%v: frame or language label drawn:\n%s", noColor, out)
		}
		if plain := stripANSI(out); plain != "⏺ Intro\n\n  code\n\n  after\n" {
			t.Errorf("noColor=%v: got %q", noColor, plain)
		}
	}
}

func TestMarkdownCodeLinesWrapAtTheirIndentInsideLists(t *testing.T) {
	t.Parallel()

	// 30 columns: rows end at column 29, so 25 code cells fit after "  " and
	// the item's 2-column content indent.
	src := "- item\n  ```\n  " + strings.Repeat("a", 40) + "\n  ```\n"
	want := strings.Join([]string{
		"⏺ • item",
		"",
		"    " + strings.Repeat("a", 25),
		"    " + strings.Repeat("a", 15),
		"",
	}, "\n")
	for _, chunk := range []int{0, 1, 4} {
		if got := renderMD(src, true, 30, chunk); got != want {
			t.Errorf("chunk %d:\n%q\nwant:\n%q", chunk, got, want)
		}
	}
}

func TestMarkdownLongParagraphPrintsRowsWhileStreaming(t *testing.T) {
	t.Parallel()

	para := strings.Repeat("streaming words keep arriving ", 20)
	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	r.SetInteractive(func() int { return 40 })
	s := r.BeginStream()
	for i := 0; i < len(para); i += 3 {
		_ = s.WriteText(para[i:min(len(para), i+3)])
	}
	if rows := strings.Count(buf.String(), "\n"); rows < 10 {
		t.Fatalf("only %d rows printed before the line ended:\n%s", rows, buf.String())
	}
	_ = s.Finish()
	if whole := renderMD(para, true, 40, 0); buf.String() != whole {
		t.Errorf("streamed rows differ from the whole render:\n%s\nwant:\n%s", buf.String(), whole)
	}

	// Markup across a row boundary, an unclosed glob, a long word and a list
	// item all end up exactly as when rendered whole.
	for _, src := range []string{
		"Here **a bold phrase that spans the row boundary** then `some code here` and [a link](https://example.com/path) end.",
		"Files matching **/*.go are scanned when the index refreshes after edits land.",
		"Token " + strings.Repeat("Zm9vYmFy", 40) + " done.",
		"- a list item that is long enough to wrap over several rows of output\n",
		"> a quoted line that is long enough to wrap over several rows of output\n",
	} {
		for _, chunk := range []int{1, 4} {
			if got, want := renderMD(src, true, 40, chunk), renderMD(src, true, 40, 0); got != want {
				t.Errorf("chunk %d of %q:\n%s\nwant:\n%s", chunk, src, got, want)
			}
		}
	}
}

func TestStreamOutputHookRunsBeforeFirstPrintedRow(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	calls, bufAtCall := 0, -1
	r.OnStreamOutput(func() {
		calls++
		bufAtCall = buf.Len()
	})
	s := r.BeginStream()
	_ = s.WriteText("Hello wor")
	if calls != 0 {
		t.Fatalf("hook ran before any row was printed")
	}
	_ = s.WriteText("ld\nmore\n")
	_ = s.Finish()
	if calls != 1 || bufAtCall != 0 {
		t.Fatalf("hook calls = %d, buffer length at call = %d; want 1 call before any byte", calls, bufAtCall)
	}
}

// assertLinearTime fails when one large input costs far more than the same
// bytes in sixteen parts, as work that grows faster than the input does. Both
// sides are equal work, so a slow or busy machine slows them alike, which a
// time limit or one short run cannot promise. Callers run alone, not parallel.
func assertLinearTime(t *testing.T, name string, input func(scale int) string, render func(src string)) {
	t.Helper()
	small, large := input(1), input(16)
	timed := func(src string, times int) time.Duration {
		start := time.Now()
		for range times {
			render(src)
		}
		return time.Since(start)
	}
	var parts, whole time.Duration
	for range 3 { // a busy machine may spoil one measurement, hardly all three
		parts, whole = timed(small, 16), timed(large, 1)
		if whole <= 3*parts {
			return
		}
	}
	t.Errorf("%s: render time grows faster than linear: %v for %d KiB in sixteen parts, %v in one", name, parts, len(large)>>10, whole)
}

func TestMarkdownLongLinesRenderInLinearTime(t *testing.T) {
	render := func(src string) { _ = renderMD(src, false, 80, 4) }
	for name, input := range map[string]func(scale int) string{
		"single word":     func(scale int) string { return strings.Repeat("Zm9v", scale*(2<<10)) },
		"underscore line": func(scale int) string { return strings.Repeat(" _a", scale*(8<<10)/3) },
		"short words":     func(scale int) string { return strings.Repeat("Zm9v _a ", scale*(1<<10)) },
		"markdown-size lines": func(scale int) string {
			var mixed strings.Builder
			for _, unit := range []string{" _a", "*a ", "[a", "``a", "~~a ", "\\*", "a**"} {
				mixed.WriteString(strings.Repeat(unit, scale*(1<<10)/len(unit)) + "\n")
			}
			return mixed.String()
		},
	} {
		assertLinearTime(t, name, input, render)
	}
}

func assertMaxWidth(t *testing.T, out string, cols int) {
	t.Helper()
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := uniseg.StringWidth(stripANSI(line)); w > cols {
			t.Errorf("line %d is %d columns wide, over %d: %q", i+1, w, cols, line)
		}
	}
}
