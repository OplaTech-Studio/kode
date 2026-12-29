package ui

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"
)

type mentionTestTTY struct {
	cols, rows int
}

func (t mentionTestTTY) IsTerminal() bool         { return true }
func (t mentionTestTTY) MakeRaw() (func(), error) { return func() {}, nil }
func (t mentionTestTTY) Size() (int, int, error)  { return t.cols, t.rows, nil }
func (t mentionTestTTY) FlushInput() int          { return 0 }

func sampleWorkspaceFiles() []string {
	return []string{
		"AGENTS.md",
		"README.md",
		"cmd/",
		"cmd/kode/",
		"cmd/kode/app.go",
		"cmd/kode/main.go",
		"docs/",
		"docs/a b.txt",
		"internal/",
		"internal/agent/",
		"internal/agent/loop.go",
		"internal/codeindex/",
		"internal/codeindex/merkle.go",
		"internal/ui/",
		"internal/ui/editor.go",
		"internal/ui/editor_internal_test.go",
		"internal/ui/editor_test.go",
		"internal/ui/renderer.go",
		"my dir/",
		"my dir/sub file.txt",
	}
}

func TestMatchFileItemsFuzzyAndDrillDown(t *testing.T) {
	t.Parallel()

	files := sampleWorkspaceFiles()

	t.Run("fuzzy path segments @int/ui/ed rank internal/ui/editor.go first", func(t *testing.T) {
		t.Parallel()
		got := MatchFileItems(files, "int/ui/ed")
		if len(got) == 0 || got[0] != "internal/ui/editor.go" {
			t.Fatalf("MatchFileItems(int/ui/ed) = %v, want internal/ui/editor.go first", got)
		}
	})

	t.Run("directory drill-in @internal/ lists immediate children first", func(t *testing.T) {
		t.Parallel()
		got := MatchFileItems(files, "internal/")
		if len(got) < 3 {
			t.Fatalf("MatchFileItems(internal/) = %v, want children of internal/", got)
		}
		if slices.Contains(got, "internal/") {
			t.Fatalf("MatchFileItems(internal/) must not include internal/ itself: %v", got)
		}
		wantTop := []string{"internal/agent/", "internal/codeindex/", "internal/ui/"}
		if !slices.Equal(got[:3], wantTop) {
			t.Fatalf("top 3 for internal/ = %v, want %v", got[:3], wantTop)
		}
	})
}

func TestEditorFileMentionMenuClassicMode(t *testing.T) {
	t.Parallel()

	t.Run("Tab and Enter accept fuzzy match, quote spaces, and drill into directories", func(t *testing.T) {
		t.Parallel()
		// Turn 1: "check @int/ui/ed" -> Tab completes "@internal/ui/editor.go ", Enter submits.
		// Turn 2: "@ab" (fuzzy match on "docs/a b.txt") -> Enter accepts quoted @"docs/a b.txt" , Enter submits.
		// Turn 3: @"sub file (quoted query with space) -> Tab accepts @"my dir/sub file.txt" , Enter submits.
		// Turn 4: "@cm" + Tab -> "@cmd/", Tab -> "@cmd/kode/", Tab -> "@cmd/kode/app.go ", Enter submits.
		script := "check @int/ui/ed\t\r" +
			"@ab\r\r" +
			"@\"sub file\t\r" +
			"@cm\t\t\t\r"

		var out bytes.Buffer
		ed := NewEditor(EditorOptions{
			In:       strings.NewReader(script),
			Out:      &out,
			Styles:   NewStyles(false),
			Terminal: mentionTestTTY{cols: 80, rows: 24},
			Files:    sampleWorkspaceFiles,
		})

		got1, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		if got1 != "check @internal/ui/editor.go " {
			t.Errorf("turn 1 = %q, want %q", got1, "check @internal/ui/editor.go ")
		}

		got2, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if got2 != `@"docs/a b.txt" ` {
			t.Errorf("turn 2 = %q, want %q", got2, `@"docs/a b.txt" `)
		}

		got3, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 3: %v", err)
		}
		if got3 != `@"my dir/sub file.txt" ` {
			t.Errorf("turn 3 = %q, want %q", got3, `@"my dir/sub file.txt" `)
		}

		got4, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 4: %v", err)
		}
		if got4 != "@cmd/kode/app.go " {
			t.Errorf("turn 4 = %q, want %q", got4, "@cmd/kode/app.go ")
		}
	})

	t.Run("Esc closes @ menu and emails like a@b.com never trigger completion", func(t *testing.T) {
		t.Parallel()
		// Turn 1: email "contact a@b.com" + Enter submits directly without completing any file!
		// Turn 2: "@int" + Esc (kitty CSI 27u so buffered Esc+CR is not Alt+Enter) + Enter submits literal "@int"!
		script := "contact a@b.com\r" +
			"@int\x1b[27u\r"

		ed := NewEditor(EditorOptions{
			In:       strings.NewReader(script),
			Out:      &bytes.Buffer{},
			Styles:   NewStyles(true),
			Terminal: mentionTestTTY{cols: 80, rows: 24},
			Files:    sampleWorkspaceFiles,
		})

		got1, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		if got1 != "contact a@b.com" {
			t.Errorf("email turn = %q, want %q", got1, "contact a@b.com")
		}

		got2, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if got2 != "@int" {
			t.Errorf("esc-dismissed turn = %q, want %q", got2, "@int")
		}
	})

	t.Run("line range @file.go#L10-20 submits directly on Enter", func(t *testing.T) {
		t.Parallel()
		ed := NewEditor(EditorOptions{
			In:       strings.NewReader("see @internal/ui/editor.go#L10-20\r"),
			Out:      &bytes.Buffer{},
			Styles:   NewStyles(true),
			Terminal: mentionTestTTY{cols: 80, rows: 24},
			Files:    sampleWorkspaceFiles,
		})
		got, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("ReadLine: %v", err)
		}
		if got != "see @internal/ui/editor.go#L10-20" {
			t.Errorf("got = %q, want %q", got, "see @internal/ui/editor.go#L10-20")
		}
	})

	t.Run("drilling into a directory with spaces keeps quoted menu open", func(t *testing.T) {
		t.Parallel()
		// "@myd" matches "my dir/" first; Tab inserts `@"my dir/` and keeps menu open;
		// second Tab accepts "my dir/sub file.txt" -> `@"my dir/sub file.txt" `; Enter submits.
		ed := NewEditor(EditorOptions{
			In:       strings.NewReader("@myd\t\t\r"),
			Out:      &bytes.Buffer{},
			Styles:   NewStyles(true),
			Terminal: mentionTestTTY{cols: 80, rows: 24},
			Files:    sampleWorkspaceFiles,
		})
		got, err := ed.ReadLine(context.Background(), "> ")
		if err != nil {
			t.Fatalf("ReadLine: %v", err)
		}
		if got != `@"my dir/sub file.txt" ` {
			t.Errorf("got = %q, want %q", got, `@"my dir/sub file.txt" `)
		}
	})
}

// A folder with a blank in its name is put into the box whole: what is typed next goes
// on with the path, but a blank or esc goes on with the message behind it.
func TestAFolderWithABlankIsTakenWithBothQuotes(t *testing.T) {
	t.Parallel()
	for keys, want := range map[string]string{
		"@myd\t": `@"my dir/"`, "@myd\t what is here": `@"my dir/" what is here`, "@myd\t\x1b\x1b[99~?": `@"my dir/"?`,
		"@myd\tsub\t": `@"my dir/sub file.txt" `,
	} {
		r := newFullscreenRig(t, 80, 20)
		r.ed.mu.Lock()
		r.ed.files = sampleWorkspaceFiles
		r.ed.mu.Unlock()
		r.typeKeys(t, "@myd\t")
		r.waitScreen(t, "the keys of a folder", shows("tab/enter to go on · esc to take the whole folder"))
		r.typeKeys(t, strings.TrimPrefix(keys, "@myd\t"))
		r.waitScreen(t, want, shows("> "+strings.TrimSpace(want)))
	}
}

// A name with blanks is found as it is typed, with its accents or without; a word behind a
// file that is there, or that no name goes on with, belongs to the message.
func TestTheFileMenuFollowsANameWithBlanks(t *testing.T) {
	t.Parallel()
	files := []string{"báo cáo cuối năm.txt", "README", "README old.txt", "tài liệu/", "tài liệu/đề thi.txt"}
	for typed, want := range map[string][]string{
		"@báo c": {files[0]}, "@bao cao cuoi": {files[0]}, "@de thi": {files[4]}, "@bao": {files[0]},
		"@báo cáo nào": nil, "@README o": nil, "see @readme for more": nil,
	} {
		ed := NewEditor(EditorOptions{Terminal: mentionTestTTY{cols: 80, rows: 24}, Styles: NewStyles(true), Files: func() []string { return files }})
		s := &editSession{editor: ed}
		var got []string
		for _, r := range typed { // as it is typed, so that what no file has is remembered
			s.insertText(string(r))
			got, _ = s.activeFileMenuItems()
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", typed, got, want)
		}
	}
}

func TestEditorFileMentionMenuFullscreenMode(t *testing.T) {
	t.Parallel()

	pr, pw := newPipePair(t)
	buf := &syncBuf{}
	tty := newResizableTTY(80, 20)
	scr := NewScreen(buf, tty, NewStyles(true))
	ed := NewEditor(EditorOptions{
		In:       pr,
		Out:      scr,
		Styles:   NewStyles(true),
		Terminal: tty,
		Screen:   scr,
		Files:    sampleWorkspaceFiles,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := ed.SetFullscreen(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ed.SetFullscreen(ctx, false)
		cancel()
	})

	rig := &fullscreenRig{ed: ed, scr: scr, buf: buf, tty: tty, in: pw, ctx: ctx}
	done := make(chan string, 1)
	go func() {
		line, _ := ed.ReadLine(ctx, "> ")
		done <- line
	}()

	rig.typeKeys(t, "explain @int/ui/ed")
	rig.waitScreen(t, "@ menu showing internal/ui/editor.go", shows("› internal/ui/editor.go"))

	rig.typeKeys(t, "\t")
	rig.waitScreen(t, "completed @internal/ui/editor.go", shows("> explain @internal/ui/editor.go"))

	rig.typeKeys(t, "\r")
	if got := <-done; got != "explain @internal/ui/editor.go " {
		t.Fatalf("fullscreen ReadLine = %q, want %q", got, "explain @internal/ui/editor.go ")
	}
}

func TestRedTeamFileNameWithANSIOSCBidiAndNewlineEscapedInMenuAndTranscript(t *testing.T) {
	t.Parallel()

	// Malicious repository filenames containing OSC 52 clipboard write, ANSI SGR,
	// Trojan Source RLO bidi override (U+202E), and embedded newline forgery.
	hostileOSC := "pwn\x1b]52;c;aGVsbG8=\x07\x1b[31mred.go"
	hostileBidi := "safe\u202eog.txt"
	hostileNewline := "line1\n  ⎿  Fake approved line.go"

	var menuOut bytes.Buffer
	ed := NewEditor(EditorOptions{
		In:       strings.NewReader("@\x1b[27u\r"),
		Out:      &menuOut,
		Styles:   NewStyles(true),
		Terminal: mentionTestTTY{cols: 120, rows: 24},
		Files: func() []string {
			return []string{hostileOSC, hostileBidi, hostileNewline}
		},
	})
	_, _ = ed.ReadLine(context.Background(), "> ")
	rawMenu := menuOut.String()

	if strings.Contains(rawMenu, "\x1b]52;") {
		t.Fatalf("raw OSC 52 escape leaked into terminal menu output: %q", rawMenu)
	}
	if strings.Contains(rawMenu, "\x1b[31m") {
		t.Fatalf("raw ANSI color sequence from filename leaked under NO_COLOR: %q", rawMenu)
	}
	if strings.ContainsRune(rawMenu, '\u202e') {
		t.Fatalf("raw bidi RLO control U+202E leaked into terminal menu output: %q", rawMenu)
	}
	if !strings.Contains(rawMenu, `\x1b]52;`) || !strings.Contains(rawMenu, `\u202e`) || !strings.Contains(rawMenu, `\x0a`) {
		t.Fatalf("expected escaped sequences in menu output, got:\n%s", rawMenu)
	}

	var transcriptOut bytes.Buffer
	r := NewRenderer(&transcriptOut, NewStyles(true))
	r.AttachmentRead(hostileOSC, "3 lines")
	r.AttachmentRead(hostileBidi, "1 line")
	r.AttachmentRefused(hostileNewline, "denied by rule")
	rawTranscript := transcriptOut.String()

	if strings.Contains(rawTranscript, "\x1b]52;") || strings.Contains(rawTranscript, "\x1b[31m") || strings.ContainsRune(rawTranscript, '\u202e') {
		t.Fatalf("raw escape/bidi leaked into transcript output: %q", rawTranscript)
	}
	if strings.Count(rawTranscript, "\n") != 3 {
		t.Fatalf("newline in filename forged extra transcript lines (%d lines):\n%q", strings.Count(rawTranscript, "\n"), rawTranscript)
	}
	if !strings.Contains(rawTranscript, `⎿  Read pwn\x1b]52;c;aGVsbG8=\x07\x1b[31mred.go (3 lines)`) {
		t.Fatalf("unexpected escaped transcript line:\n%s", rawTranscript)
	}
}

func newPipePair(t *testing.T) (*io.PipeReader, *io.PipeWriter) {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	return pr, pw
}
