package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	loopUsage = "usage: /loop <interval> [x<runs>] <prompt>, for example /loop 10m x6 is the build green? · /loop stop · /loop " + goalResume
	// Every run costs money and nobody may be watching, so a loop always ends.
	defaultLoopRuns = 10
	maxLoopRuns     = 1000
	minLoopEvery    = time.Second
	maxLoopEvery    = 24 * time.Hour
)

// wakeSource has lines for the session that nobody typed in it, such as a reply
// given in the list of sessions. They are read as a run of /loop is: once the
// turn before is over, and after what the user typed.
type wakeSource interface {
	// Ready gets a value when Take may have a line that it did not have before.
	// It is never closed, and one value may stand for several lines. A list that
	// stands open looks here, so a source that keeps lines back as Take returns
	// one tells of them again.
	Ready() <-chan struct{}
	// Take returns the next line, or ok false when there is none. Only the
	// goroutine of the REPL calls it.
	Take() (line sentLine, ok bool)
}

// promptLoop is /loop: a prompt that is sent again and again while the session
// is open. A run is a line like one the user typed, read when the turn before
// it is over, so runs never overlap and what the user typed goes first. Only
// the goroutine of the REPL uses it.
type promptLoop struct {
	app      *app
	editor   *ui.Editor
	renderer *ui.Renderer
	active   *activeSession
	now      func() time.Time
	terminal bool             // whether the user can stop a loop with ctrl+c
	signals  <-chan os.Signal // each Ctrl+C during a turn or a command
	pressed  *atomic.Bool     // set when one was taken, see interruptNote
	sources  []wakeSource
	history  func() []llm.Message // of the conversation that is open
	// woken: a source was ready, and since then not all of them came up empty.
	woken bool
	// waits: one is, and the prompt has not got to take its line yet. dueAt is when the next run
	// of the loop begins, in Unix nanoseconds, 0 for none. A list that is open asks for both.
	waits atomic.Bool
	dueAt atomic.Int64
	// seen is the loop as others see it, nil for none, and dropped that the user has stopped it
	// beside a turn, which the prompt acts on when it is next in turn.
	seen    atomic.Pointer[loopSeen]
	dropped atomic.Bool

	prompt     string // "" when there is no loop
	images     []llm.Image
	every      time.Duration
	runs, done int
	next       time.Time // zero until the run before is over
	sessionID  string

	// The line at work: whether it is a run of the loop, and its images, which /loop
	// sends with every run. The input box asks for isRun too.
	isRun      atomic.Bool
	lineImages []llm.Image
}

// loopSeen is a loop at one time.
type loopSeen struct {
	prompt     string
	sessionID  string
	every      time.Duration
	runs, done int
}

func (s loopSeen) ended(how string) string {
	return fmt.Sprintf("loop %s after %d of %d runs", how, s.done, s.runs)
}

// savedLoop is a loop on disk until it is over.
type savedLoop struct {
	Prompt string        `json:"prompt"`
	Images []llm.Image   `json:"images,omitempty"`
	Every  time.Duration `json:"every"`
	Runs   int           `json:"runs"`
	Done   int           `json:"done"`
	Next   time.Time     `json:"next,omitzero"` // zero while a run is at work
	// Left says that its conversation went on without it, so only /loop resume takes it up.
	Left bool `json:"left,omitempty"`
}

func (l *promptLoop) save() {
	l.app.keep(keptLoop, l.sessionID, savedLoop{Prompt: l.prompt, Images: l.images, Every: l.every, Runs: l.runs, Done: l.done, Next: l.next})
}

// loadLoop returns the loop of a conversation that has runs left.
func (a *app) loadLoop(sessionID string) (s savedLoop, ok bool) {
	ok = a.kept(keptLoop, sessionID, &s)
	return s, ok && s.Prompt != "" && s.Every >= minLoopEvery && s.Done < s.Runs
}

// takeUp goes on with the loop that an earlier process had in the conversation that is open, and
// reports whether there was one. What was due since then comes once.
func (l *promptLoop) takeUp() bool {
	id := l.active.currentID()
	s, ok := l.app.loadLoop(id)
	if !ok {
		return false
	}
	l.prompt, l.images, l.every, l.runs, l.done, l.next, l.sessionID = s.Prompt, s.Images, s.Every, s.Runs, s.Done, s.Next, id
	l.save()
	l.show()
	l.showStatus("")
	l.app.background.teamsChanged("") // the list of the sessions has it as done
	return true
}

// began reports whether the last turn of history is a run of the loop.
func (s loopSeen) began(history []llm.Message) bool {
	for i := len(history) - 1; i >= 0; i-- {
		if agent.OpensTurn(history, i) {
			_, said := ui.SplitBashContext(ui.StripContextBlocks(history[i].Content))
			return typedTurnPrompt(said) == s.prompt
		}
	}
	return false
}

// leaveLoop leaves a loop that its conversation goes on without to /loop resume.
func (a *app) leaveLoop(sessionID string) {
	if s, ok := a.loadLoop(sessionID); ok && !s.Left {
		s.Left = true
		a.keep(keptLoop, sessionID, s)
	}
}

// show lets others see the loop as it is now.
func (l *promptLoop) show() {
	l.seen.Store(&loopSeen{prompt: l.prompt, sessionID: l.sessionID, every: l.every, runs: l.runs, done: l.done})
}

// look is /loop and /loop stop, which a running turn need not wait for.
func (l *promptLoop) look(stop bool) string {
	waits := l.app.later.describe()
	at := l.seen.Load()
	switch {
	case at == nil && waits != "" && !stop:
		return "kode " + waits + " · /loop stop ends that"
	case at == nil && waits != "":
		l.app.later.drop()
		return "kode waits for you again, and no longer " + waits
	case at == nil:
		return "no loop is running\n" + loopUsage
	case !stop:
		return fmt.Sprintf("run %d of %d is next, every %s: %s", at.done+1, at.runs, plainDuration(at.every), ui.TermSafe(at.prompt))
	}
	l.app.later.drop() // what its model waits for would begin a turn, and a run that was cut off go on
	if at.began(l.history()) {
		l.app.background.stopResuming()
	}
	l.dropped.Store(true)
	l.app.forgetKept(keptLoop, at.sessionID) // now, as the turn may take longer than this process lives
	l.seen.Store(nil)
	l.app.loopStatus.Store(nil)
	return at.ended("stopped")
}

func (l *promptLoop) command(_ context.Context, args string) (string, error) {
	if args == "" || args == "stop" {
		return l.look(args == "stop"), nil
	}
	l.drop()
	resumes := args == goalResume
	every, runs, prompt, err := parseLoop(args)
	switch {
	case err != nil && !resumes:
		return "", err
	case l.prompt == "" && l.app.loopStatus.Load() != nil:
		return "", errors.New("a goal is running; /goal stop ends it")
	case !l.terminal:
		return "", errors.New("/loop needs a terminal, where ctrl+c can stop it")
	case resumes && l.prompt == "" && !l.takeUp():
		return "", errors.New("this conversation has no loop to go on with")
	case resumes:
		return l.look(false), nil
	}
	l.prompt, l.images, l.every, l.runs, l.done = prompt, l.lineImages, every, runs, 0
	l.next, l.sessionID = l.now(), l.active.currentID()
	l.save()
	l.show()
	return fmt.Sprintf("%d runs, %s apart · /loop stop ends it", runs, plainDuration(every)), nil
}

// plainDuration is d without the zeros that Go writes at its end: 10m, not 10m0s.
func plainDuration(d time.Duration) string {
	text := d.String()
	for _, zero := range []string{"m0s", "h0m"} {
		if strings.HasSuffix(text, zero) {
			text = text[:len(text)-2]
		}
	}
	return text
}

func parseLoop(args string) (every time.Duration, runs int, prompt string, err error) {
	first, times, prompt := slash.SplitLoop(args)
	if every, err = time.ParseDuration(first); err != nil {
		return 0, 0, "", errors.New(loopUsage)
	}
	if every < minLoopEvery || every > maxLoopEvery {
		return 0, 0, "", fmt.Errorf("the interval has to be between %s and %s", plainDuration(minLoopEvery), plainDuration(maxLoopEvery))
	}
	runs = defaultLoopRuns
	if times != "" {
		if runs, err = strconv.Atoi(times); err != nil || runs < 1 || runs > maxLoopRuns {
			return 0, 0, "", fmt.Errorf("a loop has between 1 and %d runs", maxLoopRuns)
		}
	}
	if prompt == "" {
		return 0, 0, "", errors.New(loopUsage)
	}
	if name, _, ok := slash.ParseSlash(prompt); ok && name == "loop" {
		return 0, 0, "", errors.New("a loop cannot start another one")
	}
	if strings.HasPrefix(prompt, ui.BashPrefix) {
		return 0, 0, "", errors.New("a loop sends messages and / commands; it does not run ! commands")
	}
	return every, runs, prompt, nil
}

// errStopsWaiting is a stop from elsewhere, such as the button of the page, while nothing runs here.
var errStopsWaiting = errors.New("stopped from elsewhere")

// readLine reads the next line for the REPL: what the user sends, the line of a
// source, or the prompt of the loop when its time has come. What is in the input
// box then stays in it.
func (l *promptLoop) readLine(ctx context.Context, prompt string) (sentLine, error) {
	l.isRun.Store(false)
	l.drop()
	for {
		l.dueAt.Store(0)
		var wait context.Context
		var stop func()
		switch {
		case l.prompt == "":
			l.pressed.Store(false)
			wait, stop = withInterruptCancel(ctx, l.signals)
		case l.sessionID != l.active.currentID():
			l.app.leaveLoop(l.sessionID)
			l.say(l.end("stopped, as its conversation is closed"))
			continue
		case l.done == l.runs:
			l.say(l.end("finished"))
			continue
		default:
			if l.next.IsZero() {
				l.next = l.now().Add(l.every)
				l.save()
			}
			l.dueAt.Store(l.next.UnixNano())
			l.showStatus(", next " + l.next.Format("15:04"))
			wait, stop = l.untilDue(ctx)
		}
		wait, stopWaking := l.untilWoken(wait)
		text, err := l.editor.ReadLine(wait, prompt)
		stopWaking()
		stop()
		cut := ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
		switch {
		case l.prompt != "" && errors.Is(err, ui.ErrInputInterrupted):
			l.say(l.end("stopped"))
		case cut && l.interrupted():
			l.stop()
			return sentLine{}, errStopsWaiting
		case !cut:
			return l.send(sentLine{text: text, images: l.editor.TakeImages(), bash: l.editor.TakeBash()}), err
		case l.woken:
			if line, ok := l.takeWoken(); ok {
				if !line.fromTeam && !line.resume && !line.checkGoal {
					l.editor.Submit(prompt, line.text)
				}
				return l.send(line), nil
			}
		default:
			l.done, l.next = l.done+1, time.Time{}
			l.save()
			l.show()
			l.isRun.Store(true)
			l.showStatus("")
			l.editor.Submit(prompt, l.prompt)
			return l.send(sentLine{text: l.prompt, images: l.images}), nil
		}
	}
}

// send notes what belongs to the line at work, for /loop.
func (l *promptLoop) send(line sentLine) sentLine {
	l.lineImages = line.images
	return line
}

// untilWoken returns a context that ends when a source may have a line, which
// l.woken says once stop has run. It has ended already while there may be more
// from the last time: the editor returns what the user typed even so.
func (l *promptLoop) untilWoken(ctx context.Context) (wait context.Context, stop func()) {
	wait, cancel := context.WithCancel(ctx)
	if l.woken {
		cancel()
	}
	var ready atomic.Bool
	var watching sync.WaitGroup
	for _, src := range l.sources {
		watching.Go(func() {
			defer crash.Recover()
			select {
			case <-src.Ready():
				ready.Store(true)
				l.waits.Store(true)
				cancel()
			case <-wait.Done():
			}
		})
	}
	return wait, func() {
		cancel()
		watching.Wait()
		l.woken = l.woken || ready.Load()
	}
}

// workWaits reports whether a line that nobody types now waits for the prompt.
func (l *promptLoop) workWaits() bool {
	due := l.dueAt.Load()
	return l.waits.Load() || due > 0 && l.now().UnixNano() >= due || slices.ContainsFunc(l.sources, func(s wakeSource) bool { return len(s.Ready()) > 0 })
}

func (l *promptLoop) takeWoken() (sentLine, bool) {
	l.waits.Store(false)
	if !l.app.background.setTaking(true) { // the next process takes what is there: this one ends before its turn does
		l.woken = false
		return sentLine{}, false
	}
	for _, src := range l.sources {
		// What it has told so far is about what Take finds now. Left there, it would make the list or
		// the question that this line opens stand back, for nothing. What comes later is told anew.
		select {
		case <-src.Ready():
		default:
		}
		if line, ok := src.Take(); ok {
			return line, true
		}
	}
	l.app.background.setTaking(false)
	l.woken = false
	return sentLine{}, false
}

// untilDue returns a context that ends when the next run is due or a Ctrl+C
// comes. The timer of a deadline stands still while the computer sleeps, so
// the clock is looked at too; one that is set back changes nothing.
func (l *promptLoop) untilDue(ctx context.Context) (context.Context, func()) {
	ctx, stop := withInterruptCancel(ctx, l.signals)
	ctx, cancel := context.WithDeadline(ctx, l.next)
	due := l.next.Round(0) // without the reading of the clock that sleeps
	go func() {
		defer crash.Recover()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for l.now().Round(0).Before(due) {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
		cancel()
	}()
	return ctx, func() {
		cancel()
		stop()
	}
}

// dispatch runs line if it is a command. Some call the model, so Ctrl+C cancels
// them too. The router only says that it does not know a command; a run that
// is one has failed.
func (l *promptLoop) dispatch(ctx context.Context, router *slash.Router, line string) (slash.Result, error) {
	ctx, stop := withInterruptCancel(ctx, l.signals)
	defer stop()
	res, err := router.Dispatch(ctx, line)
	if l.isRun.Load() && err == nil && strings.HasPrefix(res.Output, "unknown command /") {
		err = errors.New(res.Output)
	}
	return res, err
}

// commandFailed shows why a command failed and stops the loop when the command
// was its run. A mistake in what the user typed in between does not stop it.
func (l *promptLoop) commandFailed(ctx context.Context, err error) {
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		l.renderer.Interrupted(false)
	} else {
		l.renderer.ErrorWithHint(err.Error(), modelErrorHint(err))
	}
	if ctx.Err() == nil && l.isRun.Load() && (endsTheRest(err) || modelErrorHint(err) == "") { // the provider may be back for the next run
		l.stop()
	}
}

func (l *promptLoop) stop() {
	l.drop()
	if l.prompt != "" {
		l.say(l.end("stopped"))
	}
}

// turnFailed stops the loop after a turn that the user or a limit has ended, and when its
// pictures cannot be sent. After any other error the next run comes when it is due.
func (l *promptLoop) turnFailed(err error) {
	if endsTheRest(err) || unsent(err) {
		l.stop()
	}
}

// endsTheRest reports whether err, with which a turn ended, ends what kode does by
// itself after it, too: the user stopped it, or a limit that they have set is reached.
// Nothing that a provider does is among these. Even a key that it refuses may be taken again.
func endsTheRest(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, errTimeLimit) || errors.Is(err, llm.ErrSpendCap)
}

// unsent reports whether a turn was refused before anything of it was sent, and would be again.
func unsent(err error) bool {
	_, refused := errors.AsType[agent.NotSentError](err)
	return refused
}

// lineDone stops the loop when the user pressed Ctrl+C during the line before
// and that line did not end as interrupted: its work was just done, or it took
// the key as leaving a dialog. It reports whether they did, and whether nothing
// took it: it came once the line was over, or before this process read any.
func (l *promptLoop) lineDone() (pressed, late bool) {
	late = drainSignals(l.signals)
	if pressed = l.pressed.Swap(false) || late; pressed {
		l.stop()
	}
	return pressed, late
}

// interrupted reports whether the user pressed Ctrl+C since it was last asked.
func (l *promptLoop) interrupted() bool {
	left := drainSignals(l.signals)
	return l.pressed.Swap(false) || left
}

// loopPrompter notes a Ctrl+C in a dialog or a viewer: commands take it as
// leaving that, and a loop would open it again.
type loopPrompter struct {
	*ui.Prompter
	pressed *atomic.Bool
}

func (p loopPrompter) note(err error) error {
	if errors.Is(err, ui.ErrInputInterrupted) {
		p.pressed.Store(true)
	}
	return err
}

func (p loopPrompter) Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, ok, err := p.Prompter.Pick(ctx, title, items)
	return idx, ok, p.note(err)
}

func (p loopPrompter) PickKey(ctx context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	idx, key, ok, err := p.Prompter.PickKey(ctx, title, items)
	return idx, key, ok, p.note(err)
}

func (p loopPrompter) PickTabs(ctx context.Context, t ui.Tabs) (ui.TabChoice, bool, error) {
	choice, ok, err := p.Prompter.PickTabs(ctx, t)
	return choice, ok, p.note(err)
}

func (p loopPrompter) PickMany(ctx context.Context, items []ui.CheckItem, texts ui.CheckTexts) (bool, error) {
	ok, err := p.Prompter.PickMany(ctx, items, texts)
	return ok, p.note(err)
}

func (p loopPrompter) Confirm(ctx context.Context, question string) (bool, error) {
	yes, err := p.Prompter.Confirm(ctx, question)
	return yes, p.note(err)
}

func (p loopPrompter) ViewArtifact(ctx context.Context, src ui.ArtifactSource, review bool) (ui.ArtifactDecision, error) {
	dec, err := p.Prompter.ViewArtifact(ctx, src, review)
	if dec.Interrupted {
		p.pressed.Store(true)
	}
	return dec, p.note(err)
}

// drop ends a loop that the user has stopped beside a turn.
func (l *promptLoop) drop() {
	if l.dropped.Swap(false) && l.prompt != "" {
		l.end("stopped")
	}
}

func (l *promptLoop) end(how string) string {
	if l.sessionID == l.active.currentID() { // else it stays for who opens its conversation again
		l.app.forgetKept(keptLoop, l.sessionID)
	}
	l.prompt, l.images = "", nil
	l.app.loopStatus.Store(nil)
	l.seen.Store(nil)
	return loopSeen{runs: l.runs, done: l.done}.ended(how)
}

func (l *promptLoop) say(text string) {
	l.renderer.Info(text)
	l.renderer.BlankLine()
	l.app.background.says(text, "")
}

// showStatus puts the loop in the footer.
func (l *promptLoop) showStatus(more string) {
	status := fmt.Sprintf("loop %d/%d%s", l.done, l.runs, more)
	l.app.loopStatus.Store(&status)
}
