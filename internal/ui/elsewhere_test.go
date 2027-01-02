package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// The reader of an editor that is done still waits for a key. That key belongs
// to the editor after it.
func TestTheNextEditorGetsTheFirstKey(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	in := NewInput(pr)
	open := func() *Editor {
		return NewEditor(EditorOptions{In: in, Out: io.Discard, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	}
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { _, err := open().ReadLine(ctx, "> "); first <- err }()
	time.Sleep(50 * time.Millisecond) // until it reads
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	second := make(chan string, 1)
	go func() { line, _ := open().ReadLine(t.Context(), "> "); second <- line }()
	for _, key := range []string{"x", "yz\r"} {
		if _, err := io.WriteString(pw, key); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case line := <-second:
		if line != "xyz" {
			t.Errorf("read %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the line did not arrive")
	}
}

func TestATerminalThatShowedASessionIsPutBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		shown  []string
		resets bool
	}{
		"left while it is drawn": {[]string{enterAltScreen, "text"}, true},
		"the session ended":      {[]string{enterAltScreen, "text", leaveAltScreen + "its conversation"}, false},
		"never drawn":            {nil, false},
		"entered again":          {[]string{enterAltScreen, leaveAltScreen + "x" + enterAltScreen}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			s := &SessionScreen{Out: &out}
			for _, text := range tc.shown {
				_, _ = io.WriteString(s, text)
			}
			before := out.Len()
			s.Leave()
			if got := out.String()[before:]; (got == disableKeysANSI+leaveAltScreen) != tc.resets || !tc.resets && got != "" {
				t.Errorf("wrote %q", got)
			}
		})
	}
}

// waits records what a session waits for, and can answer.
type waits struct {
	mu      sync.Mutex
	seen    []string
	page    PageQuestion // of the last
	answers chan OutsideAnswer
}

func (w *waits) onWait(what Wait) (<-chan OutsideAnswer, func()) {
	w.note("waits " + what.Title)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.page = what.Page
	return w.answers, func() { w.note("done") }
}

func (w *waits) note(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, what)
}

func (w *waits) want(t *testing.T, want string) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if got := strings.Join(w.seen, ", "); got != want {
		t.Errorf("told %q, want %q", got, want)
	}
}

func TestAQuestionTakesAnAnswerFromElsewhere(t *testing.T) {
	t.Parallel()
	ask := AskPrompt{Questions: []AskQuestion{{Header: "Color", Question: "Which color?", Options: []AskOption{{Label: "Red"}, {Label: "Blue"}}}}}
	for name, answer := range map[string]func(r *fullscreenRig, w *waits){
		"from elsewhere": func(_ *fullscreenRig, w *waits) {
			w.answers <- OutsideAnswer{Answers: []AskAnswer{{Header: "Color", Selected: []string{"Blue"}}}}
		},
		"in the dialog": func(r *fullscreenRig, _ *waits) { r.typeKeys(t, "2") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 80, 20), &waits{answers: make(chan OutsideAnswer, 1)}
			r.ed.onWait = w.onWait
			done := make(chan AskResult, 1)
			go func() { res, _ := r.p.AskUser(r.ctx, ask); done <- res }()
			r.waitScreen(t, "the question", shows("Which color?"))
			w.want(t, "waits ")
			answer(r, w)
			select {
			case res := <-done:
				if res.Cancelled || len(res.Answers) != 1 || res.Answers[0].Selected[0] != "Blue" {
					t.Errorf("answered %+v", res)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the question is still open")
			}
			r.waitScreen(t, "the answer", func(rows []string) bool { return shows("Color: Blue")(rows) && !shows("Type something else")(rows) })
			w.want(t, "waits , done")
		})
	}
}

func TestAnApprovalIsTold(t *testing.T) {
	t.Parallel()
	r, w := newFullscreenRig(t, 80, 20), &waits{}
	r.ed.onWait = w.onWait
	done := make(chan struct{})
	go func() { defer close(done); _, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"}) }()
	r.waitScreen(t, "the dialog", shows("Do you want to proceed?"))
	w.want(t, "waits Bash(make)")
	refuse(t, r, done)
	w.want(t, "waits Bash(make), done")
}

func TestLeavingIsLeftToTheCaller(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 14)
	presses := 0
	r.ed.onLeave = func() string { presses++; return "one more" }
	line := make(chan string, 1)
	go func() { text, _ := r.ed.ReadLine(r.ctx, "> "); line <- text }()
	r.waitScreen(t, "the box", shows(">"))
	r.typeKeys(t, "ab\x1b[D\x1b[Dx") // it moves the cursor while there is text
	r.settle(t)
	r.typeKeys(t, "\x15\x1b[C\x1b[C\x15")
	r.settle(t)
	r.typeKeys(t, "\x1b[D")
	r.waitScreen(t, "the notice", shows("one more"))
	r.typeKeys(t, "go\r")
	if got := <-line; got != "go" || presses != 1 {
		t.Errorf("sent %q after %d presses", got, presses)
	}

	// Pressed while a turn comes to its end, it is answered below the next box too.
	r.typeKeys(t, "\x1b[D")
	r.waitScreen(t, "the notice during the turn", shows("one more"))
	go func() { text, _ := r.ed.ReadLine(r.ctx, "> "); line <- text }()
	r.waitScreen(t, "the next box with the notice", func(rows []string) bool {
		r.ed.mu.Lock()
		defer r.ed.mu.Unlock()
		return r.ed.active != nil && r.ed.active.frameRows > 0 && shows("one more")(rows)
	})
	r.settle(t)
	r.waitScreen(t, "the notice after it", shows("one more"))
	r.typeKeys(t, "x")
	r.waitScreen(t, "no notice behind another key", func(rows []string) bool { return !shows("one more")(rows) })
}

func TestSummariesOfToolsAndAnswers(t *testing.T) {
	t.Parallel()
	for label, want := range map[string]string{
		"edit_file src/Settings.tsx": "Editing src/Settings.tsx", "bash: go test ./...": "Running go test ./...",
		"ask_user": toolDisplayName("ask_user"), "mcp__x__y z": toolDisplayName("mcp__x__y") + " z",
	} {
		if got := ToolSummary(label); got != want {
			t.Errorf("%q: %q, want %q", label, got, want)
		}
	}
	for text, want := range map[string]string{
		"\n\n## **Done**: `a.go`\nmore": "Done: a.go", "- one\n- two": "one", "": "", "***": "", "plain": "plain",
	} {
		if got := PlainMarkdownLine(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// openDialogs are the dialogs that wait for the user of a session.
var openDialogs = map[string]struct {
	open func(r *fullscreenRig) error
	yes  string // answers it
	says string // how to leave it
}{
	"command": {func(r *fullscreenRig) error {
		_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		return err
	}, "\r", "← leaves this question for later"},
	"question": {func(r *fullscreenRig) error {
		_, err := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{Question: "Which one?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}})
		return err
	}, "\r", "← to leave it for later"},
	"plan review": {func(r *fullscreenRig) error {
		_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
		return err
	}, "a\r", "← leaves it for later"},
}

// A terminal that attaches shows a dialog that was open for long. The keys that
// were on their way then were not meant for it, either.
func TestAnOpenDialogWaitsForQuietWhenATerminalAttaches(t *testing.T) {
	t.Parallel()
	for name, d := range openDialogs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, pass := quietRig(t)
			before := r.buf.String()
			done := make(chan error, 1)
			go func() { done <- d.open(r) }()
			for r.buf.String() == before {
				time.Sleep(time.Millisecond)
			}
			r.settle(t)
			pass(time.Hour)
			r.ed.Redraw()
			r.typeKeys(t, d.yes)
			r.settle(t)
			select {
			case err := <-done:
				t.Fatalf("a key from before answered it (%v)", err)
			case <-time.After(50 * time.Millisecond):
			}
			pass(testQuiet)
			r.typeKeys(t, d.yes)
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("it takes no answer")
			}
		})
	}
}

// Who only wanted to look can go without deciding anything.
func TestADialogIsLeftOpen(t *testing.T) {
	t.Parallel()
	for name, d := range openDialogs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 100, 24), &waits{}
			r.ed.onWait = w.onWait
			left := make(chan struct{}, 4)
			r.ed.onLeave, r.ed.leavesOpen = func() string { left <- struct{}{}; return "" }, true
			done := make(chan error, 1)
			go func() { done <- d.open(r) }()
			r.waitScreen(t, "how to leave it", shows(d.says))
			for _, key := range []string{"\x1b[D", "\x04"} {
				r.typeKeys(t, key)
				select {
				case <-left:
				case <-time.After(3 * time.Second):
					t.Fatalf("%q does not leave it", key)
				}
			}
			select {
			case err := <-done:
				t.Fatalf("leaving answered it (%v)", err)
			case <-time.After(50 * time.Millisecond):
			}
			r.typeKeys(t, d.yes)
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

// In a session that ends with its terminal nobody can go and leave a dialog open, although others are
// told of it as well. ← in the empty input box there begins to move the session, which a dialog must
// not do unseen.
func TestADialogOfAnOrdinarySessionIsNotLeftOpen(t *testing.T) {
	t.Parallel()
	r, w := newFullscreenRig(t, 100, 24), &waits{}
	r.ed.onWait = w.onWait
	r.ed.onLeave = func() string { w.note("left"); return "" }
	done := make(chan struct{})
	go func() { defer close(done); _, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"}) }()
	rows := r.waitScreen(t, "the dialog", shows("Do you want to proceed?"))
	if shows("←")(rows) {
		t.Errorf("it offers a way that there is not:\n%s", strings.Join(rows, "\n"))
	}
	r.typeKeys(t, "\x1b[D")
	r.settle(t)
	refuse(t, r, done)
	w.want(t, "waits Bash(make), done")
}

// In what the user types ← moves the cursor, and with several questions it goes
// back to the one before.
func TestLeavingADialogKeepsWhatElseTheKeyDoes(t *testing.T) {
	t.Parallel()
	r, w := newFullscreenRig(t, 100, 24), &waits{}
	r.ed.onWait = w.onWait
	r.ed.onLeave, r.ed.leavesOpen = func() string { w.note("left"); return "" }, true
	done := make(chan AskResult, 1)
	go func() {
		res, _ := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{
			{Header: "One", Question: "First?", Options: []AskOption{{Label: "a"}, {Label: "b"}}},
			{Header: "Two", Question: "Second?", Options: []AskOption{{Label: "c"}, {Label: "d"}}},
		}})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("First?"))
	r.typeKeys(t, "1")
	r.waitScreen(t, "the next one", shows("Second?"))
	r.typeKeys(t, "\x1b[D")
	r.waitScreen(t, "the first one", shows("First?"))
	r.typeKeys(t, "3") // a text of their own
	r.settle(t)
	r.typeKeys(t, "xy\x1b[Dz\r")
	r.waitScreen(t, "the next one", shows("Second?"))
	r.typeKeys(t, "2\r")
	if res := <-done; len(res.Answers) != 2 || res.Answers[0].Custom != "xzy" || res.Answers[1].Selected[0] != "d" {
		t.Errorf("answered %+v", res)
	}
	w.want(t, "waits , done")
}

// The steps of a team have names as the other steps do, and not those of functions.
func TestTheStepsOfATeamHaveNames(t *testing.T) {
	t.Parallel()
	for label, want := range map[string]string{
		"team_spawn: an, binh":         "Start(an, binh)",
		"task_create: the cart":        "AddTasks(the cart)",
		"task_complete: task 5":        "Complete(task 5)",
		"task_update: task 3":          "Update(task 3)",
		"team_message: an":             "Message(an)",
		"team_shutdown: the team":      "End(the team)",
		"team_status":                  "Team",
		"task_list":                    "Board",
		"team_result: go test ./cart/": "Result(go test ./cart/)",
	} {
		if got := toolHead("", label); got != want {
			t.Errorf("%s is shown as %q, want %q", label, got, want)
		}
		if does := ToolSummary(label); strings.Contains(does, "_") {
			t.Errorf("while it runs, %s is %q", label, does)
		}
	}
}
