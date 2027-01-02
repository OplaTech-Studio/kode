package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testQuiet = time.Second

// quietRig is a fullscreen rig whose quiet time passes only when the returned
// function moves its clock, however slow the machine is.
func quietRig(t *testing.T) (*fullscreenRig, func(time.Duration)) {
	t.Helper()
	return quietRigOf(t, 80, 24)
}

func quietRigOf(t *testing.T, cols, rows int) (*fullscreenRig, func(time.Duration)) {
	t.Helper()
	r := newFullscreenRig(t, cols, rows)
	var clock atomic.Int64
	r.ed.now = func() time.Time { return time.Unix(0, clock.Load()) }
	r.ed.dialogQuiet = testQuiet
	return r, func(d time.Duration) { clock.Add(int64(d)) }
}

// Keys meant for the input box can arrive just after a dialog the agent opened
// covers it. They must not approve anything.
func TestKeysTypedAsADialogAppearsAreNoAnswer(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(r *fullscreenRig) error{
		"command": func(r *fullscreenRig) error {
			_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
			return err
		},
		"question": func(r *fullscreenRig) error {
			_, err := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{Question: "Which one?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}})
			return err
		},
		"plan review": func(r *fullscreenRig) error {
			_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, pass := quietRig(t)
			before := r.buf.String()
			done := make(chan error, 1)
			go func() { done <- open(r) }()
			for r.buf.String() == before {
				time.Sleep(time.Millisecond)
			}
			// Slower than the quiet time in all, but never quiet for that long.
			pass(testQuiet / 3) // too soon to have seen it
			for _, key := range []string{"\r", "1", "y", "a", "\r", "\r"} {
				r.typeKeys(t, key)
				r.settle(t) // the key was handled at this time
				pass(testQuiet * 2 / 3)
			}
			select {
			case err := <-done:
				t.Fatalf("typing on answered the dialog (%v)", err)
			case <-time.After(50 * time.Millisecond):
			}
			r.typeKeys(t, "\x03") // never too early
			select {
			case err := <-done:
				if !errors.Is(err, ErrInputInterrupted) {
					t.Errorf("err = %v, want the interrupt", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Ctrl+C did not close the dialog")
			}
		})
	}
}

func TestADialogTakesTheAnswerOnceItIsQuiet(t *testing.T) {
	t.Parallel()

	r, pass := quietRig(t)
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.typeKeys(t, "1")
	const note = "that key came before you could read this · press it again"
	r.waitScreen(t, "the note about the key", shows(note))
	pass(testQuiet)
	r.typeKeys(t, "\x1b[B")
	r.waitScreen(t, "the note gone with the next key", func(rows []string) bool { return !shows(note)(rows) })
	r.typeKeys(t, "1")
	select {
	case res := <-done:
		if !res.Approved {
			t.Errorf("answer = %+v, want the yes", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dialog did not take the answer")
	}
}

// A goal says that /goal stop ends it, also while it asks something.
func TestAGoalIsStoppedFromItsQuestion(t *testing.T) {
	t.Parallel()

	r, pass := quietRig(t)
	ctx, stop := context.WithCancel(r.ctx)
	ran := make(chan string, 1)
	r.ed.SetAtOnce(func(line string) bool {
		ran <- line
		stop()
		return true
	})
	done := make(chan error, 1)
	go func() {
		_, err := r.p.ApproveShell(ctx, ShellPrompt{Command: "make"})
		done <- err
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.settle(t)
	pass(testQuiet)
	r.typeKeys(t, "/goal stop")
	r.waitScreen(t, "what enter does", shows("enter stops the work and this question"))
	r.typeKeys(t, "\r")
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the question ended with %v", err)
	}
	if line := <-ran; line != "/goal stop" || r.draftText() != "" {
		t.Errorf("ran %q, and the box has %q", line, r.draftText())
	}
}

// The review of a plan has one row for what it says, and tells of such a key too.
func TestAPlanTellsOfAKeyThatCameTooSoon(t *testing.T) {
	t.Parallel()

	r, pass := quietRig(t)
	done := make(chan error, 1)
	go func() {
		_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
		done <- err
	}()
	r.waitScreen(t, "the plan", shows("a approve"))
	r.settle(t)
	r.typeKeys(t, "a")
	r.waitScreen(t, "the note about the key", shows("that key came before you could read this"))
	pass(testQuiet)
	r.typeKeys(t, "a")
	r.waitScreen(t, "the ways to go on", func(rows []string) bool {
		return shows("1")(rows) && !shows("that key came")(rows)
	})
	r.typeKeys(t, "1")
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// The key that answers can be pressed twice. The second press is no message, and does not
// send the one that waits.
func TestASecondPressOfTheAnswerGoesNowhere(t *testing.T) {
	t.Parallel()

	for name, key := range map[string]string{"enter": "\r", "a number": "1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, pass := quietRig(t)
			r.waitScreen(t, "the box", shows("────"))
			r.typeKeys(t, "later")
			r.waitScreen(t, "the message", shows("> later"))
			r.ed.src.last.Store(0) // some time ago
			done := make(chan error, 1)
			go func() {
				_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
				done <- err
			}()
			r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			r.settle(t)
			pass(testQuiet)
			r.typeKeys(t, key)
			r.waitScreen(t, "the end of the question", func(rows []string) bool {
				if shows("came before you could read this")(rows) { // on a busy machine, and then it is pressed again
					pass(testQuiet)
					r.typeKeys(t, key)
				}
				return len(done) > 0
			})
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			r.waitScreen(t, "the box again", shows("> later"))
			for range 3 { // as a key that is held down
				pass(testQuiet / 2)
				r.typeKeys(t, key)
				r.settle(t)
			}
			if got := r.draftText(); got != "later" {
				t.Fatalf("the box has %q", got)
			}
			pass(testQuiet)
			r.typeKeys(t, "1")
			r.waitScreen(t, "what is typed then", shows("> later1"))
		})
	}
}

// Whoever waits for the question with idle hands is answered as soon as it can be seen.
func TestAQuestionThatNobodyTypedBeforeIsAnsweredSoon(t *testing.T) {
	t.Parallel()

	r, pass := quietRig(t)
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.settle(t)
	pass(testQuiet / 2)
	r.typeKeys(t, "\r")
	select {
	case res := <-done:
		if !res.Approved {
			t.Errorf("answer = %+v, want the yes", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dialog did not take the answer")
	}
}

// What the user opened takes the next key at once, also right after a dialog
// that waited.
func TestWhatTheUserOpenedDoesNotWait(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(r *fullscreenRig) error{
		"menu": func(r *fullscreenRig) error {
			_, _, err := r.p.Pick(r.ctx, "Intro line.", []PickItem{{Label: "alpha"}, {Label: "beta"}})
			return err
		},
		"artifact": func(r *fullscreenRig) error {
			_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			r.ed.dialogQuiet = time.Hour
			r.ed.waitForQuiet(time.Hour)
			before := r.buf.String()
			done := make(chan struct{})
			go func() {
				_ = open(r) // only that it returns matters here
				close(done)
			}()
			for r.buf.String() == before {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			r.typeKeys(t, "\x1b")
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the key was not taken")
			}
		})
	}
}

func TestWhichEventsAreNoAnswerYet(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		ev   inputEvent
		want int
	}{
		{"text", inputEvent{kind: keyText, text: "né"}, 2},
		{"a key", inputEvent{kind: keyEnter}, 1},
		{"a paste", inputEvent{kind: keyPaste}, 1},
		{"ctrl+c", inputEvent{kind: keyCtrlC}, 0},
		{"the mouse", inputEvent{kind: keyMouse}, 0},
		{"nothing", inputEvent{kind: keyText}, 0},
	} {
		now := time.Unix(0, 0)
		e := NewEditor(EditorOptions{Out: io.Discard, Now: func() time.Time { return now }, DialogQuiet: time.Second})
		e.waitForQuiet(e.dialogQuiet)
		now = now.Add(time.Second - 1)
		if got := e.tooEarly(tt.ev); got != tt.want {
			t.Errorf("%s: %d keys, want %d", tt.name, got, tt.want)
		}
		now = now.Add(1)
		if got := e.tooEarly(tt.ev); got != tt.want {
			t.Errorf("%s: %d keys right after, want %d as it began the wait again", tt.name, got, tt.want)
		}
		now = now.Add(time.Second)
		if got := e.tooEarly(tt.ev); got != 0 {
			t.Errorf("%s: %d keys once it was quiet, want 0", tt.name, got)
		}
	}
}

// A paste can take longer to arrive than a question waits for quiet. The Enter
// that sends it is then the first key after it.
func TestEnterBehindAPasteIsNoAnswer(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(r *fullscreenRig) error{
		"Do you want to proceed?": func(r *fullscreenRig) error {
			_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, pass := quietRig(t)
			done := make(chan error, 1)
			go func() { done <- open(r) }()
			r.waitScreen(t, "the question", shows(name))
			r.settle(t)
			pass(2 * testQuiet)
			r.typeKeys(t, pasteStartSeq+"a log"+pasteEndSeq)
			r.settle(t)
			r.waitScreen(t, "the paste", shows("your message: a log"))
			if got := r.draftText(); got != "a log" {
				t.Errorf("the box has %q, want the paste", got)
			}
			pass(20 * testQuiet) // the enter of the message can come late
			r.typeKeys(t, "\r")
			r.settle(t)
			if len(done) > 0 {
				t.Fatal("a late Enter behind the paste answered")
			}
			r.waitScreen(t, "where the message is", shows("your message waits in the input box"))
			pass(20 * testQuiet) // who presses it again wants to send the message, not to say yes
			r.typeKeys(t, "\r")
			r.waitScreen(t, "how to answer", shows("a number answers the question"))
			r.settle(t)
			if len(done) > 0 {
				t.Fatal("a second Enter for the message answered")
			}
			pass(2 * testQuiet)
			r.typeKeys(t, "\x1b[B\x1b[A\r")
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the question takes no keys any more")
			}
		})
	}
}

// Who goes on typing a message as a question opens finds all of it in the box, and
// answers nothing with it, however slowly it is typed.
func TestAMessageTypedWhileAQuestionIsOpenStaysInTheBox(t *testing.T) {
	t.Parallel()

	pick := AskPrompt{Questions: []AskQuestion{{Question: "Which one?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}}
	for name, tt := range map[string]struct {
		shown, answer string
		open          func(r *fullscreenRig) error
	}{
		"command": {"Do you want to proceed?", "1", func(r *fullscreenRig) error {
			_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
			return err
		}},
		"question": {"Which one?", "2", func(r *fullscreenRig) error {
			_, err := r.p.AskUser(r.ctx, pick)
			return err
		}},
		"plan review": {"a approve", "a1", func(r *fullscreenRig) error {
			_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
			return err
		}},
	} {
		for _, draft := range []string{"", "please "} {
			if name == "question" && draft == "" {
				continue // what is begun over such a question answers it
			}
			t.Run(name+" "+draft, func(t *testing.T) {
				t.Parallel()
				typeOverAQuestion(t, draft, tt.shown, tt.answer, tt.open)
			})
		}
	}
}

// Who has gone to "No, and tell kode what to do differently" and begins to type says just that. It was
// taken for a message, and enter did nothing any more then.
func TestWordsOnTheAnswerWithANoteAreTheNote(t *testing.T) {
	t.Parallel()
	r, pass := quietRig(t)
	r.waitScreen(t, "the box", shows("────"))
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.settle(t)
	pass(time.Minute)
	r.typeKeys(t, "\x1b[A") // from the first answer to the last
	r.waitScreen(t, "the cursor on it", shows("> 2. No"))
	r.typeKeys(t, "dùng ")
	r.waitScreen(t, "the note", shows("dùng"))
	r.typeKeys(t, "3 xu\r")
	if res := <-done; res.Approved || res.Feedback != "dùng 3 xu" {
		t.Errorf("the answer is %+v", res)
	}
	if left := r.ed.draftText(); left != "" {
		t.Errorf("the box has %q", left)
	}
}

// Enter ends a message, and what is typed after it is another one, also over the next question. The two
// became one word.
func TestASecondMessageOverAQuestionStandsApart(t *testing.T) {
	t.Parallel()
	r, pass := quietRig(t)
	r.waitScreen(t, "the box", shows("────"))
	for _, said := range []string{"/rc", "/cost"} {
		done := make(chan struct{})
		go func() { defer close(done); _, _ = r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make " + said[1:]}) }()
		r.waitScreen(t, "the question", shows("make "+said[1:]))
		r.settle(t)
		for _, key := range []string{said[:2], said[2:], "\r"} {
			pass(time.Minute)
			r.typeKeys(t, key)
			r.settle(t)
		}
		r.waitScreen(t, "where the message is", shows("your message waits in the input box"))
		pass(time.Minute)
		r.typeKeys(t, "2")
		r.settle(t)
		r.typeKeys(t, "\r")
		<-done
	}
	if got := r.draftText(); got != "/rc\n/cost" {
		t.Errorf("the box has %q", got)
	}
}

// In the smallest window all the answers stay in view while a message waits below them.
func TestAMessageThatWaitsHidesNoAnswer(t *testing.T) {
	t.Parallel()
	r, _ := quietRigOf(t, 30, 10)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "a word")
	r.waitScreen(t, "the message", shows("> a word"))
	go func() {
		_, _ = r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{
			Header: "File", Question: "Where shall the file go?",
			Options: []AskOption{{Label: "Project"}, {Label: "Downloads"}, {Label: "Desktop"}},
		}}})
	}()
	r.waitScreen(t, "all of the question", func(rows []string) bool {
		screen := strings.Join(rows, "\n")
		for _, part := range []string{"Where shall", "1. Project", "2. Downloads", "3. Desktop", "4. Type something", "your message waits", "esc to cancel"} {
			if !strings.Contains(screen, part) {
				return false
			}
		}
		return true
	})
}

// typeOverAQuestion types a message over the question that open shows, which goes on
// from draft, and answers it then.
func typeOverAQuestion(t *testing.T, draft, shown, answer string, open func(r *fullscreenRig) error) {
	t.Helper()
	const quiet = 50 * time.Millisecond // the question waits for some of them, on the real clock
	r, pass := quietRig(t)
	r.ed.dialogQuiet = quiet
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, draft)
	r.waitScreen(t, "the message", shows(strings.TrimSpace("> "+draft)))
	done := make(chan error, 1)
	go func() { done <- open(r) }()
	r.waitScreen(t, "the question", shows(shown))
	if draft != "" {
		r.waitScreen(t, "where the message is", shows("your message waits in the input box"))
	}
	r.settle(t)
	pass(quiet)
	// A plan takes "a", and "add" begins with one. An input method takes letters back and
	// types them anew.
	for _, key := range []string{"a", "d", "d", " ", "1", "y", "\x7f", "n", " ", "2", "\x1b[D", "y", "\x1b[C", "\r"} {
		r.typeKeys(t, key)
		r.settle(t)
		pass(quiet + quiet/2)
	}
	r.waitScreen(t, "where the message is", shows("your message waits in the input box"))
	if got, want := r.draftText(), draft+"add 1n y2"; got != want {
		t.Errorf("the box has %q, want %q", got, want)
	}
	if len(done) > 0 {
		t.Fatalf("the message answered the question (%v)", <-done)
	}
	for _, key := range answer {
		r.typeKeys(t, string(key))
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the question did not take the answer")
	}
	r.waitScreen(t, "the whole message", shows("> "+draft+"add 1n y2"))
}

// A question does not open under the fingers of somebody who types a message.
func TestAQuestionWaitsUntilTheUserStopsTyping(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	r.ed.dialogQuiet = time.Second
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "half")
	r.waitScreen(t, "the message", shows("> half"))
	open, stop := context.WithCancel(r.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := r.p.ApproveShell(open, ShellPrompt{Command: "make"})
		done <- err
	}()
	r.typeKeys(t, " a message")
	r.waitScreen(t, "the message goes on", func(rows []string) bool {
		if shows("Do you want to proceed?")(rows) {
			t.Fatal("the question opened under the fingers")
		}
		return shows("> half a message")(rows)
	})
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the end of the turn", err)
	}
}
