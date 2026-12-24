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
	errs  io.Writer       // the log of the process
	end   context.CancelCauseFunc
	ready chan struct{} // see wakeSource

	mu   sync.Mutex
	repl *repl
	open bool         // the session has its conversation
	wt   taskWorktree // where it works, zero in place
	free func()       // lets go of wt
	now  fleet.Report // what was published last
	// asking is set while a dialog is open, and under is what goes on behind it.
	asking   bool
	under    fleet.Report
	limits   fleet.Limits
	outcome  agent.TurnOutcome
	err      error
	needSlot bool // the session has to take a slot before it asks the model
	yields   bool // the turn ends before its next step
	attached bool
	away     awayWork
	restedAt time.Time // when it began to wait at the prompt
}

// awayWork is what happened while no terminal was attached.
type awayWork struct {
	since        time.Time
	turns, calls int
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
		id: row.ID, store: store, term: fleet.NewTerminal(), limits: row.Limits,
		ctx: context.WithoutCancel(ctx), errs: log, end: end, ready: make(chan struct{}, 1), free: func() {},
	}
	defer func() { b.free() }()
	b.now = fleet.Report{State: row.State, Waiting: row.Waiting, Summary: row.Summary, InTurn: row.InTurn, Usage: row.Usage}
	b.away.since = time.Now()
	b.restedAt = b.away.since
	defer b.term.Close()
	b.host, err = fleet.Listen(ctx, store.Dir(row.ID), b.term, fleet.HostEvents{
		Attached: b.onAttached, Resized: b.onResized, Detached: b.onDetached,
		Stop: func() { end(errStopped) }, Look: b.look, Yield: b.yield,
	})
	if err != nil {
		return err
	}
	defer b.host.Close()
	self, _ := procgroup.Inspect(os.Getpid()) // without it nobody sends this process a signal
	if err := store.Up(ctx, row.ID, fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: b.host.Path, Key: b.host.Key}); err != nil {
		return err
	}
	go b.host.Serve()

	opts, err := b.prepare(ctx, home, row)
	if err == nil {
		opts.SecretEnv = secretEnv
		go b.leaveWhenIdle(ctx)
		err = runApp(ctx, opts, b.term, b.term, log)
	}
	b.over(ctx, err)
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
	b.cfg, b.clean = a.Config.Agents, newEventScrubber(a.Config)
	if isolated {
		wt, err := a.sessionWorktree(ctx, row.ID)
		if err != nil {
			return opts, fmt.Errorf("make a worktree for the session: %w", err)
		}
		// Until the process ends, nothing else works in it or removes it.
		free, err := config.TryLockDir(wt.dir)
		if err != nil {
			return opts, fmt.Errorf("its worktree: %w", err)
		}
		b.wt, b.free = wt, free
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
	opts.Background, opts.WakeSources, opts.InterruptCh = b, []wakeSource{b}, b.term.Interrupts()
	opts.Terminal, opts.OutputTerminal = b.term, true
	b.look()
	return opts, nil
}

// over publishes how the session ended.
func (b *bgSession) over(ctx context.Context, err error) {
	why := context.Cause(ctx)
	b.mu.Lock()
	r := b.now
	b.mu.Unlock()
	switch {
	case errors.Is(why, errIdle), errors.Is(why, errYields):
		return // it is what it was, and goes on when it is needed
	case errors.Is(why, errStopped):
		r.State, r.Summary = fleet.Stopped, "stopped by you"
	case why != nil && r.InTurn:
		r.State, r.Summary = fleet.Stopped, "its process was ended in the middle of a turn"
	case err != nil && why == nil:
		r.State, r.Summary = fleet.Failed, b.line(err.Error())
	default:
		return
	}
	r.InTurn, r.Waiting, r.Question = false, "", nil
	b.publish(r)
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
	b.mu.Lock()
	b.open = true
	limits, last := b.limits, b.now
	b.mu.Unlock()
	u := last.Usage
	r.app.LLMRouter.CountFrom(llm.UsageSummary{Turns: u.Steps, InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens,
		OutputTokens: u.OutputTokens, TotalCostUSD: u.CostUSD, HasCostUSD: u.HasCost})
	if err := b.apply(limits); err != nil {
		r.renderer.Warn(err.Error())
	}
	waiting, err := b.store.Waiting(b.ctx, b.id)
	if err == nil && waiting == 0 && last.InTurn {
		last.State, last.Waiting, last.InTurn = fleet.Stopped, "", false
		last.Summary = "its turn was cut short; a message goes on from there"
		b.publish(last)
	}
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
	}
	return "limits: " + limitsText(limits) + "\n/limits steps=80 cost=2 time=30m changes them, and 0 takes one away", nil
}

// yield ends the process for another one: at once at the prompt, and in a turn
// before the next step.
func (b *bgSession) yield() {
	b.mu.Lock()
	b.yields = true
	inTurn := b.now.InTurn
	b.mu.Unlock()
	if !inTurn {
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

// Ready and Take make the inbox a source of lines for the prompt.
func (b *bgSession) Ready() <-chan struct{} { return b.ready }

func (b *bgSession) look() {
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

func (b *bgSession) Take() (sentLine, bool) {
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
			return sentLine{text: lateAnswer(m.Text)}, true
		case !m.Resume:
			return sentLine{text: m.Text, images: m.Images}, true
		case b.repl.session.InTurn():
			return sentLine{resume: true}, true
		}
		b.settle() // there is no turn to go on with
	}
}

// lateAnswer words the answer to a question that was asked in a turn which is
// over, for a model that may not know the question any more.
func lateAnswer(encoded string) string {
	var answers []ui.AskAnswer
	if json.Unmarshal([]byte(encoded), &answers) != nil {
		return encoded
	}
	var parts []string
	for _, a := range answers {
		parts = append(parts, fmt.Sprintf("You asked: %s\nMy answer: %s", a.Question, cmp.Or(a.Custom, strings.Join(a.Selected, ", "))))
	}
	return strings.Join(parts, "\n\n")
}

func (b *bgSession) savedRevision() int64 {
	b.repl.active.mu.Lock()
	defer b.repl.active.mu.Unlock()
	return b.repl.active.revision
}

func (b *bgSession) settle() { b.write("settle messages", b.store.Settle) }

// atPrompt is called before the session reads its next line, so everything it
// was sent before is dealt with.
func (b *bgSession) atPrompt(ctx context.Context) {
	if b == nil || ctx.Err() != nil {
		return
	}
	b.settle()
	b.mu.Lock()
	b.restedAt = time.Now()
	b.mu.Unlock()
	b.noteChanges()
}

// noteChanges keeps the registry up to date with what commands can change.
func (b *bgSession) noteChanges() {
	a, main := b.repl.app, b.repl.app.LLMRouter.ModelsSnapshot().Main
	b.write("note settings", func(ctx context.Context, id string) error {
		return errors.Join(
			b.store.SetSettings(ctx, id, main.Provider, main.Model, main.ReasoningEffort, string(a.Authorizer.Mode())),
			b.store.SetTranscript(ctx, id, b.repl.active.currentID()))
	})
}

// write changes the registry, also while the session ends.
func (b *bgSession) write(what string, do func(ctx context.Context, id string) error) {
	ctx, cancel := context.WithTimeout(b.ctx, registryTimeout)
	defer cancel()
	if err := do(ctx, b.id); err != nil {
		b.log(what, err)
	}
}

func (b *bgSession) log(what string, err error) {
	_, _ = fmt.Fprintf(b.errs, "%s %s: %s\n", time.Now().Format(time.DateTime), what, b.line(err.Error()))
}

func (b *bgSession) publish(r fleet.Report) {
	b.mu.Lock()
	b.now = r
	b.mu.Unlock()
	b.write("publish", func(ctx context.Context, id string) error { return b.store.Publish(ctx, id, r) })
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
	go b.limitTime(ctx, cancel)
	b.mu.Lock()
	b.away.turns++
	b.mu.Unlock()

	startTool := hooks.OnToolStart
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		b.mu.Lock()
		b.away.calls++
		b.mu.Unlock()
		b.working(fleet.Working, ui.ToolSummary(cmp.Or(ev.Summary, ev.ToolName)))
		startTool(ev)
	}
	hooks.BeforeStep = func() bool {
		b.repl.active.saveBestEffort(ctx, b.repl.app, b.repl.session)
		b.settle()
		b.takeSlot(ctx)
		if b.isYielding() {
			b.end(errYields)
			return true
		}
		b.working(fleet.Working, "")
		return false
	}
	b.mu.Lock()
	b.needSlot = true
	b.mu.Unlock()
	out, err := loop.RunTurnWithImages(ctx, prompt, images, hooks)
	if err != nil && errors.Is(context.Cause(ctx), errTimeLimit) {
		err = errTimeLimit
	}
	b.write("give the slot back", b.store.GiveSlot)
	b.mu.Lock()
	b.outcome, b.err = out, err
	b.mu.Unlock()
	return out, err
}

// takeSlot waits until the session may ask the model, or the turn ends.
func (b *bgSession) takeSlot(ctx context.Context) {
	b.mu.Lock()
	need := b.needSlot
	b.mu.Unlock()
	if !need {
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
			b.needSlot = false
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

// working publishes what the turn does; without doing it still does the same.
func (b *bgSession) working(state fleet.State, doing string) {
	b.mu.Lock()
	last := b.now
	if b.asking {
		last = b.under
	}
	if doing = b.line(doing); doing == "" {
		doing = last.Summary
		if last.State != fleet.Working {
			doing = "Thinking"
		}
	}
	r := fleet.Report{State: state, InTurn: true, Summary: doing, Usage: b.usage()}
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

// limitTime ends the turn once it has worked for as long as it may. The time it
// waits for a slot or for the user does not count, and neither does sleep.
func (b *bgSession) limitTime(ctx context.Context, cancel context.CancelCauseFunc) {
	defer crash.Recover()
	const every = time.Second
	tick := time.NewTicker(every)
	defer tick.Stop()
	for worked := time.Duration(0); ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.mu.Lock()
		if b.now.State == fleet.Working {
			worked += every
		}
		over := b.limits.Time > 0 && worked >= b.limits.Time
		b.mu.Unlock()
		if over {
			cancel(errTimeLimit)
			return
		}
	}
}

// turnOver publishes how a turn ended, once it is saved.
func (b *bgSession) turnOver(ctx context.Context) {
	if b == nil {
		return
	}
	b.mu.Lock()
	out, err := b.outcome, b.err
	limits := b.limits
	b.mu.Unlock()
	r := fleet.Report{State: fleet.Completed, Usage: b.usage(), Result: b.clean.CleanModelText(out.FinalMessage.Content)}
	if len(r.Result) > maxResultBytes {
		r.Result = textutil.TruncateUTF8(r.Result, maxResultBytes) + "…"
	}
	r.Summary = b.line(ui.PlainMarkdownLine(out.FinalMessage.Content))
	switch {
	case ctx.Err() != nil: // over() says why
		return
	case errors.Is(err, llm.ErrSpendCap), errors.Is(err, errTimeLimit):
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, limitReached(err)
	case errors.Is(err, context.Canceled), errors.Is(err, ui.ErrInputInterrupted), out.StoppedByUser:
		r.State, r.Summary = fleet.Idle, "interrupted by you"
	case err != nil:
		r.State, r.Summary = fleet.Failed, b.line(err.Error())
	case out.Incomplete && limits.Steps > 0 && out.Steps >= limits.Steps:
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, limitReached(fmt.Errorf("the turn made %d steps", out.Steps))
	case out.Incomplete:
		r.State, r.Waiting, r.Summary = fleet.NeedsInput, fleet.WaitLimit, b.line(strings.Trim(out.Notice, "[]"))
	}
	b.publish(r)
	b.tellPlace(ctx)
}

func limitReached(err error) string {
	return "limit reached: " + strings.TrimPrefix(err.Error(), llm.ErrSpendCap.Error()+": ") + "; /limits raises it"
}

// tellPlace says after a turn where the changes of the session are.
func (b *bgSession) tellPlace(ctx context.Context) {
	wt := b.wt
	if wt.dir == "" {
		return
	}
	branch, open, commits, err := b.repl.app.changesIn(ctx, wt)
	if err != nil {
		b.log("look at the worktree", err)
		return
	}
	b.write("note the branch", func(ctx context.Context, id string) error {
		return b.store.SetPlace(ctx, id, b.repl.app.Workspace.CWD, wt.dir, branch)
	})
	if open+commits == 0 {
		return
	}
	b.repl.activity.Info(fmt.Sprintf("its changes are on branch %s in %s: %d uncommitted %s, %d %s on no other branch · /diff shows them, and /worktrees in the repository applies them",
		termSafe(branch), ui.ShortenPath(wt.dir, b.repl.app.Workspace.UserHomeDir, 0), open, plural(open, "file", "files"), commits, plural(commits, "commit", "commits")))
}

// onWait publishes what the agent waits for. An answer to its questions may come
// through the inbox.
func (b *bgSession) onWait(w ui.Wait) (<-chan ui.AskResult, func()) {
	b.mu.Lock()
	b.asking, b.under = true, b.now
	r := fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitPermission, InTurn: b.now.InTurn, Usage: b.now.Usage,
		Summary: "asks for permission: " + b.line(w.Title)}
	// Others may work while the user thinks.
	b.needSlot = b.needSlot || r.InTurn
	b.mu.Unlock()
	answers := make(chan ui.AskResult, 1)
	closed := make(chan struct{})
	if w.Ask != nil {
		r.Waiting, r.Summary = fleet.WaitQuestion, b.line(w.Ask.Questions[0].Question)
		r.Question = b.question(*w.Ask)
		go b.awaitAnswer(r.Question.ID, answers, closed)
	}
	b.publish(r)
	if r.InTurn {
		b.write("give the slot back", b.store.GiveSlot)
	}
	return answers, func() {
		close(closed)
		b.mu.Lock()
		b.asking = false
		next := b.under
		b.mu.Unlock()
		b.publish(next)
	}
}

func (b *bgSession) question(p ui.AskPrompt) *fleet.Question {
	q := &fleet.Question{ID: strconv.FormatInt(time.Now().UnixNano(), 36)}
	for _, part := range p.Questions {
		out := fleet.QuestionPart{Header: b.clean.Clean(part.Header), Text: b.clean.Clean(part.Question), Multi: part.MultiSelect}
		for _, o := range part.Options {
			out.Options = append(out.Options, fleet.Option{Label: o.Label, Description: b.clean.Clean(o.Description)})
		}
		q.Parts = append(q.Parts, out)
	}
	return q
}

func (b *bgSession) awaitAnswer(questionID string, answers chan<- ui.AskResult, closed <-chan struct{}) {
	defer crash.Recover()
	tick := time.NewTicker(answerPoll)
	defer tick.Stop()
	for {
		select {
		case <-closed:
			return
		case <-tick.C:
		}
		m, ok, err := b.store.Take(b.ctx, b.id, questionID, b.savedRevision())
		if err != nil {
			b.log("take an answer", err)
			return
		}
		if !ok {
			continue
		}
		var res ui.AskResult
		if json.Unmarshal([]byte(m.Text), &res.Answers) == nil {
			answers <- res
		}
		return
	}
}

func (b *bgSession) onAttached(by string) {
	b.write("note the terminal", func(ctx context.Context, id string) error { return b.store.Attached(ctx, id, by) })
	b.mu.Lock()
	r, work := b.repl, b.away
	b.attached = true
	b.mu.Unlock()
	if r == nil {
		return // it is not drawn yet
	}
	r.editor.Redraw()
	b.term.Nudge()
	if work.turns > 0 {
		recap := fmt.Sprintf("while you were away, for %s: %d %s, %d tool %s · ← goes back", time.Since(work.since).Round(time.Second),
			work.turns, plural(work.turns, "turn", "turns"), work.calls, plural(work.calls, "call", "calls"))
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
	b.write("note the terminal", func(ctx context.Context, id string) error { return b.store.Attached(ctx, id, "") })
	b.mu.Lock()
	b.attached, b.away, b.restedAt = false, awayWork{since: time.Now()}, time.Now()
	b.mu.Unlock()
}

// leave lets the attached terminal go. The session stays.
func (b *bgSession) leave() string {
	b.host.Detach("")
	return ""
}

// stays reports whether the session goes on although the user left it with
// /exit or ctrl+d: it lets them go.
func (b *bgSession) stays(ctx context.Context) bool {
	if b == nil || ctx.Err() != nil {
		return false
	}
	b.leave()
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
		b.mu.Lock()
		rests := b.open && !b.now.InTurn && !b.asking && !b.attached && time.Since(b.restedAt) >= limit
		b.mu.Unlock()
		if !rests || len(b.repl.app.staysHere()) > 0 {
			continue
		}
		ok, err := b.store.Rest(ctx, b.id)
		if err != nil {
			b.log("end while idle", err)
		}
		if ok {
			b.end(errIdle)
			return
		}
	}
}

// staysHere lists what runs in this process and could not go on in another one.
func (a *app) staysHere() []string {
	var out []string
	if a.Tools != nil && a.Subagents != nil {
		for _, p := range (appBackgroundAdapter{app: a}).ListBackground() {
			if p.Running {
				out = append(out, p.ID+" "+oneLine(p.Command))
			}
		}
	}
	if loop := a.loopStatus.Load(); loop != nil {
		out = append(out, *loop)
	}
	if a.DAP != nil && a.DAP.Status().Active {
		out = append(out, "the debugger")
	}
	return slices.Clip(out)
}
