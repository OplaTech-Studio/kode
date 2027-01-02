package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const (
	// sessionCommand is the hidden command that runs a background session.
	sessionCommand = "__session"

	queuePoll  = 300 * time.Millisecond // while a session waits for its turn
	answerPoll = 200 * time.Millisecond // while a question is open
	// registryTimeout bounds what a session writes about itself. It goes on when
	// that fails.
	registryTimeout = 5 * time.Second
	maxResultBytes  = 4000
)

var errTimeLimit = errors.New("the turn has worked for as long as it may")

// bgSession is the ordinary interactive session of this process, run in the
// background: its terminal is a fleet.Terminal, to which the user attaches when
// they like, and what it does is in the registry. The methods that the session
// calls do nothing on nil, which is the session of a real terminal.
type bgSession struct {
	id    string
	store *fleet.Store
	term  *fleet.Terminal
	host  *fleet.Host
	cfg   config.AgentsConfig
	clean *eventScrubber
	ctx   context.Context // outlives the session, for what it writes at its end
	life  context.Context // ends with the session, and says why
	errs  io.Writer       // the log of the process
	end   context.CancelCauseFunc
	ready chan struct{} // see wakeSource

	remote *remoteControl
	place  placeLock

	// telling is held from looking at what goes on until the registry has it, so
	// that of several that report the last one is right. It is taken before mu.
	telling sync.Mutex

	mu   sync.Mutex
	repl *repl
	open bool         // the session has its conversation
	here bool         // and has taken up what goes on in it, so a command finds that
	wt   taskWorktree // where it works, zero in place
	// applied is the file that is there once the user has taken its changes over, see takenOf.
	applied string
	showing sync.Mutex // see showWaiting
	// saidTaken is what it has said of that last, and appliedHere that the next time has been said
	// already. mu is for both.
	saidTaken   string
	appliedHere bool
	// origin is the folder that it was started for.
	origin string
	now    fleet.Report // what was published last
	owes   bool         // the registry does not have now: writing it failed
	// asking is set while a dialog is open, and under is what goes on behind it.
	asking bool
	under  fleet.Report
	limits fleet.Limits
	// The last turn: how it ended, what was published then, and how long the
	// session has been at work since it began.
	outcome agent.TurnOutcome
	err     error
	ended   fleet.Report
	askedAt time.Time // when the last turn began that the user asked for
	worked  time.Duration
	cutTurn context.CancelCauseFunc // ends the one that runs

	slot     bool // the session may ask the model
	unread   int  // the messages that waited when it last looked whether the user is there
	yields   bool // the turn ends before its next step
	attached bool
	away     awayWork
	restedAt time.Time // when it began to wait at the prompt
	taking   bool      // a message is out of the inbox, and its turn has not ended
	rested   bool      // the process has decided to end, and takes nothing any more

	answering int // see answers

	talk      *liveTalk // what others see that watch, nil before the session is open
	team      teamShown
	teams     movingTeams // as keepTeams has written them down
	firstLeft time.Time   // see leaveKey; one call at a time
	cameAlong atomic.Bool // the terminal was here before the session went to the background
	turnBegan time.Time
}

// awayWork is what happened while no terminal was attached.
type awayWork struct {
	since        time.Time
	turns, calls int
	broke        int // of the turns, which a goal does not count
}

// Why a session ends its process.
var (
	errStopped = errors.New("stopped by the user")
	errYields  = errors.New("another process goes on")
	errIdle    = errors.New("nothing to do for a while")
)

// runBackgroundSession is `kode __session <id>`, the process of a background
// session. It ends at once when another process has the session.
func runBackgroundSession(ctx context.Context, home, id string, secretEnv *config.SecretEnvStatus, log io.Writer) error {
	store := fleet.Open(home)
	defer func() { _ = store.Close() }()
	row, err := store.Find(ctx, id)
	if err != nil {
		return err
	}
	release, err := store.Hold(ctx, row.ID)
	if errors.Is(err, config.ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	if row, err = store.Find(ctx, row.ID); err != nil { // as the process before left it
		return err
	}
	defer func() { _ = store.Down(context.WithoutCancel(ctx), row.ID) }()

	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	b := &bgSession{
		id: row.ID, origin: row.Origin, store: store, term: fleet.NewTerminal(), limits: row.Limits,
		ctx: context.WithoutCancel(ctx), life: ctx, errs: log, end: end, ready: make(chan struct{}, 1),
	}
	defer b.place.free()
	b.now = fleet.Report{State: row.State, Waiting: row.Waiting, Summary: row.Summary, InTurn: row.InTurn, Usage: row.Usage}
	b.away.since = time.Now()
	b.restedAt = b.away.since
	defer b.term.Close()
	b.host, err = fleet.Listen(ctx, store.Dir(row.ID), b.term, fleet.HostEvents{
		Attached: b.onAttached, Resized: b.onResized, Detached: b.onDetached,
		Stop: func() { end(errStopped) }, Look: b.look, Yield: b.yield, Interrupt: b.term.Interrupt, SetMode: b.setMode, SetModel: b.setModel,
	})
	if err != nil {
		return err
	}
	defer b.host.Close()
	defer b.leaveTeam()
	b.showQuestion(struct{}{})
	self, _ := procgroup.Inspect(os.Getpid()) // without it nobody sends this process a signal
	b.changeLaunch(func(l *launchSettings) { l.Program = programHere() })
	go func() {
		defer crash.Recover()
		b.host.Serve()
	}()
	if err := store.Up(ctx, row.ID, fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: b.host.Path, Key: b.host.Key}); err != nil {
		return err
	}

	opts, err := b.prepare(ctx, home, row)
	if err == nil {
		opts.SecretEnv = secretEnv
		go b.leaveWhenIdle(ctx)
		go b.follow(ctx)
		err = runApp(ctx, opts, b.term, b.term, log)
	}
	b.over(ctx, err)
	if b.remote != nil {
		b.remote.end() // the page is closed before the next process may serve it
	}
	return err
}

// prepare finds or makes the place where the session works, and returns the
// options it runs with.
func (b *bgSession) prepare(ctx context.Context, home string, row fleet.Session) (cliOptions, error) {
	opts, err := sessionOptions(home, row)
	if err != nil {
		return opts, err
	}
	isolated := row.CWD == "" || row.Worktree != ""
	if isolated {
		opts.CWD = row.Origin
	}
	a, err := newApp(opts)
	if err != nil {
		return opts, err
	}
	defer func() { _ = a.Close() }()
	b.cfg, b.clean = a.Config.Agents, a.scrubber()
	if isolated {
		wt, err := a.sessionWorktree(ctx, row.ID)
		if err != nil {
			return opts, fmt.Errorf("make a worktree for the session: %w", err)
		}
		// Until the process ends, nothing else works in it or removes it.
		if err := b.place.take(wt.dir); err != nil {
			return opts, fmt.Errorf("its worktree: %w", err)
		}
		b.wt, b.applied = wt, a.appliedPath(sessionWorktreeName(row.ID))
		opts.CWD, opts.GitWritePaths = wt.cwdFor(a.Workspace), wt.gitWritePaths(a.Workspace.AddedDirs)
		if err := b.store.SetPlace(ctx, row.ID, opts.CWD, wt.dir, wt.branch); err != nil {
			return opts, err
		}
	}
	var revision int64
	switch saved, err := a.Sessions.Find(ctx, opts.CWD, row.SessionID); {
	case err == nil:
		opts.ResumeSession = saved.ID
		if revision, err = a.Sessions.Revision(ctx, saved.ID); err != nil {
			return opts, err
		}
	case !errors.Is(err, memory.ErrSessionNotFound):
		return opts, err
	}
	if err := b.store.Recover(ctx, b.id, revision); err != nil {
		return opts, err
	}
	opts.Arrives = a.leftBehind(row, opts.Arrives)
	opts.Background, opts.WakeSources, opts.InterruptCh = b, []wakeSource{b}, b.term.Interrupts()
	opts.Interrupt = b.term.Interrupt
	opts.Terminal, opts.OutputTerminal = bgTerminal{b.term, ui.NewMargin(b.term.Size)}, true
	b.look()
	return opts, nil
}

// bgTerminal has the margin of a terminal that a user sits at.
type bgTerminal struct {
	*fleet.Terminal
	*ui.Margin
}

func (t bgTerminal) Size() (cols, rows int, err error) { return t.Margin.Size() }

// over publishes how the session ended.
func (b *bgSession) over(ctx context.Context, err error) {
	b.telling.Lock()
	defer b.telling.Unlock()
	why := context.Cause(ctx)
	b.mu.Lock()
	r := b.now
	b.mu.Unlock()
	inTurn := false
	switch {
	case errors.Is(why, errIdle) && !r.InTurn, errors.Is(why, errYields):
		return // it is what it was, and goes on when it is needed
	case errors.Is(why, errStopped):
		r.State, r.Summary = fleet.Stopped, "stopped by you"
		b.changeLaunch(func(l *launchSettings) { l.Remote = false }) // it does not open to the phone again by itself
	case why != nil && r.InTurn:
		// The user did not ask for that: the next process can go on with it.
		r.State, r.Summary, inTurn = fleet.Stopped, "its process was ended in the middle of a turn", true
	case err != nil && why == nil:
		// What it was at is not over with that, and the next process may get further.
		inTurn = r.InTurn || r.State == fleet.Working
		r.State, r.Summary = fleet.Failed, b.line(err.Error())
	default:
		return
	}
	r.InTurn, r.Waiting, r.Question = inTurn, "", nil
	b.publish(r)
}

// goesOn reports whether the process of the session ends and the session does not:
// whatever turn it is in goes on in the next one. Only the user stops a turn.
func (b *bgSession) goesOn() bool { return b.life.Err() != nil && !b.userStopped() }

func (b *bgSession) userStopped() bool {
	return b != nil && errors.Is(context.Cause(b.life), errStopped)
}

// drawnBy is called once r can draw: a terminal may attach from then on.
func (b *bgSession) drawnBy(r *repl) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.repl = r
}

// opened is called once the session has its conversation.
func (b *bgSession) opened(r *repl) {
	if b == nil {
		return
	}
	b.telling.Lock()
	defer b.telling.Unlock()
	b.talk = &liveTalk{feed: b.host.Feed, clean: b.clean, label: plainToolLabel, lets: b.letsRun}
	b.talk.saved(r.session.History())
	b.mu.Lock()
	b.open, b.restedAt = true, time.Now()
	limits, last := b.limits, b.now
	b.mu.Unlock()
	b.showStatus(last)
	u := last.Usage
	r.app.LLMRouter.CountFrom(llm.UsageSummary{Turns: u.Steps, InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens,
		OutputTokens: u.OutputTokens, TotalCostUSD: u.CostUSD, HasCostUSD: u.HasCost})
	r.active.countsFrom(r.app.LLMRouter)
	if err := b.apply(limits); err != nil {
		r.renderer.Warn(err.Error())
	}
	b.mu.Lock()
	b.ended = last // see goOnWith for one that was at work
	b.mu.Unlock()
	b.remote = &remoteControl{b: b, app: r.app, door: web.NewDoor(r.app.Workspace.HomeDir)}
	if r.opts.Remote {
		b.remote.start()
	}
}

// completed is the report of a turn that ended with answer.
func (b *bgSession) completed(answer string, used fleet.Usage) fleet.Report {
	r := fleet.Report{State: fleet.Completed, Usage: used, Result: b.clean.CleanModelText(answer), Summary: b.line(ui.PlainMarkdownLine(answer))}
	if len(r.Result) > maxResultBytes {
		r.Result = textutil.TruncateUTF8(r.Result, maxResultBytes) + "…"
	}
	return r
}

// apply puts limits in force.
func (b *bgSession) apply(l fleet.Limits) error {
	b.repl.loop.SetMaxSteps(l.Steps)
	b.repl.app.LLMRouter.SetTokenCaps(l.InputTokens, l.OutputTokens)
	return b.repl.app.LLMRouter.SetSpendCap(l.CostUSD)
}

// limitsCommand is /limits: it shows the limits of the session or changes some.
func (b *bgSession) limitsCommand(ctx context.Context, args string) (string, error) {
	b.mu.Lock()
	limits := b.limits
	b.mu.Unlock()
	if args != "" {
		l := toConfigLimits(limits)
		for _, arg := range strings.Fields(args) {
			if err := l.Set(arg); err != nil {
				return "", err
			}
		}
		if err := b.apply(toFleetLimits(l)); err != nil {
			_ = b.apply(limits)
			return "", err
		}
		limits = toFleetLimits(l)
		b.mu.Lock()
		b.limits = limits
		b.mu.Unlock()
		if err := b.store.SetLimits(ctx, b.id, limits); err != nil {
			return "", err
		}
		b.limitRaised(limits)
	}
	return "limits: " + limitsText(limits) + "\n/limits steps=80 cost=2 time=30m changes them, and 0 takes one away", nil
}

// loosens reports whether /limits with args lets the session use more than now. Outside the
// background there are no limits.
func (b *bgSession) loosens(args string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	now := b.limits
	b.mu.Unlock()
	l := toConfigLimits(now)
	for _, arg := range strings.Fields(args) {
		if l.Set(arg) != nil {
			return false // and nothing changes
		}
	}
	then := toFleetLimits(l)
	now.Steps = cmp.Or(now.Steps, agent.DefaultMaxLoopSteps) // without a limit the loop has its own
	then.Steps = cmp.Or(then.Steps, agent.DefaultMaxLoopSteps)
	more := func(was, is float64) bool { return was > 0 && (is <= 0 || is > was) } // 0 is no limit
	return more(now.CostUSD, then.CostUSD) || more(float64(now.Steps), float64(then.Steps)) || more(float64(now.Time), float64(then.Time)) ||
		more(float64(now.InputTokens), float64(then.InputTokens)) || more(float64(now.OutputTokens), float64(then.OutputTokens))
}

// limitRaised takes the session off the list of those that need the user, unless
// what it has used is still over a limit.
func (b *bgSession) limitRaised(l fleet.Limits) {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	r := b.now
	b.mu.Unlock()
	u := r.Usage
	over := l.CostUSD > 0 && u.CostUSD >= l.CostUSD || l.InputTokens > 0 && u.InputTokens >= l.InputTokens ||
		l.OutputTokens > 0 && u.OutputTokens >= l.OutputTokens
	if r.Waiting == fleet.WaitLimit && !over {
		b.rest(fleet.Report{State: fleet.Idle, Usage: u, Summary: "the limit is raised; a message goes on from there"})
	}
}

// yield ends the process for another one: in a turn before the next step, and at
// once at the prompt, while it waits for the user, or when it is asked again. The
// step it is in is then done anew.
func (b *bgSession) yield() {
	b.mu.Lock()
	now := b.yields || b.asking || !b.now.InTurn
	b.yields = true
	b.mu.Unlock()
	if now {
		b.end(errYields)
	}
}

func (b *bgSession) isYielding() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.yields
}

func (b *bgSession) stopCommand(context.Context, string) (string, error) {
	b.end(errStopped)
	return "stopping; kode attach " + b.id + " starts the session again", nil
}

// background is /bg in a session that is in the background: it lets the terminal
// go. An instruction is the next message.
func (b *bgSession) background(ctx context.Context, instruction string) (string, error) {
	if instruction != "" {
		if err := b.store.Send(ctx, b.id, fleet.Message{Text: instruction, Images: b.repl.loopCmd.lineImages}); err != nil {
			return "", err
		}
		b.look()
	}
	return b.leave(), nil
}

// Ready and Take make the inbox a source of lines for the prompt.
func (b *bgSession) Ready() <-chan struct{} { return b.ready }

func (b *bgSession) look() {
	b.wakePrompt()
	go b.hear()
}

func (b *bgSession) wakePrompt() {
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

// answerNow answers the commands in the inbox that need not wait for what the session is at.
// Between two turns the prompt takes them.
func (b *bgSession) answerNow() {
	defer crash.Recover()
	if !b.answers(1) {
		return // the next process does
	}
	defer b.answers(-1)
	b.mu.Lock()
	r, here := b.repl, b.here
	b.mu.Unlock()
	for here && !r.reading.Load() {
		var run func()
		_, ok, err := b.store.TakeCommand(b.ctx, b.id, func(line string) bool {
			run = r.besideTurn(b.ctx, line, true)
			return run != nil
		})
		if err != nil {
			b.log("take a command", err)
		}
		if err != nil || !ok {
			return
		}
		b.somebodyIsThere(0)
		run()
	}
}

// answers counts what is being answered beside a turn. The inbox has given a command away before its
// answer is there, so the process must not end as an idle one in between. As setTaking it waits for
// hasRested, and is false once that has decided to.
func (b *bgSession) answers(n int) (may bool) {
	if b == nil {
		return false
	}
	if n > 0 {
		b.telling.Lock()
		defer b.telling.Unlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 && b.rested {
		return false
	}
	b.answering += n
	return true
}

// unseenPatience is the patience of a list that stands open where no terminal shows the session.
const unseenPatience = time.Second

// awayPatience is that of one which a terminal shows while a message from another screen waits.
const awayPatience = 2 * time.Second

func (b *bgSession) isAttached() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attached
}

func (b *bgSession) Take() (line sentLine, ok bool) {
	defer func() {
		if !ok {
			return // and no word of more: the prompt would go round for what it does not get
		}
		if !line.resume {
			b.somebodyIsThere(0)
		}
		b.showWaiting()
		if waiting, err := b.store.Pending(b.ctx, b.id); err == nil && len(waiting) > 0 {
			b.wakePrompt()
		}
	}()
	for {
		m, ok, err := b.store.Take(b.ctx, b.id, "", b.savedRevision())
		if err != nil {
			b.log("take a message", err)
		}
		if err != nil || !ok {
			return sentLine{}, false
		}
		switch {
		case m.QuestionID != "":
			if text := lateAnswer(m.Text); text != "" {
				return sentLine{text: text}, true
			}
		case !m.Resume:
			return sentLine{text: m.Text, images: m.Images}, true
		case b.repl.session.InTurn():
			return sentLine{resume: true}, true
		}
		// There is no turn to go on with, or the approval is not asked for any more.
		b.write("settle a message", func(ctx context.Context, id string) error { return b.store.SettleTaken(ctx, id, m) })
	}
}

// setTaking is on from before a line that nobody typed is taken until the prompt is there again: the
// process must not end as an idle one then. It waits for hasRested, which may have looked already: the
// line would have begun a turn in a process that ends. Once that has decided to, nothing may be taken.
func (b *bgSession) setTaking(on bool) (may bool) {
	if b == nil {
		return true
	}
	if on {
		b.telling.Lock()
		defer b.telling.Unlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.taking = on && !b.rested
	return !b.rested
}

// lateAnswer words the answer to a question that was asked in a turn which is
// over, for a model that may not know the question any more. An approval has no words: what
// it was about is over.
func lateAnswer(encoded string) string {
	var answers []ui.AskAnswer
	if json.Unmarshal([]byte(encoded), &answers) != nil {
		var a ui.OutsideAnswer
		_ = json.Unmarshal([]byte(encoded), &a) // what is neither has no words
		answers = a.Answers
	}
	var parts []string
	for _, a := range answers {
		parts = append(parts, fmt.Sprintf("You asked: %s\nMy answer: %s", a.Question, a.Text()))
	}
	return strings.Join(parts, "\n\n")
}

func (b *bgSession) savedRevision() int64 {
	b.repl.active.mu.Lock()
	defer b.repl.active.mu.Unlock()
	return b.repl.active.revision
}

// setMode is shift+tab from another place. Bypass is not to be had that way.
func (b *bgSession) setMode(mode string) {
	b.mu.Lock()
	r, now, open := b.repl, b.now, b.open
	b.mu.Unlock()
	if !open || !slices.Contains(webModes, agent.Mode(mode)) {
		return
	}
	if err := r.app.Authorizer.SetMode(agent.Mode(mode)); err != nil {
		b.log("change the mode", err)
		return
	}
	r.editor.Resized()
	b.showStatus(now)
}

// setModel is /model with a name from another place. The next request goes to it, also in the
// middle of a turn.
func (b *bgSession) setModel(name string) error {
	b.mu.Lock()
	r, now, open := b.repl, b.now, b.open
	b.mu.Unlock()
	if !open {
		return errors.New("the session is only starting: try again in a moment")
	}
	if _, err := r.router.Load().UseModel(name); err != nil {
		return err
	}
	b.noteChanges()
	r.editor.Resized()
	b.showStatus(now)
	return nil
}

func (b *bgSession) settle() { b.write("settle messages", b.store.Settle) }

// atPrompt is called before the session reads its next line, so everything it
// was sent before is dealt with. What is not saved has not arrived.
func (b *bgSession) atPrompt(ctx context.Context) {
	if b == nil || ctx.Err() != nil {
		return
	}
	if b.repl.active.isSaved() {
		b.settle()
	}
	b.mu.Lock()
	b.restedAt, b.taking = time.Now(), false
	now := b.now
	b.mu.Unlock()
	b.talk.saved(b.repl.session.History()) // a command may have changed it
	b.showStatus(now)
	b.noteChanges()
}

// noTurnYet publishes that the session waits for a message, once what it began with has been
// answered without the model. Until then it seems to start.
func (b *bgSession) noTurnYet() {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	starts := b.open && !b.now.InTurn && b.now.State == fleet.Queued
	b.mu.Unlock()
	if !starts || !b.place.waits() {
		return
	}
	if n, err := b.store.Waiting(b.ctx, b.id); err != nil || n > 0 {
		return
	}
	row, err := b.store.Find(b.ctx, b.id)
	if err != nil {
		return // the next look is in a second
	}
	b.rest(fleet.Report{State: fleet.Idle, Usage: b.usage(), Summary: b.line("has answered " + row.Prompt + ", and waits for your message")})
}

// noteChanges keeps the registry up to date with what commands can change.
func (b *bgSession) noteChanges() {
	a, main := b.repl.app, b.repl.app.LLMRouter.Chosen() // and not a backup, which the next process would keep
	b.write("note settings", func(ctx context.Context, id string) error {
		return errors.Join(
			b.store.SetSettings(ctx, id, main.Provider, main.Model, main.ReasoningEffort, string(a.Authorizer.Mode())),
			b.store.SetTranscript(ctx, id, b.repl.active.currentID()))
	})
}

// named gives the session its new name in the registry too, where the lists of sessions have it from.
func (b *bgSession) named(name string) {
	if b != nil {
		b.write("note the name", func(ctx context.Context, id string) error { return b.store.Rename(ctx, id, name) })
	}
}

// write changes the registry, also while the session ends.
func (b *bgSession) write(what string, do func(ctx context.Context, id string) error) (ok bool) {
	ctx, cancel := context.WithTimeout(b.ctx, registryTimeout)
	defer cancel()
	err := do(ctx, b.id)
	if err != nil {
		b.log(what, err)
	}
	return err == nil
}

func (b *bgSession) log(what string, err error) {
	_, _ = fmt.Fprintf(b.errs, "%s %s: %s\n", time.Now().Format(time.DateTime), what, b.line(err.Error()))
}

// publish writes r to the registry, and then tells the screens that watch the session: what
// they show can be found there. The caller holds telling.
func (b *bgSession) publish(r fleet.Report) {
	b.mu.Lock()
	if b.now.InTurn && !r.InTurn {
		b.restedAt = time.Now() // and not at the prompt before the turn, which may be hours ago
	}
	b.now = r
	b.mu.Unlock()
	ok := b.write("publish", func(ctx context.Context, id string) error { return b.store.Publish(ctx, id, r) })
	b.showStatus(r)
	b.mu.Lock()
	b.owes = !ok
	b.mu.Unlock()
}

// told reports whether the registry has what the session does now, and writes it once more
// when it has not: on a busy machine a turn that was over seemed cut off for ever. The
// caller holds telling.
func (b *bgSession) told() bool {
	b.mu.Lock()
	r, owes := b.now, b.owes
	b.mu.Unlock()
	if owes {
		b.publish(r)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.owes
}

// line is text as the one line of a summary, without secrets.
func (b *bgSession) line(text string) string {
	return firstLineSummary(b.clean.Clean(text), 300) // Clean works on nil too
}

// runTurn runs a turn of the session: it waits for a slot, saves between the
// steps, keeps the limits and tells the registry what happens.
func (b *bgSession) runTurn(ctx context.Context, loop *agent.Loop, prompt string, images []llm.Image, hooks agent.TurnHooks) (agent.TurnOutcome, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	b.mu.Lock()
	b.away.turns++
	b.worked, b.cutTurn = 0, cancel
	b.mu.Unlock()
	go b.hear() // what was sent while the process started, such as /goal stop, need not wait for the end of the turn

	startTool := hooks.OnToolStart
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		b.mu.Lock()
		b.away.calls++
		b.mu.Unlock()
		b.working(fleet.Working, ui.ToolSummary(cmp.Or(ev.Summary, ev.ToolName)))
		startTool(ev)
	}
	hooks.BeforeStep = func() bool {
		if b.repl.active.saveBestEffort(ctx, b.repl.app, b.repl.session) {
			b.settle()
		}
		b.repl.goal.inTurn()
		b.keepTeams()
		b.takeSlot(ctx)
		if b.isYielding() {
			b.end(errYields)
			return true
		}
		b.working(fleet.Working, "")
		return false
	}
	hooks.GoesOn = b.goesOn
	typed := hooks.TakeUserMessages
	hooks.TakeUserMessages = func() []string { return append(b.sentMeanwhile(ctx), typed()...) }
	b.talk.failed("")
	b.talk.watch(&hooks, b.repl.session.History)
	delta, notice := hooks.OnStreamDelta, llm.RetryNoticeFromContext(ctx)
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		b.notRefused()
		return delta(ev)
	}
	ctx = llm.WithRetryNotice(ctx, func(next llm.Retry) {
		b.asksAgain(next)
		notice(next)
	})
	out, err := loop.RunTurnWithImages(ctx, prompt, images, hooks)
	if err != nil && errors.Is(context.Cause(ctx), errTimeLimit) {
		err = errTimeLimit
	}
	b.repl.goal.inTurn()
	b.giveSlot()
	b.mu.Lock()
	if b.outcome, b.err = out, err; err != nil {
		b.away.broke++
	}
	b.mu.Unlock()
	b.showTurnEnd(err)
	return out, err
}

// sentMeanwhile takes the messages that came through the inbox while the turn runs, for the
// model to read before its next step. Like every other one they count as arrived with the
// first save that holds them. One with pictures waits for the end of the turn.
func (b *bgSession) sentMeanwhile(ctx context.Context) (texts []string) {
	defer func() {
		if len(texts) > 0 {
			b.showWaiting()
		}
	}()
	for {
		text, ok, err := b.store.TakeText(b.ctx, b.id, b.savedRevision())
		if err != nil {
			b.log("take a message", err)
		}
		if err != nil || !ok {
			return texts
		}
		b.somebodyIsThere(0)
		texts = append(texts, b.repl.showSentMessage(ctx, ui.SentNow{Shown: text, Text: text}))
		b.repl.app.unanswered.Store(true)
	}
}

// takeSlot waits until the session may ask the model, or the turn ends.
func (b *bgSession) takeSlot(ctx context.Context) {
	b.mu.Lock()
	has := b.slot
	b.mu.Unlock()
	if has {
		return
	}
	for told := false; !b.isYielding(); told = true {
		ok, err := b.store.TakeSlot(ctx, b.id, b.cfg.MaxRunning)
		if err != nil && ctx.Err() == nil {
			b.log("wait for a slot", err)
			ok = true // rather over the limit than stuck
		}
		if ok {
			b.mu.Lock()
			b.slot = true
			b.mu.Unlock()
			return
		}
		if !told {
			b.working(fleet.Queued, fmt.Sprintf("waits: %d sessions work already", b.cfg.MaxRunning))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(queuePoll):
		}
	}
}

// giveSlot lets another session work, unless sub-agents of this one still ask the
// model.
func (b *bgSession) giveSlot() {
	tasks, _ := b.repl.app.atWork()
	b.mu.Lock()
	keeps := b.slot && len(tasks) > 0
	b.slot = keeps
	b.mu.Unlock()
	if !keeps {
		b.write("give the slot back", b.store.GiveSlot)
	}
}

// working publishes what the turn does; without doing it still does the same.
func (b *bgSession) working(state fleet.State, doing string) { b.works(state, "", doing) }

// asksAgain publishes that the provider has refused a request, which is made once more.
func (b *bgSession) asksAgain(next llm.Retry) { b.refusedFor(retryReason(next.Err), next.Delay) }

// notRefused publishes that the provider has taken the request.
func (b *bgSession) notRefused() {
	b.mu.Lock()
	refused := b.now.Waiting == fleet.WaitProvider || b.asking && b.under.Waiting == fleet.WaitProvider
	b.mu.Unlock()
	if refused {
		b.working(fleet.Working, "")
	}
}

func (b *bgSession) works(state fleet.State, waiting, doing string) {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	if b.rested {
		b.mu.Unlock()
		return
	}
	last := b.now
	if b.asking {
		last = b.under
	}
	if doing = b.line(doing); doing == "" {
		doing = last.Summary
		if last.State != fleet.Working || last.Waiting != "" {
			doing = "Thinking"
		}
	}
	r := fleet.Report{State: state, Waiting: waiting, InTurn: true, Summary: doing, Usage: b.usage()}
	if b.asking {
		// Another sub-agent works on. The session still waits for the user.
		b.under = r
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	b.publish(r)
}

func (b *bgSession) usage() fleet.Usage {
	s := b.repl.app.LLMRouter.Summary()
	return fleet.Usage{Steps: s.Turns, InputTokens: s.InputTokens, CachedInputTokens: s.CachedInputTokens,
		OutputTokens: s.OutputTokens, CostUSD: s.TotalCostUSD, HasCost: s.HasCostUSD}
}

// follow keeps the time limit, and the row up to date while something goes on
// beside the conversation. The time that the session waits for a slot or for the
// user does not count, and neither does sleep.
func (b *bgSession) follow(ctx context.Context) {
	defer crash.Recover()
	const every = time.Second
	tick := time.NewTicker(every)
	defer tick.Stop()
	taken := b.lastTaken()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.telling.Lock()
		b.told()
		b.telling.Unlock()
		b.mu.Lock()
		if !b.open {
			b.mu.Unlock()
			continue
		}
		atWork := b.now.State == fleet.Working || b.now.Waiting == fleet.WaitBlocked
		if atWork {
			b.worked += every
		}
		over := b.limits.Time > 0 && b.worked >= b.limits.Time
		inTurn, cut, slot := b.now.InTurn, b.cutTurn, b.slot
		b.mu.Unlock()
		b.showTeam(ctx)
		if ctx.Err() != nil {
			return // and lets go of the teams
		}
		b.keepTeams()
		b.sharePlace(ctx)
		b.noTurnYet()
		if at := b.lastTaken(); !at.Equal(taken) {
			taken = at
			b.tellPlace(ctx) // what it has said of its changes is not so any more
		}
		tasks, commands := b.repl.app.atWork()
		beside := len(tasks)+len(commands) > 0
		switch {
		case inTurn && over:
			cut(errTimeLimit)
		case inTurn:
		case beside && over:
			b.stopBeside(ctx, append(tasks, commands...))
		case beside, atWork:
			if !b.repl.turning.Load() { // a turn that only begins says so in a moment
				b.teamsChanged("")
			}
		}
		if slot && !inTurn && len(tasks) == 0 && !b.repl.turning.Load() { // whoever said first that the last one is done
			b.giveSlot()
		}
	}
}

// turnOver publishes how a turn ended, once it is saved.
func (b *bgSession) turnOver(ctx context.Context) {
	if b == nil || ctx.Err() != nil { // over() says why
		return
	}
	b.keepTeams()
	b.tellEnd()
	b.tellPlace(ctx)
}

func (b *bgSession) tellEnd() {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	out, err := b.outcome, b.err
	limits := b.limits
	b.mu.Unlock()
	r := b.completed(out.FinalMessage.Content, b.usage())
	switch {
	case errors.Is(err, llm.ErrSpendCap), errors.Is(err, errTimeLimit):
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, limitReached(err)
	case errors.Is(err, context.Canceled), errors.Is(err, ui.ErrInputInterrupted), out.StoppedByUser:
		if r.State, r.Summary = fleet.Idle, "interrupted by you"; out.Notice == agent.DeclinedNote {
			r.Summary = "stopped, as you said no"
		}
	case err != nil:
		r.State, r.Summary = fleet.Failed, b.line(err.Error())
		if b.repl.app.goesOn.Load() != nil {
			b.talk.failed("") // it goes on by itself, which is said where it broke off
		}
	case out.Incomplete && limits.Steps > 0 && out.Steps >= limits.Steps:
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, limitReached(fmt.Errorf("the turn made %d steps", out.Steps))
	case out.Incomplete:
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, b.line(strings.Trim(out.Notice, "[]"))
	}
	b.rest(r)
}

// asked notes that the user wants something now, and no longer what was open until then.
func (b *bgSession) asked() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.askedAt = time.Now()
}

// beside is r, unless a goal, sub-agents or commands go on beside the conversation, or wait for
// the user, or it goes on by itself later: a session whose turn is over is not done then.
func (b *bgSession) beside(r fleet.Report) fleet.Report {
	b.mu.Lock()
	since := b.askedAt
	b.mu.Unlock()
	back, working := b.repl.app.comesBack(), "" // what the goal is at, between two turns or while it is checked
	if at := b.repl.app.loopStatus.Load(); at != nil && b.repl.app.goalAtWork() {
		working = *at
	}
	switch {
	case back != "" && r.State == fleet.Failed:
		r.State, r.Waiting, r.Summary = fleet.Working, fleet.WaitProvider, b.line(back+": "+r.Summary)
		return r
	case r.State == fleet.Failed && working != "":
		r.State, r.Summary = fleet.Working, b.line(working+": "+r.Summary)
		return r
	case r.State != fleet.Completed && r.State != fleet.Idle:
		return r
	}
	goal, givenUp, stopped := b.repl.app.goalStands(since)
	if r.State == fleet.Idle {
		goal, givenUp = working, "" // the user has just stopped the turn, or given it more
	}
	stuck, doing := b.repl.app.stuckOn(), b.repl.app.goesOnBeside(goal, back, r.Summary)
	switch {
	case stuck != "" && doing != "": // else nobody would go on with that in the next process
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitBlocked, b.line(stuck)
	case stuck != "", givenUp != "":
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, b.line(cmp.Or(stuck, givenUp))
	case doing != "":
		r.State, r.Summary = fleet.Working, b.line(doing)
	case stopped != "":
		r.State, r.Summary = fleet.Idle, stopped
	case b.repl.app.swarm().finished(since) != "": // else only who opens it finds out
		r.Summary = b.line(b.repl.app.swarm().finished(since) + " · " + r.Summary)
	case b.repl.app.goalReached(since):
		r.Summary = b.line("goal reached · " + r.Summary)
	case b.repl.app.hasGoal(b.repl.active.currentID()): // the user has asked for something else since, and it is still there
		r.Summary = b.line("goal not reached · " + r.Summary)
	}
	return r
}

// teamsChanged publishes how the work beside the conversation stands. summary is
// how it ended, "" while it goes on.
func (b *bgSession) teamsChanged(summary string) {
	if b == nil || b.life.Err() != nil { // what waits while the process ends goes on in the next one
		return
	}
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	if summary != "" {
		b.ended.Summary = b.line(summary)
	}
	waits := b.open && !b.rested && !b.now.InTurn && !b.asking
	b.restedAt = time.Now()
	b.mu.Unlock()
	if waits { // or else the end of the turn publishes it
		b.tellBeside()
	}
}

// tellBeside publishes how the work beside the conversation stands between two turns, and reports
// whether that was news. The caller holds telling.
func (b *bgSession) tellBeside() (news bool) {
	b.keepTeams() // a team that the user has just paused must not go on with the next process
	b.mu.Lock()
	now, r := b.now, b.ended
	b.mu.Unlock()
	r.Usage = b.usage()
	if r = b.beside(r); r == now {
		return false
	}
	b.publish(r)
	return true
}

// stopWork ends work beside the conversation, as atWork lists it. A team waits for the user then.
func (b *bgSession) stopWork(ctx context.Context, work []string) {
	teams := b.repl.app.teamsAtWork(false)
	if err := b.repl.app.stopTeams(ctx); err != nil {
		b.log("stop the team", err)
	}
	for _, what := range work {
		if slices.Contains(teams, what) {
			continue
		}
		id, _, _ := strings.Cut(what, " ")
		if _, err := (appBackgroundAdapter{app: b.repl.app}).KillBackground(ctx, id); err != nil {
			b.log("stop "+id, err)
		}
	}
}

// stopResuming takes back the word to go on with a turn that was cut off or has moved here, when it
// has not begun yet.
func (b *bgSession) stopResuming() {
	if b == nil {
		return
	}
	for stopped := false; ; stopped = true { // a process that was ended before it began has left its own
		back, err := b.store.TakeBack(b.ctx, b.id, fleet.Message{Resume: true})
		if err != nil {
			b.log("stop the turn that was to go on", err)
		}
		if back {
			continue
		}
		if stopped {
			b.telling.Lock()
			defer b.telling.Unlock()
			b.rest(fleet.Report{State: fleet.Idle, Summary: "interrupted by you", Usage: b.usage()})
		}
		return
	}
}

// stopAgents ends the agents beside the conversation, which ask the model and cost money, and
// returns which. A command, such as a server, stays.
func (b *bgSession) stopAgents(ctx context.Context) string {
	if b == nil {
		return ""
	}
	agents, _ := b.repl.app.atWork()
	if len(agents) > 0 {
		b.stopWork(ctx, agents)
	}
	return strings.Join(agents, ", ")
}

// stopBeside ends what goes on beside the conversation, as the session has worked
// for as long as it may.
func (b *bgSession) stopBeside(ctx context.Context, work []string) {
	b.stopWork(ctx, work)
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	r, waits := b.ended, !b.now.InTurn && !b.asking
	b.mu.Unlock()
	if waits {
		r.State, r.Waiting, r.Summary, r.Usage = fleet.NeedsInput, fleet.WaitLimit, limitReached(errTimeLimit), b.usage()
		b.rest(r)
	}
}

// rest publishes how the session stands until its next turn.
func (b *bgSession) rest(r fleet.Report) {
	b.mu.Lock()
	b.ended = r
	b.mu.Unlock()
	b.publish(b.beside(r))
}

// limitWords begin what a session says that has used up what it may: others wait as it does.
const limitWords = "limit reached: "

func limitReached(err error) string {
	return limitWords + strings.TrimPrefix(err.Error(), llm.ErrSpendCap.Error()+": ") + "; in a terminal, /limits raises it"
}

const asksForPermission = "asks for permission: "

// onWait publishes what the agent waits for, and takes an answer to exactly that through the
// inbox.
func (b *bgSession) onWait(w ui.Wait) (<-chan ui.OutsideAnswer, func()) {
	b.telling.Lock()
	defer b.telling.Unlock()
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	page := w.Page
	b.mu.Lock()
	b.asking, b.under = true, b.now
	r := fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitPermission, InTurn: b.now.InTurn, Usage: b.now.Usage,
		Summary: asksForPermission + b.line(w.Title), AsksFor: id}
	b.mu.Unlock()
	if w.Ask != nil {
		r.Waiting, r.Summary = fleet.WaitQuestion, b.line(w.Ask.Questions[0].Question)
		page.Parts = b.cleanQuestions(*w.Ask)
		page = page.Signed()
		r.Question = registryQuestion(id, page.Parts)
	}
	page.ID = id
	b.showQuestion(page)
	b.publish(r)
	answers := make(chan ui.OutsideAnswer, 1)
	closed := make(chan struct{})
	var looking sync.WaitGroup
	var came *ui.OutsideAnswer
	looking.Go(func() {
		defer crash.Recover()
		came = b.awaitAnswer(page, answers, closed)
	})
	if r.InTurn {
		b.giveSlot() // others may work while the user thinks
	}
	return answers, func() {
		close(closed)
		looking.Wait()
		b.telling.Lock()
		defer b.telling.Unlock()
		b.mu.Lock()
		b.asking = false
		next := b.under
		b.mu.Unlock()
		b.showQuestion(struct{}{})
		b.publish(next)
		// From here on nobody can answer it.
		used := came != nil && len(answers) == 0
		if used && (w.Ask != nil || page.Says(came.Option)) {
			b.talk.answered(oneLine(b.clean.Clean(answeredWith(w.Title, page, *came))))
		}
		switch {
		case used && w.Ask == nil:
			b.write("note that the answer is used", func(ctx context.Context, session string) error { return b.store.SettleAnswer(ctx, session, id) })
		case !used && (w.Ask == nil || b.life.Err() == nil):
			// It came too late. Words are for the next process when this one ends; a yes is not.
			b.write("drop an answer that came too late", func(ctx context.Context, session string) error { return b.store.DropAnswer(ctx, session, id) })
		}
	}
}

// showQuestion tells the screens that watch the session what it asks, struct{}{} for nothing.
func (b *bgSession) showQuestion(v any) {
	if b.host != nil {
		b.host.Feed.SetAsks(v)
	}
}

// cleanQuestions are those of the agent as they are written down.
func (b *bgSession) cleanQuestions(p ui.AskPrompt) (out []ui.AskQuestion) {
	for _, q := range p.Questions {
		q.Header, q.Question, q.Options = b.clean.Clean(q.Header), b.clean.Clean(q.Question), slices.Clone(q.Options)
		for i, o := range q.Options {
			q.Options[i].Description = b.clean.Clean(o.Description)
		}
		out = append(out, q)
	}
	return out
}

func registryQuestion(id string, parts []ui.AskQuestion) *fleet.Question {
	q := &fleet.Question{ID: id}
	for _, part := range parts {
		out := fleet.QuestionPart{Header: part.Header, Text: part.Question, Multi: part.MultiSelect}
		for _, o := range part.Options {
			out.Options = append(out.Options, fleet.Option{Label: o.Label, Description: o.Description})
		}
		q.Parts = append(q.Parts, out)
	}
	return q
}

// awaitAnswer looks for an answer to q in the inbox until the question is closed, and
// returns it.
func (b *bgSession) awaitAnswer(q ui.PageQuestion, answers chan<- ui.OutsideAnswer, closed <-chan struct{}) (came *ui.OutsideAnswer) {
	tick := time.NewTicker(answerPoll)
	defer tick.Stop()
	for {
		select {
		case <-closed:
			return nil
		case <-tick.C:
		}
		text, ok, err := b.store.Answer(b.ctx, b.id, q.ID)
		if err == nil && ok {
			a, fits := answerFor(q, text)
			if over := time.Since(time.UnixMilli(a.Until)); over >= 0 && over < time.Minute {
				continue // kode web takes it back, unless it was killed
			}
			var m fleet.Message
			if fits {
				m, ok, err = b.store.Take(b.ctx, b.id, q.ID, b.savedRevision())
			}
			if fits && ok && m.Text != text { // that one was taken back, and another came
				a, fits = answerFor(q, m.Text)
			}
			if fits && ok {
				answers <- a
				return &a
			}
			if !fits {
				// It is for something else than what is asked, or too old, so it answers nothing.
				b.write("drop an answer that does not count", func(ctx context.Context, id string) error { return b.store.DropAnswer(ctx, id, q.ID) })
			}
		}
		if err != nil {
			b.log("take an answer", err)
		}
	}
}

// answerFor reads an answer to q. It has the digest of what was shown; only the view of the
// sessions, which shows the questions of the agent from the registry, sends the bare answers.
func answerFor(q ui.PageQuestion, text string) (a ui.OutsideAnswer, ok bool) {
	if len(q.Parts) > 0 && json.Unmarshal([]byte(text), &a.Answers) == nil {
		return a, true
	}
	a = ui.OutsideAnswer{}
	if json.Unmarshal([]byte(text), &a) != nil || a.Digest != q.Digest || a.Until > 0 && time.Now().UnixMilli() >= a.Until {
		return a, false
	}
	return a, len(a.Answers) == len(q.Parts)
}

func (b *bgSession) onAttached(by string) {
	b.mu.Lock()
	r, work := b.repl, b.away
	b.attached = true
	b.mu.Unlock()
	b.write("note the terminal", func(ctx context.Context, id string) error { return b.store.Attached(ctx, id, by) })
	if r == nil {
		return // it is not drawn yet
	}
	r.editor.Redraw()
	r.tui.askBackground()
	b.term.EndPaste()
	b.term.Nudge()
	if work.turns > 0 {
		recap := fmt.Sprintf("while no terminal had this open, for %s: %s, %d tool %s · /recap tells more · ← goes back", time.Since(work.since.Round(0)).Round(time.Second), // also while the computer slept
			turnsOf(work.turns, work.broke), work.calls, textutil.Plural(work.calls, "call", "calls"))
		go func() {
			defer crash.Recover()
			r.activity.Info(recap) // waits while a dialog is open, which nothing else may
		}()
	}
}

func (b *bgSession) onResized() {
	b.mu.Lock()
	r := b.repl
	b.mu.Unlock()
	if r != nil {
		r.editor.Resized()
		b.term.Nudge()
	}
}

func (b *bgSession) onDetached() {
	b.cameAlong.Store(false)
	b.write("note the terminal", func(ctx context.Context, id string) error { return b.store.Attached(ctx, id, "") })
	b.mu.Lock()
	b.attached, b.away, b.restedAt = false, awayWork{since: time.Now()}, time.Now()
	b.mu.Unlock()
}

// leaveKey is ← in the empty input box. Who has turned on remote control came here in the middle of
// their work, and may not know that this is a visit. Who has opened the session from the list does.
func (b *bgSession) leaveKey() string {
	if now := time.Now(); b.cameAlong.Load() && now.Sub(b.firstLeft) > leaveWindow {
		b.firstLeft = now
		return "← again leaves this session, which goes on in the background"
	}
	return b.leave()
}

// leave lets the attached terminal go. The session stays.
func (b *bgSession) leave() string {
	b.host.Detach("")
	return ""
}

// stays reports whether the session goes on although the user left it with
// /exit or ctrl+d: it lets them go, and out of the list that they came from too.
func (b *bgSession) stays(ctx context.Context) bool {
	if b == nil || ctx.Err() != nil {
		return false
	}
	b.host.Detach(leftKode)
	return true
}

// leaveWhenIdle ends the process of a session that has waited long enough for
// its user. It is started again for the next message.
func (b *bgSession) leaveWhenIdle(ctx context.Context) {
	defer crash.Recover()
	limit := b.cfg.IdleExit.Std()
	if limit <= 0 {
		return
	}
	tick := time.NewTicker(min(limit/4+time.Millisecond, time.Minute))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if b.hasRested(ctx, limit) {
			b.end(errIdle)
			return
		}
	}
}

// hasRested reports whether the session has waited for limit, and closes it to messages
// then. What it tells the registry is written first: a process that ended before that
// left a turn behind that seemed cut off.
func (b *bgSession) hasRested(ctx context.Context, limit time.Duration) bool {
	b.telling.Lock()
	defer b.telling.Unlock()
	b.mu.Lock()
	works := b.now.AtWork()
	rests := b.open && !b.remote.on() && !b.taking && b.answering == 0 && !b.now.InTurn && b.now.State != fleet.Queued && !b.asking && !b.attached && time.Since(b.restedAt) >= limit
	b.mu.Unlock()
	if !rests || len(b.repl.app.staysHere(false)) > 0 {
		return false
	}
	if works {
		if b.tellBeside() { // what was at work has ended just now, and teamsChanged is on its way
			return false
		}
		b.mu.Lock()
		stillAtWork := b.now.AtWork()
		b.mu.Unlock()
		if stillAtWork {
			return false
		}
	}
	if !b.told() {
		return false
	}
	ok, err := b.store.Rest(ctx, b.id)
	if err != nil {
		b.log("end while idle", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rested = ok
	return ok
}

// staysHere lists what runs in this process and could not go on in another one. When the session is
// moving its goal or its loop and its teams go along, see arrival, and what kode waits for does, see keep.
func (a *app) staysHere(moving bool) []string {
	tasks, commands := a.besideTurn()
	out := append(commands, tasks...)
	for _, status := range []*string{a.loopStatus.Load(), a.goesOn.Load(), a.looksAgain.Load()} {
		if status != nil && !moving {
			out = append(out, *status)
		}
	}
	if a.DAP != nil && a.DAP.Status().Active {
		out = append(out, "the debugger")
	}
	if !moving {
		out = append(out, a.teamsAtWork(false)...) // one without anything to do is there again in the next process
	}
	return slices.Clip(out)
}

// atWork lists the sub-agents and the shell commands that go on beside the
// conversation, each beginning with its id.
func (a *app) atWork() (tasks, commands []string) {
	tasks, commands = a.besideTurn()
	return append(tasks, a.teamsAtWork(false)...), commands
}

// besideTurn is what atWork has but for the teams.
func (a *app) besideTurn() (tasks, commands []string) {
	if a.Subagents != nil {
		for _, t := range a.Subagents.BackgroundTasks() {
			if t.Running {
				tasks = append(tasks, t.Name+" "+oneLine(t.Description))
			}
		}
	}
	if a.Tools != nil {
		for _, c := range a.Tools.ListBackground() {
			if c.Running {
				commands = append(commands, c.ID+" "+oneLine(c.Command))
			}
		}
	}
	return tasks, commands
}
