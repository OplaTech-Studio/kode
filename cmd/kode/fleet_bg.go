package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// leaveWindow is how long a second ← moves the session to the background.
	leaveWindow   = 3 * time.Second
	fleetCountGap = 2 * time.Second
)

// afterwards is what kode does once an interactive session is over.
type afterwards struct {
	// view opens the list of background sessions, with session highlighted. When
	// the user leaves the list, they are back in session.
	view    bool
	session string
	attach  string // the background session to open, "" for none
	list    bool   // the list is where the user goes back to from attach
}

// runTurn has the model answer prompt. An empty one goes on with the turn that
// the conversation ends in.
func (a *app) runTurn(ctx context.Context, loop *agent.Loop, prompt string, images []llm.Image, hooks agent.TurnHooks) (agent.TurnOutcome, error) {
	if m, back := a.LLMRouter.ComeBack(); back {
		a.tells(m.Model+" is asked again", "")
	}
	if a.background != nil {
		return a.background.runTurn(ctx, loop, prompt, images, hooks)
	}
	if save := hooks.BeforeStep; a.handOver != nil {
		hooks.BeforeStep = func() bool { return save != nil && save() || a.handOver() }
	}
	return loop.RunTurnWithImages(ctx, prompt, images, hooks)
}

// mover moves the session of the REPL to the background.
type mover struct {
	repl  *repl
	ready chan struct{} // see wakeSource
	// firstLeft is when ← was pressed once. The input box calls leaveKey with its
	// lock held, so that is one call at a time.
	firstLeft time.Time
	asked     atomic.Bool // ← was pressed twice
	moving    atomic.Bool // what is typed now goes along, and stops nothing here

	cut    bool   // the turn was ended between two steps for this
	behind string // a command that the session gets once that turn is over there
	moved  bool   // the session is over here
	id     string // of the background session, "" when there was nothing to move
}

// leaveKey is ← in the empty input box.
func (m *mover) leaveKey() string {
	now := m.repl.now()
	if now.Sub(m.firstLeft) > leaveWindow {
		m.firstLeft = now
		return "← again moves this session to the background and lists them all"
	}
	m.asked.Store(true)
	select {
	case m.ready <- struct{}{}:
	default:
	}
	return "moving to the background after this step"
}

func (m *mover) Ready() <-chan struct{} { return m.ready }

func (m *mover) Take() (sentLine, bool) {
	if !m.asked.Swap(false) {
		return sentLine{}, false
	}
	m.repl.opts.after.view = true
	return sentLine{text: "/bg"}, true
}

// handOver ends the running turn between two steps when the user wants to move
// the session. /bg is the next line then.
func (m *mover) handOver() bool {
	m.cut = m.asked.Load() || m.repl.editor.Queued(isBackgroundCommand)
	return m.cut
}

func isBackgroundCommand(line string) bool {
	name, _, ok := slash.ParseSlash(line)
	return ok && (name == "bg" || name == "background") || slash.IsRemoteControl(line)
}

// command is /bg: the session goes on in a process of its own, from where it is,
// and this one ends. With an instruction it gets that first.
func (m *mover) command(ctx context.Context, instruction string) (string, error) {
	r := m.repl
	switch {
	case !r.tty.IsTerminal():
		return "", errors.New("/bg needs a terminal; kode --bg starts a session from a script")
	case instruction == "" && r.editor.Queued(slash.IsRemoteControl): // the user wants both by now
		return m.remoteControl(ctx, "")
	case len(r.session.History()) == 0 && instruction == "":
		if !r.opts.after.view {
			return "", errors.New("there is nothing to move yet; /bg <task> starts with one")
		}
		// The list would ask, and a no there ends kode.
		if err := m.trust(ctx); err != nil {
			return "", notMoved(err, "/bg")
		}
		m.moved = true
		return "", nil
	}
	if ok, err := m.leavesBehind(ctx, "Move to the background"); err != nil || !ok {
		return "not moved", err
	}
	id, err := m.move(ctx, instruction)
	if err != nil {
		return "", notMoved(err, "/bg")
	}
	m.moved, m.id, r.opts.after.session = true, id, id
	if err := m.sendUnsent(ctx, id); err != nil {
		return "", fmt.Errorf("%s goes on in the background, without the messages that waited: %w", id, err)
	}
	return "goes on in the background as " + id + " · kode agents lists every one", nil // printResumeHint says how to open it
}

// sendUnsent gives the session what the user has sent during the turn and the turn has not taken.
func (m *mover) sendUnsent(ctx context.Context, id string) (err error) {
	s := newSupervisor(m.repl.app.Workspace.HomeDir)
	defer s.Close()
	ctx = context.WithoutCancel(ctx) // the session has moved
	waiting, _ := m.repl.editor.Unsent()
	if m.behind != "" {
		waiting = slices.Insert(waiting, 0, ui.Unsent{Text: m.behind})
	}
	for _, u := range waiting {
		if isBackgroundCommand(u.Text) && !slash.IsRemoteControl(u.Text) { // what comes with the second one
			_, u.Text, _ = textutil.SplitCommand(u.Text)
		}
		switch {
		case u.Text == "", slash.IsRemoteControl(u.Text) && m.repl.opts.Remote: // typed twice
		case slash.IsRemoteControl(u.Text):
			err = errors.Join(err, errors.New(oneLine(u.Text)+" has not run"))
		case strings.HasPrefix(u.Text, ui.BashPrefix): // nobody but the user at a terminal runs one
			err = errors.Join(err, errors.New(oneLine(u.Text)+" has not run"))
		default:
			err = errors.Join(err, s.store.Send(ctx, id, fleet.Message{Text: u.Text, Images: u.Images}))
		}
	}
	if row, lost := s.store.Find(ctx, id); len(waiting) > 0 && lost == nil && row.Alive {
		_ = fleet.AskToLook(ctx, row) // it may have read its inbox before; one that only starts reads it then
	}
	return err
}

// leavesBehind asks about what cannot move along, if there is anything.
func (m *mover) leavesBehind(ctx context.Context, title string) (ok bool, err error) {
	stays := m.repl.app.staysHere(true)
	if len(stays) > 0 {
		ok, err = m.repl.prompter.ConfirmList(ctx, title, "Stop "+textutil.Plural(len(stays), "it", "them")+" and move the session?", stays,
			textutil.Plural(len(stays), "It cannot", "They cannot")+" move along.")
		if err != nil || !ok {
			return ok, err
		}
	}
	if run := m.repl.app.teamwork().footer(); run != "" {
		return m.repl.prompter.ConfirmList(ctx, title, "Move it with the session?", []string{run},
			"It goes on there. What its agents have not handed in yet is done again.")
	}
	return true, nil
}

// notMoved is err in the words for the person who has typed command.
func notMoved(err error, command string) error {
	if errors.Is(err, notTrustedError{}) {
		return errors.New("the session stays here: to go on without this terminal it needs your trust in this folder · " + command + " asks again")
	}
	if mode, ok := errors.AsType[notConfirmedError](err); ok {
		return fmt.Errorf("the session stays here, as you did not let it work alone in %s mode · %s asks again", string(mode), command)
	}
	return fmt.Errorf("not moved: %w", err)
}

// notConfirmedError is the no of the user to a mode, which it names, that asks nobody.
type notConfirmedError string

func (mode notConfirmedError) Error() string {
	return "not started: " + string(mode) + " mode was not confirmed"
}

// trust asks whether background sessions may work in this folder, once.
func (m *mover) trust(ctx context.Context) error {
	s := newSupervisor(m.repl.app.Workspace.HomeDir)
	defer s.Close()
	s.confirm, s.confirmRisk = m.repl.prompter.ConfirmStart, m.repl.prompter.ConfirmRisk
	return s.trust(ctx, m.repl.app)
}

// agree asks what the user has to agree to before the session works where nobody watches: once about the
// folder and auto mode, and not again about that mode when this session had it there before, as opening it
// from the list would go on in it too. What is left to ask about the mode newRow asks. The options are
// those that it takes.
func (m *mover) agree(ctx context.Context, s *supervisor) (opts cliOptions, err error) {
	r, mode := m.repl, m.repl.app.Authorizer.Mode()
	opts = r.opts
	old, ok, err := s.store.OfTranscript(ctx, r.active.currentID())
	if err != nil {
		return opts, err
	}
	if ok && mode == agent.ModeAuto && old.Unwatched && launchOf(old).Mode == mode {
		opts.PermissionMode = string(mode)
	}
	s.goesOn = true
	trusted, err := config.IsWorkspaceTrusted(r.app.Workspace)
	if err != nil {
		return opts, err
	}
	if trusted || mode != agent.ModeAuto || opts.PermissionMode == string(mode) {
		return opts, s.trust(ctx, r.app)
	}
	yes, err := s.confirm(ctx, "Auto mode in the background, in "+ui.ShortenPath(r.app.Workspace.ProjectRoot, r.app.Workspace.UserHomeDir, 0),
		"Do you trust the files in this folder, and let the session work in it without asking you?", s.withNo(autoUnseen, steeredByFiles)...)
	if err != nil {
		return opts, err
	}
	if !yes {
		return opts, notTrustedError{refused: true}
	}
	opts.PermissionMode = string(mode)
	return opts, config.SaveWorkspaceTrust(r.app.Workspace)
}

func (m *mover) move(ctx context.Context, instruction string) (id string, err error) {
	r, undo := m.repl, context.WithoutCancel(ctx)                // ctrl+c ends the move, and what puts all back has to run
	if m.behind = ""; m.cut && textutil.IsCommand(instruction) { // it begins no turn in place of the one that was cut
		instruction, m.behind = "", instruction
	}
	m.moving.Store(true)
	s := newSupervisor(r.app.Workspace.HomeDir)
	defer s.Close()
	s.confirm, s.confirmRisk = r.prompter.ConfirmStart, r.prompter.ConfirmRisk
	if r.opts.LaunchSession != nil {
		s.launch = r.opts.LaunchSession
	}
	if len(r.session.History()) > 0 {
		if !r.session.InTurn() {
			r.tellOfFiles(ctx, "") // the process that goes on takes the files as they are now
		}
		if err := r.active.save(ctx, r.app, r.session); err != nil {
			return "", err
		}
	}
	opts, err := m.agree(ctx, s)
	if err != nil {
		return "", err
	}
	teams := r.app.teamsThatMove()
	_, draft := r.editor.Unsent()
	if now := (arrival{Draft: draft, Goal: r.goal.goal != "", Loop: r.loopCmd.prompt != "", Begins: m.message(instruction) != nil && !textutil.IsCommand(instruction), movingTeams: teams}); r.opts.Remote || draft.Text != "" || now.Goal || now.Loop || teams != (movingTeams{}) {
		opts.Arrives = &now
	}
	if r.goal.goal != "" {
		r.goal.save("")
	} else {
		r.app.stopGoal(r.active.currentID()) // one from before that the user has left alone
	}
	if r.loopCmd.prompt == "" {
		r.app.leaveLoop(r.active.currentID())
	}
	row, err := s.newRow(ctx, r.app, opts)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.app.takeTeams(undo, teams))
		}
	}()
	if err := r.app.letTeamsGo(); err != nil { // behind the last question, which may stand there for long
		return "", err
	}
	r.active.mu.Lock()
	row.SessionID, row.Name = r.active.id, r.active.name
	r.active.mu.Unlock()
	clean := r.app.scrubber()
	row.State = fleet.Idle
	if hist := r.session.History(); len(hist) > 0 && !r.session.InTurn() {
		row.State, row.Summary = fleet.Completed, firstLineSummary(clean.CleanModelText(ui.PlainMarkdownLine(hist[len(hist)-1].Content)), 300)
	}
	first := m.message(instruction)
	switch { // where its process ends before it has begun, this is what the next one goes on for
	case first != nil:
		row.State, row.Summary = fleet.Queued, "starts"
	case r.goal.goal != "", teams != (movingTeams{}), r.app.comesBack() != "":
		row.State, row.Summary = fleet.Working, "starts"
	}
	if old, ok, err := s.store.OfTranscript(ctx, row.SessionID); err != nil {
		return "", err
	} else if ok {
		return old.ID, m.again(ctx, s, old, row, instruction)
	}
	title := instruction
	if turns := extractHistoryTurns(r.session.History()); len(turns) > 0 {
		title = turns[0].typed
	}
	title = clean.Clean(title)
	if row.Name == "" {
		row.Name = s.nameFor(ctx, title, row.ID)
	}
	row.Prompt, row.CWD = firstLineSummary(title, 200), row.Origin
	row.Limits = toFleetLimits(r.app.Config.Agents.Limits)
	if r.opts.MaxSteps > 0 {
		row.Limits.Steps = r.opts.MaxSteps
	}
	if r.opts.MaxBudgetUSD > 0 {
		row.Limits.CostUSD = r.opts.MaxBudgetUSD
	}
	row.Usage = addUsage(fleet.Usage{}, r.active.spentHere(r.app.LLMRouter))
	return row.ID, s.add(ctx, row, first)
}

func addUsage(base fleet.Usage, add llm.UsageSummary) fleet.Usage {
	base.Steps += add.Turns
	base.InputTokens += add.InputTokens
	base.CachedInputTokens += add.CachedInputTokens
	base.OutputTokens += add.OutputTokens
	base.CostUSD += add.TotalCostUSD
	base.HasCost = base.HasCost || add.HasCostUSD
	return base
}

func tighterLimit[T ~int | ~float64](a, b T) T {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	}
	return min(a, b)
}

func tightenLimits(base fleet.Limits, maxSteps int, maxBudgetUSD float64) fleet.Limits {
	base.Steps = tighterLimit(base.Steps, maxSteps)
	base.CostUSD = tighterLimit(base.CostUSD, maxBudgetUSD)
	return base
}

// again moves to old, which the session was in the background before, as row. How it stood there is
// long over.
func (m *mover) again(ctx context.Context, s *supervisor, old, row fleet.Session, instruction string) error {
	usage := addUsage(old.Usage, m.repl.active.spentHere(m.repl.app.LLMRouter))
	limits := tightenLimits(old.Limits, m.repl.opts.MaxSteps, m.repl.opts.MaxBudgetUSD)
	if err := errors.Join(s.store.SetLaunch(ctx, old.ID, row.Launch, row.Unwatched),
		s.store.SetSettings(ctx, old.ID, row.Provider, row.Model, row.Effort, row.Mode),
		s.store.SetLimits(ctx, old.ID, limits),
		s.store.Publish(ctx, old.ID, fleet.Report{State: row.State, Summary: row.Summary, Usage: usage})); err != nil {
		return err
	}
	err := m.goOn(ctx, s, old, instruction)
	if err != nil { // or the next start of it would do what has failed here
		undo := context.WithoutCancel(ctx)
		err = errors.Join(err, s.store.SetLaunch(undo, old.ID, old.Launch, old.Unwatched),
			s.store.SetSettings(undo, old.ID, old.Provider, old.Model, old.Effort, old.Mode),
			s.store.SetLimits(undo, old.ID, old.Limits),
			s.store.Publish(undo, old.ID, fleet.Report{State: old.State, Summary: old.Summary, Usage: old.Usage}))
	}
	return err
}

// message is what the session begins with in the background, nil for nothing.
func (m *mover) message(instruction string) *fleet.Message {
	switch {
	case instruction != "":
		return &fleet.Message{Text: instruction, Images: m.repl.loopCmd.lineImages}
	case m.cut:
		return &fleet.Message{Resume: true}
	}
	return nil
}

// goOn starts a session again that was in the background before. When that fails,
// everything is as it was.
func (m *mover) goOn(ctx context.Context, s *supervisor, row fleet.Session, instruction string) error {
	first := m.message(instruction)
	if first != nil {
		if err := s.store.Send(ctx, row.ID, *first); err != nil {
			return err
		}
	}
	m.repl.app.releaseTranscript()
	err := s.launch(ctx, row)
	if err != nil {
		undo := context.WithoutCancel(ctx)
		err = errors.Join(err, m.repl.app.holdTranscript(undo, row.SessionID))
		if first != nil {
			_, notBack := s.store.TakeBack(undo, row.ID, *first)
			err = errors.Join(err, notBack)
		}
	}
	return err
}

// stayed goes on with a turn that was cut for a move that did not happen.
func (m *mover) stayed(ctx context.Context) {
	cut := m.cut
	if cut {
		m.repl.runGoesOn()
	}
	m.moving.Store(false)
	m.cut, m.repl.opts.after.view = false, false
	if cut && m.repl.session.InTurn() && !m.repl.editor.Queued(m.repl.stopsWork) {
		m.repl.turn(ctx, "", sentLine{})
	}
}

// countWaiting keeps the number of background sessions that wait for the user in
// the footer.
func (a *app) countWaiting(ctx context.Context) {
	defer crash.Recover()
	tick := time.NewTicker(fleetCountGap)
	defer tick.Stop()
	for {
		n := int32(0)
		if !a.fleet.Empty() {
			rows, err := a.fleet.List(ctx)
			if err != nil {
				return // the footer is the last place to tell it
			}
			for _, row := range rows {
				if row.State == fleet.NeedsInput && row.ID != a.ownFleetID() {
					n++
				}
			}
		}
		if a.agentsWaiting.Swap(n) != n && a.footerChanged != nil {
			a.footerChanged()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *app) waitingDetail() string {
	n := a.agentsWaiting.Load()
	if n == 0 {
		return ""
	}
	return "← " + countStates(slices.Repeat([]fleet.State{fleet.NeedsInput}, int(n)), "")
}
