package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const doubleCtrlCExitWindow = 2 * time.Second

func runInteractiveREPL(
	ctx context.Context,
	instance *app,
	renderer *ui.Renderer,
	styles ui.Styles,
	stdin io.Reader,
	stdout io.Writer,
	opts cliOptions,
) error {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pressed := new(atomic.Bool)
	ctx = context.WithValue(ctx, interruptNote{}, pressed)

	mascot := fileMascot{path: filepath.Join(instance.Workspace.HomeDir, "mascot.txt")}
	tty := opts.Terminal
	if tty == nil {
		tty = ui.NewOSTerminal(stdin, stdout)
	}
	termWidth := func() int {
		cols, _, err := tty.Size()
		if err != nil {
			return 0
		}
		return cols
	}
	// On a terminal all output goes through a Screen, which passes it through
	// in classic mode and draws the fullscreen renderer otherwise.
	out := stdout
	var screen *ui.Screen
	if tty.IsTerminal() && (isTerminalWriter(stdout) || opts.OutputTerminal) {
		screen = ui.NewScreen(stdout, tty, styles)
		screen.SetClipboard(func(text string) error { return writeClipboardText(ctx, text) })
		renderer = ui.NewRenderer(screen, styles)
		out = screen
	}
	renderer.SetInteractive(termWidth)
	if isTerminalWriter(stdout) {
		renderer.SetLinks(ui.LinkOptions{
			Enabled:     config.TerminalHyperlinks(),
			ResolvePath: workspaceLinkResolver(instance.Workspace),
			Images:      imageProtocol(config.TerminalImages()),
		})
	}

	// The small axolotl sits at the right edge above the prompt; nil (no pet)
	// when colors are off, which includes pipes and NO_COLOR. Only a Screen
	// knows whether the banner's mascot is still in view, so without one
	// (input that is not a terminal) there is no pet either.
	if screen != nil {
		instance.Pet = ui.NewAxolotlPet(styles)
	}
	renderer.AttachPet(instance.Pet)
	var slashRouter *slash.Router
	var editor *ui.Editor
	instance.Files = codeindex.NewFileList(codeindex.FileListOptions{
		Workspace:     instance.Workspace,
		WorkspaceRoot: instance.WorkspaceRoot,
		OnUpdate: func() {
			if editor != nil {
				editor.RefreshMenu()
			}
		},
	})
	history := newPromptHistory(instance.Workspace.ProjectStateDir)
	editor = ui.NewEditor(ui.EditorOptions{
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
		Out:      out,
		Styles:   styles,
		Terminal: opts.Terminal, DialogQuiet: opts.DialogQuiet,
		Screen: screen,
		Pet:    instance.Pet,
		OnShiftTab: func() string {
			next := instance.Authorizer.CycleMode()
			return promptForMode(next)
		},
		Status: func() (string, ui.Tone) {
			return "? for shortcuts", modeView(instance.Authorizer.Mode(), instance.Authorizer.SandboxAvailable()).tone
		},
		Footer: func() (string, ui.Tone, string) {
			v := modeView(instance.Authorizer.Mode(), instance.Authorizer.SandboxAvailable())
			return v.label, v.tone, instance.footerDetail()
		},
		Placeholder: func() string {
			return modeView(instance.Authorizer.Mode(), instance.Authorizer.SandboxAvailable()).placeholder
		},
		Commands: func() []ui.SlashItem { return slashMenu(slashRouter) },
	})

	// A panic on any goroutine leaves the terminal as an open prompt or
	// fullscreen set it (raw mode, key reporting, the alternate screen)
	// unless it is put back before the process ends. The headless browser
	// leads its own session, so it would outlive kode unless killed here.
	crash.SetHook(func() {
		editor.RestoreTerminal()
		if instance.Browser != nil {
			_ = instance.Browser.Close()
		}
	})
	defer crash.SetHook(nil)
	defer crash.Recover()
	// Runs last, after fullscreen printed the conversation into the normal
	// screen, so the hint is the final line in the scrollback.
	var resumeHint func()
	defer func() {
		if resumeHint != nil {
			resumeHint()
		}
	}()

	// The spinner runs only on a color terminal: styles are colorless for
	// pipes and NO_COLOR.
	activity := ui.NewActivity(renderer, !styles.NoColor(), termWidth)
	instance.activity = activity // the first setup shows the address of a sign-in
	// The spinner keeps running until the first row of an answer is printed;
	// a long paragraph can stream for a while before its first row is final.
	// That row starts a new block, one blank line after tool lines.
	blocks := &turnBlocks{}
	renderer.OnStreamOutput(func() {
		activity.Streaming()
		if blocks.enter(blockAnswer) {
			renderer.BlankLine()
		}
	})
	activity.AttachPet(instance.Pet)
	activity.SetHeight(func() int {
		_, rows, err := tty.Size()
		if err != nil {
			return 0
		}
		return rows
	})
	grants := instance.approvalGrants()
	prompter := ui.NewPrompter(ui.PrompterOptions{
		Editor:       editor,
		Out:          out,
		Styles:       styles,
		Activity:     activity,
		OnShellGrant: grants.grantShell,
		OnEditGrant:  grants.grantEdits,
		OnWebGrant:   grants.grantWeb,
		OnMCPGrant:   grants.grantMCP,
	})

	// tuiCtl stays a nil interface without a terminal.
	var tuiCtl slash.TUIController
	var tui *tuiSwitch
	if screen != nil {
		tui = &tuiSwitch{
			ctx:      ctx,
			editor:   editor,
			renderer: renderer,
			screen:   screen,
			cfgPath:  filepath.Join(instance.Workspace.HomeDir, "config.yaml"),
			homeDir:  instance.Workspace.UserHomeDir,
			envVar:   instance.Config.UI.TUIEnv,
		}
		if startFullscreen(instance.Config.UI, true) {
			if err := tui.set(true); err != nil {
				renderer.Warn("fullscreen unavailable, using classic: " + err.Error())
			}
		}
		tuiCtl = tui
		// Leaving prints the conversation into the normal screen.
		defer func() { _ = editor.SetFullscreen(ctx, false) }()
	}

	// Claude Code-style automatic first-run onboarding when ~/.kode/config.yaml
	// does not exist and no API key (or local endpoint) is configured yet. It
	// runs once fullscreen is on, so the wizard and its result stay in the
	// conversation instead of being hidden by the alternate screen.
	if tty.IsTerminal() && config.NeedsOnboarding(instance.Workspace.HomeDir, instance.Config) {
		summary, notes, completed, obErr := instance.runInteractiveOnboarding(ctx, prompter, opts)
		if obErr != nil {
			return obErr
		}
		if !completed {
			renderer.Info("setup cancelled — run kode again or kode init when ready")
			return nil
		}
		showSetup(renderer, summary, notes)
		renderer.BlankLine()
	}

	banner := ui.BannerInfo{
		Version:   currentVersion().Version,
		MainModel: instance.LLMRouter.ModelsSnapshot().Main.Model,
		FastModel: instance.LLMRouter.ModelsSnapshot().Fast.Model,
		CWD:       instance.Workspace.CWD,
		HomeDir:   instance.Workspace.UserHomeDir,
	}
	if isTerminalWriter(stdout) {
		pick := pickStartupMascot(mascot, styles)
		banner.Mascot, banner.Art, banner.ArtWidth = pick.Mascot, pick.Art, pick.ArtWidth
		banner.Width = termWidth()
		// The color sprite greets for about a second; the prompt takes keys
		// meanwhile.
		banner.Intro = pick.Art != nil
	}
	renderer.Banner(banner)
	// Settings the project config asked for but was not allowed to change.
	for _, n := range instance.Config.Notices {
		renderer.Warn(n)
	}

	if instance.Workspace.WorktreeRoot == "/" || (instance.Workspace.UserHomeDir != "" && instance.Workspace.WorktreeRoot == instance.Workspace.UserHomeDir) {
		renderer.Warn("running inside $HOME or /: ~/.kode stays blocked, but a project directory is a safer place to start")
	}
	if err := instance.attachTools(ctx, prompter, activity); err != nil {
		return err
	}
	instance.footerChanged = editor.RefreshFooter
	if instance.Tools != nil {
		instance.Tools.SetOnBackgroundChange(instance.footerChanged)
	}

	session, loop, err := instance.newAgentLoop(prompter, activityHooks(activity, "[sub-agent] "))
	if err != nil {
		return err
	}
	defer forgetBackgroundTasks(ctx, instance.Subagents)
	activeSess := newActiveSession()
	instance.Artifacts.SetSession(activeSess.currentID)
	instance.Tools.SetSession(activeSess.currentID)
	resumer := &appSessionResumer{app: instance, session: session, active: activeSess, transcript: renderer}
	artifacts := &artifactUI{
		app: instance, store: instance.Artifacts, prompter: prompter, renderer: renderer,
		session: session, active: activeSess, now: nowFn,
		runTerminal: runOnTerminal, openFile: instance.openWithSystem,
	}
	changes := newChangesUI(artifacts)
	changes.prompter = loopPrompter{prompter, pressed}
	loopCmd := &promptLoop{app: instance, editor: editor, renderer: renderer, active: activeSess, now: nowFn, terminal: tty.IsTerminal(), signals: opts.InterruptCh, pressed: pressed}
	rewind := &rewindUI{
		app: instance, prompter: prompter, session: session, active: activeSess,
		onConversationRewound: func(prompt string) {
			if screen.ClearConversation() {
				renderer.Transcript(session.History(), instance.toolCallLabel)
				renderer.BlankLine()
			}
			editor.SetDraft(prompt)
		},
	}
	if tui != nil {
		tui.history, tui.label = session.History, instance.toolCallLabel
	}
	resumeHint = func() {
		if id, ok := activeSess.savedID(); ok {
			_, _ = io.WriteString(stdout, styles.Dim("Resume this session with: kode --resume "+ui.TermSafe(id))+"\n")
		}
	}
	startSource := "startup"
	if strings.TrimSpace(opts.ResumeSession) != "" {
		if rErr := resumer.resumeAtStart(ctx, opts); rErr != nil {
			return rErr
		}
		startSource = "resume"
	}
	if err := instance.fireSessionStart(ctx, session, startSource); err != nil {
		return err
	}

	sbStatus := instance.SandboxStatus
	slashRouter = slash.NewRouter(slash.Options{
		Models:        instance.LLMRouter,
		Session:       &replSessionController{session: session, active: activeSess, skills: instance.Skills, agents: instance.Agents, subagents: instance.Subagents, mcp: instance.MCP, tools: instance.Tools, todos: instance.Todos, reads: instance.ReadTracker, dap: instance.DAP, browser: instance.Browser, activity: activity, warn: instance.warnOnce},
		Compactor:     sessionCompactorAdapter{app: instance, session: session, router: instance.LLMRouter, active: activeSess},
		Config:        instance.Config,
		Workspace:     instance.Workspace,
		Mascot:        mascot,
		Permissions:   authorizerSlashAdapter{auth: instance.Authorizer},
		RemoteTrust:   appRemoteTrust{app: instance},
		GitStatus:     instance.gitStatus,
		CopyText:      screenCopier(screen),
		PinnedMemory:  instance.PinnedMemory,
		Resumer:       resumer,
		Picker:        loopPrompter{prompter, pressed},
		TermWidth:     termWidth,
		LSP:           instance.LSP,
		Debug:         instance.DAP,
		MCP:           instance.mcpController(),
		Background:    appBackgroundAdapter{app: instance},
		Skills:        instance.Skills,
		Agents:        instance.Agents,
		ApproveAgents: prompter.ApproveProjectAgents,
		EditAgentFile: newAgentEditorRunner(instance, prompter, runOnTerminal, nil),
		SandboxStatus: &sbStatus,
		SecretEnv:     opts.SecretEnv,
		ToolPacks:     instance.toolSelection.Summary(),
		CheckSQLite: func(checkCtx context.Context) error {
			_, err := instance.StateDB.DB(checkCtx)
			return err
		},
		IndexStatus:  instance.Index.Status,
		MemoryStatus: instance.memoryDoctorStatus,
		Setup: func(setupCtx context.Context) (string, error) {
			summary, notes, completed, setupErr := instance.runInteractiveOnboarding(setupCtx, prompter, opts)
			if setupErr != nil {
				return "", setupErr
			}
			if completed && slashRouter != nil {
				slashRouter.SetConfig(instance.Config)
			}
			return setupOutcome(summary, notes, completed), nil
		},
		CheckKey:     opts.checkKey,
		CheckRemote:  opts.checkRemote,
		ChatGPT:      instance.chatGPT,
		OpenSignIn:   instance.openSignIn,
		Reload:       func() (config.Config, error) { return instance.reloadProviders(opts) },
		TUI:          tuiCtl,
		MemoryGraph:  instance.memoryGraphReader(),
		MemoryKey:    instance.memoryRepoKey,
		GraphView:    prompter,
		Artifacts:    artifacts.command,
		Conversation: slash.ConversationCommands{Rewind: rewind.command, Rename: resumer.rename, Fork: rewind.fork, Export: resumer.export, Worktrees: changes.worktrees, Diff: changes.diff, Loop: loopCmd.command},
	})

	var lastEmptyCtrlC time.Time
	ctxWarn := &contextWarning{}
	turn := func(prompt string, images []llm.Image) {
		defer quietStatusKey(tty)()
		blocks.reset()
		if n := artifacts.deliverComments(ctx); n > 0 {
			activity.Info(fmt.Sprintf("sent %d artifact %s with this message", n, plural(n, "comment", "comments")))
		}
		if executeInteractiveChatTurn(ctx, instance, session, activeSess, loop, renderer, activity, blocks, ctxWarn, prompt, images, editor.TakeSendNow, opts.InterruptCh) {
			renderer.BlankLine()
		} else {
			loopCmd.turnFailed()
		}
	}

	// Every block the loop prints ends with one blank line, so the input box
	// and the next block always sit one blank line below it. The banner
	// (and a restored transcript) end the same way.
	renderer.BlankLine()
	if tty.IsTerminal() {
		instance.Files.WarmAsync()
	}
	pending := strings.TrimSpace(opts.InitialPrompt)
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		loopCmd.lineDone()

		var line string
		var images []llm.Image
		bash := false
		if pending != "" {
			line, pending = pending, ""
			editor.Submit(promptForMode(instance.Authorizer.Mode()), line)
		} else {
			var readErr error
			line, readErr = loopCmd.readLine(ctx, promptForMode(instance.Authorizer.Mode()))
			if readErr != nil {
				if errors.Is(readErr, io.EOF) || errors.Is(readErr, context.Canceled) {
					return nil
				}
				if errors.Is(readErr, ui.ErrRewindRequested) {
					lastEmptyCtrlC = time.Time{}
					rewindCtx, stopRewind := withInterruptCancel(ctx, opts.InterruptCh)
					rewindOut, rErr := rewind.command(rewindCtx, "")
					stopRewind()
					if rErr != nil {
						renderer.Error(rErr.Error())
						continue
					}
					if rewindOut != "" && rewindOut != "cancelled" {
						renderer.Info(rewindOut)
						renderer.BlankLine()
					}
					continue
				}
				if errors.Is(readErr, ui.ErrInputInterrupted) {
					now := nowFn()
					if !lastEmptyCtrlC.IsZero() && now.Sub(lastEmptyCtrlC) <= doubleCtrlCExitWindow {
						return nil
					}
					lastEmptyCtrlC = now
					editor.SetNotice("press ctrl+c again to exit (or type /quit)")
					continue
				}
				return readErr
			}
			images = loopCmd.takeImages()
			bash = editor.TakeBash()
		}

		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lastEmptyCtrlC = time.Time{}

		// A line sent from bash mode runs as a shell command; its output
		// sits right under its line, like a slash command's result.
		if bash {
			runBashMode(ctx, instance, session, activeSess, renderer, activity, line, opts.InterruptCh)
			instance.Files.Invalidate()
			renderer.BlankLine()
			continue
		}

		slashRes, slashErr := loopCmd.dispatch(ctx, slashRouter, trimmed)
		if !slashRes.Handled {
			expandedPrompt := line
			var notices []tools.MentionNotice
			if instance.Tools != nil {
				exp := instance.Tools.ExpandMentions(ctx, line)
				expandedPrompt, notices = exp.Prompt, exp.Notices
				renderMentionNotices(renderer, notices)
			}
			// One blank line under the sent line (or its attachment rows); piped input shows none unless attachments printed.
			if tty.IsTerminal() || len(notices) > 0 {
				renderer.BlankLine()
			}
			turn(expandedPrompt, images)
			instance.Files.Invalidate()
			continue
		}
		if slashRes.Quit {
			return nil
		}
		// A command's result or error sits right under its line; Error
		// keeps its own blank lines.
		if slashErr != nil {
			loopCmd.commandFailed(ctx, slashErr)
			continue
		}
		out := slashRes.Output
		if slashRes.Skill != "" {
			out = strings.TrimSpace(out + "\nskill " + slashRes.Skill + " loaded")
		}
		if out != "" {
			renderer.CommandResult(out)
		}
		agentPrompt := slashRes.AgentPrompt
		if agentPrompt != "" && instance.Tools != nil {
			if _, skillArgs, ok := slash.ParseSlash(trimmed); ok && strings.ContainsRune(skillArgs, '@') {
				exp := instance.Tools.ExpandMentions(ctx, skillArgs)
				renderMentionNotices(renderer, exp.Notices)
				if idx := strings.Index(exp.Prompt, "\n\n<attached_files"); idx >= 0 {
					agentPrompt += exp.Prompt[idx:]
				}
			}
		}
		renderer.BlankLine()
		if agentPrompt != "" {
			release := func() {}
			if name, _, _ := slash.ParseSlash(trimmed); name == "init" && instance.Tools != nil {
				release = instance.Tools.AskBeforeReplacing(slash.InitRulesFile)
			}
			turn(agentPrompt, images)
			release()
			instance.Files.Invalidate()
		}
	}
}

// quietStatusKey keeps ctrl+t for the next prompt and returns what undoes that.
// In classic mode the terminal stays in its normal mode during a turn, where
// the key would make the macOS kernel print its status line into the
// transcript.
func quietStatusKey(tty ui.Terminal) (restore func()) {
	if q, ok := tty.(interface{ QuietStatusKey() (func(), error) }); ok {
		if restore, err := q.QuietStatusKey(); err == nil {
			return restore
		}
	}
	return func() {}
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
	// history and label reprint the conversation when fullscreen starts
	// mid-session; nil before the session exists.
	history func() []llm.Message
	label   func(name, args string) string
}

func (t *tuiSwitch) Renderer() string {
	if t.screen.Active() {
		return config.TUIFullscreen
	}
	return config.TUIClassic
}

// set turns fullscreen on or off; inline images draw only in classic.
func (t *tuiSwitch) set(on bool) error {
	t.renderer.SetInlineImages(!on)
	if err := t.editor.SetFullscreen(t.ctx, on); err != nil {
		t.renderer.SetInlineImages(true)
		return err
	}
	return nil
}

func (t *tuiSwitch) SetRenderer(_ context.Context, name string) (string, error) {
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
	msg := "renderer: " + name
	saved, err := config.SaveTUI(t.cfgPath, name)
	switch {
	case err != nil:
		msg += " for this session; not saved: " + err.Error()
	case !saved:
		msg += " for this session; add ui.tui: " + name + " to " + path + " to keep it"
	default:
		msg += ", saved as ui.tui in " + path
	}
	if t.envVar != "" {
		msg += "\n" + t.envVar + " is set and decides the renderer at startup"
	}
	return msg, nil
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

// retryNotice shows that the model is asked again, and ends what the failed try
// had printed: takeStream returns its stream, nil when it printed nothing.
func retryNotice(activity *ui.Activity, takeStream func() *ui.StreamSession) llm.RetryNoticeFunc {
	return func(attempt, maxAttempts int, delay time.Duration, err error) {
		if s := takeStream(); s != nil {
			_ = s.Finish()
			if s.WroteText() {
				activity.Info("the answer broke off; asking for it again")
			}
		}
		delay = max(delay.Round(100*time.Millisecond), 100*time.Millisecond)
		reason := ""
		if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
			reason = fmt.Sprintf("HTTP %d · ", status.StatusCode)
		}
		activity.Thinking(0) // the status line went when the answer began
		activity.Detail(fmt.Sprintf("%sretrying in %s (%d/%d)", reason, delay, attempt, maxAttempts))
	}
}

func executeInteractiveChatTurn(
	ctx context.Context,
	instance *app,
	session *agent.Session,
	activeSess *activeSession,
	loop *agent.Loop,
	renderer *ui.Renderer,
	activity *ui.Activity,
	blocks *turnBlocks,
	ctxWarn *contextWarning,
	prompt string,
	images []llm.Image,
	// sendNow takes the queued messages the user chose to send into this
	// turn; nil sends none.
	sendNow func() []ui.SentNow,
	interruptCh <-chan os.Signal,
) (endBlank bool) {
	turnCtx, stopTurn := withInterruptCancel(ctx, interruptCh)
	defer stopTurn()

	var streamMu sync.Mutex
	var activeStream *ui.StreamSession
	ensureStream := func() *ui.StreamSession {
		streamMu.Lock()
		defer streamMu.Unlock()
		if activeStream == nil {
			activeStream = renderer.BeginStream()
		}
		return activeStream
	}
	takeStream := func() *ui.StreamSession {
		streamMu.Lock()
		defer streamMu.Unlock()
		s := activeStream
		activeStream = nil
		return s
	}
	flushStream := func() error {
		if s := takeStream(); s != nil {
			return s.Finish()
		}
		return nil
	}
	turnCtx = llm.WithRetryNotice(turnCtx, retryNotice(activity, takeStream))

	hooks := activityHooks(activity, "")
	startTool := hooks.OnToolStart
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		if blocks.enter(blockTools) {
			activity.Info("")
		}
		startTool(ev)
	}
	hooks.OnStepStart = activity.Thinking
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		s := ensureStream()
		if ev.ReasoningDelta != "" {
			if wErr := s.WriteReasoning(ev.ReasoningDelta); wErr != nil {
				return wErr
			}
		}
		if ev.TextDelta != "" {
			if wErr := s.WriteText(ev.TextDelta); wErr != nil {
				return wErr
			}
		}
		return nil
	}
	hooks.OnStepComplete = func(_ int, _ bool) error {
		return flushStream()
	}
	instance.deliverTaskResults(session)
	hooks.TakeUserMessages = instance.Subagents.TakeBackgroundResults
	if sendNow != nil {
		// Each message shows where it joins the conversation: after the
		// step's tool lines, before the model's next reply.
		hooks.TakeUserMessages = func() []string {
			texts := instance.Subagents.TakeBackgroundResults()
			for _, m := range sendNow() {
				if blocks.enter(blockPrompt) {
					activity.Info("")
				}
				activity.UserMessage(m.Shown)
				text := m.Text
				instance.Authorizer.UserSaid(text)
				if instance.Tools != nil {
					exp := instance.Tools.ExpandMentions(turnCtx, text)
					text = exp.Prompt
					for _, n := range exp.Notices {
						if n.Refused {
							activity.Info("Refused @" + n.Path + ": " + n.Detail)
						} else {
							activity.Info("Read " + n.Path + " (" + n.Detail + ")")
						}
					}
				}
				texts = append(texts, text)
			}
			return texts
		}
	}
	endTurn := activeSess.beginTurn(instance, session)
	instance.Authorizer.UserSaid(ui.TypedText(prompt))
	outcome, err := loop.RunTurnWithImages(turnCtx, prompt, images, hooks)
	endTurn()
	activity.Finish()
	_ = flushStream()
	activeSess.saveBestEffort(ctx, instance, session)
	// Interrupted and Error print their own blank line after them; every
	// other ending leaves it to the caller.
	if err != nil {
		if (errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted)) && ctx.Err() == nil {
			renderer.Interrupted()
			return false
		}
		renderer.ErrorWithHint(err.Error(), modelErrorHint(err))
		return false
	}

	if outcome.Notice != "" {
		renderer.Info(outcome.Notice)
	}
	// A declined action already explains the stop in its notice.
	if outcome.StoppedByUser && outcome.Notice == "" {
		renderer.Info("stopped")
	}
	if outcome.HasUsage {
		renderer.TurnFooter(outcome.LastUsage, outcome.ContextWindow)
		if msg := ctxWarn.check(ui.ContextPercent(outcome.LastUsage, outcome.ContextWindow)); msg != "" {
			renderer.Info(msg)
		}
	}
	return true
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

// setupOutcome is what /setup prints when it ends.
func setupOutcome(summary string, notes []string, completed bool) string {
	if !completed {
		return "setup cancelled (no files changed)"
	}
	return strings.Join(append([]string{"✓ " + summary}, notes...), "\n  [info] ")
}
