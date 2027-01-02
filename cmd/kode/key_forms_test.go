package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

type wireKeyForm struct {
	name, ctrlC, ctrlD, ctrlZ, ctrlO, ctrlB, ctrlR, ctrlL, shiftTab, altB, altEnter string
}

var allWireKeyForms = []wireKeyForm{
	{
		name:     "legacy",
		ctrlC:    "\x03",
		ctrlD:    "\x04",
		ctrlZ:    "\x1a",
		ctrlO:    "\x0f",
		ctrlB:    "\x02",
		ctrlR:    "\x12",
		ctrlL:    "\x0c",
		shiftTab: "\x1b[Z",
		altB:     "\x1bb",
		altEnter: "\x1b\r",
	},
	{
		name:     "kitty",
		ctrlC:    "\x1b[99;5u",
		ctrlD:    "\x1b[100;5u",
		ctrlZ:    "\x1b[122;5u",
		ctrlO:    "\x1b[111;5u",
		ctrlB:    "\x1b[98;5u",
		ctrlR:    "\x1b[114;5u",
		ctrlL:    "\x1b[108;5u",
		shiftTab: "\x1b[9;2u",
		altB:     "\x1b[98;3u",
		altEnter: "\x1b[13;3u",
	},
	{
		name:     "xterm",
		ctrlC:    "\x1b[27;5;99~",
		ctrlD:    "\x1b[27;5;100~",
		ctrlZ:    "\x1b[27;5;122~",
		ctrlO:    "\x1b[27;5;111~",
		ctrlB:    "\x1b[27;5;98~",
		ctrlR:    "\x1b[27;5;114~",
		ctrlL:    "\x1b[27;5;108~",
		shiftTab: "\x1b[27;2;9~",
		altB:     "\x1b[27;3;98~",
		altEnter: "\x1b[27;3;13~",
	},
}

// In an ordinary fullscreen session, every terminal encoding of ctrl+c and the
// other control/modified keys behaves identically while a turn is thinking.
func TestCtrlCAndKeysDuringTurnInOrdinarySession(t *testing.T) {
	t.Parallel()
	for _, form := range allWireKeyForms {
		t.Run(form.name, func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 0)
			interrupt := make(chan os.Signal, 1)
			send, out, end := openLoopSession(t, srv, "fullscreen", interrupt)
			defer end()

			send("hang\r")
			select {
			case <-srv.hanging:
			case <-time.After(10 * time.Second):
				t.Fatal("model was not called")
			}

			// Text in box: alt+b, ctrl+b, alt+enter edit it; ctrl+c clears it
			// without stopping the running turn.
			send("one two" + form.altB + "big " + form.ctrlB + "!" + form.altEnter + "line2")
			waitForOutput(t, out, "line2")
			send(form.ctrlC)
			waitForOutput(t, out, "ctrl+y puts the text back")

			// shift+tab, ctrl+o, ctrl+z, ctrl+r, ctrl+l, ctrl+d all work while thinking.
			send(form.shiftTab)
			waitForOutput(t, out, "accept edits")
			send(form.ctrlO)
			waitForOutput(t, out, "no thinking")
			send(form.ctrlZ)
			waitForOutput(t, out, "ctrl+z needs a shell")
			send(form.ctrlR)
			waitForOutput(t, out, "search history")
			send(form.ctrlC) // closes history search
			send(form.ctrlL)
			send(form.ctrlD)
			waitForOutput(t, out, "kode ends after this turn")

			// Empty box + ctrl+c stops the running turn and cancels queued ctrl+d.
			send(form.ctrlC)
			waitForOutput(t, out, "interrupted ·")
			waitForOutput(t, out, "kode stays open, as you stopped the turn")
		})
	}
}

// In a background session attached over fleet.Attach, every terminal encoding
// of ctrl+c and the other control/modified keys behaves identically during a turn.
func TestCtrlCAndKeysDuringTurnInBackgroundSession(t *testing.T) {
	t.Parallel()
	for _, form := range allWireKeyForms {
		t.Run(form.name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			release := r.model.holdAnswers()
			defer release()
			id := r.start("take your time")
			r.waitAsked("take your time")
			a := r.attach(id)
			defer func() {
				a.goes()
				a.leaves()
			}()
			waitForOutput(t, a.seen, "take your time")

			// Mode change from outside must not push an extra kitty enable sequence.
			beforeEnable := strings.Count(a.seen.String(), "\x1b[>1u")
			if err := fleet.AskToSetMode(t.Context(), r.row(id), "acceptEdits"); err != nil {
				t.Fatalf("AskToSetMode: %v", err)
			}
			waitForOutput(t, a.seen, "accept edits")
			if got := strings.Count(a.seen.String(), "\x1b[>1u"); got != beforeEnable {
				t.Errorf("AskToSetMode pushed kitty enable: before=%d after=%d", beforeEnable, got)
			}

			// Text in box: ctrl+c clears the box and leaves the turn Working.
			a.typed <- "draft" + form.altB + "my " + form.ctrlB + "!" + form.altEnter + "two"
			waitForOutput(t, a.seen, "two")
			a.typed <- form.ctrlC
			waitForOutput(t, a.seen, "ctrl+y puts the text back")
			if st := r.row(id).State; st != fleet.Working {
				t.Fatalf("ctrl+c with text changed state to %q, want working", st)
			}

			// shift+tab, ctrl+o, ctrl+z, ctrl+r, ctrl+l, ctrl+d during turn.
			a.typed <- form.shiftTab
			waitForOutput(t, a.seen, "auto")
			a.typed <- form.ctrlO
			waitForOutput(t, a.seen, "no thinking")
			a.typed <- form.ctrlZ
			waitForOutput(t, a.seen, "ctrl+z needs a shell")
			a.typed <- form.ctrlR
			waitForOutput(t, a.seen, "search history")
			a.typed <- form.ctrlC
			a.typed <- form.ctrlL
			a.typed <- form.ctrlD
			waitForOutput(t, a.seen, "kode ends after this turn")

			// Empty box + ctrl+c stops the running turn.
			a.typed <- form.ctrlC
			if row := r.waitState(id, fleet.Idle); row.Summary != "interrupted by you" || !row.Alive {
				t.Errorf("after %s ctrl+c: %+v", form.name, row)
			}
		})
	}
}

// A /goal waiting between two turns stops on ctrl+c in every encoding without
// exiting kode on the very next ctrl+c.
func TestGoalBetweenTurnsStoppedByCtrlCInAllForms(t *testing.T) {
	t.Parallel()
	for _, form := range allWireKeyForms {
		t.Run(form.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"error":{"message":"The model is overloaded"}}`+"\n\n")
			}))
			t.Cleanup(srv.Close)
			homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
			interrupt := make(chan os.Signal, 1)
			send, out, end := openSession(t, cliOptions{
				CWD: repoDir, HomeDir: homeDir,
				InterruptCh: interrupt,
				Interrupt: func() {
					select {
					case interrupt <- os.Interrupt:
					default:
					}
				},
			})
			defer end()

			send("/goal finish it\r")
			waitForOutput(t, out, "the goal goes on at ")
			send(form.ctrlC)
			waitForOutput(t, out, "goal stopped · ")
			// A second ctrl+c now shows the exit hint instead of immediately exiting.
			send(form.ctrlC)
			waitForOutput(t, out, exitHint)
		})
	}
}

func startFullscreenCtrlCSession(t *testing.T, serverURL string) (inW *io.PipeWriter, out *lockedTestBuf, done <-chan error) {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, serverURL, "ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out = &lockedTestBuf{}
	interrupt := make(chan os.Signal, 1)
	ch := make(chan error, 1)
	go func() {
		ch <- runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir,
			Terminal: smallTTY{100, 30}, OutputTerminal: true,
			InterruptCh: interrupt,
			Interrupt: func() {
				select {
				case interrupt <- os.Interrupt:
				default:
				}
			},
		}, inR, out, &bytes.Buffer{})
	}()
	return inW, out, ch
}

func waitPromptAfter(t *testing.T, out *lockedTestBuf, marker string) {
	t.Helper()
	waitForOutput(t, out, marker)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s := out.String()
		if i := strings.Index(s, marker); i >= 0 && strings.Contains(s[i:], "? for shortcuts") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for prompt after %q", marker)
}

func expectCtrlCExit(t *testing.T, name string, done <-chan error, out *lockedTestBuf) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runApp: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s ctrl+c did not exit kode; output:\n%s", name, plainOutput(out.String()))
	}
	if got := out.String(); strings.Contains(got, "available commands:") {
		t.Errorf("trailing /help ran instead of exiting on %s ctrl+c:\n%s", name, plainOutput(got))
	}
}

// Back-to-back ctrl+c presses at the prompt in fullscreen mode must not be
// swallowed by the background input pump between two ReadLine calls, whether
// stopping a waiting /goal first or double-pressing ctrl+c to exit.
func TestFullscreenBackToBackCtrlCNotSwallowed(t *testing.T) {
	t.Parallel()
	const enableKeys = "\x1b[>1u"
	for _, form := range allWireKeyForms {
		t.Run("after_goal/"+form.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"error":{"message":"The model is overloaded"}}`+"\n\n")
			}))
			t.Cleanup(srv.Close)
			inW, out, done := startFullscreenCtrlCSession(t, srv.URL)

			if _, err := io.WriteString(inW, "/goal finish it\r"); err != nil {
				t.Fatal(err)
			}
			waitPromptAfter(t, out, "the goal goes on at ")
			if _, err := io.WriteString(inW, form.ctrlC+form.ctrlC); err != nil {
				t.Fatal(err)
			}
			waitForOutput(t, out, "goal stopped · ")
			waitForOutput(t, out, exitHint)
			if _, err := io.WriteString(inW, form.ctrlC+"/help\r"); err != nil {
				t.Fatal(err)
			}
			expectCtrlCExit(t, form.name, done, out)
		})

		t.Run("idle/"+form.name, func(t *testing.T) {
			t.Parallel()
			inW, out, done := startFullscreenCtrlCSession(t, "http://127.0.0.1:1")
			waitForOutput(t, out, enableKeys)
			if _, err := io.WriteString(inW, form.ctrlC+form.ctrlC+"/help\r"); err != nil {
				t.Fatal(err)
			}
			expectCtrlCExit(t, form.name, done, out)
		})
	}
}

func seedWebDevices(t *testing.T, door *web.Door, names ...string) {
	t.Helper()
	for _, dev := range names {
		code, err := door.NewCode()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := door.SignIn(code, dev); err != nil {
			t.Fatal(err)
		}
	}
}

func checkKodeWebCloseKey(t *testing.T, name, seq string) {
	t.Helper()
	door := web.NewDoor(t.TempDir())
	seedWebDevices(t, door, "Phone1", "Phone2", "Phone3", "Phone4", "Phone5")
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	var out lockedTestBuf
	tty := ui.NewOSTerminal(pr, &out)
	styles := ui.NewStyles(true)
	ed := ui.NewEditor(ui.EditorOptions{In: pr, Out: &out, Terminal: tty, Styles: styles})
	w := &webTerminal{
		door: door, out: &out, in: pr, tty: tty, editor: ed, styles: styles,
		address: "http://10.0.0.7:7717",
	}
	done := make(chan error, 1)
	go func() { done <- w.run(t.Context(), nil) }()
	waitForOutput(t, &out, "q close")
	if _, err := io.WriteString(pw, "d"); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, &out, "Phone5")
	if _, err := io.WriteString(pw, seq); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("web run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not close kode web", name)
	}
	devs, err := door.Devices()
	if err != nil || len(devs) != 5 {
		t.Errorf("devices after %s = %d (%v), want all 5 still signed in", name, len(devs), err)
	}
}

// In kode web, all three encodings of ctrl+c and ctrl+d exit cleanly without
// leaking escape-sequence digits as device sign-out shortcuts.
func TestKodeWebCtrlCAndCtrlDInAllForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seq string
	}{
		{"ctrl+c/legacy", "\x03"},
		{"ctrl+c/kitty", "\x1b[99;5u"},
		{"ctrl+c/xterm", "\x1b[27;5;99~"},
		{"ctrl+d/legacy", "\x04"},
		{"ctrl+d/kitty", "\x1b[100;5u"},
		{"ctrl+d/xterm", "\x1b[27;5;100~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkKodeWebCloseKey(t, tc.name, tc.seq)
		})
	}
}
