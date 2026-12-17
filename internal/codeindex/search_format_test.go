package codeindex

import (
	"strconv"
	"strings"
	"testing"
)

func TestFormatHitSnippetCountsWrittenLinesAndMarksCutLines(t *testing.T) {
	t.Parallel()

	t.Run("byte limit stops early", func(t *testing.T) {
		t.Parallel()
		lines := make([]string, 30)
		for i := range lines {
			lines[i] = strings.Repeat("x", 190)
		}
		got := formatHitSnippet(strings.Join(lines, "\n"), 1)
		written := strings.Count(got, " | ")
		want := "(" + strconv.Itoa(30-written) + " more lines;"
		if written >= maxSnippetLines || !strings.Contains(got, want) {
			t.Fatalf("wrote %d lines, want the marker %q:\n%s", written, want, got)
		}
	})

	t.Run("line limit", func(t *testing.T) {
		t.Parallel()
		lines := make([]string, 30)
		for i := range lines {
			lines[i] = "x"
		}
		got := formatHitSnippet(strings.Join(lines, "\n"), 1)
		if !strings.Contains(got, "(2 more lines;") {
			t.Fatalf("missing marker:\n%s", got)
		}
	})

	t.Run("long line gets an ellipsis", func(t *testing.T) {
		t.Parallel()
		got := formatHitSnippet(strings.Repeat("y", 300)+"\nshort", 10)
		first, _, _ := strings.Cut(got, "\n")
		if !strings.HasSuffix(first, "…") {
			t.Fatalf("cut line has no ellipsis: %q", first)
		}
		if strings.Contains(got, "short…") || strings.Contains(got, "more lines") {
			t.Fatalf("unexpected marker:\n%s", got)
		}
	})
}

func TestFormatSearchResponseQuotesUnusualPathsAndNotesFileCap(t *testing.T) {
	t.Parallel()
	resp := SearchResponse{
		IndexedFiles: 3,
		Hits: []SearchHit{
			{RelPath: "evil\n\x1b[31mfake.go", StartLine: 1, EndLine: 2, Content: "a\nb"},
			{RelPath: "plain/ok.go", StartLine: 1, EndLine: 1, Content: "c"},
		},
	}
	got := formatSearchResponse("q", resp, 25000)
	if strings.Contains(got, "\x1b") || strings.Contains(got, "evil\n") {
		t.Fatalf("raw control characters in output:\n%q", got)
	}
	if !strings.Contains(got, `"evil\n\x1b[31mfake.go":1-2`) {
		t.Fatalf("unusual path not quoted:\n%s", got)
	}
	if !strings.Contains(got, "plain/ok.go:1-1") || strings.Contains(got, `"plain/ok.go"`) {
		t.Fatalf("plain path should stay unquoted:\n%s", got)
	}
	if !strings.Contains(got, "25000") || !strings.Contains(got, "not indexed") {
		t.Fatalf("missing file cap note:\n%s", got)
	}
	if strings.Contains(formatSearchResponse("q", resp, 0), "not indexed") {
		t.Fatal("file cap note shown without truncation")
	}
}
