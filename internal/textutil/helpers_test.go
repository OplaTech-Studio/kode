package textutil_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

func TestCutAddsTheMarkOnlyWhenItCuts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		max  int
		mark string
		want string
	}{
		{"fits", "abc", 5, "...", "abc"},
		{"exact", "abc", 3, "...", "abc"},
		{"ascii cut", "abcdef", 4, "...", "abcd..."},
		{"whole rune kept before cut", "aéb", 3, "~", "aé~"},
		{"cut backs off a rune", "aé", 2, "...", "a..."},
		{"empty mark", "abcdef", 2, "", "ab"},
		{"empty input", "", 0, "...", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textutil.Cut(tc.in, tc.max, tc.mark); got != tc.want {
				t.Errorf("Cut(%q, %d, %q) = %q, want %q", tc.in, tc.max, tc.mark, got, tc.want)
			}
		})
	}
}

func TestEscapeClosingTagNeutralizesOnlyItsOwnTag(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, want string
	}{
		{"plain", "a </data> b", "a <\\/data> b"},
		{"any case", "</DaTa>", "<\\/DaTa>"},
		{"spaces after bracket and slash", "< / data>", "<\\/ data>"},
		{"tab after bracket and slash", "<\t/\tdata>", "<\\/\tdata>"},
		{"opening tag stays", "<data>text</data>", "<data>text<\\/data>"},
		{"other names stay", "</database> </other> <data>", "<\\/database> </other> <data>"},
		{"short tag stays", "</dat", "</dat"},
		{"space before name without slash stays", "< data>", "< data>"},
		{"lone bracket stays", "x <", "x <"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textutil.EscapeClosingTag(tc.in, "data"); got != tc.want {
				t.Errorf("EscapeClosingTag(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSplitNormalizedLines(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"empty has no lines", "", nil},
		{"one line without newline", "a", []string{"a"}},
		{"one line with newline", "a\n", []string{"a"}},
		{"two lines", "a\nb", []string{"a", "b"}},
		{"crlf drops one final newline", "a\r\nb\r\n", []string{"a", "b"}},
		{"blank last line kept when there are two newlines", "a\n\n", []string{"a", ""}},
		{"only a newline is one empty line", "\n", []string{""}},
		{"crlf inside is normalized", "a\r\n\r\nb", []string{"a", "", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textutil.SplitNormalizedLines(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("SplitNormalizedLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("SplitNormalizedLines(%q) = %q, want %q", tc.in, got, tc.want)
					break
				}
			}
		})
	}
}

func TestCodeFenceOutgrowsEveryBacktickRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, code, want string
	}{
		{"empty", "", "```"},
		{"plain code", "plain code", "```"},
		{"single backtick", "a ` b", "```"},
		{"two backticks in a row", "``", "```"},
		{"three backticks in a row", "```", "````"},
		{"six backticks in a row", "``````", "```````"},
		{"separate runs do not add up", "`a`b`c`d", "```"},
		{"newlines do not affect the run", "```\n````", "`````"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textutil.CodeFence(tc.code); got != tc.want {
				t.Errorf("CodeFence(%q) = %q, want %q", tc.code, got, tc.want)
			}
		})
	}
}

func TestPathSegments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"/", nil},
		{".", nil},
		{"a", []string{"a"}},
		{"a/b/c", []string{"a", "b", "c"}},
		{"/a//b/./c/", []string{"a", "b", "c"}},
		{"./a/./b", []string{"a", "b"}},
	}
	for _, tc := range cases {
		got := textutil.PathSegments(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("PathSegments(%q) = %q, want %q", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("PathSegments(%q) = %q, want %q", tc.in, got, tc.want)
				break
			}
		}
	}
}

func TestMatchSegmentsHandlesDoublestar(t *testing.T) {
	t.Parallel()
	eq := func(pat, name string) bool { return pat == name }
	cases := []struct {
		name string
		pat  []string
		cand []string
		want bool
	}{
		{"exact", []string{"a", "b"}, []string{"a", "b"}, true},
		{"different name", []string{"a", "b"}, []string{"a", "c"}, false},
		{"shorter candidate", []string{"a", "b"}, []string{"a"}, false},
		{"longer candidate", []string{"a"}, []string{"a", "b"}, false},
		{"doublestar spans none", []string{"a", "**", "b"}, []string{"a", "b"}, true},
		{"doublestar spans many", []string{"a", "**", "b"}, []string{"a", "x", "y", "b"}, true},
		{"doublestar at end spans all", []string{"a", "**"}, []string{"a", "x", "y"}, true},
		{"doublestar at start spans all", []string{"**", "b"}, []string{"a", "x", "b"}, true},
		{"two doublestars", []string{"**", "a", "**", "b", "**"}, []string{"x", "y", "a", "z", "b", "w"}, true},
		{"doublestar does not skip required tail", []string{"**", "b"}, []string{"a", "x"}, false},
		{"repeated branch states", []string{"**", "**", "**", "c"}, []string{"a", "b", "c"}, true},
		{"empty pattern empty candidate", nil, nil, true},
		{"empty pattern with candidate", nil, []string{"a"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textutil.MatchSegments(tc.pat, tc.cand, eq); got != tc.want {
				t.Errorf("MatchSegments(%q, %q) = %v, want %v", tc.pat, tc.cand, got, tc.want)
			}
		})
	}
}

func TestCoversPathIncludesFilesBelowADirectory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		pattern string
		file    string
		want    bool
	}{
		{"same file", "src/a.go", "src/a.go", true},
		{"file in named directory", "src", "src/a.go", true},
		{"directory itself", "src", "src", true},
		{"sibling with same prefix", "src", "src2/a.go", false},
		{"star in one segment", "src/*.go", "src/a.go", true},
		{"star does not cross a directory", "src/*.go", "src/sub/a.go", false},
		{"doublestar directory", "src/**/*.go", "src/sub/deep/a.go", true},
		{"doublestar matches no directory", "src/**/*.go", "src/a.go", true},
		{"brackets are literal", "pages/[id].tsx", "pages/[id].tsx", true},
		{"brackets do not match a name", "pages/[id].tsx", "pages/42.tsx", false},
		{"cleaned pattern", "a/b/../c", "a/c/d.txt", true},
		{"cleaned file", "./src/a.go", "src/a.go", true},
		{"dot segments are ignored", "src", "./src/a.go", true},
		{"trailing slash names the directory", "docs/", "docs/guide.md", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := textutil.CoversPath(tc.pattern, tc.file); got != tc.want {
				t.Errorf("CoversPath(%q, %q) = %v, want %v", tc.pattern, tc.file, got, tc.want)
			}
		})
	}
}
