package ui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A list that nobody uses gives way to work that waits for the keyboard, and to a question of an
// agent. While keys come it stays.
func TestAListThatNobodyUsesStandsBack(t *testing.T) {
	t.Parallel()
	items := []PickItem{{Label: "one"}, {Label: "two"}}
	open := func(t *testing.T, patience time.Duration, waits *atomic.Bool) (r *fullscreenRig, p *Prompter, closed chan error) {
		r = newFullscreenRig(t, 80, 20)
		p = NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true), WorkWaits: func() (time.Duration, bool) { return patience, waits.Load() }})
		closed = make(chan error, 1)
		go func() {
			_, _, err := p.Pick(context.Background(), "A list", items)
			closed <- err
		}()
		r.waitText(t, "A list")
		return r, p, closed
	}
	stood := func(t *testing.T, closed chan error, want error) {
		t.Helper()
		select {
		case err := <-closed:
			if !errors.Is(err, want) {
				t.Errorf("it ends with %v, want %v", err, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the list stands open")
		}
	}
	t.Run("work waits", func(t *testing.T) {
		t.Parallel()
		var waits atomic.Bool
		r, _, closed := open(t, 300*time.Millisecond, &waits)
		time.Sleep(600 * time.Millisecond)
		select {
		case err := <-closed:
			t.Fatalf("it closed for nothing: %v", err)
		default:
		}
		waits.Store(true)
		r.typeKeys(t, "\x1b[B")
		stood(t, closed, ErrStoodBack)
	})
	t.Run("a question of an agent waits", func(t *testing.T) {
		t.Parallel()
		r, p, closed := open(t, 300*time.Millisecond, &atomic.Bool{})
		answer := make(chan bool, 1)
		go func() {
			yes, _ := p.ConfirmStart(context.Background(), "Another", "May the agent go on?")
			answer <- yes
		}()
		stood(t, closed, ErrStoodBack)
		r.waitText(t, "May the agent go on?")
		r.typeKeys(t, "1")
		if !<-answer {
			t.Error("the question does not get its answer")
		}
	})
	t.Run("the user chooses", func(t *testing.T) {
		t.Parallel()
		waits := &atomic.Bool{}
		waits.Store(true)
		r, _, closed := open(t, 2*time.Second, waits)
		for range 6 {
			time.Sleep(500 * time.Millisecond)
			r.typeKeys(t, "\x1b[B")
		}
		r.typeKeys(t, "\r")
		stood(t, closed, nil)
	})
}

// patientRig has a prompter as cmd/kode has it, whose lists stand back after patience.
func patientRig(t *testing.T, patience time.Duration, waits bool) (*fullscreenRig, *Prompter) {
	r := newFullscreenRig(t, 80, 24)
	r.ed.dialogQuiet = 500 * time.Millisecond
	return r, NewPrompter(PrompterOptions{Editor: r.ed, Styles: NewStyles(true), WorkWaits: func() (time.Duration, bool) { return patience, waits }})
}

// The key that was on its way to a list as it closed by itself is no answer to the question that
// takes its place.
func TestAKeyForAListThatStoodBackApprovesNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		open func(p *Prompter) error
		key  string
	}{
		"enter in a list": {func(p *Prompter) error {
			_, _, err := p.Pick(context.Background(), "Something", []PickItem{{Label: "one"}, {Label: "two"}})
			return err
		}, "\r"},
		"a digit of a line": {func(p *Prompter) error {
			if _, ok, err := p.AskLine(context.Background(), "Something", ""); err != nil || !ok {
				return err
			}
			return nil
		}, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, p := patientRig(t, 800*time.Millisecond, false)
			closed := make(chan error, 1)
			go func() { closed <- c.open(p) }()
			r.waitText(t, "Something")
			answer := make(chan ApprovalResult, 1)
			go func() {
				res, _ := p.ApproveShell(r.ctx, ShellPrompt{Command: "make all"})
				answer <- res
			}()
			if err := <-closed; !errors.Is(err, ErrStoodBack) {
				t.Fatalf("it closed with %v", err)
			}
			r.waitText(t, "make all")
			time.Sleep(300 * time.Millisecond)
			r.send(t, c.key)
			select {
			case res := <-answer:
				t.Fatalf("the key answered the question: %+v", res)
			case <-time.After(time.Second):
			}
			time.Sleep(time.Second) // now they have seen it
			r.send(t, "1")
			if res := <-answer; !res.Approved {
				t.Errorf("the question does not get its answer: %+v", res)
			}
		})
	}
}

// Who looks up a key in the browser takes longer than a list waits. What they paste must not land
// in the message box.
func TestTheFieldForAKeyStaysOpen(t *testing.T) {
	t.Parallel()
	r, p := patientRig(t, 200*time.Millisecond, true)
	got := make(chan string, 1)
	go func() {
		key, _, _ := p.AskSecret(context.Background(), "API key")
		got <- key.Value()
	}()
	r.waitText(t, "API key")
	time.Sleep(time.Second)
	r.send(t, "\x1b[200~the-key\x1b[201~\r")
	if key := <-got; key != "the-key" {
		t.Errorf("the field gives %q", key)
	}
}

// What a command of the user asks stands back like its lists. Any other question waits for them.
func TestAQuestionThatTheUserOpenedStandsBack(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		ctx  func(context.Context) context.Context
		want error
	}{
		"of a command":  {OpenedByUser, ErrStoodBack},
		"of kode alone": {func(ctx context.Context) context.Context { return ctx }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, p := patientRig(t, 300*time.Millisecond, true)
			ctx, stop := context.WithCancel(context.Background())
			closed := make(chan error, 1)
			go func() {
				_, err := p.ApproveMCPServer(c.ctx(ctx), MCPServerPrompt{Server: "notes", Command: "/bin/notes", Sandboxed: true})
				closed <- err
			}()
			r.waitText(t, "Trust MCP server notes?")
			time.Sleep(1500 * time.Millisecond)
			stop()
			if err := <-closed; !errors.Is(err, c.want) {
				t.Errorf("it ends with %v, want %v", err, c.want)
			}
		})
	}
}

// Where no terminal shows the session a list stands back at once, as nobody sees it. A question is on
// the page too, and has the time of one that is read.
func TestAQuestionOnAnotherScreenHasItsTime(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		open func(ctx context.Context, p *Prompter) error
		want error
	}{
		"yes or no": {func(ctx context.Context, p *Prompter) error {
			_, err := p.Confirm(ctx, "Something?")
			return err
		}, context.Canceled},
		"an approval": {func(ctx context.Context, p *Prompter) error {
			_, err := p.ConfirmStart(OpenedByUser(ctx), "Start", "Something?")
			return err
		}, context.Canceled},
		"a list": {func(ctx context.Context, p *Prompter) error {
			_, _, err := p.Pick(ctx, "Something?", []PickItem{{Label: "one"}, {Label: "two"}})
			return err
		}, ErrStoodBack},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, p := patientRig(t, 300*time.Millisecond, true)
			r.ed.onWait = func(Wait) (<-chan OutsideAnswer, func()) { return nil, func() { /* nobody answers */ } }
			ctx, stop := context.WithCancel(context.Background())
			closed := make(chan error, 1)
			go func() { closed <- c.open(ctx, p) }()
			r.waitText(t, "Something?")
			time.Sleep(1500 * time.Millisecond)
			stop()
			if err := <-closed; !errors.Is(err, c.want) {
				t.Errorf("it ends with %v, want %v", err, c.want)
			}
		})
	}
}

// What is typed as a terminal attaches chooses nothing in a list that stands open there.
func TestAnOpenListTakesNoKeyOfWhoAttaches(t *testing.T) {
	t.Parallel()
	r, p := patientRig(t, 30*time.Second, false)
	chosen := make(chan rune, 1)
	go func() {
		_, key, _, _ := p.PickKey(context.Background(), "Servers", []PickItem{{Label: "notes", Keys: []PickKey{{Key: 't', Label: "trust"}, {Key: 'e', Label: "enable"}}}})
		chosen <- key
	}()
	r.waitText(t, "Servers")
	r.ed.Redraw()
	r.send(t, "e")
	select {
	case key := <-chosen:
		t.Fatalf("it chose %q", key)
	case <-time.After(700 * time.Millisecond):
	}
	r.send(t, "t")
	if key := <-chosen; key != 't' {
		t.Errorf("later it takes %q, want t", key)
	}
	if strings.Contains(strings.Join(frame(r.scr, r.buf), "\n"), "Servers") {
		t.Error("the list still stands there")
	}
}

// A panel can open by itself while the user types, as after a move into the background.
func TestAPanelTakesNoKeyOfAMessage(t *testing.T) {
	t.Parallel()
	r, p := patientRig(t, 30*time.Second, false)
	pressed := make(chan rune, 1)
	go func() {
		key, _ := p.Panel(context.Background(), "on", func(int, int) []string { return []string{"The panel"} })
		pressed <- key
	}()
	r.waitText(t, "The panel")
	r.ed.Redraw()
	for _, key := range []string{"n", "o", "t"} {
		r.send(t, key)
		time.Sleep(300 * time.Millisecond)
	}
	select {
	case key := <-pressed:
		t.Fatalf("a letter of the message counts as %q", key)
	case <-time.After(700 * time.Millisecond):
	}
	r.send(t, "o")
	if key := <-pressed; key != 'o' {
		t.Errorf("later it takes %q, want o", key)
	}
}

// What somebody is typing stands nowhere else yet. Half a minute without a key, to look an address up, took
// it away with the line, and the rest of it landed in the message box. A terminal that is closed holds up
// nobody: a session in the background has to read what comes from the phone.
func TestWhatIsBeingTypedIsNeverTakenAway(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		open  func(r *fullscreenRig)
		shown string
		begin string // the keys before the text
		reads bool
	}{
		"a line":                {func(r *fullscreenRig) { _, _, _ = r.p.AskLine(r.ctx, "Your address", "") }, "Your address", "", false},
		"a comment on a plan":   {func(r *fullscreenRig) { _, _ = r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), false) }, "q close", "c", true},
		"the reason for its no": {func(r *fullscreenRig) { _, _ = r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), false) }, "q close", "r", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 80, 24)
			closed := make(chan struct{})
			go func() { defer close(closed); tc.open(r) }()
			r.waitText(t, tc.shown)
			gives := func(patience time.Duration) bool { return r.ed.givesWay(patience, time.Hour, tc.reads) }
			if !gives(ListPatience) {
				t.Error("nobody types, and it holds up the work")
			}
			r.typeKeys(t, tc.begin+"https://kode")
			r.waitText(t, "https://kode")
			if gives(ListPatience) || !gives(time.Second) {
				t.Errorf("it is taken away: %v; and where no terminal shows it: %v", gives(ListPatience), gives(time.Second))
			}
			r.typeKeys(t, "\x1b")
			r.typeKeys(t, "q") // leaves the plan, too
			if tc.reads {
				<-closed
			}
			if !gives(ListPatience) {
				t.Error("once it is closed the next list never gives way")
			}
		})
	}
}

// The panel with the code of /rc says that esc closes it, and is gone as the phone signs in. Who looks
// up from the phone and presses esc then ended the turn, and the goal of a night with it.
func TestAnEscapeForWhatHasClosedByItselfStopsNoWork(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 24)
	var stops atomic.Int32
	r.ed.mu.Lock()
	r.ed.onInterrupt = func() { stops.Add(1) }
	r.ed.mu.Unlock()
	shown, signedIn := context.WithCancelCause(r.ctx)
	closed := make(chan error, 1)
	go func() {
		_, err := r.p.Panel(shown, "no", func(int, int) []string { return []string{"scan this · esc go on here"} })
		closed <- err
	}()
	r.waitScreen(t, "the panel", shows("scan this"))
	why := errors.New("a phone is in")
	signedIn(why)
	if err := <-closed; !errors.Is(err, why) {
		t.Fatalf("the panel closes with %v", err)
	}
	const esc = "\x1b\x1b[99~"
	r.typeKeys(t, esc)
	r.waitScreen(t, "what esc would do now", shows(strayHint))
	if n := stops.Load(); n != 0 {
		t.Errorf("the work is stopped %d times by an esc for the panel", n)
	}
	r.typeKeys(t, esc)
	r.settle(t)
	if n := stops.Load(); n != 1 {
		t.Errorf("the next esc stops the work %d times, want once", n)
	}
}
