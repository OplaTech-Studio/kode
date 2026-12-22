package ui

import (
	"errors"
	"testing"
	"time"
)

const testQuiet = 200 * time.Millisecond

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
			r := newFullscreenRig(t, 80, 24)
			r.ed.dialogQuiet = testQuiet
			before := r.buf.String()
			done := make(chan error, 1)
			go func() { done <- open(r) }()
			for r.buf.String() == before {
				time.Sleep(time.Millisecond)
			}
			// Slower than the quiet time in all, but never quiet for that long.
			for _, key := range []string{"\r", "1", "y", "a", "\r", "\r"} {
				time.Sleep(testQuiet / 3)
				r.typeKeys(t, key)
			}
			select {
			case err := <-done:
				t.Fatalf("typing on answered the dialog (%v)", err)
			case <-time.After(testQuiet / 3):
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

	r := newFullscreenRig(t, 80, 24)
	r.ed.dialogQuiet = testQuiet
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- res
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.typeKeys(t, "ab")
	r.waitScreen(t, "the note about the keys", shows("(ignored 2 keys typed too early)"))
	time.Sleep(testQuiet + 50*time.Millisecond)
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

// A menu the user opened takes the next key at once.
func TestAMenuTheUserOpenedDoesNotWait(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	r.ed.dialogQuiet = time.Hour
	done := make(chan int, 1)
	go func() {
		i, _, _ := r.p.Pick(r.ctx, "Intro line.", []PickItem{{Label: "alpha"}, {Label: "beta"}})
		done <- i
	}()
	r.waitScreen(t, "the menu", shows("Intro line."))
	time.Sleep(20 * time.Millisecond)
	r.typeKeys(t, "\r")
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the menu did not take the key")
	}
}
