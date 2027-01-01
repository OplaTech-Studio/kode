package textutil_test

import (
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

func TestTruncateUTF8(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"fits", "abc", 3, "abc"},
		{"ascii cut", "abcdef", 4, "abcd"},
		{"backs off a two-byte rune", "aé", 2, "a"},
		{"keeps a whole two-byte rune", "aéb", 3, "aé"},
		{"backs off a three-byte rune", "ab漢", 4, "ab"},
		{"backs off a four-byte rune", "a\U0001F600", 4, "a"},
		{"zero", "abc", 0, ""},
		{"negative", "abc", -1, ""},
		{"empty", "", 5, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textutil.TruncateUTF8(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("TruncateUTF8(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TruncateUTF8(%q, %d) = %q is not valid UTF-8", tc.in, tc.max, got)
			}
		})
	}
}

func TestTailUTF8(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"fits", "abc", 3, "abc"},
		{"ascii cut", "abcdef", 4, "cdef"},
		{"skips a split two-byte rune", "éa", 2, "a"},
		{"keeps a whole two-byte rune", "béa", 3, "éa"},
		{"skips a split three-byte rune", "漢ab", 4, "ab"},
		{"skips a split four-byte rune", "\U0001F600a", 4, "a"},
		{"only continuation bytes left", "a漢", 2, ""},
		{"zero", "abc", 0, ""},
		{"negative", "abc", -1, ""},
		{"empty", "", 5, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textutil.TailUTF8(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("TailUTF8(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("TailUTF8(%q, %d) = %q is not valid UTF-8", tc.in, tc.max, got)
			}
		})
	}
}

// Who keeps the end of a long output does not keep all of it.
func TestAPartDoesNotKeepTheWhole(t *testing.T) {
	var kept []string
	for range 20 {
		output := strings.Repeat("x", 8<<20)
		kept = append(kept, textutil.TailUTF8(output, 1000), textutil.TruncateUTF8(output, 1000))
	}
	runtime.GC()
	var now runtime.MemStats
	if runtime.ReadMemStats(&now); now.HeapAlloc > 40<<20 {
		t.Errorf("%d parts of 1000 bytes keep %d MB", len(kept), now.HeapAlloc>>20)
	}
	runtime.KeepAlive(kept)
}

func TestEscapeTag(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                             "",
		"a < b <c> </note>":            "a < b <c> </note>",
		"x </data> y":                  "x &lt;/data> y",
		"<data><DaTa a=1></ data >":    "&lt;data>&lt;DaTa a=1>&lt;/ data >",
		"<\t/\n/data> <\r\n/DATA":      "&lt;\t/\n/data> &lt;\r\n/DATA",
		"<<data>":                      "<&lt;data>",
		"<dat":                         "<dat",
		"end <":                        "end <",
		"\u202e<data \xff</data>\xffz": "\u202e&lt;data \xff&lt;/data>\xffz",
	} {
		if got := textutil.EscapeTag(in, "data"); got != want {
			t.Errorf("EscapeTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOneLine(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in, want string
		max      int
	}{
		{"  a\tb\r\n\n c ", "a b c", 0}, {"a\u200bb\u202ec\U000e0041\x1b[31m", "abc[31m", 0}, {"\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9", "\u00e9\u00e9...", 5},
		{"abcde", "abcde", 5}, {"", "", 5}, {"\u200b", "", 0},
	} {
		if got := textutil.OneLine(c.in, c.max); got != c.want {
			t.Errorf("OneLine(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestSaysDiskFull(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"write a.txt: no space left on device":                              true,
		"fatal: unable to write loose object file: No space left on device": true,
		"fatal: sha1 file 'index.lock' write error. Out of diskspace":       true,
		"commit: database or disk is full (13)":                             true,
		"fatal: Unable to create 'index.lock': File exists":                 false,
		"": false,
	} {
		if got := textutil.SaysDiskFull(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}
