package ui

import (
	"context"
	"errors"
	"io"
	"os"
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

// A slow link can deliver a paste in two parts, cut anywhere and far apart.
func TestPasteArrivingInTwoPartsIsStillAPaste(t *testing.T) {
	t.Parallel()

	const marked = pasteStartSeq + "log\r!ls\r" + pasteEndSeq
	for cut := 1; cut < len(marked); cut++ {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			r.waitScreen(t, "the box", shows("────"))
			r.typeKeys(t, marked[:cut])
			time.Sleep(2 * escTimeout)
			r.typeKeys(t, marked[cut:]+"!")
			r.waitScreen(t, "the key typed after it", shows("!ls"))
			r.typeKeys(t, "\x1b[99~\x1b[99~") // read once everything before it was handled
			r.ed.mu.Lock()
			defer r.ed.mu.Unlock()
			if got, want := strings.Join(r.ed.draftLocked().clusters, ""), "log\n!ls\n!"; got != want || len(r.ed.queue) != 0 {
				t.Errorf("box = %q with %d messages sent, want %q and none", got, len(r.ed.queue), want)
			}
		})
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
	for cut := 1; cut < len(marked); cut++ {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			r.ed.escWait = time.Minute // the first cut leaves the ESC alone, which is no Esc key
			r.waitScreen(t, "the box", shows("────"))
			r.typeKeys(t, marked[:cut])
			done := make(chan ApprovalResult, 1)
			go func() {
				res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
				done <- res
			}()
			r.waitScreen(t, "the question", shows("Do you want to proceed?"))
			time.Sleep(50 * time.Millisecond) // past the point where a menu drops earlier keys
			// "y" right behind the paste was typed before the user saw anything.
			r.typeKeys(t, marked[cut:]+"y\r")
			select {
			case res := <-done:
				t.Fatalf("the paste answered the dialog: %+v", res)
			case <-time.After(150 * time.Millisecond):
			}
			r.typeKeys(t, "\r") // ends the message
			select {
			case res := <-done:
				t.Fatalf("the enter behind the paste answered the dialog: %+v", res)
			case <-time.After(20 * time.Millisecond):
			}
			r.typeKeys(t, "2\r")
			select {
			case res := <-done:
				if res.Approved {
					t.Fatalf("answer = %+v, want the no typed after the paste", res)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the dialog takes no keys any more")
			}
			// The "y" is dropped, or goes on with the message when the question was open
			// before the paste was read at all. It is no answer either way.
			if got, want := strings.TrimSuffix(r.draftText(), "y"), "log\ny\n1\n"; got != want {
				t.Errorf("draft = %q, want the pasted text %q", got, want)
			}
		})
	}
}

// What was typed before a dialog opened is dropped, but not the paste that
// began in it.
func TestDroppedTypeaheadKeepsAnUnfinishedPaste(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, early, late string
		dropped           int
		paste             string
	}{
		{"keys only", "yes", "", 3, ""},
		{"a whole paste", pasteStartSeq + "a" + pasteEndSeq, "", len(pasteStartSeq) + 1 + len(pasteEndSeq), ""},
		{"an unfinished paste", "y\r" + pasteStartSeq + "lo", "g\r2" + pasteEndSeq, 2, "log\n2"},
		{"the second of two", pasteStartSeq + "a" + pasteEndSeq + pasteStartSeq + "b", "c" + pasteEndSeq, len(pasteStartSeq) + 1 + len(pasteEndSeq), "bc"},
		{"nothing of it yet", pasteStartSeq, "log" + pasteEndSeq, 0, "log"},
		{"half its start marker", "y" + pasteStartSeq[:3], pasteStartSeq[3:] + "log" + pasteEndSeq, 1, "log"},
		{"only the escape", "y" + pasteStartSeq[:1], pasteStartSeq[1:] + "log" + pasteEndSeq, 1, "log"},
		{"half an arrow key", "\x1b[", "A", 0, ""},
		{"half another key", "\x1b[2", "4~", 0, ""},
		{"half an alt key", "\x1b", "y", 0, ""},
		{"a lone esc", "y\x1b", "", 1, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := NewEditor(EditorOptions{In: io.MultiReader(strings.NewReader(tt.early), strings.NewReader(tt.late)), Out: io.Discard, Styles: NewStyles(false)})
			if _, err := e.bufIn.Peek(1); err != nil {
				t.Fatal(err)
			}
			e.mu.Lock()
			dropped := e.discardTypeaheadLocked()
			e.mu.Unlock()
			if dropped != tt.dropped {
				t.Errorf("dropped %d keys, want %d", dropped, tt.dropped)
			}
			ev, err := e.readKey()
			for err == nil && ev.kind == keyText {
				if ev.text != "" {
					t.Errorf("%q was read as a key", ev.text)
				}
				ev, err = e.readKey()
			}
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if got := strings.Join(e.draftLocked().clusters, ""); got != tt.paste {
				t.Errorf("draft = %q, want the paste %q", got, tt.paste)
			}
		})
	}
}

// The input changes hands after every single byte of a paste, each time with
// the drop of earlier keys that comes with a dialog.
func TestPasteSurvivesEveryHandover(t *testing.T) {
	t.Parallel()

	const marked = pasteStartSeq + "a\ry\r" + pasteEndSeq
	pr, pw, err := os.Pipe() // a write never waits for the reader, however slow the machine
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pw.Close(), pr.Close() }()
	e := NewEditor(EditorOptions{In: pr, Out: io.Discard, Styles: NewStyles(false)})
	e.escWait = time.Minute // the rest of the marker comes, whatever holds the machine up
	read := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		defer cancel()
		e.src.ctx = ctx
		for {
			ev, err := e.readKey()
			if ctx.Err() != nil {
				return
			}
			if err != nil || ev.kind != keyText || ev.text != "" {
				t.Fatalf("read the key %+v, %v", ev, err)
			}
		}
	}
	read()
	for i := range len(marked) {
		if _, err := pw.Write([]byte{marked[i]}); err != nil {
			t.Fatal(err)
		}
		if e.src.ctx = nil; !e.src.waitMore(time.Minute) { // it is there when the dialog drops earlier keys
			t.Fatalf("byte %d of the paste never arrived", i)
		}
		e.mu.Lock()
		if n := e.discardTypeaheadLocked(); n != 0 {
			t.Fatalf("byte %d of the paste was dropped as a key", i)
		}
		e.mu.Unlock()
		read()
	}
	const want = "a\ny\n"
	draft := func() string { return strings.Join(e.draftLocked().clusters, "") }
	for deadline := time.Now().Add(30 * time.Second); draft() != want && time.Now().Before(deadline); {
		read() // on a loaded machine the last bytes are not there yet
	}
	if got := draft(); got != want {
		t.Errorf("draft = %q, want %q", got, want)
	}
}

func TestControlBytesInAPasteAreNoKeys(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 80, 24)
	r.waitScreen(t, "the box", shows("────"))
	r.typeKeys(t, pasteStartSeq+"a\x03\x04\x15\x18\x1b\x1b[200~b"+pasteEndSeq+"c")
	r.waitScreen(t, "the text around them", shows("bc"))
}

func TestPasteIsCutAtTheInputCap(t *testing.T) {
	t.Parallel()

	for _, over := range []int{-1, 0, 1, len(pasteEndSeq) - 1, len(pasteEndSeq), 5000} {
		e := NewEditor(EditorOptions{In: strings.NewReader(strings.Repeat("a", maxInputBytes+over) + pasteEndSeq + "x"), Out: io.Discard, Styles: NewStyles(false)})
		ev, err := e.readBracketedPasteBody()
		got := ev.text
		note := ""
		if over > 0 {
			note = pasteCutNote
		}
		if want := maxInputBytes + min(over, 0); err != nil || len(got) != want || strings.Trim(got, "a") != note {
			t.Errorf("%d over the cap: %d bytes, %v; want %d and the note %q", over, len(got), err, want, note)
		}
		box := &editSession{editor: e}
		if name := box.collapsePasteLocked(got); strings.Contains(name, "cut at 1 MiB") != (over > 0) {
			t.Errorf("%d over the cap: the box shows %q", over, name)
		}
		if b, err := e.bufIn.ReadByte(); err != nil || b != 'x' {
			t.Errorf("%d over the cap: the next key is %q, %v; want x", over, b, err)
		}
	}
}

// Ctrl+C frees a prompt from a paste that stopped arriving, in each form a
// terminal sends it. The same byte inside the pasted text does not.
func TestCtrlCFreesThePromptFromAStuckPaste(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		parts []string // each arrives after a pause
		want  string
	}{
		{"ctrl+c", []string{"\x03", "hello", "\r"}, "hello"},
		{"ctrl+c of the kitty protocol", []string{"\x1b[99;5u", "hello", "\r"}, "hello"},
		{"ctrl+c of xterm", []string{"\x1b[27;5;99~", "hello", "\r"}, "hello"},
		{"inside the text", []string{"\x03!ls\r" + pasteEndSeq, "\r"}, "stuck!ls\n"},
		{"the rest comes after all", []string{"\x03", "more\r!ls\r" + pasteEndSeq, "\r"}, "more\n!ls\n"},
		{"the rest comes after all, in blocks", []string{"\x03", "more\r!ls\r", "tail\r" + pasteEndSeq, "\r"}, "more\n!ls\ntail\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			line := make(chan string, 1)
			go func() {
				l, err := r.ed.ReadLine(r.ctx, "> ")
				for errors.Is(err, ErrInputInterrupted) { // Ctrl+C in the empty box; the app opens it again
					l, err = r.ed.ReadLine(r.ctx, "> ")
				}
				line <- l
			}()
			for _, p := range append([]string{pasteStartSeq + "stuck"}, tt.parts...) {
				r.typeKeys(t, p)
				time.Sleep(pasteStall + 100*time.Millisecond)
			}
			select {
			case got := <-line:
				if got != tt.want || r.ed.TakeBash() {
					t.Errorf("the prompt returned %q, want %q", got, tt.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the prompt takes no keys any more")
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
	r.typeKeys(t, "y")
	time.Sleep(pasteStall + 100*time.Millisecond)
	r.typeKeys(t, "\x03")
	select {
	case err := <-done:
		if !errors.Is(err, ErrInputInterrupted) {
			t.Errorf("err = %v, want the interrupt", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the dialog takes no keys any more")
	}
}

// What ends a paste early is used up: the same Ctrl+C must not count twice, as
// the second one would leave kode, and a key that shows the marker was none
// must not leave the next keys to be read as one.
func TestAnAbandonedPasteLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	e := NewEditor(EditorOptions{In: pr, Out: io.Discard, Styles: NewStyles(false)})
	next := func(keys string, want inputEvent) {
		t.Helper()
		go func() {
			time.Sleep(pasteStall + 100*time.Millisecond) // or else Ctrl+C is text
			_, _ = io.WriteString(pw, keys)
		}()
		if ev, err := e.readInputEvent(); err != nil || ev.kind != want.kind || ev.text != want.text {
			t.Fatalf("%q was read as %+v, %v; want %+v", keys, ev, err, want)
		}
	}
	e.paste.marker = len(pasteStartSeq)
	next("\x03", inputEvent{kind: keyCtrlC})
	next("x", inputEvent{kind: keyText, text: "x"})

	e.paste.marker = 2
	go func() { _, _ = io.WriteString(pw, "A") }()
	if ok, err := e.resumeMarker(); ok || err != nil || e.paste.marker != 0 {
		t.Errorf("a key was taken for a marker: %v, %v, %d bytes of it left", ok, err, e.paste.marker)
	}
}
