package main

import (
	"bytes"
	"go/ast"
	"go/token"
	"html"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The spellings of an emoji that the source text does not show as one.

var (
	markdownCode = regexp.MustCompile("(?ms)^[ \t]*```.*?^[ \t]*```|`[^`\n]*`")
	// A shortcode stands apart from words and colons, which leaves out times,
	// "a::b" and "key:value:".
	emojiShortcode = regexp.MustCompile(`(?:^|[^\w:]):([a-z0-9_+-]*[a-z][a-z0-9_+-]*|\+1|-1):(?:$|[^\w:])`)
)

// checkNoEmojiInFile applies the emoji rule to a file of any name: whatever is
// UTF-8 with no NUL byte is text, a log excepted, which is what a run left
// behind. Markdown and SVG are read as they render, with their character
// references decoded, and Markdown outside code also turns ":name:" into an
// emoji.
func checkNoEmojiInFile(rel string, raw []byte) []archViolation {
	text, ext := string(raw), filepath.Ext(rel)
	if ext == ".log" || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil
	}
	if ext != ".md" && ext != ".svg" {
		return checkNoEmojiInText(rel, text)
	}
	violations := checkNoEmojiInText(rel, html.UnescapeString(text))
	if ext != ".md" {
		return violations
	}
	prose := markdownCode.ReplaceAllStringFunc(text, func(code string) string {
		return strings.Repeat("\n", strings.Count(code, "\n"))
	})
	for i, line := range strings.Split(prose, "\n") {
		if m := emojiShortcode.FindStringSubmatch(line); m != nil {
			violations = append(violations, archViolation{
				Gate: "no-emoji", Path: filepath.ToSlash(rel), Line: i + 1, Detail: "emoji shortcode :" + m[1] + ":",
			})
		}
	}
	return violations
}

// hexEmoji reports an integer written in hex that is an emoji code point.
// Decimal numbers that fall in the emoji blocks are ordinary numbers.
func hexEmoji(lit *ast.BasicLit) (rune, bool) {
	if lit.Kind != token.INT || !strings.HasPrefix(strings.ToLower(lit.Value), "0x") {
		return 0, false
	}
	v, err := strconv.ParseUint(lit.Value, 0, 64)
	if err != nil || v > unicode.MaxRune {
		return 0, false
	}
	return rune(v), isForbiddenEmoji(rune(v))
}

func TestEmojiAreRejectedHoweverTheyAreSpelled(t *testing.T) {
	t.Parallel()

	rocket := string(rune(0x1F680))
	for _, tc := range []struct {
		name, rel, content string
		want               bool
	}{
		{"decimal entity in Markdown", "docs/a.md", "go &#128640;", true},
		{"hex entity in an SVG", "assets/a.svg", "<text>&#x1F680;</text>", true},
		{"shortcode", "docs/a.md", "ship it :rocket:", true},
		{"shortcode beside punctuation", "docs/a.md", "(:+1:)", true},
		{"raw in an SVG", "assets/a.svg", "<text>" + rocket + "</text>", true},
		{"raw in a Makefile", "Makefile", "\techo " + rocket, true},
		{"raw in a file without extension", "scripts/release", rocket, true},
		{"a clock time", "docs/a.md", "at 10:30:00 UTC", false},
		{"two colons", "docs/a.md", "std::io::Read and a::b", false},
		{"colons between words", "docs/a.md", "key:value: pairs", false},
		{"inline code", "docs/a.md", "SQLite `:memory:` databases", false},
		{"a fenced block", "docs/a.md", "```yaml\n:name: value\n```\n", false},
		{"shortcode outside Markdown", "internal/a.yaml", "key: \":memory:\"", false},
		{"a binary file", "assets/a.png", "\x00" + rocket, false},
		{"not UTF-8", "assets/a.bin", "\xff" + rocket, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := checkNoEmojiInFile(tc.rel, []byte(tc.content))
			if (len(got) == 1) != tc.want || len(got) > 1 {
				t.Fatalf("violations = %+v, want one = %v", got, tc.want)
			}
		})
	}

	t.Run("hex integers in shipped Go", func(t *testing.T) {
		t.Parallel()
		const src = "package ui\n\nvar a = rune(0x1F680)\nvar b = 0X2B50\nvar c, d, e = 0x276F, 128640, 0x7FFFFFFFFFFF\n"
		fset, f := parseGateFixture(t, "internal/ui/bad.go", src)
		got := checkNoEscapedEmojiInGoLiterals(fset, f, "internal/ui/bad.go")
		if len(got) != 2 || got[0].Line != 3 || got[1].Line != 4 {
			t.Fatalf("violations = %+v, want lines 3 and 4", got)
		}
		if got := checkNoEscapedEmojiInGoLiterals(fset, f, "internal/ui/bad_test.go"); len(got) != 0 {
			t.Fatalf("test files feed emoji to the code under test, got %+v", got)
		}
	})
}
