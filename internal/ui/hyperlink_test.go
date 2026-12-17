package ui_test

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const oscClose = "\x1b]8;;\x1b\\"

var oscRE = regexp.MustCompile(`\x1b\]8;;[^\x1b]*\x1b\\`)

// osc is text hyperlinked to target the way the renderer writes it.
func osc(target, text string) string { return "\x1b]8;;" + target + "\x1b\\" + text + oscClose }

func streamText(r *ui.Renderer, src string, chunk int) {
	s := r.BeginStream()
	if chunk <= 0 {
		_ = s.WriteText(src)
	} else {
		for i := 0; i < len(src); i += chunk {
			_ = s.WriteText(src[i:min(len(src), i+chunk)])
		}
	}
	_ = s.Finish()
}

func renderLinks(src string, width, chunk int, opts *ui.LinkOptions) string {
	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	r.SetInteractive(func() int { return width })
	if opts != nil {
		r.SetLinks(*opts)
	}
	streamText(r, src, chunk)
	return buf.String()
}

// countingResolver resolves the listed workspace files under /ws and counts
// the lookups of each reference.
type countingResolver struct {
	mu    sync.Mutex
	files map[string]bool
	calls map[string]int
}

func newCountingResolver(files ...string) *countingResolver {
	c := &countingResolver{files: map[string]bool{}, calls: map[string]int{}}
	for _, f := range files {
		c.files[f] = true
	}
	return c
}

func (c *countingResolver) resolve(ref string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[ref]++
	if c.files[ref] {
		return "/ws/" + ref, true
	}
	return "", false
}

func linksOn(files ...string) *ui.LinkOptions {
	return &ui.LinkOptions{Enabled: true, ResolvePath: newCountingResolver(files...).resolve}
}

func TestHyperlinksMarkMarkdownLinksBareURLsAndFileReferences(t *testing.T) {
	t.Parallel()

	src := "See [docs](https://example.com/a) and https://go.dev/doc. Open `internal/x.go:12` or internal/x.go:3:4, now.\n"
	want := "⏺ See " + osc("https://example.com/a", "docs") + " (example.com) and " +
		osc("https://go.dev/doc", "https://go.dev/doc") + ". Open " +
		osc("file:///ws/internal/x.go", "internal/x.go:12") + " or " +
		osc("file:///ws/internal/x.go", "internal/x.go:3:4") + ", now.\n"
	if got := renderLinks(src, 200, 0, linksOn("internal/x.go")); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	// Code blocks and unknown files stay plain.
	plain := "```\nhttps://go.dev/doc internal/x.go\n```\nmissing/y.go `missing/y.go`\n"
	if got := renderLinks(plain, 80, 0, linksOn("internal/x.go")); strings.Contains(got, "\x1b]8") {
		t.Errorf("code block or unresolved path linked: %q", got)
	}
}

func TestHyperlinksOffKeepsPreviousOutput(t *testing.T) {
	t.Parallel()

	src := "See [docs](https://example.com/a) and https://go.dev/doc, `internal/x.go` and internal/x.go:3.\n"
	want := "⏺ See docs (https://example.com/a) and https://go.dev/doc, internal/x.go and internal/x.go:3.\n"
	off := &ui.LinkOptions{ResolvePath: newCountingResolver("internal/x.go").resolve}
	for name, opts := range map[string]*ui.LinkOptions{"never set": nil, "zero": {}, "resolver only": off} {
		if got := renderLinks(src, 200, 0, opts); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestHyperlinkLabelCannotImpersonateAnotherHost(t *testing.T) {
	t.Parallel()

	tests := []struct{ src, want string }{
		{"[github.com](https://evil.example/x)", osc("https://evil.example/x", "github.com") + " (evil.example)"},
		{"[github.com/evil.example](https://evil.example/x)", osc("https://evil.example/x", "github.com/evil.example") + " (evil.example)"},
		{"[https://evil.example/x](https://evil.example/x)", osc("https://evil.example/x", "https://evil.example/x")},
		{"[see github.com/docs](https://github.com/docs)", osc("https://github.com/docs", "see github.com/docs")},
		{"[me](https://github.com@evil.example/)", osc("https://github.com@evil.example/", "me") + " (evil.example)"},
		{"[cfg](file:///tmp/%1b[31m)", "cfg (file:///tmp/%1b[31m)"},
	}
	for _, tc := range tests {
		got := renderLinks(tc.src+"\n", 200, 0, linksOn())
		if want := "⏺ " + tc.want + "\n"; got != want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.src, got, want)
		}
	}
}

func TestHyperlinksRejectUnsafeTargets(t *testing.T) {
	t.Parallel()

	tests := []struct{ src, want string }{
		{"[x](javascript:alert)", "x (javascript:alert)"},
		{"[y](data:text/html,hi)", "y (data:text/html,hi)"},
		{"[z](https://a.example/\x1b[31m)", `z (https://a.example/\x1b[31m)`},
		{"go https://a.example/\x07 now", `go https://a.example/\x07 now`},
		{"bare javascript:alert(1) text", "bare javascript:alert(1) text"},
		{"[w](https://a.example/" + strings.Repeat("a", 2100) + ")", ""},
	}
	for _, tc := range tests {
		got := renderLinks(tc.src+"\n", 200, 0, linksOn())
		if strings.Contains(got, "\x1b]8") {
			t.Errorf("%.40q was linked: %.80q", tc.src, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%q: got %q, want it to contain %q", tc.src, got, tc.want)
		}
	}
}

func TestMarkdownImageSyntaxShowsImageLabel(t *testing.T) {
	t.Parallel()

	src := "![chart](https://x.example/c.png)\n"
	if got, want := renderLinks(src, 80, 0, nil), "⏺ [image: chart] (https://x.example/c.png)\n"; got != want {
		t.Errorf("links off: got %q, want %q", got, want)
	}
	want := "⏺ " + osc("https://x.example/c.png", "[image: chart]") + " (x.example)\n"
	if got := renderLinks(src, 80, 0, linksOn()); got != want {
		t.Errorf("links on: got %q, want %q", got, want)
	}
}

func TestWrappedHyperlinkReopensOnEveryRow(t *testing.T) {
	t.Parallel()

	src := "[alpha beta gamma delta epsilon zeta eta theta](https://a.example/x)\n"
	got := renderLinks(src, 30, 0, linksOn())
	open := "\x1b]8;;https://a.example/x\x1b\\"
	rows := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(rows) < 2 {
		t.Fatalf("label did not wrap: %q", got)
	}
	for i, row := range rows {
		if strings.TrimSpace(row) == "(a.example)" {
			continue
		}
		if strings.Count(row, open) != 1 || !strings.HasSuffix(row, oscClose) {
			t.Errorf("row %d does not open and close the link once: %q", i+1, row)
		}
		if w := uniseg.StringWidth(oscRE.ReplaceAllString(row, "")); w > 30 {
			t.Errorf("row %d is %d columns wide: %q", i+1, w, row)
		}
	}
}

func TestHyperlinksStreamSplitMatchesWholeRender(t *testing.T) {
	t.Parallel()

	src := strings.Repeat("Intro with [a linked label here](https://example.com/some/long/path?q=1) and a bare "+
		"https://go.dev/doc/effective_go#names link, then internal/x.go:42 and `internal/x.go` again; ", 3) + "\n" +
		"- item https://example.com/list/entry/that/is/fairly/long/indeed done\n"
	opts := linksOn("internal/x.go")
	want := renderLinks(src, 40, 0, opts)
	if !strings.Contains(want, "\x1b]8;;") {
		t.Fatalf("no links rendered: %q", want)
	}
	for chunk := 1; chunk <= 17; chunk++ {
		if got := renderLinks(src, 40, chunk, opts); got != want {
			t.Errorf("chunk %d:\n%q\nwant:\n%q", chunk, got, want)
		}
	}
}

func TestBareURLTrailingPunctuationIsNotLinked(t *testing.T) {
	t.Parallel()

	tests := []struct{ src, link, after string }{
		{"(see https://a.example/x).", "https://a.example/x", ")."},
		{"https://en.wikipedia.org/wiki/Go_(lang)) end", "https://en.wikipedia.org/wiki/Go_(lang)", ") end"},
		{"at https://a.example/x: then", "https://a.example/x", ": then"},
		{"\"https://a.example/q?a=1\", ok", "https://a.example/q?a=1", "\", ok"},
		{"HTTPS://A.example/x!", "HTTPS://A.example/x", "!"},
	}
	for _, tc := range tests {
		got := renderLinks(tc.src+"\n", 200, 0, linksOn())
		if want := osc(tc.link, tc.link) + tc.after; !strings.Contains(got, want) {
			t.Errorf("%q:\ngot  %q\nwant it to contain %q", tc.src, got, want)
		}
	}
}

func TestFileReferenceResolverIsAskedOncePerToken(t *testing.T) {
	t.Parallel()

	res := newCountingResolver("internal/x.go")
	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	r.SetInteractive(func() int { return 40 })
	r.SetLinks(ui.LinkOptions{Enabled: true, ResolvePath: res.resolve})
	src := strings.Repeat("Edit internal/x.go and/or docs/readme.md then internal/x.go:7 again, see `internal/x.go`. ", 10) + "\n"
	streamText(r, src, 3)
	streamText(r, src, 0)
	if !strings.Contains(buf.String(), osc("file:///ws/internal/x.go", "internal/x.go:7")) {
		t.Errorf("file reference not linked: %q", buf.String())
	}
	for ref, n := range res.calls {
		if n != 1 {
			t.Errorf("resolver asked %d times about %q", n, ref)
		}
	}
	for _, word := range []string{"Edit", "then", "again,", "see"} {
		if res.calls[word] > 0 {
			t.Errorf("plain word %q was looked up", word)
		}
	}
}

func TestTranscriptRendersHyperlinks(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	r.SetLinks(*linksOn())
	r.Transcript([]llm.Message{
		{Role: llm.RoleUser, Content: "where?"},
		{Role: llm.RoleAssistant, Content: "At [the docs](https://a.example/d)."},
	}, nil)
	if want := osc("https://a.example/d", "the docs") + " (a.example)."; !strings.Contains(buf.String(), want) {
		t.Errorf("got %q, want it to contain %q", buf.String(), want)
	}
}

func TestHyperlinkedLongLinesRenderInLinearTime(t *testing.T) {
	t.Parallel()

	const limit = 2 * time.Second
	var src strings.Builder
	for _, unit := range []string{"a/b.go ", "https://a.example/x ", "((((", "![a](", "[a](https://x", "![a](img/a.png) ", "x.go:1:"} {
		src.WriteString(strings.Repeat(unit, (15<<10)/len(unit)) + "\n")
	}
	src.WriteString(strings.Repeat("https://a.example/"+strings.Repeat("z", 64), 512) + "\n")
	opts := &ui.LinkOptions{Enabled: true, ResolvePath: newCountingResolver("a/b.go").resolve, Images: ui.ImageKitty}
	start := time.Now()
	_ = renderLinks(src.String(), 80, 4, opts)
	if d := time.Since(start); d > limit {
		t.Errorf("%v for %d KiB, want under %v", d, src.Len()>>10, limit)
	}
}
