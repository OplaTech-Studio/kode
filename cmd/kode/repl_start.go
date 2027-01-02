package main

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// repl is an interactive session: the terminal it runs on, the conversation, and
// what the user's lines and commands act on. Its parts are made in this order:
// newREPL, openPrompts, startFullscreen, openSession.
type repl struct {
	app     *app
	opts    cliOptions
	now     func() time.Time
	pressed *atomic.Bool // see interruptNote

	stdout   io.Writer
	out      io.Writer // screen, or stdout without one
	tty      ui.Terminal
	screen   *ui.Screen  // nil when stdin or stdout is no terminal
	reading  atomic.Bool // it waits for a line, and nothing else runs
	turning  atomic.Bool // a turn runs
	held     *heldBack
	styles   ui.Styles
	renderer *ui.Renderer
	editor   *ui.Editor
	activity *ui.Activity
	blocks   *turnBlocks
	prompter *ui.Prompter
	tui      *tuiSwitch // nil without a screen

	session *agent.Session
	loop    *agent.Loop
	active  *activeSession // nil until there is a session
	// welcomed says that the banner stands over the first setup already.
	welcomed bool
	// openElsewhere is the id of a conversation that another terminal has open, too,
	// until this one goes on in a copy.
	openElsewhere string
	resumer       *appSessionResumer
	artifacts     *artifactUI
	changes       *changesUI
	loopCmd       *promptLoop
	goal          *goalLoop
	named         chan struct{} // closed once the terminal has said its name; nil when it was not asked
	goOn          *goOn
	rewind        *rewindUI
	suggest       *suggester
	learn         *learner
	router        atomic.Pointer[slash.Router] // nil until every part it needs is there, and keys are read before that

	mover   *mover
	ctxWarn *contextWarning
	pending string // a message to send at once: from the command line, or of a command
}

// newREPL opens the terminal and the input box on it.
func newREPL(ctx context.Context, instance *app, renderer *ui.Renderer, styles ui.Styles, stdin io.Reader, stdout io.Writer, opts cliOptions, pressed *atomic.Bool) *repl {
	r := &repl{
		app: instance, opts: opts, now: opts.Now, pressed: pressed,
		stdout: stdout, out: stdout, tty: opts.Terminal, styles: styles, renderer: renderer,
		blocks: &turnBlocks{}, ctxWarn: &contextWarning{}, pending: strings.TrimSpace(opts.InitialPrompt),
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.tty == nil {
		r.tty = ui.NewOSTerminal(stdin, stdout)
	}
	if r.opts.ResumeSession == resumeByChoice && r.tty.IsTerminal() && r.pending == "" {
		r.opts.ResumeSession, r.pending = "", "/resume"
	}
	r.opts.ResumeSession = r.opts.resumeUnasked()
	// On a terminal all output goes through a Screen, which passes it through
	// in classic mode and draws the fullscreen renderer otherwise.
	if r.tty.IsTerminal() && (isTerminalWriter(stdout) || opts.OutputTerminal) {
		r.screen = ui.NewScreen(stdout, r.tty, styles)
		r.screen.SetClipboard(func(text string) error { return writeClipboardText(ctx, text) })
		r.screen.SetBell(instance.Config.UI.Bell)
		r.screen.SetNotices(config.TerminalNotices())
		r.screen.SetPointers(config.TerminalPointers())
		r.renderer = ui.NewRenderer(r.screen, styles)
		r.out = r.screen
	}
	r.renderer.SetInteractive(r.termWidth)
	if isTerminalWriter(stdout) {
		r.renderer.SetLinks(ui.LinkOptions{
			Enabled:       config.TerminalHyperlinks(),
			ResolvePath:   workspaceLinkResolver(instance.Workspace),
			Images:        imageProtocol(config.TerminalImages()),
			ImagesInCells: config.TerminalImageCells(),
		})
	}

	// The small axolotl sits at the right edge above the prompt; nil (no pet)
	// when colors are off, which includes pipes and NO_COLOR. Only a Screen
	// knows whether the banner's mascot is still in view, so without one
	// (input that is not a terminal) there is no pet either.
	if r.screen != nil {
		instance.Pet = ui.NewAxolotlPet(styles)
	}
	r.renderer.AttachPet(instance.Pet)
	instance.Files = codeindex.NewFileList(codeindex.FileListOptions{
		Workspace:     instance.Workspace,
		WorkspaceRoot: instance.WorkspaceRoot,
		OnUpdate: func() {
			if r.editor != nil {
				r.editor.RefreshMenu()
			}
		},
	})
	if r.opts.after == nil {
		r.opts.after = &afterwards{}
	}
	r.mover = &mover{repl: r, ready: make(chan struct{}, 1)}
	r.editor = r.newEditor(stdin)
	opts.Background.drawnBy(r)
	return r
}

func (r *repl) newEditor(stdin io.Reader) *ui.Editor {
	instance := r.app
	view := func() modeInfo {
		return modeView(instance.Authorizer.Mode(), instance.Authorizer)
	}
	history := newPromptHistory(instance.Workspace.ProjectStateDir)
	leave := r.mover.leaveKey
	if r.opts.Background != nil {
		leave = r.opts.Background.leaveKey
	}
	var onTerminal func(name string)
	if r.screen != nil && config.TerminalSaysItsVersion() {
		r.named = make(chan struct{})
		said := sync.OnceFunc(func() { close(r.named) })
		onTerminal = func(name string) {
			if config.LacksImageCells(name) {
				r.renderer.NoImagesInCells()
			}
			said()
		}
	}
	return ui.NewEditor(ui.EditorOptions{
		History:   history.Load(),
		OnHistory: history.Append,
		Files:     instance.Files.Entries,
		PasteImage: func(ctx context.Context) (llm.Image, error) {
			return readClipboardImage(ctx, instance.Workspace.TmpDir)
		},
		AttachPath: func(path string) (llm.Image, bool) {
			return readImageFile(path, instance.Workspace.UserHomeDir)
		},
		In:       stdin,
		Out:      r.out,
		Styles:   r.styles,
		Terminal: r.tty, DialogQuiet: r.opts.DialogQuiet,
		Screen:      r.screen,
		Pet:         instance.Pet,
		OnShiftTab:  func() string { return promptForMode(instance.Authorizer.CycleMode()) },
		OnTerminal:  onTerminal,
		OnInterrupt: r.opts.Interrupt,
		Status:      func() (string, ui.Tone) { return ui.ShortcutsHint, view().tone },
		Footer:      func() (string, ui.Tone, string) { v := view(); return v.label, v.tone, instance.footerDetail() },
		Placeholder: func() string { return view().placeholder() },
		Commands:    func() []ui.SlashItem { return slashMenu(r.router.Load()) },
		OnLeave:     leave,
		BashIn:      r.opts.Background.copyOf(instance.Workspace.UserHomeDir),
	})
}

// awaitTerminal waits a moment for the name of a terminal that was asked for it: pictures
// in the conversation that is printed next depend on that.
func (r *repl) awaitTerminal() {
	if r.named == nil || !r.screen.Active() {
		return
	}
	select {
	case <-r.named:
	case <-time.After(200 * time.Millisecond):
	}
}

func (r *repl) termWidth() int {
	cols, _, err := r.tty.Size()
	if err != nil {
		return 0
	}
	return cols
}

func (r *repl) termHeight() int {
	_, rows, err := r.tty.Size()
	if err != nil {
		return 0
	}
	return rows
}

// restoreTerminal undoes what an open prompt or fullscreen did to the terminal
// (raw mode, key reporting, the alternate screen) when kode panics. The headless
// browser leads its own session, so it would outlive kode unless killed here.
func (r *repl) restoreTerminal() {
	r.editor.RestoreTerminal()
	if r.app.Browser != nil {
		_ = r.app.Browser.Close()
	}
}

// printResumeHint runs last, after fullscreen printed the conversation into the
// normal screen, so the hint is the final line in the scrollback.
func (r *repl) printResumeHint() {
	if r.active == nil {
		return
	}
	if r.opts.after.attach != "" {
		return // it opens next
	}
	if id := r.mover.id; id != "" {
		_, _ = io.WriteString(r.stdout, r.styles.Dim("This session goes on in the background. Open it with: kode attach "+id)+"\n")
	} else if !r.active.isSaved() {
		_, _ = io.WriteString(r.stdout, r.styles.Warn("This session is not saved: what came last cannot be resumed.")+"\n")
	} else if id, ok := r.active.savedID(); ok {
		hint := "Resume this session with: " + ui.TermSafe(resumeCommand(r.app.Workspace.CWD, id))
		if r.app.kept(keptWake, id, new(savedWake)) {
			hint += "\nkode was to look at something again. It does so once the session is open."
		}
		_, _ = io.WriteString(r.stdout, r.styles.Dim(hint)+"\n")
	}
}

// openPrompts makes the spinner and the dialogs.
func (r *repl) openPrompts() {
	// The spinner runs only on a color terminal: styles are colorless for
	// pipes and NO_COLOR.
	r.activity = ui.NewActivity(r.renderer, !r.styles.NoColor(), r.termWidth)
	r.app.activity = r.activity // the first setup shows the address of a sign-in
	// The spinner keeps running until the first row of an answer is printed;
	// a long paragraph can stream for a while before its first row is final.
	// That row starts a new block, one blank line after tool lines.
	r.renderer.OnStreamOutput(func() {
		r.activity.Streaming()
		if r.blocks.enter(blockAnswer) {
			r.renderer.BlankLine()
		}
	})
	r.activity.AttachPet(r.app.Pet)
	r.activity.SetHeight(r.termHeight)
	grants := r.app.approvalGrants()
	onWait := r.app.waitsHere
	if r.opts.Background != nil {
		onWait = r.opts.Background.onWait
	}
	judge := newAutoJudge(r.app)
	judge.pause = judgeAgain
	r.prompter = ui.NewPrompter(ui.PrompterOptions{
		OnWait:       onWait,
		LeavesOpen:   r.opts.Background != nil,
		Editor:       r.editor,
		Out:          r.out,
		Styles:       r.styles,
		Activity:     r.activity,
		OnShellGrant: grants.grantShell,
		Judge:        r.opts.Background.whileJudged(judge.decide),
		JudgeAgain: func(ctx context.Context) (func(), error) {
			defer r.opts.Background.standsStill(ctx)()
			return judge.again(ctx)
		},
		Unanswered: func(ctx context.Context, req ui.Request) {
			r.app.refused(grants.authorizer(ctx).Root(), req, "", "nobody answered in time")
		},
		WorkWaits: r.workWaits,
		Mode:      func() string { return string(r.app.Authorizer.Mode()) },
		Wait: func(ctx context.Context) time.Duration {
			if !grants.authorizer(ctx).Unattended() {
				return 0
			}
			return r.app.Config.Permissions.AutoWait.Std()
		},
		OnEditGrant: grants.grantEdits,
		OnWebGrant:  grants.grantWeb,
		OnMCPGrant:  grants.grantMCP,
	})
	r.prompter.SetModernGraph(r.app.Config.UI.MemoryGraph == config.MemoryGraphModern)
	r.app.confirmHere = r.prompter.ConfirmList
}

// startFullscreen draws the fullscreen renderer unless the user chose classic.
// leave prints the conversation into the normal screen.
func (r *repl) startFullscreen(ctx context.Context) (leave func()) {
	if r.screen == nil {
		return func() { /* classic mode has no screen to leave */ }
	}
	r.tui = &tuiSwitch{
		ctx:      ctx,
		editor:   r.editor,
		renderer: r.renderer,
		screen:   r.screen,
		cfgPath:  filepath.Join(r.app.Workspace.HomeDir, "config.yaml"),
		homeDir:  r.app.Workspace.UserHomeDir,
		envVar:   r.app.Config.UI.TUIEnv,
		fixed:    r.opts.Background != nil,
	}
	if startFullscreen(r.app.Config.UI, true) {
		if err := r.tui.set(true); err != nil {
			r.renderer.Warn("fullscreen unavailable, using classic: " + err.Error())
		}
	}
	return func() { _ = r.editor.SetFullscreen(ctx, false) }
}

// workWaits says to a list that stands open whether it keeps a goal, a run of /loop or what came
// from elsewhere from going on, and how long it may without a key.
func (r *repl) workWaits() (patience time.Duration, waits bool) {
	patience = ui.ListPatience
	switch b := r.opts.Background; {
	case b == nil:
	case !b.isAttached():
		patience = unseenPatience
	case len(b.Ready()) > 0: // the user writes from another screen, and is not at this one
		patience = awayPatience
	}
	return patience, r.loopCmd != nil && !r.turning.Load() && r.loopCmd.workWaits()
}

// setupWithBannerRows is the height of a window that has room for the banner over the
// first question of the setup.
const setupWithBannerRows = 30

// setUpFirst runs the first-run onboarding, as Claude Code does, when
// ~/.kode/config.yaml does not exist and no API key (or local endpoint) is
// configured yet. It comes once fullscreen is on, so the wizard and its result
// stay in the conversation instead of being hidden by the alternate screen. ok is
// false when the user cancelled it.
func (r *repl) setUpFirst(ctx context.Context) (ok bool, err error) {
	if !r.tty.IsTerminal() || !config.NeedsOnboarding(r.app.Workspace.HomeDir, r.app.Config) {
		return true, nil
	}
	if r.termHeight() >= setupWithBannerRows {
		r.welcome("")
		r.welcomed = true
		r.renderer.BlankLine()
	}
	summary, notes, completed, err := r.app.runInteractiveOnboarding(ctx, r.prompter, r.opts)
	if err != nil {
		return false, err
	}
	if !completed {
		r.renderer.Info(setupCancelled + " — run kode again or kode init when ready")
		return false, nil
	}
	showSetup(r.renderer, summary, notes)
	r.renderer.BlankLine()
	return true, nil
}

// welcome prints the banner, with the model that answers when there is one already.
func (r *repl) welcome(model string) {
	ws := r.app.Workspace
	banner := ui.BannerInfo{
		Version: currentVersion().short(),
		Model:   model,
		CWD:     ws.CWD,
		HomeDir: ws.UserHomeDir,
	}
	if isTerminalWriter(r.stdout) {
		banner.Art, banner.ArtWidth = ui.AxolotlWelcome(r.styles), ui.AxolotlWidth()
		banner.Width, banner.Height = r.termWidth(), r.termHeight()
		// The sprite greets for about a second; the prompt takes keys meanwhile.
		banner.Intro = true
	}
	r.renderer.Banner(banner)
}

// greet prints the banner, unless the setup stands under it, and what the user should
// know about the settings.
func (r *repl) greet() {
	if !r.welcomed {
		r.welcome(r.app.modelDetail())
	}
	r.welcomed = false
	ws := r.app.Workspace
	// Settings the project config asked for but was not allowed to change.
	for _, n := range r.app.Config.Notices {
		r.renderer.Warn(n)
	}
	if ws.WorktreeRoot == "/" || (ws.UserHomeDir != "" && ws.WorktreeRoot == ws.UserHomeDir) {
		r.renderer.Warn("running inside $HOME or /: ~/.kode stays blocked, but a project directory is a safer place to start")
	}
}

// openSession makes the tools, the conversation, new or resumed, and the
// commands. The caller forgets the background tasks when it ends.
func (r *repl) openSession(ctx context.Context) (err error) {
	instance := r.app
	instance.interrupts = r.opts.InterruptCh
	if err := instance.attachTools(ctx, r.prompter, r.activity); err != nil {
		return err
	}
	instance.pace = &pace{now: r.now}
	instance.wake, instance.later = newBackgroundWake(instance.backgroundNews, instance.pace), newLaterWake(instance, instance.pace)
	instance.footerChanged = r.editor.RefreshFooter
	if instance.Tools != nil {
		instance.Tools.SetOnBackgroundChange(func() {
			instance.footerChanged()
			instance.wake.changed()
		})
		instance.Tools.WakesOnEnd()
		instance.Tools.EndWaitsWhen(func() bool { return instance.unanswered.Load() || r.editor.HasSendNow() })
	}
	instance.diary = instance.newDiary(func() string { return r.active.currentID() })
	if r.session, r.loop, err = instance.newAgentLoop(r.prompter, activityHooks(r.activity, instance.diary)); err != nil {
		return err
	}
	r.active = newActiveSession()
	instance.swarmRef.Store(newSwarm(ctx, instance, r.session, r.active))
	tw := newTeamworkUI(ctx, instance, r.prompter.Waits)
	tw.history = r.session.History
	instance.teamworkRef.Store(tw)
	r.editor.SetAgentControl(instance.tellAgent, instance.stopAgent)
	r.editor.SetTeamBoards(ctx, instance.teamBoards())
	instance.openBoard = func(ctx context.Context, kind string) (bool, error) {
		if !r.prompter.Fullscreen() {
			return false, nil
		}
		return true, r.editor.OpenTeamBoard(ctx, kind)
	}
	if r.opts.SessionID != "" {
		r.active.id = r.opts.SessionID
	}
	instance.Artifacts.SetSession(r.active.currentID)
	instance.Tools.SetSession(r.active.currentID)
	instance.sessionID = r.active.currentID
	r.resumer = &appSessionResumer{app: instance, session: r.session, active: r.active, transcript: r.renderer}
	if r.opts.Arrives != nil {
		r.resumer.moved = *r.opts.Arrives
	}
	if r.tty.IsTerminal() && r.opts.Background == nil {
		r.resumer.opener = &opener{r}
	}
	r.artifacts = &artifactUI{
		app: instance, store: instance.Artifacts, prompter: r.prompter, renderer: r.renderer,
		session: r.session, active: r.active, now: r.now, next: &r.pending,
		runTerminal: runOnTerminal, openFile: instance.openWithSystem,
	}
	r.changes = newChangesUI(r.artifacts)
	r.held = &heldBack{ctx: ctx, repl: r, ready: make(chan struct{}, 1)}
	instance.held = r.held.keep
	r.changes.prompter = loopPrompter{r.prompter, r.pressed}
	r.goal = newGoalLoop(r)
	r.goOn = &goOn{app: instance, session: r.active.currentID, ready: make(chan struct{}, 1), retries: llm.LaterTries, say: r.goal.goesOnAt}
	instance.studyRef.Store(&study{app: instance, session: r.active.currentID, history: r.session.History})
	instance.dropGoOn = r.goOn.drop
	instance.teamworkOver = r.goal.wake
	r.loopCmd = &promptLoop{
		app: instance, editor: r.editor, renderer: r.renderer, active: r.active, now: r.now,
		terminal: r.tty.IsTerminal(), signals: r.opts.InterruptCh, pressed: r.pressed, history: r.session.History,
		// What the user has sent from elsewhere goes before what kode does by itself, as what they type does.
		sources: append(slices.Clone(r.opts.WakeSources), instance.swarm(), instance.wake, instance.later, r.held, r.goal, r.goOn, r.mover),
	}
	if r.tty.IsTerminal() && r.opts.Background == nil {
		instance.handOver = r.mover.handOver
		r.editor.SetSoon(isBackgroundCommand)
	}
	r.rewind = &rewindUI{app: instance, prompter: r.prompter, session: r.session, active: r.active, onConversationRewound: r.showRewound}
	r.learn = &learner{app: instance, loop: r.loop}
	r.suggest = &suggester{app: instance, loop: r.loop, editor: r.editor, loopCmd: r.loopCmd, screen: r.tty.IsTerminal() && r.opts.Background == nil}
	r.suggest.mode.Store(&instance.Config.UI.PromptSuggestions)
	r.editor.SetAtOnce(func(line string) bool { return r.answerBeside(ctx, line) })
	r.editor.SetApart(slash.IsApart)
	if r.tui != nil {
		r.tui.history, r.tui.label = r.session.History, instance.toolCallLabel
	}
	startSource := "startup"
	if strings.TrimSpace(r.opts.ResumeSession) != "" {
		r.awaitTerminal()
		if err := r.resumer.resumeAtStart(ctx, r.opts); err != nil || r.mover.moved {
			return err
		}
		startSource = "resume"
	}
	if err := instance.fireSessionStart(ctx, r.session, startSource); err != nil {
		return err
	}
	r.router.Store(r.newRouter())
	r.offersCommands()
	r.opts.Background.opened(r)
	r.opts.Background.arrive(r)
	if r.tty.IsTerminal() {
		go instance.countWaiting(ctx)
		go instance.sweepOften(ctx)
	}
	return nil
}

// showRewound draws the conversation as it is after a rewind and puts the message
// it went back to into the input box. What was to go on by itself, a turn that had broken off
// or a goal, does not: it would take up the work that the user has just taken back.
func (r *repl) showRewound(prompt string, images []llm.Image) {
	r.goOn.drop()
	r.goal.turnFailed(context.Canceled)
	if r.screen.ClearConversation() {
		r.renderer.Transcript(r.session.History(), r.app.toolCallLabel)
		r.renderer.BlankLine()
	}
	r.editor.SetDraft(prompt, images)
}

// startOver leaves the conversation to whoever resumes it, and in fullscreen the view
// begins anew with the next one, as the window does after /clear in other programs.
func (r *repl) startOver() {
	r.app.releaseTranscript()
	if r.screen.ClearConversation() {
		r.greet()
		r.renderer.Transcript([]llm.Message{{Role: llm.RoleUser, Content: "/clear"}}, r.app.toolCallLabel)
	}
}

func (r *repl) newRouter() *slash.Router {
	instance, sbStatus := r.app, r.app.SandboxStatus
	background, remote := r.mover.command, r.mover.remoteControl
	var stop, limits func(context.Context, string) (string, error)
	if b := r.opts.Background; b != nil {
		background, stop, limits, remote = b.background, b.stopCommand, b.limitsCommand, b.remoteCommand
	}
	var tui slash.TUIController // stays a nil interface without a screen
	if r.tui != nil {
		tui = r.tui
	}
	return slash.NewRouter(slash.Options{
		Models:        instance.LLMRouter,
		Session:       &replSessionController{session: r.session, active: r.active, skills: instance.Skills, agents: instance.Agents, app: instance, subagents: instance.Subagents, mcp: instance.MCP, tools: instance.Tools, todos: instance.Todos, reads: instance.ReadTracker, dap: instance.DAP, browser: instance.Browser, activity: r.activity, warn: instance.warnOnce, left: r.startOver},
		Compactor:     sessionCompactorAdapter{app: instance, session: r.session, router: instance.LLMRouter, active: r.active},
		Config:        instance.Config,
		Workspace:     instance.Workspace,
		Permissions:   authorizerSlashAdapter{auth: instance.Authorizer},
		RemoteTrust:   appRemoteTrust{app: instance},
		GitStatus:     instance.gitStatus,
		CopyText:      screenCopier(r.screen),
		PinnedMemory:  instance.PinnedMemory,
		UserMemory:    instance.UserMemory,
		OnUserMemory:  instance.syncSoon,
		Resumer:       r.resumer,
		Picker:        loopPrompter{r.prompter, r.pressed},
		TermWidth:     r.termWidth,
		LSP:           instance.LSP,
		Debug:         instance.DAP,
		MCP:           instance.mcpController(),
		Background:    appBackgroundAdapter{app: instance},
		Skills:        instance.Skills,
		Agents:        instance.Agents,
		ApproveAgents: r.prompter.ApproveProjectAgents,
		EditAgentFile: newAgentEditorRunner(instance, r.prompter, runOnTerminal, nil),
		SandboxStatus: &sbStatus,
		AgreeToMode:   r.agreeToMode,
		SecretEnv:     r.opts.SecretEnv,
		ToolPacks:     instance.toolSelection.Summary(),
		CheckSQLite: func(checkCtx context.Context) error {
			_, err := instance.StateDB.DB(checkCtx)
			return err
		},
		IndexStatus:  instance.Index.Status,
		MemoryStatus: instance.memoryDoctorStatus,
		ContextUse:   r.contextStatus,
		Terminal:     r.terminal,
		TerminalGap:  tmuxGap,
		Setup:        r.setUpAgain,
		CheckKey: func(ctx context.Context, p config.ProviderConfig) (res ui.KeyCheck) {
			r.prompter.During(checkingKey(p.BaseURL), func() { res = r.opts.checkKey(ctx, p) })
			return res
		},
		CheckRemote: func(ctx context.Context, baseURL string, key config.Secret) (res ui.KeyCheck) {
			r.prompter.During(checkingKey(baseURL), func() { res = r.opts.checkRemote(ctx, baseURL, key) })
			return res
		},
		ConnectProject: instance.connectProject,
		ProjectWaits:   instance.projectWaits,
		ChatGPT:        instance.chatGPT,
		OpenSignIn:     instance.openSignIn,
		Reload:         func() (config.Config, error) { return instance.reloadProviders(r.opts) },
		TUI:            tui,
		Settings:       r.settings(),
		MemoryGraph:    instance.memoryGraphReader(),
		MemoryKey:      instance.memoryRepoKey,
		MemoryProject:  instance.memoryProject,
		SyncMemory:     instance.syncMemoryNow,
		ShareWork:      instance.shareWork,
		SharesWork: func(ctx context.Context) bool {
			on, _ := instance.currentRemoteSync().SharesWork(ctx)
			return on
		},
		ForgetFact: instance.forgetFact,
		ShareNote:  instance.shareNote,
		SyncFails:  func(ctx context.Context) bool { return instance.syncTrouble(ctx) != nil },
		TellNote: func(note string) {
			r.session.AddUserContext(ui.ContextBlock("memory_note", "The user pinned this to MEMORY.md, the memory of the project:\n"+note))
		},
		GraphView: r.prompter,
		Artifacts: r.artifacts.command,
		Tasks:     r.activity.TaskList,
		Conversation: slash.ConversationCommands{
			Rewind: r.rewind.command, Rename: r.resumer.rename, Fork: r.rewind.fork, Export: r.resumer.export,
			Worktrees: r.changes.worktrees, Diff: r.changes.diff, Loop: r.loopCmd.command, Aside: r.aside,
			Swarm: instance.swarm().command, Teamwork: instance.teamwork().command, Goal: r.goal.command, Study: r.app.study().command, Recap: r.recap,
			Background: background, Stop: stop, Limits: limits, Answers: r.resumer.answers, RemoteControl: remote,
			MayExport: r.resumer.mayExport, LoosensLimits: r.opts.Background.loosens,
		},
	})
}

// settings are the rows of /config.
func (r *repl) settings() []slash.Setting {
	if r.tui == nil || r.opts.Background != nil {
		return nil
	}
	return slices.Concat(r.plainSettings(), []slash.Setting{r.tui.setting(), r.suggest.setting(), r.webSetting()},
		newToolSettings(r.prompter, r.app.Config, r.app.Workspace).settings())
}

// setUpAgain is /setup.
func (r *repl) setUpAgain(ctx context.Context) (string, error) {
	summary, notes, completed, err := r.app.runInteractiveOnboarding(ctx, r.prompter, r.opts)
	if err != nil {
		return "", err
	}
	if router := r.router.Load(); completed && router != nil {
		router.SetConfig(r.app.Config)
	}
	return setupOutcome(summary, notes, completed), nil
}
