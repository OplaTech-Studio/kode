package ui_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestMarkdownTableInsideQuoteWithoutBlankLine(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"> Coding agent, window 3.000 token. Hệ thống ghép các mảnh theo thứ tự và giữ ngữ cảnh trong khung cho đến khi đầy:",
		"> | Mảnh | Nội dung | Tổng token đến mảnh đó |",
		"> |---|---|---|",
		"> | 1 | system prompt: \"bạn là Rust assistant\" | 250 |",
		"> | 2 | lịch sử hội thoại | 1.250 |",
		"",
		"Ngoài trích dẫn.",
	}, "\n")

	for _, cols := range []int{90, 60, 40, 26, 22} {
		whole := renderMD(src, true, cols, 0)
		for _, chunk := range []int{1, 3, 7} {
			if got := renderMD(src, true, cols, chunk); got != whole {
				t.Errorf("width %d chunk %d diverged:\n%s\nwant:\n%s", cols, chunk, got, whole)
			}
		}
		assertMaxWidth(t, whole, cols)
		if strings.Contains(whole, "|---|---|---|") {
			t.Errorf("width %d leaked raw table separator:\n%s", cols, whole)
		}
		for _, word := range []string{"Mảnh", "system", "prompt", "1.250"} {
			if !strings.Contains(whole, word) {
				t.Errorf("width %d missing %q in:\n%s", cols, word, whole)
			}
		}
		if !strings.Contains(whole, "\n\n  Ngoài trích dẫn.\n") {
			t.Errorf("width %d trailing paragraph outside quote malformed:\n%s", cols, whole)
		}
	}

	// At width 26 the table drops cell padding to stay inside the quote; at 22
	// it switches to wrapped "Header: value" rows, still inside the quote bar.
	tight := renderMD(src, true, 26, 0)
	if !strings.Contains(tight, "│ │Mảnh│") {
		t.Errorf("tight quoted table missing unpadded borders inside quote:\n%s", tight)
	}
	narrow := renderMD(src, true, 22, 0)
	if !strings.Contains(narrow, "│ - Mảnh: 1") {
		t.Errorf("narrow quoted table fallback missing quote bar:\n%s", narrow)
	}

	wide := renderMD(src, true, 90, 0)
	for _, want := range []string{"⏺ │ Coding agent", "\n  │\n", "  │ ┌", "  │ ├", "  │ └"} {
		if !strings.Contains(wide, want) {
			t.Errorf("missing %q in wide quoted table:\n%s", want, wide)
		}
	}
	colored := renderMD(src, false, 90, 3)
	if stripANSI(colored) != wide {
		t.Errorf("colored quoted table stripped differs from noColor:\n%s\nwant:\n%s", stripANSI(colored), wide)
	}
}

func TestMarkdownBlocksInsideQuote(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"> ## Tiêu đề",
		">",
		"> - mục một với **in đậm** và $x^2$",
		">   - mục con",
		"> 1. bước một",
		">",
		"> ```go",
		"> func main() {",
		">     // > giữ nguyên trong code",
		">",
		">     return",
		"> }",
		"> ```",
		">",
		"> $$",
		"> a = \\frac{b}{c}",
		"> $$",
		">",
		"> ---",
		">",
		"> > | K | V |",
		"> > |---|---:|",
		"> > | p | 10 |",
		">",
		"> Hết trích dẫn.",
	}, "\n")

	whole := renderMD(src, true, 72, 0)
	for _, chunk := range []int{1, 5} {
		if got := renderMD(src, true, 72, chunk); got != whole {
			t.Errorf("chunk %d diverged:\n%s\nwant:\n%s", chunk, got, whole)
		}
	}
	assertMaxWidth(t, whole, 72)

	for _, want := range []string{
		"⏺ │ Tiêu đề",
		"  │ • mục một với in đậm và x²",
		"  │   • mục con",
		"  │ 1. bước một",
		"  │ func main() {",
		"  │     // > giữ nguyên trong code",
		"  │     return",
		"  │     a = ───",
		"  │ ───",
		"  │ │ ┌",
		"  │ │ │ K",
		"  │ │ │ p   │  10 │",
		"  │ Hết trích dẫn.",
	} {
		if !strings.Contains(whole, want) {
			t.Errorf("missing %q in:\n%s", want, whole)
		}
	}
	if strings.Contains(whole, "```") || strings.Contains(whole, "$$") || strings.Contains(whole, "|---|") {
		t.Errorf("raw block markers leaked in:\n%s", whole)
	}

	// CodeBlocks extracts fenced code blocks inside quotes without quote markers.
	blocks := ui.CodeBlocks(src)
	if len(blocks) != 1 || blocks[0].Lang != "go" || !strings.Contains(blocks[0].Code, "    // > giữ nguyên trong code") || strings.Contains(blocks[0].Code, "\n> ") {
		t.Errorf("CodeBlocks(quoted) = %+v", blocks)
	}
}

func TestMarkdownQuotedCodeLiteralGreaterThanAndWideFormula(t *testing.T) {
	t.Parallel()

	// A code line inside a quote starting with "> " stays literal code, not a nested quote.
	codeInQuote := "> ```sh\n> > out.txt\n> ```\nAfter\n"
	got := renderMD(codeInQuote, true, 60, 2)
	want := "⏺ │ > out.txt\n\n  After\n"
	if got != want {
		t.Errorf("literal > in quoted code:\ngot:  %q\nwant: %q", got, want)
	}

	// A wide display formula inside a quote stays within the quote's remaining width.
	formula := "> $$f(x) = \\frac{\\text{first long term}}{2} = \\text{second long term} = \\text{third}$$\n"
	fOut := renderMD(formula, true, 48, 3)
	assertMaxWidth(t, fOut, 48)
	if !strings.Contains(fOut, "│") || strings.Contains(fOut, "$$") {
		t.Errorf("quoted wide formula malformed:\n%s", fOut)
	}

	// Pipe lines without a separator row inside a quote render as italic quoted prose.
	notTable := "> | just | pipes |\n> | no sep |\n"
	ntColor := renderMD(notTable, false, 60, 2)
	if !strings.Contains(ntColor, "\x1b[2m\x1b[3m| just | pipes |") && !strings.Contains(ntColor, "\x1b[2m") {
		t.Errorf("quoted non-table pipe lines missing quote style: %q", ntColor)
	}
	if strings.Contains(stripANSI(ntColor), "┌") {
		t.Errorf("non-table pipe lines drawn as a table:\n%s", stripANSI(ntColor))
	}

	// Unclosed formula inside a quote flushes cleanly inside the quote when the quote ends.
	unclosed := "> $$\n> x + y\n\nOutside\n"
	uOut := renderMD(unclosed, true, 60, 2)
	if !strings.Contains(uOut, "⏺ │ $$\n  │ x + y\n\n  Outside\n") {
		t.Errorf("unclosed formula in quote:\n%q", uOut)
	}
}
