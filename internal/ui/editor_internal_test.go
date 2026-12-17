package ui

import (
	"slices"
	"testing"
	"unicode/utf8"
)

func TestCutGraphemesEndsOnABoundary(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 2, "ab"},
		{"aé", 2, "a"},   // é is 2 bytes: cutting at 2 would split it
		{"aéx", 3, "a"}, // e + combining acute is one cluster of 3 bytes
		{"aéx", 4, "aé"},
		{"漢字", 4, "漢"},
		{"x", 0, ""},
	} {
		got := cutGraphemes(tc.in, tc.n)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("cutGraphemes(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

func TestWrapWordsBreaksBetweenWords(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in    string
		width int
		want  []string
	}{
		{"hello world foo", 11, []string{"hello world", "foo"}},
		// The space after a full row hangs instead of starting the next one.
		{"hello world  foo", 11, []string{"hello world", " foo"}},
		{"abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"a\nb c", 3, []string{"a", "b c"}},
	} {
		if got := wrapWords(tc.in, tc.width); !slices.Equal(got, tc.want) {
			t.Errorf("wrapWords(%q, %d) = %q, want %q", tc.in, tc.width, got, tc.want)
		}
	}
}

func TestWrapCodeSpansBreaksAfterSpaces(t *testing.T) {
	t.Parallel()

	rows := func(spans []styledSpan, w int) []string {
		var out []string
		for _, r := range wrapCodeSpans(spans, w) {
			var b []byte
			for _, sp := range r {
				b = append(b, sp.text...)
			}
			out = append(out, string(b))
		}
		return out
	}
	for _, tc := range []struct {
		in   string
		w    int
		want []string
	}{
		{"return someFunction(argument, other)", 20, []string{"return ", "someFunction(argumen", "t, other)"}},
		{"    indented words here", 12, []string{"    indented", " words here"}},
		{"averyveryverylongidentifier x", 10, []string{"averyveryv", "erylongide", "ntifier x"}},
		{"", 10, []string{""}},
	} {
		if got := rows([]styledSpan{{text: tc.in}}, tc.w); !slices.Equal(got, tc.want) {
			t.Errorf("wrap %q at %d = %q, want %q", tc.in, tc.w, got, tc.want)
		}
	}
	// Styles stay with their text across the break.
	got := wrapCodeSpans([]styledSpan{{text: "func ", style: 1}, {text: "main() {}", style: 2}}, 10)
	if len(got) != 2 || got[0][0].text != "func " || got[1][0].text != "main() {}" || got[1][0].style != 2 {
		t.Errorf("styled wrap = %+v", got)
	}
}

func TestTermSafeEscapesInvisibleCodePoints(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"a\u00adb":                   `a\xadb`,
		"x\u2060y\ufeffz":            `x\u2060y\ufeffz`,
		"\u180e":                     `\u180e`,
		"\U0001f468\u200d\U0001f469": "\U0001f468\u200d\U0001f469", // emoji ZWJ sequence
		"\u2764\ufe0f":               "\u2764\ufe0f",               // variation selector
		"\u0645\u200c\u06cc":         "\u0645\u200c\u06cc",         // ZWNJ in Persian
		"\u0600":                     "\u0600",                     // prepended concatenation mark
		"plain ascii":                "plain ascii",
	} {
		if got := TermSafe(in); got != want {
			t.Errorf("TermSafe(%q) = %q, want %q", in, got, want)
		}
	}
}
