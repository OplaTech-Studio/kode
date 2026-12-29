package ui

import (
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

const testQuiet = time.Second

// quietRig is a fullscreen rig whose quiet time passes only when the returned
// function moves its clock, however slow the machine is.
func quietRig(t *testing.T) (*fullscreenRig, func(time.Duration)) {
	t.Helper()
	r := newFullscreenRig(t, 80, 24)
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
			for _, key := range []string{"\r", "1", "y", "a", "\r", "\r"} {
				pass(testQuiet * 2 / 3)
				r.typeKeys(t, key)
				r.settle(t) // the key was handled at this time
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
	r.typeKeys(t, "ab")
	r.waitScreen(t, "the note about the keys", shows("(ignored 2 keys typed too early)"))
	pass(testQuiet)
	r.typeKeys(t, "y")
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
			r.ed.waitForQuiet(true)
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
		e.waitForQuiet(true)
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
		"Which one?": func(r *fullscreenRig) error {
			_, err := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{Question: "Which one?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}})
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
			pass(testQuiet / 2)
			r.typeKeys(t, "\r")
			r.settle(t)
			select {
			case err := <-done:
				t.Fatalf("the Enter behind the paste answered (%v)", err)
			case <-time.After(50 * time.Millisecond):
			}
			if got := r.draftText(); got != "a log" {
				t.Errorf("the box has %q, want the paste", got)
			}
			pass(2 * testQuiet)
			r.typeKeys(t, "\r")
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

// Who goes on typing a message as a question opens finds all of it in the box.
func TestTextTypedAsAQuestionOpensStaysInTheMessage(t *testing.T) {
	t.Parallel()

	r, pass := quietRig(t)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, "please al")
	r.waitScreen(t, "the message", shows("> please al"))
	done := make(chan AskResult, 1)
	go func() {
		res, _ := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{Question: "Which one?", Options: []AskOption{{Label: "a"}, {Label: "b"}}}}})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("Which one?"))
	r.typeKeys(t, "2") // would be an answer
	r.waitScreen(t, "the note about it", shows("(ignored 1 key typed too early)"))
	r.typeKeys(t, "so update the docs 1")
	r.typeKeys(t, "\r")
	r.waitScreen(t, "the note about enter", shows("(ignored 2 keys typed too early)"))
	pass(testQuiet)
	r.typeKeys(t, "2")
	select {
	case res := <-done:
		if res.Answers[0].Text() != "b" {
			t.Errorf("answer = %+v, want b", res)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the question did not take the answer")
	}
	r.waitScreen(t, "the whole message", shows("> please also update the docs 1"))
}
