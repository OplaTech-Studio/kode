package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestStartFullscreenDefaultsOnTerminalsOnly(t *testing.T) {
	t.Parallel()

	def := config.DefaultConfig().UI
	if !startFullscreen(def, true) {
		t.Error("default config on a terminal is not fullscreen")
	}
	if startFullscreen(def, false) {
		t.Error("fullscreen without a terminal")
	}
	if startFullscreen(config.UIConfig{TUI: config.TUIClassic}, true) {
		t.Error("ui.tui classic started fullscreen")
	}
}

// smallTTY is a fake terminal of a chosen size.
type smallTTY struct{ cols, rows int }

func (s smallTTY) IsTerminal() bool                  { return true }
func (s smallTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (s smallTTY) Size() (cols, rows int, err error) { return s.cols, s.rows, nil }
func (s smallTTY) FlushInput() int                   { return 0 }

func newTUITestRepo(t *testing.T, baseURL, extra string) (homeDir, repoDir string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	repoDir = filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, baseURL)
	appendConfig(t, homeDir, extra)
	return homeDir, repoDir
}

func TestClassicREPLOutputIsUnchangedAndHasNoFullscreenSequences(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"classic answer\n\n` + "```go\\nx := 1\\n```" + `"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	start := time.Now()
	run := func(outputTerminal bool) string {
		var out bytes.Buffer
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, Terminal: smallTTY{60, 10}, OutputTerminal: outputTerminal,
			Now: func() time.Time { return start }, // the line under the answer says how long it took
		}, strings.NewReader("hello\r\x04"), &out, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("runApp: %v", err)
		}
		return out.String()
	}
	// The same session written through the classic Screen and straight to
	// the output: identical bytes, but for the saved session's id.
	hint := regexp.MustCompile(`--resume \S+`)
	direct, screened := hint.ReplaceAllString(run(false), "--resume ID"), hint.ReplaceAllString(run(true), "--resume ID")
	if !strings.Contains(direct, "classic answer") {
		t.Fatalf("no answer:\n%s", direct)
	}
	if direct != screened {
		t.Errorf("classic output changed by the Screen:\n%q\n%q", direct, screened)
	}
	for _, seq := range []string{"\x1b[?1049", "\x1b[?1000", "\x1b[?1006", "\x1b[?2026"} {
		if strings.Contains(screened, seq) {
			t.Errorf("classic output holds %q", seq)
		}
	}

	// -p never draws fullscreen either, whatever ui.tui says.
	fullHome, fullRepo := newTUITestRepo(t, srv.URL, "")
	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: fullRepo, HomeDir: fullHome, PrintPrompt: "hi", Terminal: smallTTY{60, 10}, OutputTerminal: true},
		strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if strings.Contains(out.String(), "\x1b[?1049") {
		t.Errorf("-p switched to the alternate screen: %q", out.String())
	}
}

func TestFullscreenREPLShowsNewMessagePillAndClickJumpsToBottom(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	started := make(chan struct{})
	long := strings.Repeat(`line of the first answer\n`, 30)
	srv := newFakeSSEServer(t, func(turn, _ int) []string {
		text := long
		if turn == 2 {
			close(started)
			<-release
			text = "second answer"
		}
		return []string{
			`data: {"choices":[{"delta":{"content":"` + text + `"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})
	// No ui setting: fullscreen is the default on a terminal.
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "")

	inR, inW := io.Pipe()
	out := &lockedTestBuf{}
	done := make(chan error, 1)
	go func() {
		done <- runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, Terminal: smallTTY{60, 10}, OutputTerminal: true,
		}, inR, out, &bytes.Buffer{})
	}()
	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(inW, s); err != nil {
			t.Fatalf("input: %v", err)
		}
	}
	waitFor := func(what string, ok func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !ok(out.String()) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; output:\n%q", what, out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	waitFor("the alternate screen", func(s string) bool { return strings.Contains(s, "\x1b[?1049h\x1b[>4;1m\x1b[?1000h\x1b[?1006h") })
	send("first\r")
	waitFor("the first answer", func(s string) bool { return strings.Count(s, "line of the first answer") >= 4 })
	send("second\r")
	<-started

	// Two wheel notches up while the turn runs: the pump reads them.
	send("\x1b[<64;5;5M\x1b[<64;5;5M")
	waitFor("the pill", func(s string) bool { return strings.Contains(s, " Jump to bottom · ctrl+end ↓ ") })
	close(release)
	waitFor("the new message count", func(s string) bool { return strings.Contains(s, " 1 new message · ctrl+end ↓ ") })

	// The input box takes the bottom 4 rows, so the pill is on row 6, right
	// above it, its label centred: columns 14 to 43.
	mark := len(out.String())
	send("\x1b[<0;25;6M")
	waitFor("the jump to the bottom", func(s string) bool {
		return strings.Contains(s[mark:], "second answer") && strings.Contains(s[mark:], "\x1b[6;1H")
	})
	if after := out.String()[mark:]; strings.Contains(after, "new message") || strings.Contains(after, "Jump to bottom") {
		t.Errorf("pill still drawn after the click: %q", after)
	}

	send("\x04")
	if err := <-done; err != nil {
		t.Fatalf("runApp: %v", err)
	}
	// Leaving fullscreen prints the conversation into the normal screen.
	final := out.String()
	i := strings.LastIndex(final, "\x1b[?1049l")
	if i < 0 {
		t.Fatal("alternate screen never left")
	}
	transcript := final[i:]
	for _, want := range []string{"> first", "line of the first answer", "> second", "⏺ second answer"} {
		if !strings.Contains(transcript, want) {
			t.Errorf("transcript after leaving misses %q:\n%s", want, transcript)
		}
	}
	if strings.Contains(transcript, "[<64") || strings.Contains(transcript, "[<0;") {
		t.Errorf("mouse report reached the conversation: %q", transcript)
	}
}

func TestTUIFullscreenAfterClassicShowsTheConversation(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"the classic answer"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, Terminal: smallTTY{60, 30}, OutputTerminal: true,
	}, strings.NewReader("hello\r/tui fullscreen\r\x04"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp: %v", err)
	}
	got := out.String()
	enter := strings.Index(got, "\x1b[?1049h")
	leave := strings.LastIndex(got, "\x1b[?1049l")
	if enter < 0 || leave < enter {
		t.Fatalf("never entered fullscreen: %q", got)
	}
	// What fullscreen printed into the scrollback when it ended.
	printed := got[leave:]
	for _, want := range []string{"> hello", "the classic answer", "> /tui fullscreen", "screen: fullscreen"} {
		if !strings.Contains(printed, want) {
			t.Errorf("fullscreen conversation misses %q:\n%s", want, printed)
		}
	}
	if strings.Index(printed, "> /tui fullscreen") > strings.Index(printed, "screen: fullscreen") {
		t.Errorf("the command's result is not under its line:\n%s", printed)
	}
}

func TestExitPrintsTheResumeCommand(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"saved answer"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "")
	run := func(o cliOptions, input string) string {
		t.Helper()
		var out bytes.Buffer
		o.CWD, o.HomeDir, o.Terminal, o.OutputTerminal = repoDir, homeDir, smallTTY{60, 20}, true
		if err := runApp(context.Background(), o, strings.NewReader(input), &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("runApp: %v", err)
		}
		return out.String()
	}
	hint := regexp.MustCompile(`Resume this session with: kode --cwd \S+ --resume (\S+)\n$`)

	if got := run(cliOptions{}, "\x04"); strings.Contains(got, "Resume this session") {
		t.Errorf("hint after a session with no messages:\n%q", got)
	}
	m := hint.FindStringSubmatch(run(cliOptions{}, "remember me\r\x04"))
	if m == nil {
		t.Fatal("no resume hint as the last line after a turn")
	}
	id := m[1]
	// The shell, which gets this answer, has no /resume.
	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, ResumeSession: "banana"}, strings.NewReader(""), io.Discard, io.Discard)
	if want := `no session of this directory is called "banana"; kode --resume lists them; kode without --resume or --continue starts a new one`; err == nil || err.Error() != want {
		t.Errorf("--resume banana: %v, want %s", err, want)
	}
	if here, err := os.Getwd(); err != nil || resumeCommand(here, id) != "kode --resume "+id {
		t.Errorf("from the directory itself it is %q, %v", resumeCommand(here, id), err)
	}
	// The id is one --resume takes; resuming prints it again.
	again := run(cliOptions{ResumeSession: id}, "\x04")
	if !strings.Contains(again, "remember me") {
		t.Errorf("--resume %s did not restore the session:\n%s", id, again)
	}
	if m := hint.FindStringSubmatch(again); m == nil || m[1] != id {
		t.Errorf("hint after resuming = %v, want id %s", m, id)
	}

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi"},
		strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if strings.Contains(out.String(), "Resume this session") {
		t.Errorf("-p printed the hint: %q", out.String())
	}
}

// statusTTY is a classic terminal that records QuietStatusKey.
type statusTTY struct {
	smallTTY
	active *atomic.Int32
}

func (s statusTTY) QuietStatusKey() (func(), error) {
	s.active.Add(1)
	return func() { s.active.Add(-1) }, nil
}

func TestClassicTurnQuietsTheTerminalStatusKey(t *testing.T) {
	t.Parallel()

	var active, seenDuringTurn atomic.Int32
	srv := newFakeSSEServer(t, func(int, int) []string {
		seenDuringTurn.Store(active.Load())
		return []string{`data: {"choices":[{"delta":{"content":"ok"}}]}`, `data: [DONE]`}
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, Terminal: statusTTY{smallTTY{72, 24}, &active}, OutputTerminal: true,
	}, strings.NewReader("hello\r\x04"), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	if seenDuringTurn.Load() != 1 {
		t.Fatalf("status key quieted %d times while the turn ran, want 1", seenDuringTurn.Load())
	}
	if active.Load() != 0 {
		t.Fatalf("status key not put back after the turn (%d still quiet)", active.Load())
	}
}
