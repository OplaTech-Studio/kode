package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

type keyForm struct {
	name string
	seq  string
}

var (
	ctrlCFormList = []keyForm{
		{"legacy", "\x03"},
		{"kitty", "\x1b[99;5u"},
		{"xterm", "\x1b[27;5;99~"},
	}
	ctrlDFormList = []keyForm{
		{"legacy", "\x04"},
		{"kitty", "\x1b[100;5u"},
		{"xterm", "\x1b[27;5;100~"},
	}
	ctrlZFormList = []keyForm{
		{"legacy", "\x1a"},
		{"kitty", "\x1b[122;5u"},
		{"xterm", "\x1b[27;5;122~"},
	}
	ctrlOFormList = []keyForm{
		{"legacy", "\x0f"},
		{"kitty", "\x1b[111;5u"},
		{"xterm", "\x1b[27;5;111~"},
	}
	ctrlBFormList = []keyForm{
		{"legacy", "\x02"},
		{"kitty", "\x1b[98;5u"},
		{"xterm", "\x1b[27;5;98~"},
	}
	ctrlRFormList = []keyForm{
		{"legacy", "\x12"},
		{"kitty", "\x1b[114;5u"},
		{"xterm", "\x1b[27;5;114~"},
	}
	ctrlLFormList = []keyForm{
		{"legacy", "\x0c"},
		{"kitty", "\x1b[108;5u"},
		{"xterm", "\x1b[27;5;108~"},
	}
	shiftTabFormList = []keyForm{
		{"legacy", "\x1b[Z"},
		{"kitty", "\x1b[9;2u"},
		{"xterm", "\x1b[27;2;9~"},
	}
)

// Every terminal encoding of a key must decode to the exact same inputEvent.
func TestKeyFormsParseIdentically(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		seqs []string
		want inputEvent
	}{
		{"ctrl+c", []string{"\x03", "\x1b[99;5u", "\x1b[27;5;99~", "\x1b[99;69u", "\x1b[99;5:1u", "\x1b[27;5;67~"}, inputEvent{kind: keyCtrlC, ctrl: 0x03}},
		{"ctrl+d", []string{"\x04", "\x1b[100;5u", "\x1b[27;5;100~", "\x1b[100;69u"}, inputEvent{kind: keyCtrlD, ctrl: 0x04}},
		{"ctrl+z", []string{"\x1a", "\x1b[122;5u", "\x1b[27;5;122~"}, inputEvent{kind: keyCtrlZ, ctrl: 0x1a}},
		{"ctrl+o", []string{"\x0f", "\x1b[111;5u", "\x1b[27;5;111~"}, inputEvent{kind: keyCtrlO, ctrl: 0x0f}},
		{"ctrl+b", []string{"\x02", "\x1b[98;5u", "\x1b[27;5;98~"}, inputEvent{kind: keyLeft, ctrl: 0x02}},
		{"ctrl+r", []string{"\x12", "\x1b[114;5u", "\x1b[27;5;114~"}, inputEvent{kind: keyCtrlR, ctrl: 0x12}},
		{"ctrl+l", []string{"\x0c", "\x1b[108;5u", "\x1b[27;5;108~"}, inputEvent{kind: keyCtrlL, ctrl: 0x0c}},
		{"ctrl+j", []string{"\n", "\x1b[106;5u", "\x1b[27;5;106~"}, inputEvent{kind: keyNewline}},
		{"ctrl+h", []string{"\x08", "\x1b[104;5u", "\x1b[27;5;104~"}, inputEvent{kind: keyBackspace}},
		{"ctrl+i", []string{"\t", "\x1b[105;5u", "\x1b[27;5;105~"}, inputEvent{kind: keyTab}},
		{"ctrl+m", []string{"\r", "\x1b[109;5u", "\x1b[27;5;109~"}, inputEvent{kind: keyEnter}},
		{"ctrl+[", []string{"\x1b[27u", "\x1b[91;5u", "\x1b[27;5;91~"}, inputEvent{kind: keyEscape}},
		{"shift+tab", []string{"\x1b[Z", "\x1b[9;2u", "\x1b[27;2;9~", "\x1b[9;66u", "\x1b[9;130u", "\x1b[1;2Z"}, inputEvent{kind: keyShiftTab}},
		{"enter with caps lock", []string{"\r", "\x1b[13u", "\x1b[13;65u", "\x1b[13;129u"}, inputEvent{kind: keyEnter}},
		{"alt+b", []string{"\x1bb", "\x1bB", "\x1b[98;3u", "\x1b[27;3;98~", "\x1b[27;3;66~", "\x1b[98;67u"}, inputEvent{kind: keyWordLeft}},
		{"alt+f", []string{"\x1bf", "\x1bF", "\x1b[102;3u", "\x1b[27;3;102~", "\x1b[27;3;70~"}, inputEvent{kind: keyWordRight}},
		{"alt+d", []string{"\x1bd", "\x1bD", "\x1b[100;3u", "\x1b[27;3;100~", "\x1b[27;3;68~"}, inputEvent{kind: keyWordOut}},
		{"alt+backspace", []string{"\x1b\x7f", "\x1b\x08", "\x1b[127;3u", "\x1b[27;3;127~", "\x1b[8;3u", "\x1b[27;3;8~"}, inputEvent{kind: keyCtrlW}},
		{"alt+enter", []string{"\x1b\r", "\x1b\n", "\x1b[13;3u", "\x1b[27;3;13~"}, inputEvent{kind: keyNewline}},
		{"alt+left", []string{"\x1b\x1b[D", "\x1b[1;3D", "\x1b[1;67D"}, inputEvent{kind: keyWordLeft}},
		{"alt+right", []string{"\x1b\x1b[C", "\x1b[1;3C", "\x1b[1;67C"}, inputEvent{kind: keyWordRight}},
		{"alt+delete", []string{"\x1b[3;3~", "\x1b[3;67~"}, inputEvent{kind: keyWordOut}},
		{"kitty release ignored", []string{"\x1b[99;5:3u", "\x1b[1;3:3D", "\x1b[9;2:3u"}, inputEvent{}},
		{"ctrl+alt+c not ctrl+c", []string{"\x1b[99;7u", "\x1b[27;7;99~"}, inputEvent{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, seq := range tc.seqs {
				ed := NewEditor(EditorOptions{In: strings.NewReader(seq), Out: io.Discard, Terminal: screenTTY{80, 24}})
				ev, err := ed.readKey()
				if err != nil {
					t.Errorf("%q: readKey err = %v", seq, err)
					continue
				}
				if ev.kind != tc.want.kind || (tc.want.ctrl != 0 && ev.ctrl != tc.want.ctrl) || ev.text != tc.want.text {
					t.Errorf("%q: got %+v, want %+v", seq, ev, tc.want)
				}
			}
		})
	}
}

// During a turn, every form of ctrl+c clears non-empty text and stops the turn
// when the box is empty (cancelling any queued ctrl+d exit, like esc).
func TestCtrlCAllFormsDuringTurnAndIdle(t *testing.T) {
	t.Parallel()
	for _, form := range ctrlCFormList {
		t.Run(form.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 16)
			var stops atomic.Int32
			r.ed.mu.Lock()
			r.ed.onInterrupt = func() { stops.Add(1) }
			r.ed.mu.Unlock()

			// With text in the box: clears it without stopping the turn.
			r.typeKeys(t, "draft text"+form.seq)
			r.waitScreen(t, "cleared with ctrl+y notice", shows("ctrl+y puts the text back"))
			if got := r.draftText(); got != "" {
				t.Errorf("draft = %q, want empty", got)
			}
			if got := stops.Load(); got != 0 {
				t.Errorf("ctrl+c with text stopped the turn %d times", got)
			}

			// With bash mode open and empty text: clears bash mode without stopping.
			r.typeKeys(t, "!"+form.seq)
			r.settle(t)
			if got := stops.Load(); got != 0 {
				t.Errorf("ctrl+c in bash mode stopped the turn %d times", got)
			}

			// With an empty box after ctrl+d: stops the turn and keeps kode open.
			r.typeKeys(t, "\x04")
			r.waitScreen(t, "ctrl+d queued", shows(leavesNote))
			r.typeKeys(t, form.seq)
			r.waitScreen(t, "ctrl+d cleared", func(rows []string) bool { return !shows(leavesNote)(rows) })
			if got := stops.Load(); got != 1 {
				t.Fatalf("ctrl+c on empty box stopped the turn %d times, want 1", got)
			}

			// Between turns (ReadLine): returns ErrInputInterrupted on an empty box.
			done := make(chan error, 1)
			go func() {
				_, err := r.ed.ReadLine(r.ctx, "> ")
				done <- err
			}()
			r.waitPrompt(t)
			r.typeKeys(t, form.seq)
			select {
			case err := <-done:
				if !errors.Is(err, ErrInputInterrupted) {
					t.Errorf("ReadLine err = %v, want ErrInputInterrupted", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ReadLine did not return on ctrl+c")
			}
		})
	}
}

// Every control/modified key must behave identically across legacy, kitty and
// xterm forms while a turn is running in fullscreen.
func TestAllControlAndModifiedKeysDuringATurn(t *testing.T) {
	t.Parallel()
	for _, formIdx := range []int{0, 1, 2} {
		formName := ctrlCFormList[formIdx].name
		t.Run(formName, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 18)
			act := NewActivity(NewRenderer(r.scr, NewStyles(true)), false, func() int { return 80 })
			act.setInput(r.ed)
			var modeCalls, leaveCalls, stops atomic.Int32
			r.scr.canStop = func() bool { return true }
			var suspended atomic.Int32
			r.scr.stop = func() { suspended.Add(1) }
			r.ed.mu.Lock()
			r.ed.activity = act
			r.ed.onInterrupt = func() { stops.Add(1) }
			r.ed.onShiftTab = func() string {
				modeCalls.Add(1)
				return "> "
			}
			r.ed.onLeave = func() string {
				leaveCalls.Add(1)
				return "left notice"
			}
			r.ed.recordHistoryLocked("earlier prompt", false, nil)
			r.ed.draftLocked().historyCursor = len(r.ed.history)
			r.ed.mu.Unlock()

			// shift+tab cycles mode.
			r.typeKeys(t, shiftTabFormList[formIdx].seq)
			r.settle(t)
			if got := modeCalls.Load(); got != 1 {
				t.Errorf("shift+tab calls = %d, want 1", got)
			}

			// ctrl+o reports sub-agent/thinking notice.
			r.typeKeys(t, ctrlOFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+o notice", shows("no thinking"))

			// ctrl+l repaints cleanly.
			before := len(r.buf.String())
			r.typeKeys(t, ctrlLFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+l repaint", func([]string) bool { return len(r.buf.String()) > before })

			// ctrl+z suspends without turning enableKeysANSI on during a turn.
			r.typeKeys(t, ctrlZFormList[formIdx].seq)
			r.settle(t)
			if got := suspended.Load(); got != 1 {
				t.Errorf("ctrl+z suspends = %d, want 1", got)
			}
			r.ed.termMu.Lock()
			keysOn := r.ed.keysOn
			r.ed.termMu.Unlock()
			if keysOn {
				t.Error("ctrl+z during a turn left keysOn=true")
			}

			// ctrl+b in empty box triggers onLeave; with text moves cursor left.
			r.typeKeys(t, ctrlBFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+b leave notice", shows("left notice"))
			if got := leaveCalls.Load(); got != 1 {
				t.Errorf("ctrl+b leave calls = %d, want 1", got)
			}
			r.typeKeys(t, "ab"+ctrlBFormList[formIdx].seq+"X")
			r.waitScreen(t, "ctrl+b moved left", shows("> aXb"))
			r.typeKeys(t, ctrlCFormList[formIdx].seq)
			r.waitScreen(t, "cleared", shows("ctrl+y puts the text back"))

			// ctrl+r opens reverse history search; ctrl+c closes it.
			r.typeKeys(t, ctrlRFormList[formIdx].seq)
			r.waitScreen(t, "history search", shows("search history"))
			r.typeKeys(t, ctrlCFormList[formIdx].seq)
			r.settle(t)

			// ctrl+d deletes forward when non-empty, queues exit when empty.
			r.typeKeys(t, "ab"+ctrlBFormList[formIdx].seq+ctrlDFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+d deleted b", shows("> a"))
			r.typeKeys(t, ctrlCFormList[formIdx].seq+ctrlDFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+d queued exit", shows(leavesNote))

			// ctrl+c on empty box stops the turn and clears queued ctrl+d.
			r.typeKeys(t, ctrlCFormList[formIdx].seq)
			r.waitScreen(t, "ctrl+d cleared by ctrl+c", func(rows []string) bool { return !shows(leavesNote)(rows) })
			if got := stops.Load(); got != 1 {
				t.Errorf("stops = %d, want 1", got)
			}

			// alt/option keys during a turn: word left/right, word delete, alt+bs, alt+enter.
			altSeqs := [3]struct{ b, f, d, bs, enter string }{
				{"\x1bb", "\x1bf", "\x1bd", "\x1b\x7f", "\x1b\r"},
				{"\x1b[98;3u", "\x1b[102;3u", "\x1b[100;3u", "\x1b[127;3u", "\x1b[13;3u"},
				{"\x1b[27;3;98~", "\x1b[27;3;102~", "\x1b[27;3;100~", "\x1b[27;3;127~", "\x1b[27;3;13~"},
			}[formIdx]
			r.typeKeys(t, "one two"+altSeqs.b+"big "+altSeqs.f+altSeqs.bs+"three"+altSeqs.enter+"four")
			r.waitScreen(t, "alt edit", shows("> one big three\n  four"))
		})
	}
}

// During the setup wizard's key check and sign-in, all three forms of ctrl+c
// cancel the check and exit setup with ErrInputInterrupted.
func TestSetupCheckStoppedByCtrlCInAllForms(t *testing.T) {
	t.Parallel()
	for _, form := range ctrlCFormList {
		t.Run("check_key/"+form.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 100, 30)
			stop := make(chan struct{}, 1)
			r.ed.mu.Lock()
			r.ed.onInterrupt = func() {
				select {
				case stop <- struct{}{}:
				default:
				}
			}
			r.ed.mu.Unlock()
			done := make(chan error, 1)
			go func() {
				_, err := r.p.RunOnboarding(r.ctx, config.DefaultConfig(), OnboardingOptions{
					CheckKey: func(context.Context, config.ProviderConfig) KeyCheck {
						<-stop
						return KeyCheck{Stopped: true}
					},
				})
				done <- err
			}()
			r.answer(t, "Choose a provider", "\r")
			r.answer(t, "API key for", "sk-test\r")
			r.answer(t, "checking the key", form.seq)
			select {
			case err := <-done:
				if !errors.Is(err, ErrInputInterrupted) {
					t.Errorf("%s: RunOnboarding err = %v, want ErrInputInterrupted", form.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: ctrl+c did not stop key check", form.name)
			}
		})
		t.Run("sign_in/"+form.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 100, 30)
			stop := make(chan struct{}, 1)
			r.ed.mu.Lock()
			r.ed.onInterrupt = func() {
				select {
				case stop <- struct{}{}:
				default:
				}
			}
			r.ed.mu.Unlock()
			done := make(chan error, 1)
			go func() {
				_, err := r.p.RunOnboarding(r.ctx, config.DefaultConfig(), OnboardingOptions{
					SignIn: func(context.Context) error {
						_, _ = io.WriteString(r.scr, "Waiting for sign-in\r\n")
						<-stop
						return context.Canceled
					},
				})
				done <- err
			}()
			r.answer(t, "Choose a provider", "chatgpt\r")
			r.waitScreen(t, "sign-in waiting", shows("Waiting for sign-in"))
			r.typeKeys(t, form.seq)
			select {
			case err := <-done:
				if !errors.Is(err, ErrInputInterrupted) {
					t.Errorf("%s: RunOnboarding SignIn err = %v, want ErrInputInterrupted", form.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: ctrl+c did not leave setup during sign-in", form.name)
			}
		})
	}
}

// While the fullscreen pump is paused between two ReadLine calls, back-to-back
// ctrl+c presses wait for the next ReadLine instead of invoking onInterrupt.
func TestPausePumpKeepsCtrlCForNextReadLine(t *testing.T) {
	t.Parallel()
	for _, form := range ctrlCFormList {
		t.Run(form.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 16)
			var stops atomic.Int32
			r.ed.mu.Lock()
			r.ed.onInterrupt = func() { stops.Add(1) }
			r.ed.mu.Unlock()

			r.ed.PausePump()
			done := make(chan error, 2)
			go func() {
				_, err1 := r.ed.ReadLine(r.ctx, "> ")
				done <- err1
				_, err2 := r.ed.ReadLine(r.ctx, "> ")
				done <- err2
			}()
			r.waitPrompt(t)
			r.send(t, form.seq+form.seq)
			for i := range 2 {
				select {
				case err := <-done:
					if !errors.Is(err, ErrInputInterrupted) {
						t.Fatalf("ReadLine #%d err = %v, want ErrInputInterrupted", i+1, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("ReadLine #%d timed out", i+1)
				}
			}
			if got := stops.Load(); got != 0 {
				t.Fatalf("paused pump invoked onInterrupt %d times, want 0", got)
			}

			r.ed.ResumePump()
			r.typeKeys(t, form.seq)
			deadline := time.Now().Add(5 * time.Second)
			for stops.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := stops.Load(); got != 1 {
				t.Fatalf("resumed pump invoked onInterrupt %d times, want 1", got)
			}
		})
	}
}
