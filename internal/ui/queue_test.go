package ui

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// readLine ends the turn: the prompt asks for its next line.
func (r *fullscreenRig) readLine() <-chan string {
	ch := make(chan string, 1)
	go func() {
		l, err := r.ed.ReadLine(r.ctx, "> ")
		if err != nil {
			l = err.Error()
		}
		ch <- l
	}()
	return ch
}

// waitPrompt returns once a prompt has taken over the box. Until then a key
// typed goes to the box of the turn before it, where Enter means something else.
func (r *fullscreenRig) waitPrompt(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		r.ed.mu.Lock()
		open := r.ed.active != nil && !r.ed.active.background
		r.ed.mu.Unlock()
		if open {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no prompt took over the box")
		}
		time.Sleep(time.Millisecond)
	}
}

func wantLine(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("the prompt returned %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the prompt returned nothing, want %q", want)
	}
}

// The box looks the same with a queued message, a draft and a history entry
// in it, so the line under it says when Enter puts a message back.
func TestTheScreenSaysThatAQueuedMessageIsEdited(t *testing.T) {
	t.Parallel()

	const up, esc = "\x1b[A", "\x1b\x1b[99~"
	const editing = "editing a queued message"
	r := newFullscreenRig(t, 80, 16)
	for _, step := range []struct {
		keys, want, not string
	}{
		{"one\r", editQueuedHint, editing},
		{up, "enter sends it at the next step · esc cancels", editQueuedHint},
		{"\x15", "enter drops this message · esc keeps it", editQueuedHint},
		{"new", "enter sends it at the next step", "drops"},
		{"\x15?" + esc, "enter drops this message", "shift+tab"}, // esc closed the key list, not the edit
		{" ", "enter drops this message", "sends it"},
		{esc + up, "enter sends it at the next step", "puts it back"},
		{"\x01/", "enter puts it back", "next step"}, // a command cannot go into a running turn
		{"\x7f", "enter sends it at the next step", "puts it back"},
		{up, "queued: one · sending at the next step", editing}, // nothing older, and no history
		{esc + "draft", "> draft", editing},
	} {
		r.typeKeys(t, step.keys)
		r.settle(t)
		r.waitScreen(t, step.want+" and not "+step.not, func(rows []string) bool {
			return shows(step.want)(rows) && !shows(step.not)(rows)
		})
	}
}

// The mode gives way to the state of the edit in a narrow terminal.
func TestTheEditIsShownInANarrowTerminal(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 40, 16)
	r.ed.mu.Lock()
	r.ed.footer = func() (string, Tone, string) { return "accept edits", ToneNormal, "some-model" }
	r.ed.mu.Unlock()
	r.typeKeys(t, "one\r")
	r.settle(t)
	r.waitScreen(t, "the mode", shows("accept edits"))
	r.typeKeys(t, "\x1b[A")
	r.waitScreen(t, "the edit", shows("editing a queued message"))
	r.typeKeys(t, "\x15")
	r.waitScreen(t, "the emptied edit", shows("enter drops this message"))
}

func TestAPasteStaysWithItsQueuedMessage(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("line\n", 40)
	r := newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "see "+pasteStartSeq+long+pasteEndSeq+"\rtwo\r")
	r.typeKeys(t, "\x1b[A\x1b[A now\r")
	r.settle(t)
	r.waitScreen(t, "the short form of the paste", shows("queued: see [Pasted text"))
	wantLine(t, r.readLine(), "see "+long+" now")
	wantLine(t, r.readLine(), "two")
}

// kode may take the box away at any time, even before the first key.
func TestTheBoxKeepsItsTextWhenReadingIsCalledOff(t *testing.T) {
	t.Parallel()

	in, typed := io.Pipe()
	var out lockedBuffer
	ed := NewEditor(EditorOptions{In: in, Out: &out, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	ed.SetDraft("half a ", nil)
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if line, err := ed.ReadLine(over, "> "); line != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("a call that is over = %q, %v", line, err)
	}
	soon, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	go func() { _, _ = io.WriteString(typed, "mess") }()
	if line, err := ed.ReadLine(soon, "> "); line != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a call that ends = %q, %v", line, err)
	}
	if shown := replayTerminal(out.String()); strings.Contains(strings.Join(shown, "\n"), "half") {
		t.Errorf("the box is still there: %q", shown)
	}
	go func() { _, _ = io.WriteString(typed, "age\r") }()
	if line, err := ed.ReadLine(t.Context(), "> "); line != "half a message" || err != nil {
		t.Errorf("then the user sent %q, %v", line, err)
	}
}

func TestSendNowMarkEndsWithTheTurn(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "one\rtwo\r\x18\x1b[A\x1b[A") // "one" is marked and in the box
	r.settle(t)
	wantLine(t, r.readLine(), "two")
	r.typeKeys(t, "!\r")
	r.waitScreen(t, "the message back in the queue", shows("queued: one!"))
	if sent := r.ed.TakeSendNow(); len(sent) != 1 || sent[0].Text != "one!" {
		t.Errorf("the next turn takes %+v at its next step, want the message put back", sent)
	}
}

func TestCtrlDDoesNotEndTheSessionOverUnsentText(t *testing.T) {
	t.Parallel()

	const up, ctrlD = "\x1b[A", "\x04"
	for _, tt := range []struct {
		name, keys string
		lines      []string // what the prompt returns, one per turn
		finish     string   // typed at the prompt that opens instead of the exit
	}{
		{"a message being edited", "one\rtwo\r" + ctrlD + up + "!", []string{"one", "two!"}, "\r"},
		{"a draft", "one\r" + ctrlD + "draft", []string{"one", "draft"}, "\r"},
		{"an emptied edit", "one\r" + ctrlD + up + "\x15", []string{"one"}, "\r"},
		{"a message queued after it", ctrlD + ctrlD + "one\r", []string{"one", io.EOF.Error()}, ""},
		{"nothing left", "one\r" + ctrlD, []string{"one", io.EOF.Error()}, ""},
		{"an edit that was put back", "one\r" + ctrlD + up + "!\r", []string{"one!", io.EOF.Error()}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 16)
			r.typeKeys(t, tt.keys)
			r.settle(t)
			for i, want := range tt.lines {
				ch := r.readLine()
				if tt.finish != "" && i == len(tt.lines)-1 {
					r.waitPrompt(t)
					r.typeKeys(t, tt.finish)
				}
				wantLine(t, ch, want)
			}
		})
	}
}

// Who asked kode to end and then stops the turn stays, and reads why.
func TestStoppingTheTurnAfterCtrlDSaysThatKodeStays(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 16)
	r.ed.mu.Lock()
	r.ed.onInterrupt = func() { /* the turn ends with the test */ }
	r.ed.mu.Unlock()
	r.typeKeys(t, "\x04")
	r.waitScreen(t, "that kode ends", shows("kode ends after this turn"))
	r.typeKeys(t, "\x1b")
	r.waitScreen(t, "that it does not", func(rows []string) bool { return !shows("kode ends after this turn")(rows) })
	r.readLine()
	r.waitScreen(t, "why", shows("kode stays open, as you stopped the turn"))
}

func TestCtrlDDuringATurnSaysThatKodeEnds(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "\x04\x04")
	if rows := r.waitScreen(t, "the note", shows(leavesNote)); strings.Count(strings.Join(rows, "\n"), leavesNote) != 1 {
		t.Errorf("pressed twice: %q", rows)
	}
}

func TestSendNowMarksInTheQueueEndWithTheTurn(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 16)
	r.typeKeys(t, "/one\rtwo\r/three\rfour\r\x18\x18")
	r.settle(t)
	wantLine(t, r.readLine(), "/one")
	if sent := r.ed.TakeSendNow(); len(sent) != 1 || sent[0].Text != "two" {
		t.Errorf("%+v went into the turn of /one, want what waited for that and nothing behind /three", sent)
	}
}

// Browsing the history away from a message whose turn ended during the edit
// does not lose it.
func TestAnEditThatOutlivesItsTurnIsKeptInTheHistory(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 16)
	r.ed.mu.Lock()
	r.ed.recordHistoryLocked("start", false, nil)
	r.ed.draftLocked().historyCursor = len(r.ed.history)
	r.ed.mu.Unlock()
	r.typeKeys(t, "one\r\x1b[A!")
	r.waitScreen(t, "the edit", shows("> one!"))
	ch := r.readLine()
	const unsent = "this message was not sent yet · enter sends it"
	r.waitScreen(t, "that it is still here", func(rows []string) bool {
		return shows("> one!")(rows) && shows(unsent)(rows) && !shows("editing")(rows)
	})
	r.typeKeys(t, "!")
	r.waitScreen(t, "the same while it is changed", func(rows []string) bool { return shows("> one!!")(rows) && shows(unsent)(rows) })
	r.typeKeys(t, "\x7f\x1b[A\x1b[A\r")
	wantLine(t, ch, "start")
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	if !slices.ContainsFunc(r.ed.history, func(h historyEntry) bool { return h.text == "one!" }) {
		t.Errorf("the edited message is gone; history = %+v", r.ed.history)
	}
}

// A message handed back keeps its pictures. When they are gone, so are their marks.
func TestADraftComesWithItsPictures(t *testing.T) {
	t.Parallel()
	pic := llm.Image{MediaType: "image/png", Data: []byte("p")}
	for _, tc := range []struct {
		images []llm.Image
		want   string
	}{{[]llm.Image{pic}, "[Image #1] what is wrong?"}, {nil, "what is wrong?"}} {
		ed := NewEditor(EditorOptions{In: strings.NewReader("?\r"), Out: io.Discard, Terminal: screenTTY{80, 24}})
		ed.SetDraft("[Image #1] what is wrong", tc.images)
		line, err := ed.ReadLine(t.Context(), "> ")
		if got := ed.TakeImages(); err != nil || line != tc.want || len(got) != len(tc.images) {
			t.Errorf("%q with %d pictures (%v), want %q with %d", line, len(got), err, tc.want, len(tc.images))
		}
	}
}

// Esc has other work first: it closes what is open and ends an edit. Only then
// it stops the turn, and what is typed stays in the box.
func TestEscapeStopsTheTurn(t *testing.T) {
	t.Parallel()

	const esc = "\x1b\x1b[99~"
	r := newFullscreenRig(t, 80, 16)
	var stops atomic.Int32
	r.ed.mu.Lock()
	r.ed.onInterrupt = func() { stops.Add(1) }
	r.ed.mu.Unlock()
	for _, step := range []struct {
		name, keys string
		want       int32
	}{
		{"closes the key list", "?" + esc, 0},
		{"leaves bash mode", "!" + esc, 0},
		{"ends the edit of a queued message", "one\r\x1b[A" + esc, 0},
		{"stops the turn", esc, 1},
		{"stops it with a draft too", "draft" + esc, 2},
		{"takes back the ctrl+d before it", "\x15\x04" + esc + "draft", 3},
	} {
		r.typeKeys(t, step.keys)
		r.settle(t)
		if got := stops.Load(); got != step.want {
			t.Errorf("%s: %d stops, want %d", step.name, got, step.want)
		}
	}
	r.waitScreen(t, "the draft", shows("> draft"))
	r.typeKeys(t, "\x15")
	ch := r.readLine()
	wantLine(t, ch, "one")
	ch = r.readLine()
	r.waitScreen(t, "the prompt between turns, where Esc twice rewinds", func([]string) bool {
		r.ed.mu.Lock()
		defer r.ed.mu.Unlock()
		return r.ed.active != nil && !r.ed.active.background
	})
	r.typeKeys(t, esc+"x\r")
	wantLine(t, ch, "x")
	if got := stops.Load(); got != 3 {
		t.Errorf("%d stops after an Esc between turns", got)
	}
}

// A command that need not wait for the end of the turn runs as it is typed, and
// neither goes into the turn nor holds up a message behind it. One that has to
// wait says so.
func TestACommandDuringATurnIsAnsweredAtOnce(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 70, 18)
	asked := make(chan string, 1)
	r.ed.SetAtOnce(func(line string) bool {
		if line != "/clear" && line != "/bg" {
			asked <- line
			return true
		}
		return false
	})
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "/btw  what is left? \r")
	select {
	case got := <-asked:
		if got != "/btw  what is left?" {
			t.Errorf("asked %q", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("nothing was asked")
	}
	r.typeKeys(t, "use the other file\r")
	r.waitScreen(t, "the message", shows("queued: use the other file · "+sendingNowNote))
	if sent := r.ed.TakeSendNow(); len(sent) != 1 || sent[0].Text != "use the other file" {
		t.Errorf("%q went into the turn", sent)
	}
	r.typeKeys(t, "/clear\r")
	r.waitScreen(t, "the command that waits", shows("queued: /clear · "+waitingNote))
	r.ed.SetSoon(func(line string) bool { return line == "/clear" })
	r.typeKeys(t, "x")
	r.waitScreen(t, "a command that the turn ends for", shows("queued: /clear · "+soonNote))
}

// What comes while a reply is printed stands after it.
func TestBesideWaitsForTheReply(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), false, func() int { return 80 })
	a.Thinking(1)
	a.Beside("first")
	a.Streaming()
	_, _ = out.Write([]byte("the reply\n"))
	a.Beside("second")
	_, _ = out.Write([]byte("goes on\n"))
	a.Finish()
	a.Beside("third")
	got := strings.Join(strings.Fields(out.String()), " ")
	if want := "first the reply goes on second third"; !strings.HasSuffix(got, want) {
		t.Errorf("printed %q, want %q", got, want)
	}
}

// What a command says while a reply is printed stands over the box at once, as the reply may take
// minutes, and in the conversation behind the reply, which closes the panel.
func TestAnAnswerDuringAReplyIsSeenAtOnce(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 60, 20)
	act := NewActivity(NewRenderer(r.scr, NewStyles(true)), false, func() int { return 60 })
	act.setInput(r.ed)
	act.Thinking(1)
	act.Streaming()
	if _, err := io.WriteString(r.scr, "the reply\n"); err != nil {
		t.Fatal(err)
	}
	act.AnswerNow("/rename *new*", "session named *new*\x1b[2J", nil)
	r.waitScreen(t, "the panel", shows("/rename *new*\n\n  session named *new*\\x1b[2J\n"))
	r.typeKeys(t, "x")
	r.waitScreen(t, "the box", shows("> x"))
	act.AnswerNow("/cost", "two cents", nil)
	r.waitScreen(t, "the next one", shows("  two cents"))
	act.Finish()
	r.waitScreen(t, "both in the conversation, and the box", func(rows []string) bool {
		all := strings.Join(rows, "\n")
		return strings.Contains(all, "> x") && strings.Contains(all, "> /cost") && strings.Count(all, "two cents") == 1
	})
}

// Shift+Enter is told from Enter during a turn, too: a terminal that reports it only on
// demand, such as tmux, is asked all the time. ctrl+j needs no report.
func TestANewLineDuringATurn(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 60, 16)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "one\ntwo\x1b[27;2;13~three")
	r.waitScreen(t, "three lines", func(rows []string) bool { return shows("> one\n  two\n  three")(rows) })
	last := func() string {
		all := r.buf.String()
		return all[max(strings.LastIndex(all, "\x1b[>4m"), strings.LastIndex(all, keepShiftEnter)):]
	}
	if !strings.HasPrefix(last(), keepShiftEnter) {
		t.Errorf("during a turn the terminal is told %.12q last", last())
	}
	ch := r.readLine()
	r.typeKeys(t, "\r")
	wantLine(t, ch, "one\ntwo\nthree")
	if !strings.HasPrefix(last(), keepShiftEnter) {
		t.Errorf("after a prompt the terminal is told %.12q last", last())
	}
	if err := r.ed.SetFullscreen(r.ctx, false); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(last(), "\x1b[>4m") {
		t.Errorf("after fullscreen the terminal is told %.12q last", last())
	}
}

// A message that begins with a path is no command: it goes into the turn, as the prompt takes it for
// a message between two turns.
func TestAPathIsNoCommand(t *testing.T) {
	t.Parallel()
	for text, goes := range map[string]bool{
		"/tmp/x fails": true, "  /usr/bin/foo\nsays no": true, "//": true, "fix /tmp": true,
		"/compact": false, " /model x/y": false, "/": false, "/cost": false, "": false,
	} {
		if got := (queuedLine{text: text}).sendable(); got != goes {
			t.Errorf("%q goes into the turn: %v", text, got)
		}
	}
}

// Only a command that may change what a message is about holds it back.
func TestWhatHoldsAMessageBack(t *testing.T) {
	t.Parallel()
	for before, goes := range map[string]bool{"/provider": true, "/clear": false, "use b": true} {
		e := &Editor{apart: func(line string) bool { return line == "/provider" }}
		e.enqueueLocked(queuedLine{text: before})
		e.enqueueLocked(queuedLine{text: "and go on"})
		if got := e.goesLocked(e.queue[1]); got != goes {
			t.Errorf("behind %q it goes at the next step: %v", before, got)
		}
	}
	e := &Editor{apart: func(string) bool { return true }}
	e.enqueueLocked(queuedLine{text: "provider", bash: true})
	e.enqueueLocked(queuedLine{text: "and go on"})
	if e.goesLocked(e.queue[1]) {
		t.Error("it overtakes a line for the shell")
	}
}
