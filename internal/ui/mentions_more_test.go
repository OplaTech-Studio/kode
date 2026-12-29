package ui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSingleLineTermSafeEscapesLineBreaks(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, in, want string }{
		{name: "plain path", in: "internal/ui/mentions.go", want: "internal/ui/mentions.go"},
		{name: "newline", in: "a\nb", want: `a\x0ab`},
		{name: "carriage return", in: "a\rb", want: `a\x0db`},
		{name: "tab", in: "a\tb", want: `a\x09b`},
		{name: "escape byte", in: "a\x1bb", want: `a\x1bb`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SingleLineTermSafe(tc.in); got != tc.want {
				t.Errorf("SingleLineTermSafe(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestStripAttachedFilesKeepsWhatTheUserTyped(t *testing.T) {
	t.Parallel()

	const block = "<attached_files note=\"data\">\nfile body\n</attached_files>"
	cases := []struct{ name, in, want string }{
		{name: "typed words stay", in: "explain this\n\n" + block, want: "explain this"},
		{name: "a newline after the block does not hide it", in: "explain this\n\n" + block + "\n", want: "explain this"},
		{name: "a message that is only attachments shows nothing", in: block, want: ""},
		{name: "plain text is left alone", in: "explain this", want: "explain this"},
		{
			name: "the opening tag in prose is left alone",
			in:   "the marker <attached_files stays in the message",
			want: "the marker <attached_files stays in the message",
		},
		{
			name: "an unterminated block is left alone",
			in:   "explain this\n\n<attached_files note=\"data\">\nno closing tag",
			want: "explain this\n\n<attached_files note=\"data\">\nno closing tag",
		},
		{
			name: "text after the closing tag is left alone",
			in:   "explain\n\n" + block + "\nand then more",
			want: "explain\n\n" + block + "\nand then more",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := StripAttachedFiles(tc.in); got != tc.want {
				t.Errorf("StripAttachedFiles(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFormatMentionTokenQuotesWhatCannotStandAlone(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, item string
		keepOpen   bool
		want       string
	}{
		{name: "plain path", item: "internal/ui/mentions.go", want: "@internal/ui/mentions.go"},
		{name: "space", item: "docs/a b.txt", want: `@"docs/a b.txt"`},
		{name: "a directory with a space stays open", item: "my dir/", keepOpen: true, want: `@"my dir/`},
		{name: "quote", item: `a"b.txt`, want: `@"a\"b.txt"`},
		{name: "backslash", item: `a\b.txt`, want: `@"a\\b.txt"`},
		{name: "newline", item: "a\nb.txt", want: `@"a\nb.txt"`},
		{name: "carriage return", item: "a\rb.txt", want: `@"a\rb.txt"`},
		{name: "tab", item: "a\tb.txt", want: `@"a\tb.txt"`},
		{name: "hash reads as a line range", item: "issue#1.txt", want: `@"issue#1.txt"`},
		{name: "escape byte", item: "a\x1bb.txt", want: `@"a\x1bb.txt"`},
		{name: "bidi override", item: "a\u202eb.txt", want: `@"a\u202eb.txt"`},
		{name: "invisible tag rune above the basic plane", item: "a\U000e0001b.txt", want: `@"a\U000e0001b.txt"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FormatMentionToken(tc.item, tc.keepOpen); got != tc.want {
				t.Errorf("FormatMentionToken(%q, %v) = %q, want %q", tc.item, tc.keepOpen, got, tc.want)
			}
		})
	}
}

func TestUnescapeQuotedMentionDecodesAndKeepsUnknownEscapes(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, in, want string }{
		{name: "no escape at all", in: "docs/a b.txt", want: "docs/a b.txt"},
		{name: "backslash and quote", in: `a\\b\"c`, want: `a\b"c`},
		{name: "control letters", in: `a\nb\rc\td`, want: "a\nb\rc\td"},
		{name: "hex escape", in: `a\x41b`, want: "aAb"},
		{name: "lowercase u escape", in: `a\u202eb`, want: "a\u202eb"},
		{name: "plane two escape", in: `a\U0002f800b`, want: "a\U0002f800b"},
		{name: "bad hex digits are kept", in: `a\xZb`, want: `a\xZb`},
		{name: "truncated hex escape is kept", in: `a\x`, want: `a\x`},
		{name: "truncated u escape is kept", in: `a\u12`, want: `a\u12`},
		{name: "bad u digits are kept", in: `a\uZZZZb`, want: `a\uZZZZb`},
		{name: "plane escape beyond Unicode is kept", in: `a\U00110000b`, want: `a\U00110000b`},
		{name: "unknown escape is kept", in: `a\qb`, want: `a\qb`},
		{name: "trailing backslash is kept", in: `a\`, want: `a\`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := UnescapeQuotedMention(tc.in); got != tc.want {
				t.Errorf("UnescapeQuotedMention(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	t.Run("quoting a name and reading it back gives the name", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"docs/a b.txt", `a"b.txt`, `a\b.txt`, "tab\there.txt", "esc\x1bname", "rlo\u202ename", "tag\U000e0001name", "hash#1.txt"} {
			token := FormatMentionToken(name, false)
			quoted, ok := strings.CutPrefix(token, `@"`)
			if !ok || !strings.HasSuffix(quoted, `"`) {
				t.Fatalf("FormatMentionToken(%q) = %q, want a quoted token", name, token)
			}
			if got := UnescapeQuotedMention(strings.TrimSuffix(quoted, `"`)); got != name {
				t.Errorf("round trip of %q gave %q", name, got)
			}
		}
	})
}

func TestEditorMentionCompletionAroundTheCursor(t *testing.T) {
	t.Parallel()

	script := "see @al more" + strings.Repeat("\x1b[D", 5) + "\t\r" +
		"check @alpha plus" + strings.Repeat("\x1b[D", 8) + "\t\r" +
		`@"docs/a b.txt"` + "\x1b[D\t\r" +
		"first\\\r@al\t\r" +
		"@\"a\\\"b\t\r"
	ed := NewEditor(EditorOptions{
		In:       strings.NewReader(script),
		Out:      &bytes.Buffer{},
		Styles:   NewStyles(true),
		Terminal: mentionTestTTY{cols: 100, rows: 24},
		Files:    func() []string { return []string{`a"b.txt`, "alpha.go", "beta.go", "docs/a b.txt"} },
	})

	want := []string{
		"see @alpha.go more",
		"check @alpha.go plus",
		`@"docs/a b.txt" `,
		"first\n@alpha.go ",
		`@"a\"b.txt" `,
	}
	for i, w := range want {
		got, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn %d: %v", i+1, err)
		}
		if got != w {
			t.Errorf("turn %d = %q, want %q", i+1, got, w)
		}
	}
}

func TestEditorMentionMenuStaysClosedForBrokenQuotes(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	script := `@"alpha#` + "\r" + `@"alpha` + "\\\r\r" + "@alpha#\r" + "@@alpha\r"
	ed := NewEditor(EditorOptions{
		In:       strings.NewReader(script),
		Out:      &out,
		Styles:   NewStyles(true),
		Terminal: mentionTestTTY{cols: 100, rows: 24},
		Files:    func() []string { return []string{"alpha.go"} },
	})

	want := []string{`@"alpha#`, "@\"alpha\n", "@alpha#", "@@alpha"}
	for i, w := range want {
		got, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn %d: %v", i+1, err)
		}
		if got != w {
			t.Errorf("turn %d = %q, want %q", i+1, got, w)
		}
	}
	if strings.Contains(out.String(), "›") {
		t.Errorf("a mention the menu cannot offer opened the menu:\n%q", out.String())
	}
}

// mentionFiles is the file list a background scan fills in while a test types.
type mentionFiles struct {
	mu    sync.Mutex
	names []string
}

func (f *mentionFiles) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.names)
}

func (f *mentionFiles) set(names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = names
}

func TestEditorMentionMenuScrollsAndFollowsALateFileList(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	files := &mentionFiles{}
	r.ed.mu.Lock() // the box is being drawn already
	r.ed.files = files.list
	r.ed.mu.Unlock()
	go func() { _, _ = r.ed.ReadLine(r.ctx, "> ") }()
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "explain @")
	r.waitScreen(t, "the typed @", shows("explain @"))

	names := make([]string, 0, 12)
	for i := range 12 {
		names = append(names, fmt.Sprintf("f%02d.txt", i))
	}
	files.set(names...)
	r.ed.RefreshMenu()
	r.waitScreen(t, "the menu the finished scan offers", shows("› f00.txt"))
	r.waitScreen(t, "the position of the first entry", shows("1/12"))

	r.typeKeys(t, strings.Repeat(down, 8))
	r.waitScreen(t, "the ninth entry scrolled into view", shows("› f08.txt"))
	r.waitScreen(t, "the counter at 9/12", shows("9/12"))

	r.typeKeys(t, up)
	r.waitScreen(t, "the eighth entry", shows("› f07.txt"))
	r.typeKeys(t, up)
	r.waitScreen(t, "the counter at 7/12", shows("7/12"))
	r.typeKeys(t, strings.Repeat(up, 6))
	r.waitScreen(t, "the window scrolled back to the first entry", func(rows []string) bool {
		text := strings.Join(rows, "\n")
		return strings.Contains(text, "› f00.txt") && strings.Contains(text, "1/12")
	})

	r.typeKeys(t, down+down)
	r.waitScreen(t, "the third entry", shows("› f02.txt"))
	files.set("only.go")
	r.ed.RefreshMenu()
	r.waitScreen(t, "the single entry the shorter scan left", shows("› only.go"))

	r.typeKeys(t, "\x1b[27u")
	r.waitGone(t, "› only.go")

	files.set("later.go")
	r.ed.RefreshMenu()
	if text := strings.Join(frame(r.scr, r.buf), "\n"); strings.Contains(text, "later.go") {
		t.Errorf("RefreshMenu reopened a dismissed menu:\n%s", text)
	}
}

func TestRefreshMenuIgnoresANilEditor(t *testing.T) {
	t.Parallel()

	var ed *Editor
	ed.RefreshMenu()
}

func TestMatchFileItemsRanking(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		files []string
		query string
		want  []string
	}{
		{
			name:  "a path that is the query beats a file of that name elsewhere",
			files: []string{"docs/notes.md", "notes.md"},
			query: "notes.md",
			want:  []string{"notes.md", "docs/notes.md"},
		},
		{
			name:  "a base name that is the query beats one that only starts with it",
			files: []string{"internal/ui/editor.go", "editor.go.bak"},
			query: "editor.go",
			want:  []string{"internal/ui/editor.go", "editor.go.bak"},
		},
		{
			name:  "a path that starts with the query beats a base name that does",
			files: []string{"my/interface.go", "internal/foo.go"},
			query: "int",
			want:  []string{"internal/foo.go", "my/interface.go"},
		},
		{
			name:  "the query inside the base name beats one only in a directory",
			files: []string{"thelong/x.go", "pkg/helper.go"},
			query: "hel",
			want:  []string{"pkg/helper.go", "thelong/x.go"},
		},
		{
			name:  "a segment no single path segment holds drops the entry",
			files: []string{"a/xb/c.go", "ab/c.go"},
			query: "ab/c",
			want:  []string{"ab/c.go"},
		},
		{
			name:  "letters at word boundaries rank above letters buried mid-word",
			files: []string{"xsxtx.go", "xs_xs_t.go"},
			query: "st",
			want:  []string{"xs_xs_t.go", "xsxtx.go"},
		},
		{
			name:  "a boundary letter that cannot finish the query is passed over",
			files: []string{"xsxtx.go", "xs_t_s.go"},
			query: "st",
			want:  []string{"xs_t_s.go", "xsxtx.go"},
		},
		{
			name:  "the last letter of a query is taken at a word boundary when it is there",
			files: []string{"xtx.go", "xt_t.go"},
			query: "t",
			want:  []string{"xt_t.go", "xtx.go"},
		},
		{
			name:  "a name stored with its accents apart is found as it is typed",
			files: []string{"ba\u0301o ca\u0301o.md", "bao.md"},
			query: "b\u00e1o",
			want:  []string{"ba\u0301o ca\u0301o.md"},
		},
		{
			name:  "so is a directory",
			files: []string{"ta\u0300i/", "ta\u0300i/a.md", "ta\u0300i/b/c.md"},
			query: "t\u00e0i/",
			want:  []string{"ta\u0300i/a.md", "ta\u0300i/b/c.md"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := MatchFileItems(tc.files, tc.query); !slices.Equal(got, tc.want) {
				t.Errorf("MatchFileItems(%v, %q) = %v, want %v", tc.files, tc.query, got, tc.want)
			}
		})
	}
}

func TestMatchFileItemsLeavesOutWhatItCannotPlace(t *testing.T) {
	t.Parallel()

	t.Run("an empty list matches nothing", func(t *testing.T) {
		t.Parallel()
		for _, q := range []string{"", "x", "a/"} {
			if got := MatchFileItems(nil, q); got != nil {
				t.Errorf("MatchFileItems(nil, %q) = %v, want nil", q, got)
			}
		}
	})

	t.Run("a query ending in a slash with no such directory is matched fuzzily", func(t *testing.T) {
		t.Parallel()
		got := MatchFileItems([]string{"other.go", "zz/q.go"}, "q/")
		if !slices.Equal(got, []string{"zz/q.go"}) {
			t.Fatalf("MatchFileItems(zz/q.go, q/) = %v, want [zz/q.go]", got)
		}
	})

	t.Run("a query segment no later path segment holds drops the entry", func(t *testing.T) {
		t.Parallel()
		if got := MatchFileItems([]string{"a/b/x/cd.go"}, "ab/cd"); len(got) != 0 {
			t.Fatalf("MatchFileItems(ab/cd) = %v, want nothing", got)
		}
	})
}

func TestMatchFileItemsOfQueriesWithSlashes(t *testing.T) {
	t.Parallel()

	t.Run("a query of only a slash lists every entry", func(t *testing.T) {
		t.Parallel()
		files := []string{"aa/longer.go", "b.go", "a.go", "ab.go", "a/x.y"}
		want := []string{"a/x.y", "aa/longer.go", "a.go", "b.go", "ab.go"}
		if got := MatchFileItems(files, "/"); !slices.Equal(got, want) {
			t.Fatalf("MatchFileItems(/) = %v, want %v", got, want)
		}
	})

	t.Run("empty query segments are skipped", func(t *testing.T) {
		t.Parallel()
		got := MatchFileItems(sampleWorkspaceFiles(), "internal//")
		if len(got) == 0 {
			t.Fatal("MatchFileItems(internal//) = nothing, want the entries under internal/")
		}
		for _, p := range got {
			if !strings.HasPrefix(p, "internal/") {
				t.Errorf("MatchFileItems(internal//) offered %q, which is not under internal/", p)
			}
		}
		if !slices.Contains(got, "internal/ui/editor.go") {
			t.Errorf("MatchFileItems(internal//) left out internal/ui/editor.go: %v", got)
		}
	})

	long := "a/" + strings.Repeat("x", 300) + "b.go"
	short := "a/" + strings.Repeat("x", 200) + "b.go"
	ties := []struct {
		name  string
		files []string
		want  []string
	}{
		{
			name:  "equally ranked entries of one length put the shallower one first",
			files: []string{"a/b/c.d", "ab/cd.e"},
			want:  []string{"ab/cd.e", "a/b/c.d"},
		},
		{
			name:  "equally ranked long entries put the shorter one first",
			files: []string{long, short},
			want:  []string{short, long},
		},
	}
	for _, tc := range ties {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := MatchFileItems(tc.files, "/"); !slices.Equal(got, tc.want) {
				t.Errorf("MatchFileItems(/) = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMatchFileItemsCapsAtTheMenuSize(t *testing.T) {
	t.Parallel()

	all := make([]string, 0, 250)
	for i := range 250 {
		all = append(all, fmt.Sprintf("f%03d.txt", i))
	}
	got := MatchFileItems(all, "")
	if len(got) != maxFileMenuMatches {
		t.Fatalf("MatchFileItems returned %d entries, want %d", len(got), maxFileMenuMatches)
	}
	if got[0] != "f000.txt" || got[len(got)-1] != "f199.txt" {
		t.Fatalf("capped list runs from %q to %q, want the first 200", got[0], got[len(got)-1])
	}
}
