package ui

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// paste sends text the way a terminal does: with every line break as a
// carriage return, and marked as a paste only while the program asks for it.
func (r *fullscreenRig) paste(t *testing.T, text string) {
	t.Helper()
	text = strings.ReplaceAll(text, "\n", "\r")
	time.Sleep(50 * time.Millisecond) // past the point where a menu drops earlier keys
	if raw := r.buf.String(); strings.LastIndex(raw, enablePasteANSI) > strings.LastIndex(raw, disablePasteANSI) {
		text = pasteStartSeq + text + pasteEndSeq
	}
	r.typeKeys(t, text)
}

func (r *fullscreenRig) draftText() string {
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	return strings.Join(r.ed.draftLocked().clusters, "")
}

func TestPasteDuringATurnStaysInTheBox(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 20)
	r.waitScreen(t, "the box", shows("────"))
	r.paste(t, "please review this log:\n!rm -rf build\ndone")
	r.waitScreen(t, "the whole paste in the box", shows("done"))
	r.ed.mu.Lock()
	defer r.ed.mu.Unlock()
	for _, q := range r.ed.queue {
		t.Errorf("the paste sent %q, as a shell command: %v", q.text, q.bash)
	}
}

func TestPasteIsNoAnswerInAMenu(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(r *fullscreenRig) error{
		"plan review": func(r *fullscreenRig) error {
			_, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
			return err
		},
		"picker": func(r *fullscreenRig) error {
			_, _, err := r.p.Pick(r.ctx, "Intro line.", []PickItem{{Label: "alpha"}, {Label: "beta"}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			done := make(chan error, 1)
			go func() { done <- open(r) }()
			r.waitScreen(t, "the menu", shows("Intro line."))
			r.paste(t, "a\nb")
			select {
			case err := <-done:
				t.Fatalf("the paste answered (%v)", err)
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// A dialog can open at any point of a paste that is still arriving: the rest
// must neither answer it nor get lost.
func TestDialogOpenedInsideAPasteIsNotAnsweredByIt(t *testing.T) {
	t.Parallel()

	const body = "log\ry\r1\r"
	marked := pasteStartSeq + body + pasteEndSeq
	for cut := len(pasteStartSeq); cut < len(marked); cut++ {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			r.waitScreen(t, "the box", shows("────"))
			r.typeKeys(t, marked[:cut])
			done := make(chan ApprovalResult, 1)
			go func() {
				res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
				done <- res
			}()
			r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			// "y" right behind the paste was typed before the user saw anything.
			r.typeKeys(t, marked[cut:]+"y\r")
			select {
			case res := <-done:
				t.Fatalf("the paste answered the dialog: %+v", res)
			case <-time.After(150 * time.Millisecond):
			}
			r.typeKeys(t, "n\r")
			select {
			case res := <-done:
				if res.Approved {
					t.Fatalf("answer = %+v, want the n typed after the paste", res)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the dialog takes no keys any more")
			}
			if got, want := r.draftText(), "log\ny\n1\n"; got != want {
				t.Errorf("draft = %q, want the pasted text %q", got, want)
			}
		})
	}
}

func TestCtrlCLeavesAPasteWhoseEndNeverCame(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, pasteStartSeq+"half a paste")
	done := make(chan error, 1)
	go func() {
		_, err := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- err
	}()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	r.typeKeys(t, "y\x03")
	select {
	case err := <-done:
		if !errors.Is(err, ErrInputInterrupted) {
			t.Errorf("err = %v, want the interrupt", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dialog takes no keys any more")
	}
}
