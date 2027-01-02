package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const exitHint = "press ctrl+c again to exit (or type /quit)"

func runInteractiveREPL(
	ctx context.Context,
	instance *app,
	renderer *ui.Renderer,
	styles ui.Styles,
	stdin io.Reader,
	stdout io.Writer,
	opts cliOptions,
) error {
	pressed := new(atomic.Bool)
	ctx = llm.WithQuotaWait(context.WithValue(ctx, interruptNote{}, pressed), instance.autoMode)
	r := newREPL(ctx, instance, renderer, styles, stdin, stdout, opts, pressed)
	asksBypass := r.holdBypass()

	crash.SetHook(r.restoreTerminal)
	defer crash.SetHook(nil)
	defer crash.Recover()
	defer r.printResumeHint()
	r.openPrompts()
	defer r.startFullscreen(ctx)()
	if ok, err := r.setUpFirst(ctx); !ok {
		return err
	}
	r.greet()
	instance.checkStorage(ctx)
	defer func() {
		instance.leaveConversation(ctx)
		instance.teamwork().leave()
		if opts.Background.userStopped() && r.active != nil {
			instance.stopKept(r.active.currentID())
		}
	}()
	if err := r.openSession(ctx); err != nil || r.mover.moved {
		return err
	}
	if asksBypass {
		if err := r.startBypassed(ctx); err != nil {
			return err
		}
	}
	instance.startStayingAwake(ctx)

	// Every block the loop prints ends with one blank line, so the input box
	// and the next block always sit one blank line below it. The banner
	// (and a restored transcript) end the same way.
	r.renderer.BlankLine()
	if r.tty.IsTerminal() {
		instance.Files.WarmAsync()
		if r.opts.Arrives == nil || r.opts.Arrives.Teamwork == "" { // that one goes on by itself
			instance.teamwork().mention()
		}
		instance.mentionSessions(ctx)
	}
	return r.run(ctx)
}

// nobodyTyped ends a message that starts a turn without the user. All of it is in English,
// and the last language that the model has read is the one that it writes in.
const nobodyTyped = "Nobody typed this message. Write to the user in the language of their own messages, not in that of these lines."

// typedByNobody is its end as the model gets it.
var typedByNobody = "\n\n" + ui.ContextBlock("from_kode", nobodyTyped)

// betweenLines is what is due once a line was dealt with and before the next one.
func (r *repl) betweenLines(ctx context.Context) {
	r.editor.PausePump()
	switch pressed, late := r.loopCmd.lineDone(); {
	case late:
		r.stopsWaiting()
	case pressed:
		r.goal.turnFailed(context.Canceled)
	}
	if r.goal.goal != "" {
		r.goal.movedOn() // the line may have been /clear or /resume
	}
	r.held.run(ctx)
	r.opts.Background.atPrompt(ctx)
	if id, saved := r.active.savedID(); saved {
		if r.opts.Background == nil && r.app.markOpen(id) {
			r.openElsewhere = id
			r.renderer.Warn("this conversation was open in another terminal: what you say here goes into a copy of it, which /resume lists as \"" + forkPrefix + "…\"")
			r.renderer.BlankLine()
		}
		if r.openElsewhere != id { // else the other one wakes
			r.app.later.takeUp(ctx, id)
			r.goOn.takeUp(id, r.opts.Background != nil)
		}
	}
}

// leaveToOther goes on in a copy of the conversation that another terminal has open, as
// two that write to one would each take it from the other.
func (r *repl) leaveToOther(ctx context.Context) {
	id := r.openElsewhere
	r.openElsewhere = ""
	if id == "" || id != r.active.currentID() {
		return
	}
	if old, err := r.app.Sessions.Find(ctx, r.app.Workspace.CWD, id); err == nil {
		r.active.fork(r.app, old.Title, r.session.History())
		r.app.study().goesAlong(id)
	}
}

// run answers the user's lines until they leave.
func (r *repl) run(ctx context.Context) error {
	for ctx.Err() == nil {
		r.betweenLines(ctx)
		line, ok, err := r.next(ctx)
		if errors.Is(err, io.EOF) {
			if r.opts.Background.stays(ctx) || !r.leaves(ctx) {
				continue
			}
			return nil
		}
		if err != nil {
			return err
		}
		if line.resume {
			r.editor.ResumePump()
			r.goOn.mine = r.goal.goal == ""
			r.turn(ctx, "", sentLine{})
			continue
		}
		if line.checkGoal {
			r.editor.ResumePump()
			r.turning.Store(true)
			r.goal.checkAfterRestart(ctx, r.session.History())
			r.turning.Store(false)
			continue
		}
		trimmed := strings.TrimSpace(line.text)
		if !ok || trimmed == "" {
			continue
		}
		r.editor.ResumePump()
		r.app.userSpoke.Store(false)

		// A line sent from bash mode runs as a shell command; its output
		// sits right under its line, like a slash command's result.
		if line.fromTeam {
			r.renderer.BlankLine() // under the note that says what came
			r.goOn.mine = r.goal.goal == ""
			r.turn(ctx, line.text+typedByNobody, sentLine{})
			continue
		}
		if !line.pending { // else the model could keep the pace up with a command in each turn
			r.app.pace.userCame()
			r.goal.userCame()
			r.app.modeStarted.Store(false)
		}
		if line.bash {
			runBashMode(ctx, r, line.text)
			r.app.Files.Invalidate()
			r.renderer.BlankLine()
			continue
		}
		res, err := r.loopCmd.dispatch(ctx, r.router.Load(), trimmed)
		switch {
		case !res.Handled:
			r.sendMessage(ctx, line)
		case res.Quit:
			if !r.opts.Background.stays(ctx) && r.leaves(ctx) {
				return nil
			}
		case err != nil:
			// A command's result or error sits right under its line; Error
			// keeps its own blank lines.
			r.loopCmd.commandFailed(ctx, err)
			r.opts.Background.commandSaid(trimmed, slash.Result{Output: ui.FormatError(err.Error())})
		default:
			r.finishCommand(ctx, sentLine{text: trimmed, images: line.images}, res)
		}
		if r.mover.moved {
			return nil
		}
		r.mover.stayed(ctx)
	}
	return nil
}

// leaves reports whether the user really wants to go: what still runs in this process
// ends with it, and a server that was started here is missed much later. Ctrl+C and
// ctrl+d in that question mean what they mean in front of it. A team and wake_me are kept,
// and go on when the session is opened again.
func (r *repl) leaves(ctx context.Context) bool {
	tasks, commands := r.app.besideTurn()
	stays := append(commands, tasks...)
	if len(stays) == 0 || !r.tty.IsTerminal() {
		return true
	}
	ok, err := r.prompter.ConfirmList(ctx, "Leave kode", "Stop "+textutil.Plural(len(stays), "it", "them")+" and leave?", stays,
		textutil.Plural(len(stays), "It ends", "They end")+" when kode does.")
	if !ok && err == nil {
		r.editor.SetNotice("kode stays open")
	}
	return ok || err != nil
}

// sentLine is what the user sent from the input box.
type sentLine struct {
	text   string
	images []llm.Image
	bash   bool // sent from bash mode
	// fromTeam marks mail of the members of a team, which is no line of the user.
	fromTeam bool
	pending  bool // nobody typed it now, see repl.pending
	// resume stands for no line: the turn that the conversation ends in goes on.
	resume bool
	// checkGoal runs the goal check of a turn that finished before a restart.
	checkGoal bool
}

// next waits for a line. ok is false when a key did something else than send one,
// and err is io.EOF when the user leaves.
func (r *repl) next(ctx context.Context) (line sentLine, ok bool, err error) {
	prompt := promptForMode(r.app.Authorizer.Mode())
	if r.pending != "" {
		line.text, line.pending, r.pending = r.pending, true, ""
		r.editor.Submit(prompt, line.text)
		return line, true, nil
	}
	r.reading.Store(true)
	r.opts.Background.atRest(ctx, true)
	line, err = r.loopCmd.readLine(ctx, prompt)
	if line.resume {
		r.runGoesOn()
	}
	r.reading.Store(false)
	r.opts.Background.atRest(ctx, false)
	switch {
	case err == nil:
		return line, true, nil
	case errors.Is(err, context.Canceled):
		return line, false, io.EOF
	case errors.Is(err, ui.ErrRewindRequested):
		r.rewindByKey(ctx)
		return line, false, nil
	case errors.Is(err, ui.ErrInputInterrupted):
		if r.editor.Repeats(exitHint) {
			return line, false, io.EOF
		}
		if !r.stopsWaiting() {
			r.editor.SetNotice(exitHint)
		}
		return line, false, nil
	case errors.Is(err, errStopsWaiting):
		r.stopsWaiting()
		if agents := r.opts.Background.stopAgents(ctx); agents != "" {
			r.goal.says("stopped: " + agents)
		}
		return line, false, nil
	}
	return line, false, err
}

// runGoesOn is called before the rest of a turn that was cut off, which a run of the loop may be:
// /loop stop ends that as well, also when it comes before the turn is at work.
func (r *repl) runGoesOn() {
	seen := r.loopCmd.seen.Load()
	r.loopCmd.isRun.Store(seen != nil && r.session.InTurn() && seen.began(r.session.History()))
}

// stopsWaiting has nothing go on by itself that waits for its time, and reports
// whether anything was waiting.
func (r *repl) stopsWaiting() (stopped bool) {
	if r.goal.goal != "" {
		stopped = true
		r.goal.turnFailed(context.Canceled)
	}
	if r.goOn.drop() {
		stopped = true
		r.goal.says(goOnDropped)
	}
	r.opts.Background.stopResuming()
	if why := r.app.later.drop(); why != "" {
		stopped = true
		r.goal.says("kode waits for you again, and no longer looks by itself: " + why)
	}
	return stopped
}

// rewindByKey is what esc esc in an empty input box does.
func (r *repl) rewindByKey(ctx context.Context) {
	rewindCtx, stop := withInterruptCancel(ctx, r.opts.InterruptCh)
	out, err := r.rewind.command(rewindCtx, "")
	stop()
	if err != nil {
		r.renderer.Error(err.Error())
		return
	}
	if out == noTurnsToRewind {
		r.editor.SetNotice(out) // a key pressed again and again leaves no lines
		return
	}
	if out != "" && out != "cancelled" {
		r.renderer.Info(out)
		r.renderer.BlankLine()
	}
}

// sendMessage runs a turn on a line that is no command.
func (r *repl) sendMessage(ctx context.Context, line sentLine) {
	r.app.userSpoke.Store(!r.loopCmd.isRun.Load())
	prompt := line.text
	var notices []tools.MentionNotice
	if r.app.Tools != nil {
		exp := r.app.Tools.ExpandMentions(ctx, line.text)
		prompt, notices = exp.Prompt, exp.Notices
		renderMentionNotices(r.renderer, notices)
	}
	r.renderer.Attached(line.images)
	// One blank line under the sent line (or its attachment rows); piped input shows none unless attachments printed.
	if r.tty.IsTerminal() || len(notices) > 0 {
		r.renderer.BlankLine()
	}
	r.turn(ctx, prompt, line)
}

// finishCommand shows the result of a command and runs the turn it asks for, as
// a skill does.
func (r *repl) finishCommand(ctx context.Context, line sentLine, res slash.Result) {
	out := res.Output
	if res.Skill != "" {
		out = strings.TrimSpace(out + "\nskill " + res.Skill + " loaded")
	}
	switch {
	case res.Lay != nil:
		r.renderer.CommandPage(res.Lay)
		out = res.Lay(pageColumns)
	case res.Markdown:
		r.renderer.Answer(out)
	case out != "":
		r.renderer.CommandResult(out)
	}
	res.Output = out
	r.opts.Background.commandSaid(line.text, res)
	name, args, isCommand := slash.ParseSlash(line.text)
	prompt := res.AgentPrompt
	if prompt != "" && r.app.Tools != nil && isCommand && strings.ContainsRune(args, '@') {
		exp := r.app.Tools.ExpandMentions(ctx, args)
		renderMentionNotices(r.renderer, exp.Notices)
		if idx := strings.Index(exp.Prompt, "\n\n<attached_files"); idx >= 0 {
			prompt += exp.Prompt[idx:]
		}
	}
	r.renderer.BlankLine()
	if prompt == "" {
		return
	}
	if name == "init" && r.app.Tools != nil {
		defer r.app.Tools.AskBeforeReplacing(slash.InitRulesFile)()
	}
	r.turn(ctx, prompt, line)
}

// turn has the model answer prompt, which the user sent as line: that is back in the box
// when the model cannot take it.
func (r *repl) turn(ctx context.Context, prompt string, line sentLine) {
	if !r.opts.Background.setTaking(true) {
		return
	}
	r.turning.Store(true)
	defer r.turning.Store(false)
	defer r.app.Files.Invalidate()
	defer quietKeys(r.tty)()
	r.editor.DropSuggestion()
	r.leaveToOther(ctx)
	if r.opts.Background == nil {
		r.app.markOpen(r.active.currentID()) // before the first save shows a new one to other terminals
	}
	r.blocks.reset()
	r.goal.turnBegins(ctx)
	if n := r.artifacts.deliverComments(ctx); n > 0 {
		r.activity.Info(fmt.Sprintf("sent %d artifact %s with this message", n, textutil.Plural(n, "comment", "comments")))
	}
	if now, _, err := r.app.UserMemory.Load(); err == nil {
		if rules, err := agent.GlobalRules(r.app.Workspace.HomeDir); err == nil {
			if news := agent.UserMemoryNews(r.session.Prefix(), r.session.History(), rules, now); news != "" {
				r.session.AddUserContext(news)
			}
		}
	}
	if line.text != "" { // nobody wrote the other ones
		r.tellOfFiles(ctx, line.text)
		if name, _, _ := slash.ParseSlash(line.text); name != "recap" { // which lets a refused command of that work run
			r.opts.Background.asked()
		}
	}
	prompt, began := r.app.study().before(r.goOn.before(prompt)), r.now()
	outcome, err := executeInteractiveChatTurn(ctx, r, prompt, line.images, r.editor.TakeSendNow)
	if ctx.Err() != nil {
		r.opts.Background.turnOver(ctx)
		return // kode ends. Whoever opens the conversation again goes on
	}
	if err != nil {
		if unsent(err) {
			r.editor.SetDraft(line.text, line.images)
		}
		r.app.modeWish.Store(nil)
		r.app.commandWish.Store(nil)
		// Work that was under way goes on without the user, who may have left it to kode for
		// the night. Who soon gets no answer at all sits there, but for a session in the
		// background, and a goal or a loop goes on itself.
		r.goOn.mine = r.goOn.mine || r.goal.goal == "" && !r.loopCmd.isRun.Load() && r.leftAlone(outcome.Steps, r.now().Sub(began))
		r.loopCmd.turnFailed(err)
		r.goal.turnFailed(err)
		r.goOn.turnFailed(err)
		if endsTheRest(err) {
			r.app.later.drop()
		}
		r.opts.Background.turnOver(ctx) // now it is known whether it goes on by itself
		return
	}
	r.opts.Background.turnOver(ctx)
	r.goOn.drop()
	r.app.pace.turnOver(r.session.History())
	r.renderer.BlankLine()
	r.learn.afterTurn(ctx, outcome)
	if outcome.StoppedByUser { // what was to begin then belongs to the turn that they stopped
		r.app.modeWish.Store(nil)
		r.app.commandWish.Store(nil)
		r.loopCmd.turnFailed(context.Canceled)
		r.stopsWaiting()
	}
	r.startWishedMode(ctx)
	if r.mover.cut { // the rest of the turn comes, here or in the background
		r.goal.cut = true
		return
	}
	if r.takeCommandWish(); r.pending == "/goal stop" {
		return // before the goal looks at the turn and begins the next one
	}
	if r.goal.turnEnded(ctx, outcome); r.goal.goal == "" && r.pending == "" {
		r.suggest.afterTurn(ctx, outcome)
	}
}

// tellOfFiles puts into the next message which files somebody else has changed.
func (r *repl) tellOfFiles(ctx context.Context, said string) {
	if news := r.app.fileNews(ctx, r.session, said); news != "" {
		r.session.AddUserContext(news)
	}
}

// fileNews is what the model of session hears of changed files with the message said, which
// the user sees in one line.
func (a *app) fileNews(ctx context.Context, session *agent.Session, said string) string {
	if rules, ok := session.RulesInPrompt(); ok {
		a.Tools.KnowRules(ctx, rules)
	}
	news, files := a.Tools.FileNews(ctx, said)
	if len(files) > 0 && a.activity != nil {
		a.activity.Info(toldOfFiles(files))
	}
	return news
}

// maxFilesShown is how many changed files that line names.
const maxFilesShown = 3

func toldOfFiles(files []string) string {
	more := ""
	if n := len(files) - maxFilesShown; n > 0 {
		files, more = files[:maxFilesShown], fmt.Sprintf("; and %d more %s", n, textutil.Plural(n, "file", "files"))
	}
	return "told the model: " + strings.Join(files, "; ") + more
}

// quietKeys keeps what is typed for the next prompt and returns what undoes that. In classic mode
// the terminal stays in its normal mode during a turn, where it would draw each key into the answer,
// and the macOS kernel its status line for ctrl+t.
func quietKeys(tty ui.Terminal) (restore func()) {
	if q, ok := tty.(interface{ QuietKeys() (func(), error) }); ok {
		if restore, err := q.QuietKeys(); err == nil {
			return restore
		}
	}
	return func() { /* the terminal quieted nothing */ }
}

// slashMenu lists the commands for the input box; router is nil until the
// session is set up.
func slashMenu(router *slash.Router) []ui.SlashItem {
	if router == nil {
		return nil
	}
	specs := router.Commands()
	items := make([]ui.SlashItem, len(specs))
	for i, s := range specs {
		items[i] = ui.SlashItem{Name: s.Name, ArgHint: s.ArgHint, Description: s.Description, Project: s.Project}
	}
	return items
}

// startFullscreen reports whether an interactive session starts in the
// fullscreen renderer: ui.tui says so (its default) and stdin and stdout are
// terminals. -p never gets here.
func startFullscreen(cfg config.UIConfig, terminals bool) bool {
	return terminals && cfg.TUI != config.TUIClassic
}

// tuiSwitch switches the renderer for /tui and records the choice in the
// user's config.yaml.
type tuiSwitch struct {
	// ctx is the session's: the fullscreen input reader lives as long as it.
	ctx      context.Context
	editor   *ui.Editor
	renderer *ui.Renderer
	screen   *ui.Screen
	cfgPath  string
	homeDir  string
	envVar   string
	fixed    bool // in the background, where nobody may look while it is switched
	// history and label reprint the conversation when fullscreen starts
	// mid-session; nil before the session exists.
	history func() []llm.Message
	label   func(name, args string) string
}

// setting is the row of /config for it.
func (t *tuiSwitch) setting() slash.Setting {
	return slash.Setting{
		Key: "ui.tui", Label: "Screen", Grant: slash.Free,
		Choices: []slash.SettingChoice{
			{Value: config.TUIFullscreen, Does: "input pinned at the bottom, mouse wheel scrolling"},
			{Value: config.TUIClassic, Does: "inline, with the terminal's own scrollback"},
		},
		Value: t.Renderer,
		Set:   t.SetRenderer,
		Waits: true,
	}
}

func (t *tuiSwitch) Renderer() string {
	if t.screen.Active() {
		return config.TUIFullscreen
	}
	return config.TUIClassic
}

// set turns fullscreen on or off.
func (t *tuiSwitch) set(on bool) error {
	t.renderer.SetFullscreen(on)
	if err := t.editor.SetFullscreen(t.ctx, on); err != nil {
		t.renderer.SetFullscreen(false)
		return err
	}
	t.askBackground()
	return nil
}

// askBackground has the colors fit to the terminal that shows the session now.
func (t *tuiSwitch) askBackground() {
	if t != nil && config.TerminalTellsItsBackground() {
		t.screen.AskBackground()
	}
}

func (t *tuiSwitch) SetRenderer(_ context.Context, name string) (string, error) {
	if t.fixed {
		return "", errors.New("a session in the background keeps its screen · /tui in any other kode sets it for the next ones")
	}
	if name != t.Renderer() {
		if err := t.set(name == config.TUIFullscreen); err != nil {
			return "", err
		}
		if name == config.TUIFullscreen && t.history != nil {
			// The new screen starts empty: it shows the conversation so
			// far and this command, which the result then follows.
			t.renderer.Transcript(append(t.history(), llm.Message{Role: llm.RoleUser, Content: "/tui " + name}), t.label)
		}
	}
	path := ui.ShortenPath(t.cfgPath, t.homeDir, 0)
	saved, err := config.SaveTUI(t.cfgPath, name)
	msg := "screen: " + name + savedNote("ui.tui", name, path, saved, err)
	if t.envVar != "" {
		msg += "\n" + t.envVar + " is set and decides the screen at the start"
	}
	return msg, nil
}

// savedNote says after a changed setting whether it is kept.
func savedNote(key, value, path string, saved bool, err error) string {
	switch {
	case err != nil:
		return " for this session; not saved: " + err.Error()
	case !saved:
		return " for this session; add " + key + ": " + value + " to " + path + " to keep it"
	}
	return ", saved as " + key + " in " + path
}

// Kinds of blocks a turn prints, for turnBlocks.
const (
	blockNone = iota
	blockAnswer
	blockTools
	blockPrompt // a message the user sent into the running turn
)

// turnBlocks tracks what a turn printed last, so an answer and a group of
// tool lines that follow each other get one blank line between them.
type turnBlocks struct {
	mu   sync.Mutex
	last int
}

// enter records that a block of kind k starts and reports whether a blank
// line must come first.
func (t *turnBlocks) enter(k int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	sep := t.last != blockNone && t.last != k
	t.last = k
	return sep
}

func (t *turnBlocks) reset() {
	t.mu.Lock()
	t.last = blockNone
	t.mu.Unlock()
}

// leftAlone reports whether the user may have left the work of a turn to kode, which took so many steps
// and so long: it goes on without them then when it breaks off.
func (r *repl) leftAlone(steps int, took time.Duration) bool {
	return r.tty.IsTerminal() && (steps > 1 || took >= longWait || r.opts.Background != nil)
}

// goesOnLater reports whether a turn that breaks off now goes on by itself, as a part of a goal or a
// loop does too.
func (r *repl) goesOnLater(steps int, took time.Duration) bool {
	return r.goal.goal != "" || r.loopCmd.isRun.Load() || r.goOn.mine || r.leftAlone(steps, took)
}

// longWait is after how long without an answer a user is taken to have left. All tries of a
// request take a minute or two, but for a network that is away.
const longWait = 5 * time.Minute

// longTurn is how long a turn takes that a user does not sit and wait for.
const longTurn = 30 * time.Second

func executeInteractiveChatTurn(
	ctx context.Context,
	r *repl,
	prompt string,
	images []llm.Image,
	// sendNow takes the queued messages the user chose to send into this
	// turn; nil sends none.
	sendNow func() []ui.SentNow,
) (outcome agent.TurnOutcome, err error) {
	turnCtx, stopTurn := withInterruptCancel(ctx, r.opts.InterruptCh)
	defer stopTurn()

	r.app.currentRemoteSync().Refresh()
	r.app.turnsRunning.Add(1)
	r.app.worksHere()
	defer func() {
		r.app.turnsRunning.Add(-1)
		r.app.worksHere()
	}()
	began, before, had, waited := r.now(), r.app.LLMRouter.But(agent.OfMembers), len(r.session.History()), r.activity.Waited() // a team works beside the turn
	defer func() {
		if took := r.now().Sub(began); took >= longTurn && !r.editor.Queued(func(string) bool { return true }) {
			how := "Done"
			if err != nil {
				how = "Stopped by an error"
			}
			r.editor.Ring(how + " after " + took.Round(time.Second).String() + ": " + prompt)
		}
	}()
	streams := &turnStreams{renderer: r.renderer, activity: r.activity, waits: r.goal.providerAway}
	turnCtx = llm.WithRetryNotice(turnCtx, retryNotice(r.activity, streams, r.app.diary, func(after time.Duration) bool {
		return r.goesOnLater(len(r.session.History())-had, r.now().Sub(began)+after)
	}))

	hooks := r.turnHooks(turnCtx, ctx, sendNow, streams)
	prompt = r.app.deliverAgentMail(r.session, prompt)
	endTurn := r.active.beginTurn(r.app, r.session, prompt == "")
	r.app.userSaid(ui.TypedText(prompt))
	r.activity.Thinking(0) // hooks and the memory come before the first step, and may take a while
	outcome, err = r.app.runTurn(turnCtx, r.loop, prompt, images, hooks)
	endTurn()
	r.activity.Finish()
	_ = streams.flush()
	saved := r.active.saveBestEffort(ctx, r.app, r.session)
	r.app.currentRemoteSync().WorkChanged(remotesync.AfterTurn)
	r.app.swarm().turnEnded(ctx, saved, outcome.Steps > 0)
	// Interrupted and Error print their own blank line after them; every
	// other ending leaves it to the caller.
	r.app.diary.turnOver(r.now().Sub(began)-(r.activity.Waited()-waited), r.app.LLMRouter.But(agent.OfMembers).Since(before), err, err == nil && r.mover.cut)
	if err != nil {
		r.showTurnError(ctx, err, streams.failure(), r.goesOnLater(outcome.Steps, r.now().Sub(began)))
		return outcome, err
	}

	r.activity.Answered(outcome.FinalMessage.Content)
	r.showTurnOutcome(outcome, r.app.LLMRouter.But(agent.OfMembers).Since(before), r.now().Sub(began))
	return outcome, nil
}

// turnHooks are what the turn reports to the terminal: tool lines, the
// streaming answer, its usage and the messages the user sends into the turn.
func (r *repl) turnHooks(turnCtx, ctx context.Context, sendNow func() []ui.SentNow, streams *turnStreams) agent.TurnHooks {
	hooks := activityHooks(r.activity, r.app.diary)
	startTool := hooks.OnToolStart
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		if r.blocks.enter(blockTools) {
			r.activity.Info("")
		}
		startTool(ev)
	}
	r.learn.watch(&hooks)
	hooks.OnStepStart = func(step int) {
		streams.drop() // of a model that stopped in the middle, whose place another one takes
		r.activity.Thinking(step)
	}
	r.app.unanswered.Store(false)
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if strings.TrimSpace(ev.TextDelta) != "" {
			r.app.unanswered.Store(false)
		}
		return streams.writeDelta(ev)
	}
	hooks.OnStepComplete = func(_ int, _ bool) error {
		return streams.flush()
	}
	hooks.TakeMail, hooks.OnUsage = r.app.takeAgentMail, r.app.swarm().used
	if sendNow != nil {
		// Each message shows where it joins the conversation: after the
		// step's tool lines, before the model's next reply.
		hooks.TakeUserMessages = func() []string {
			return r.sentMessages(turnCtx, sendNow)
		}
	}
	hooks.BeforeStep = r.active.whileWorking(ctx, r.app, r.session)
	hooks.GoesOn = func() bool { return ctx.Err() != nil }
	return hooks
}

// sentMessages takes the messages the user sent into the running turn. Each shows where it
// joins the conversation, and the texts the model reads are returned.
func (r *repl) sentMessages(turnCtx context.Context, sendNow func() []ui.SentNow) (texts []string) {
	for _, m := range sendNow() {
		texts = append(texts, r.showSentMessage(turnCtx, m))
		r.app.unanswered.Store(true)
	}
	return texts
}

// showSentMessage prints a message the user sent into the running turn and
// returns the text the model reads, with its @mentions expanded.
func (r *repl) showSentMessage(turnCtx context.Context, m ui.SentNow) string {
	if r.blocks.enter(blockPrompt) {
		r.activity.Info("")
	}
	r.activity.UserMessage(m.Shown)
	r.app.userSaid(m.Text)
	r.app.userSpoke.Store(true)
	if r.app.Tools == nil {
		return m.Text
	}
	exp := r.app.Tools.ExpandMentions(turnCtx, m.Text)
	for _, n := range exp.Notices {
		if n.Refused {
			r.activity.Info("Not attached: @" + n.Path + ": " + n.Detail)
		} else {
			r.activity.Info("Read " + n.Path + " (" + n.Detail + ")")
		}
	}
	return strings.TrimSpace(r.app.fileNews(turnCtx, r.session, m.Text) + "\n\n" + exp.Prompt)
}

// turnStreams holds the streaming answer of one turn, so that hooks and the
// retry notice share it and each new answer starts a new stream.
type turnStreams struct {
	renderer *ui.Renderer
	activity *ui.Activity
	mu       sync.Mutex
	active   *ui.StreamSession
	failed   error          // why the model is asked again, nil once it answers
	waits    func(yes bool) // hears when it begins to be asked again, and when it answers; nil for nobody
}

// asksAgain notes why the model is asked again.
func (s *turnStreams) asksAgain(why error) {
	s.mu.Lock()
	other := (why != nil) != (s.failed != nil)
	s.failed = why
	s.mu.Unlock()
	if other && s.waits != nil {
		s.waits(why != nil)
	}
}

// failure is what the turn waited out last, nil when an answer has come since.
func (s *turnStreams) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// ensure begins the stream when the answer has not started one yet.
func (s *turnStreams) ensure() *ui.StreamSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		s.active = s.renderer.BeginStream()
	}
	return s.active
}

// take hands back the stream of the answer so far and forgets it.
func (s *turnStreams) take() *ui.StreamSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := s.active
	s.active = nil
	return active
}

// drop ends the stream of an answer that is asked for again, and reports whether some of its
// text had been shown.
func (s *turnStreams) drop() (shown bool) {
	stream := s.take()
	if stream == nil {
		return false
	}
	_ = stream.Drop()
	return stream.WroteText()
}

// flush ends the stream of the answer so far; a turn without one does nothing.
func (s *turnStreams) flush() error {
	if stream := s.take(); stream != nil {
		return stream.Finish()
	}
	return nil
}

// writeDelta writes a piece of the answer as it streams in. Of a tool call it says
// how much has come once that is more than a moment's work.
func (s *turnStreams) writeDelta(ev llm.StreamEvent) error {
	s.activity.Heard()
	s.asksAgain(nil)
	if ev.ToolName != "" {
		if ev.ToolBytes < 1<<10 {
			return nil
		}
		err := s.flush()
		s.activity.Writing(ev.ToolName, ev.ToolBytes)
		return err
	}
	stream := s.ensure()
	if ev.ReasoningDelta != "" {
		if err := stream.WriteReasoning(ev.ReasoningDelta); err != nil {
			return err
		}
	}
	if ev.TextDelta != "" {
		return stream.WriteText(ev.TextDelta)
	}
	return nil
}

// showTurnError names why the turn failed; a turn the user interrupted says so
// itself, after what it was waiting out, if anything.
func (r *repl) showTurnError(ctx context.Context, err, waitedOut error, goesOn bool) {
	if (errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted)) && ctx.Err() == nil {
		if waitedOut != nil {
			r.renderer.ErrorWithHint(waitedOut.Error(), modelErrorHint(waitedOut))
		}
		r.renderer.Interrupted(r.editor.Queued(func(string) bool { return true }))
		return
	}
	hint := modelErrorHint(err)
	if goesOn {
		hint = strings.Replace(hint, tryAgain, "", 1) // the next line says when kode does
	}
	r.renderer.ErrorWithHint(err.Error(), hint)
	r.activity.TurnFailed(err.Error())
}

// afterANo is the DeclinedNote of the conversation for somebody who sees the step right above it, where it
// says already that it was declined.
const afterANo = "Stopped, as you said no. What came before is done; /rewind undoes it."

// showTurnOutcome prints how the turn ended and what the model used.
func (r *repl) showTurnOutcome(outcome agent.TurnOutcome, used llm.UsageSummary, took time.Duration) {
	switch outcome.Notice {
	case "":
	case agent.DeclinedNote:
		r.renderer.Info(afterANo)
	default:
		r.renderer.Info(outcome.Notice)
	}
	// A declined action already explains the stop in its notice.
	if outcome.StoppedByUser && outcome.Notice == "" {
		r.renderer.Info("stopped")
	}
	if outcome.HasUsage {
		full := ui.ContextPercent(outcome.LastUsage, outcome.ContextWindow)
		r.renderer.TurnFooter(used, took, full)
		if msg := r.ctxWarn.check(full); msg != "" {
			r.renderer.Info(msg)
		}
	}
}

// contextWarningPercent is where a warning precedes the budget thresholds.
const contextWarningPercent = 50

// contextWarning warns once each time context use enters a higher threshold tier
// (50% pre-prune, 60% pruned, 80% compaction pending), resetting below 50%.
type contextWarning struct {
	tier int
}

// check returns the warning for pct, or "" when there is nothing new to say.
func (w *contextWarning) check(pct int) string {
	prunePct := int(agent.BatchPruneThreshold * 100)
	compactPct := int(agent.CompactionThreshold * 100)

	var nextTier int
	switch {
	case pct >= compactPct:
		nextTier = 3
	case pct >= prunePct:
		nextTier = 2
	case pct >= contextWarningPercent:
		nextTier = 1
	default:
		w.tier = 0
		return ""
	}
	if nextTier <= w.tier {
		return ""
	}
	w.tier = nextTier
	switch nextTier {
	case 3:
		return fmt.Sprintf("context %d%% · history compacts before the next request (or run /compact now)", pct)
	case 2:
		return fmt.Sprintf("context %d%% · older tool results pruned at %d%%, history compacts at %d%% (/compact)", pct, prunePct, compactPct)
	default:
		return fmt.Sprintf("context %d%% · older tool results are pruned at %d%%, history compacts at %d%%", pct, prunePct, compactPct)
	}
}

// interruptNote is the context key of an *atomic.Bool that withInterruptCancel
// sets when it takes a signal, for a Ctrl+C that came too late to cancel.
type interruptNote struct{}

func withInterruptCancel(parent context.Context, interruptCh <-chan os.Signal) (context.Context, func()) {
	turnCtx, cancel := context.WithCancel(parent)
	if interruptCh == nil {
		return turnCtx, cancel
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer crash.Recover()
		select {
		case <-done:
			return
		case <-turnCtx.Done():
			return
		case <-interruptCh:
			if pressed, ok := parent.Value(interruptNote{}).(*atomic.Bool); ok {
				pressed.Store(true)
			}
			cancel()
		}
	}()

	return turnCtx, func() {
		close(done)
		cancel()
		wg.Wait()
	}
}

// drainSignals drops the signals that wait in ch and reports whether there were
// any.
func drainSignals(ch <-chan os.Signal) (waited bool) {
	for {
		select {
		case <-ch:
			waited = true
		default:
			return waited
		}
	}
}

// setupCancelled is said of a setup that was left before its end.
const setupCancelled = "setup cancelled: nothing was saved"

// setupOutcome is what /setup prints when it ends.
func setupOutcome(summary string, notes []string, completed bool) string {
	if !completed {
		return setupCancelled
	}
	return strings.Join(append([]string{"✓ " + summary}, notes...), "\n  [info] ")
}
