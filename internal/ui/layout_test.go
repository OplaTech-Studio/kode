package ui

import (
	"bytes"
	"image"
	"image/png"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestWrapPlainWordsKeepsColumnsAndHangsContinuationRows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		cols int
		want []string
	}{
		{"a line that fits is left alone", "  /help    show  commands", 40, []string{"  /help    show  commands"}},
		{
			"continuation rows start at the second column", "  /model [name]  pick the model and reasoning effort for this session", 40,
			[]string{"  /model [name]  pick the model and", "                 reasoning effort for", "                 this session"},
		},
		{
			"a far second column sets them in under the label", "  output tokens    65 tokens a second while the model writes", 34,
			[]string{"  output tokens    65 tokens a", "    second while the model writes"},
		},
		{
			"continuation rows start after a label", "error: the request failed because the server closed the connection", 30,
			[]string{"error: the request failed", "       because the server", "       closed the connection"},
		},
		{
			"continuation rows start after a badge", "  [ok] sqlite (~/.kode/state.db): WAL ready and migrations applied", 40,
			[]string{"  [ok] sqlite (~/.kode/state.db): WAL", "       ready and migrations applied"},
		},
		{
			"spacing inside a wrapped line is kept", "x = 1    // aligned comment that is long enough to wrap here", 30,
			[]string{"x = 1    // aligned comment", "         that is long enough", "         to wrap here"},
		},
		{"a path moves to the next row whole", "see internal/ui/markdown.go for details", 24, []string{"see", "internal/ui/markdown.go", "for details"}},
		{
			"a path wider than a row is broken", "path /a/very/long/path/that/exceeds/the/width/x.go end", 20,
			[]string{"path", "/a/very/long/path/th", "at/exceeds/the/width", "/x.go end"},
		},
	}
	for _, tc := range tests {
		got := strings.Split(WrapPlainWords(tc.in, tc.cols), "\n")
		if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%s:\ngot\n%s\nwant\n%s", tc.name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

func TestCommandResultPrintsALaidOutTableUnchangedAt80Columns(t *testing.T) {
	t.Parallel()

	help := strings.Join([]string{
		"available commands:",
		"  /help                   show commands and keys",
		"  /model [name] [effort]  pick the model and reasoning effort for this session; names outside models.choices keep the old context window",
		"  /resume [id|#|latest]   restore an earlier session of this project",
		"",
		"keys:",
		"  ctrl+c                  clear the input, or stop the running turn",
	}, "\n")
	var out bytes.Buffer
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	r.CommandResult(help)
	want := strings.Join([]string{
		"  ⎿  available commands:",
		"       /help                   show commands and keys",
		"       /model [name] [effort]  pick the model and reasoning effort for this",
		"                               session; names outside models.choices keep the",
		"                               old context window",
		"       /resume [id|#|latest]   restore an earlier session of this project",
		"",
		"     keys:",
		"       ctrl+c                  clear the input, or stop the running turn",
		"",
	}, "\n")
	if out.String() != want {
		t.Errorf("help at 80 columns:\n%s\nwant:\n%s", out.String(), want)
	}
	if CommandResultWidth(80) != 74 {
		t.Errorf("CommandResultWidth(80) = %d, want 74", CommandResultWidth(80))
	}

	// With colors, a badge becomes its mark before wrapping, so the wrapped
	// text lines up under the text after the mark.
	out.Reset()
	r = NewRenderer(&out, NewStyles(false))
	r.SetInteractive(func() int { return 80 })
	const doctor = "doctor:\n  [ok] provider openai (https://api.openai.com/v1, cache_mode=auto): api key loaded from OPENAI_API_KEY\n  [info] tool rg: not found in PATH, grep falls back to the slower built-in scanner here"
	r.CommandResult(doctor)
	wantColor := "\x1b[2m  ⎿  \x1b[0mdoctor:\n" +
		"       \x1b[32m✓\x1b[0m provider openai (https://api.openai.com/v1, cache_mode=auto): api key\n" +
		"         loaded from OPENAI_API_KEY\n" +
		"       \x1b[2m· tool rg: not found in PATH, grep falls back to the slower built-in\x1b[0m\n" +
		"         \x1b[2mscanner here\x1b[0m\n"
	if out.String() != wantColor {
		t.Errorf("badges at 80 columns:\n%q\nwant:\n%q", out.String(), wantColor)
	}
	full := NewRenderer(newFullscreenRig(t, 80, 24).scr, NewStyles(false))
	full.SetInteractive(func() int { return 80 })
	if got := regexp.MustCompile(markOpen+`[^\x1b]*\x1b\\`).ReplaceAllString(full.commandResult(doctor, false), ""); got != wantColor {
		t.Errorf("badges in fullscreen:\n%q\nwant:\n%q", got, wantColor)
	}
}

func TestTranscriptWrapsLongPromptsUnderTheText(t *testing.T) {
	t.Parallel()

	history := []llm.Message{{Role: llm.RoleUser, Content: "please refactor the streaming markdown renderer so that very long paragraphs wrap at the terminal width minus one column and keep shading"}}
	render := func(noColor bool) string {
		var out bytes.Buffer
		r := NewRenderer(&out, NewStyles(noColor))
		r.SetInteractive(func() int { return 80 })
		r.Transcript(history, nil)
		return out.String()
	}
	shade := func(s string) string { return sgrPromptBg + s + sgrReset + "\n" }
	want := shade(" > please refactor the streaming markdown renderer so that very long ") +
		shade("   paragraphs wrap at the terminal width minus one column and keep shading ")
	if got := render(false); got != want {
		t.Errorf("shaded prompt:\n%q\nwant:\n%q", got, want)
	}
	want = "> please refactor the streaming markdown renderer so that very long paragraphs\n" +
		"  wrap at the terminal width minus one column and keep shading\n"
	if got := render(true); got != want {
		t.Errorf("NO_COLOR prompt:\n%q\nwant:\n%q", got, want)
	}
	for _, line := range strings.Split(strings.TrimSuffix(render(false), "\n"), "\n") {
		if w := uniseg.StringWidth(stripSGR(line)); w > 79 {
			t.Errorf("prompt row %d columns wide at 80 columns: %q", w, line)
		}
	}
}

func TestErrorIsABlockWithOneBlankLineAroundIt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 40 })
	r.ToolStatus("main", "read_file a.go", "", false)
	r.Error("open config: permission denied while reading the project settings file")
	r.Error("second failure")
	r.Info("next")
	r.Interrupted(false)
	want := "⏺ Read(a.go)\n" +
		"\n" +
		"  ✗ open config: permission denied\n" +
		"    while reading the project settings\n" +
		"    file\n" +
		"\n" +
		"  ✗ second failure\n" +
		"\n" +
		"  next\n" +
		"\n" +
		"  interrupted · type what kode should\n" +
		"  do instead\n" +
		"\n"
	if out.String() != want {
		t.Errorf("error blocks:\n%q\nwant:\n%q", out.String(), want)
	}
}

func TestMarkdownTableCellsWrapKeepingInlineStyles(t *testing.T) {
	t.Parallel()

	src := "| name | notes |\n|---|---|\n| **bold** | a long cell with `code` and a [link](https://example.com) that wraps |\n"
	render := func(noColor bool) string {
		var out bytes.Buffer
		r := NewRenderer(&out, NewStyles(noColor))
		r.SetInteractive(func() int { return 40 })
		s := r.BeginStream()
		_ = s.WriteText(src)
		_ = s.Finish()
		return out.String()
	}
	want := strings.Join([]string{
		"⏺ ┌──────┬────────────────────────────┐",
		"  │ name │ notes                      │",
		"  ├──────┼────────────────────────────┤",
		"  │ bold │ a long cell with code and  │",
		"  │      │ a link                     │",
		"  │      │ (https://example.com) that │",
		"  │      │ wraps                      │",
		"  └──────┴────────────────────────────┘",
		"",
	}, "\n")
	got := render(true)
	if got != want {
		t.Errorf("wrapped table:\n%s\nwant:\n%s", got, want)
	}
	color := render(false)
	for _, styled := range []string{sgrBold + "bold" + sgrReset, sgrCyan + "code" + sgrReset, sgrBold + "link" + sgrReset} {
		if !strings.Contains(color, styled) {
			t.Errorf("cell lost its style %q:\n%q", styled, color)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(color, "\n"), "\n") {
		if w := uniseg.StringWidth(stripSGR(line)); w > 39 {
			t.Errorf("table row %d columns wide at 40 columns: %q", w, line)
		}
	}
}

func TestLongLinesRenderTheSameStreamedOrWhole(t *testing.T) {
	t.Parallel()

	para := strings.Repeat("some **bold** words and `code` here ", (20<<10)/36) + "**end**\n"
	render := func(chunk int) string {
		var out bytes.Buffer
		r := NewRenderer(&out, NewStyles(false))
		r.SetInteractive(func() int { return 60 })
		s := r.BeginStream()
		if chunk <= 0 {
			chunk = len(para)
		}
		for i := 0; i < len(para); i += chunk {
			_ = s.WriteText(para[i:min(len(para), i+chunk)])
		}
		_ = s.Finish()
		return out.String()
	}
	whole := render(0)
	if !strings.Contains(whole, sgrBold+"end"+sgrReset) {
		t.Fatalf("a line past %d bytes lost its Markdown:\n%.300q", maxMarkdownLineBytes, whole[len(whole)-300:])
	}
	for _, chunk := range []int{7, 4096} {
		if got := render(chunk); got != whole {
			t.Errorf("chunks of %d bytes differ from the whole render", chunk)
		}
	}
}

func TestFileLinksOnlyReachTheWorkspace(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	r.SetLinks(LinkOptions{Enabled: true, ResolvePath: func(ref string) (string, bool) {
		if ref == "/ws/a.go" {
			return "/ws/a.go", true
		}
		return "", false
	}})
	s := r.BeginStream()
	_ = s.WriteText("[cfg](file:///ws/a.go) and [pw](file:///etc/passwd)\n")
	_ = s.Finish()
	want := "⏺ " + osc8Open("file:///ws/a.go") + "cfg" + osc8Close + " (file:///ws/a.go) and pw (file:///etc/passwd)\n"
	if out.String() != want {
		t.Errorf("file links:\n%q\nwant:\n%q", out.String(), want)
	}
}

func TestHeadingOneIsStrongerThanHeadingTwo(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	r := NewRenderer(&out, NewStyles(false))
	r.SetInteractive(func() int { return 80 })
	s := r.BeginStream()
	_ = s.WriteText("# One\n## Two\n")
	_ = s.Finish()
	rows := strings.Split(out.String(), "\n")
	if len(rows) < 3 || !strings.Contains(rows[0], sgrUnderline) || strings.Contains(rows[2], sgrUnderline) ||
		!strings.Contains(rows[2], sgrBold) || !strings.Contains(rows[2], sgrAccent) {
		t.Errorf("H1 should be underlined, H2 bold accent only:\n%q", out.String())
	}
}

func TestToolStatusLinesReadNameTargetSummary(t *testing.T) {
	t.Parallel()

	tests := []struct{ label, summary, want string }{
		{"read_file hello.go", "hello.go:1-7", "⏺ Read(hello.go)\n  ⎿  Read 7 lines\n"},
		{"read_file empty.go", "empty.go (0 lines)", "⏺ Read(empty.go)\n  ⎿  Read 0 lines\n"},
		{"read_file a.go:3-9", "a.go:3-9", "⏺ Read(a.go:3-9)\n  ⎿  Read 7 lines\n"},
		{"edit_file ./x.go", "x.go", "⏺ Update(./x.go)\n  ⎿  Updated ./x.go\n"},
		{"edit_file a.go", "+3 -1; reformatted by gofmt", "⏺ Update(a.go)\n  ⎿  Updated a.go with 3 additions and 1 removal; reformatted by gofmt\n"},
		{"edit_file a.go", "-2", "⏺ Update(a.go)\n  ⎿  Updated a.go with 2 removals\n"},
		{"notebook_edit lab.ipynb: replace cell 3", "+2 -1; reformatted by black", "⏺ NotebookEdit(lab.ipynb: replace cell 3)\n  ⎿  Updated lab.ipynb with 2 additions and 1 removal; reformatted by black\n"},
		{"write_file new.go", "+12", "⏺ Write(new.go)\n  ⎿  Wrote 12 lines to new.go\n"},
		{"delete_file old.go", "deleted", "⏺ Delete(old.go)\n  ⎿  deleted\n"},
		{"move_file a.go -> b/a.go", "moved", "⏺ Move(a.go -> b/a.go)\n  ⎿  moved\n"},
		{"bash: go test ./...", "Done, 0.4s", "⏺ Bash(go test ./...)\n  ⎿  Done\n"},
		{"bash: false", "exit 1, 0.1s", "⏺ Bash(false)\n  ⎿  exit 1\n"},
		{"grep TODO", "3 matches", "⏺ Search(TODO)\n  ⎿  3 matches\n"},
		{"memory_search: retry", "2 results", "⏺ memory_search(retry)\n  ⎿  2 results\n"},
	}
	for _, tc := range tests {
		var out bytes.Buffer
		NewRenderer(&out, NewStyles(true)).ToolStatus("main", tc.label, tc.summary, false)
		if out.String() != tc.want {
			t.Errorf("ToolStatus(%q, %q) = %q, want %q", tc.label, tc.summary, out.String(), tc.want)
		}
	}
}

func TestLargeImagesAreScaledDownBeforeEncoding(t *testing.T) {
	t.Parallel()

	dir, _ := imageWorkspace(t)
	big := filepath.Join(dir, "img", "big.jpg")
	writeImage(t, big, 1800, 1200, jpegEnc)
	small := filepath.Join(dir, "img", "small.png")
	smallData := writeImage(t, small, 160, 80, pngEnc)

	for _, proto := range []ImageProtocol{ImageKitty, ImageITerm2} {
		d := loadImage(big, proto, maxImageWidthPx, maxImageHeightPx)
		if !d.ok || d.w != 800 || d.h != 533 {
			t.Fatalf("protocol %d: loaded %dx%d (ok %v), want 800x533", proto, d.w, d.h, d.ok)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(d.data))
		if err != nil || cfg.Width != 800 || cfg.Height != 533 {
			t.Errorf("protocol %d: sent %dx%d PNG (%v), want 800x533", proto, cfg.Width, cfg.Height, err)
		}
	}
	if d := loadImage(small, ImageKitty, maxImageWidthPx, maxImageHeightPx); !d.ok || !bytes.Equal(d.data, smallData) {
		t.Errorf("a small PNG should be sent as is")
	}

	// Averaging keeps the picture: a half black, half white image stays so.
	src := image.NewRGBA(image.Rect(0, 0, 100, 10))
	for y := range 10 {
		for x := 50; x < 100; x++ {
			src.Pix[y*src.Stride+4*x], src.Pix[y*src.Stride+4*x+3] = 255, 255
		}
	}
	dst := downscale(src, 10, 1)
	if dst.Pix[0] != 0 || dst.Pix[4*9] != 255 {
		t.Errorf("downscale mixed the halves: %v", dst.Pix)
	}
}

func TestImageCacheEvictsTheLeastRecentlyUsed(t *testing.T) {
	t.Parallel()

	lk := newLinker(LinkOptions{ResolvePath: func(string) (string, bool) { return "", false }, Images: ImageKitty})
	img := func(n int) *imageData { return &imageData{ok: true, w: 1, h: 1, data: make([]byte, n)} }
	lk.cacheImage("/a", img(16<<20))
	lk.cacheImage("/b", img(10<<20))
	lk.cachedImage("/a") // drawn again: now the most recent
	lk.cacheImage("/c", img(10<<20))
	if lk.cachedImage("/a") == nil || lk.cachedImage("/c") == nil {
		t.Errorf("recently used images were evicted")
	}
	if lk.cachedImage("/b") != nil {
		t.Errorf("the least recently used image was kept")
	}
	if lk.imgsBytes != 26<<20 {
		t.Errorf("cache holds %d bytes, want %d", lk.imgsBytes, 26<<20)
	}
}

func TestRowCountIncludesImageRowsButNotTheStatusZone(t *testing.T) {
	t.Parallel()

	dir, resolve := imageWorkspace(t)
	writeImage(t, filepath.Join(dir, "img", "d.png"), 160, 80, pngEnc) // 20 x 5 cells
	var buf bytes.Buffer
	r := NewRenderer(&buf, NewStyles(false))
	r.SetInteractive(func() int { return 80 })
	r.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty})
	streamImages(r, "![d](img/d.png)\n", 0)
	if got, want := r.rows.count(), strings.Count(buf.String(), "\n")+4; got != want {
		t.Errorf("counted %d rows, want %d (the image takes 5)", got, want)
	}

	pet := NewAxolotlPet(NewStyles(false))
	if pet == nil {
		t.Fatal("no pet")
	}
	before := r.rows.count()
	a := NewActivity(r, true, func() int { return 80 })
	a.AttachPet(pet)
	a.Thinking(1)
	a.Finish()
	if got := r.rows.count(); got != before {
		t.Errorf("the transient status zone added %d rows", got-before)
	}
}

func stripSGR(s string) string {
	for {
		i := strings.Index(s, "\x1b[")
		if i < 0 {
			return s
		}
		j := strings.IndexFunc(s[i+2:], func(r rune) bool { return r >= '@' && r <= '~' })
		if j < 0 {
			return s
		}
		s = s[:i] + s[i+2+j+1:]
	}
}

// count reads the rows written so far; only tests need it.
func (c *rowCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows
}
