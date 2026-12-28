package codeindex_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

func TestFormatOutlineWithoutSymbolsAndWithFallbackLabels(t *testing.T) {
	t.Parallel()

	if got := codeindex.FormatOutline("empty.go", codeindex.ParsedFile{Language: "go", LineCount: 0}); !strings.Contains(got, "no declarations extracted") {
		t.Errorf("empty outline = %q", got)
	}
	parsed := codeindex.ParsedFile{
		RelPath:   "x.go",
		Language:  "go",
		LineCount: 3,
		Symbols: []codeindex.SymbolOutline{
			{Name: "Run", Kind: "func", StartLine: 1, EndLine: 1, TopLevel: true},
			{Name: "Read", Kind: "method", Receiver: "T", StartLine: 2, EndLine: 2},
			{Name: "helper", Kind: "func", Signature: "func helper()", StartLine: 3, EndLine: 3, TopLevel: true},
		},
	}
	out := codeindex.FormatOutline("x.go", parsed)
	for _, want := range []string{"L1 ", "func Run", "L2 ", "    ", "method (T) Read", "func helper()"} {
		if !strings.Contains(out, want) {
			t.Errorf("outline = %q, missing %q", out, want)
		}
	}
}

func TestParseFileMarkdownHeadingsAndEmptySource(t *testing.T) {
	t.Parallel()

	src := "# Top Title\nbody\n## \n#### too deep\n#nospace\n### Sub Section\nmore\n# Last\n"
	parsed, err := codeindex.ParseFile(context.Background(), "", "README.md", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, sym := range parsed.Symbols {
		names = append(names, sym.Name)
	}
	if strings.Join(names, "|") != "Top Title|Sub Section|Last" {
		t.Fatalf("markdown symbols = %v, want the three real headings", names)
	}
	if got := parsed.Symbols[0].EndLine; got != 5 {
		t.Errorf("first heading ends at %d, want 5", got)
	}
	if got := parsed.Symbols[len(parsed.Symbols)-1].EndLine; got != 8 {
		t.Errorf("last heading ends at %d, want the end of the file", got)
	}
	if parsed.Symbols[0].TopLevel != true || parsed.Symbols[1].TopLevel != false {
		t.Errorf("heading levels wrong: %+v", parsed.Symbols)
	}

	empty, err := codeindex.ParseFile(context.Background(), "", "empty.go", nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.LineCount != 0 || len(empty.Symbols) != 0 || len(empty.Chunks) != 0 {
		t.Errorf("empty source parsed as %+v", empty)
	}
}
