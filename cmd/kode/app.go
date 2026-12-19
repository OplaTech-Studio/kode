package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/term"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// cliOptions holds parsed command-line execution parameters.
type cliOptions struct {
	CWD           string
	HomeDir       string
	ModelOverride string
	PrintPrompt   string
	OutputFormat  string // --output-format: text (default), json or stream-json
	// InitialPrompt, given as a plain argument, is sent as the first message
	// of the interactive session.
	InitialPrompt  string
	ResumeSession  string
	PermissionMode string   // --permission-mode; overrides permissions.default_mode
	Allow          []string // --allow prefixes; this session only, never persisted
	ShowVersion    bool
	RunInit        bool
	InterruptCh    <-chan os.Signal
	Terminal       ui.Terminal
	// OutputTerminal treats stdout as a terminal, for tests that pass a fake
	// Terminal and capture the output.
	OutputTerminal bool
	Now            func() time.Time
	// CommandRunner replaces the process runner of the session's tools and
	// bash mode, for tests that must not start real processes; nil runs them.
	CommandRunner tools.CommandRunner
	// BackgroundStarter replaces how the bash tool starts background
	// processes, for tests; nil starts them in the sandbox.
	BackgroundStarter tools.BackgroundStarter
	// KeyCheckTransport carries setup's one API key check, for tests that
	// must not reach the network; nil uses the real one.
	KeyCheckTransport http.RoundTripper
	// SecretEnv is what startup did with the secrets in kode's environment,
	// for /doctor; nil leaves the line out.
	SecretEnv *config.SecretEnvStatus
}

// app owns the hand-wired dependencies for a CLI invocation.
type app struct {
	Config    config.Config
	Workspace config.WorkspacePaths
	// worktreeSweep runs the leftover-worktree sweep once, on the first task
	// that asks for a worktree, to keep it off the startup path.
	worktreeSweep  sync.Once
	WorkspaceRoot  *os.Root
	SelfExecutable string
	SandboxStatus  sandbox.Status
	Authorizer     *agent.Authorizer
	ReadTracker    *tools.ReadTracker
	Todos          *tools.TodoStore
	Checkpoints    *tools.CheckpointStore
	Tools          *tools.Registry
	toolsRef       atomic.Pointer[tools.Registry]
	// Files is the lazy workspace path cache backing the "@" mention menu.
	Files *codeindex.FileList
	// Index is the code index of the main worktree, for /doctor.
	Index        *codeindex.Indexer
	LSP          *lsp.Manager
	DAP          *dap.Manager
	MCP          *mcp.Manager
	Skills       *slash.Catalog
	Agents       *agent.CustomAgentsCatalog
	Subagents    *agent.SubagentExecutor
	SubdirRules  *memory.SubdirTracker
	PinnedMemory *memory.PinnedStore
	Sessions     *memory.SessionStore
	MemoryGraph  *sqlitegraph.Graph
	// Artifacts keeps the plans and documents the agent writes for the user.
	Artifacts  *artifact.Store
	Browser    *browser.Manager
	RemoteSync *remotesync.Syncer
	RepoKeys   *remotesync.KeyResolver
	// commandRunner is cliOptions.CommandRunner.
	commandRunner tools.CommandRunner
	// backgroundStarter is cliOptions.BackgroundStarter.
	backgroundStarter tools.BackgroundStarter
	// activity shows tool progress; set by attachTools, nil in tests.
	activity *ui.Activity
	notices  onceNotices
	// Pet is the prompt-side mascot; the agent loop switches its state.
	Pet         *ui.Pet
	Logger      *zap.Logger
	HTTPClients map[string]*httpclient.Client
	LLMRouter   *llm.Router
	StateDB     *sqlite.LazyDB
	logCloser   io.Closer
}

func newApp(opts cliOptions) (*app, error) {
	ws, err := config.ResolveWorkspace(opts.CWD, opts.HomeDir)
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(
		config.WithGlobalConfigPath(filepath.Join(ws.HomeDir, "config.yaml")),
		config.WithProjectConfigPath(filepath.Join(ws.WorktreeRoot, ".kode.yaml")),
		config.WithDotEnvPath(filepath.Join(ws.HomeDir, ".env")),
	)
	if err != nil {
		return nil, err
	}

	if err := applySessionOverrides(&cfg, opts); err != nil {
		return nil, err
	}

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %s: %w", ws.WorktreeRoot, err)
	}

	logger, logCloser, err := logging.NewFileLogger(logging.FileOptions{
		Path:         ws.LogFilePath,
		Level:        cfg.Log.Level,
		MaxSizeBytes: cfg.Log.MaxSizeBytes,
	})
	if err != nil {
		_ = wsRoot.Close()
		return nil, err
	}

	httpClients, llmClients := buildProviderClients(cfg)

	llmRouter, err := llm.NewRouter(llmClients, cfg.Models)
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}

	stateDB := sqlite.NewLazy(ws.StateDBPath, allStateMigrations())

	subdirRules, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
	})
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}
	pinnedMem := memory.NewPinnedStore(ws.ProjectStateDir)
	sessionStore := memory.NewSessionStore(stateDB)
	// One cached resolver for the process: the outbox stamps rows with the key and the syncer
	// pushes by it, so both must see the same value, resolved once.
	repoKeys := remotesync.NewWorkspaceKeyResolver(ws)
	memGraph := sqlitegraph.New(sqlitegraph.Options{
		DB:           stateDB,
		EnableOutbox: cfg.Remote.Mode == "sync",
		OutboxKey:    repoKeys.KeyOrEmpty,
	})

	selfExe, _ := os.Executable()
	sbStatus := sandbox.Detect(selfExe)

	authorizer, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		HomeKodeDir:         ws.HomeDir,
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxAvailable:    sbStatus.Available,
		GlobalConfigPath:    filepath.Join(ws.HomeDir, "config.yaml"),
		RepoRules:           cfg.RepoPermissions,
		SessionAllow:        opts.Allow,
	})
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}

	return &app{
		Config:            cfg,
		Workspace:         ws,
		WorkspaceRoot:     wsRoot,
		SelfExecutable:    selfExe,
		SandboxStatus:     sbStatus,
		Authorizer:        authorizer,
		ReadTracker:       tools.NewReadTracker(),
		Todos:             tools.NewTodoStore(nil),
		SubdirRules:       subdirRules,
		PinnedMemory:      pinnedMem,
		Sessions:          sessionStore,
		MemoryGraph:       memGraph,
		Artifacts:         artifact.NewStore(filepath.Join(ws.ProjectStateDir, "artifacts")),
		RepoKeys:          repoKeys,
		Logger:            logger,
		HTTPClients:       httpClients,
		LLMRouter:         llmRouter,
		StateDB:           stateDB,
		logCloser:         logCloser,
		commandRunner:     opts.CommandRunner,
		backgroundStarter: opts.BackgroundStarter,
	}, nil
}

func allStateMigrations() []sqlite.Migration {
	out := slices.Clone(codeindex.Migrations())
	out = append(out, memory.Migrations()...)
	return out
}

// isHeadless reports whether nobody is at the terminal to approve plans
// (-p / non-interactive). An explicit plan-mode start is not headless:
// there the plan is the deliverable, so it keeps the full tool set.
func (a *app) isHeadless(approver tools.Approver) bool {
	if _, interactive := approver.(*ui.Prompter); interactive {
		return false
	}
	return a.Authorizer == nil || a.Authorizer.Mode() != agent.ModePlan
}

// autoMode reports whether the session is in auto mode now.
func (a *app) autoMode() bool {
	return a.Authorizer != nil && a.Authorizer.Mode() == agent.ModeAuto
}

// notice prints one dim line of untrusted text (made safe) in the
// transcript, or on stderr with -p.
func (a *app) notice(text string) {
	if a.activity != nil {
		a.activity.Info(oneLine(text))
	}
}

// serverHost is the host of a server URL, without credentials.
func serverHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// warnOnce logs a failure and shows it once per session (identical texts are
// shown once), so a background problem is visible without repeating.
func (a *app) warnOnce(text string) {
	if a.Logger != nil {
		a.Logger.Warn(text)
	}
	if a.activity != nil {
		// Not cut to oneLine's 120 runes: the notice wraps, and a cut warning
		// (an agent file's validation error, say) hides what to fix.
		a.notices.show(a.activity, oneLineMax(text, maxWarningRunes))
	}
}

// maxWarningRunes bounds one session warning.
const maxWarningRunes = 2000

// onceNotices prints each distinct notice once per session, so a warning that
// every semantic_search repeats reaches the user only the first time.
type onceNotices struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (n *onceNotices) show(act *ui.Activity, text string) {
	n.mu.Lock()
	if n.seen[text] {
		n.mu.Unlock()
		return
	}
	if n.seen == nil {
		n.seen = map[string]bool{}
	}
	n.seen[text] = true
	n.mu.Unlock()
	act.Info(text)
}

func (a *app) Close() error {
	var errs []error
	if a.Files != nil {
		errs = append(errs, a.Files.Close())
	}
	a.toolsRef.Store(nil)
	// MCP servers stop first: their tools live in the registry.
	if a.MCP != nil {
		errs = append(errs, a.MCP.Close())
	}
	if a.Tools != nil {
		errs = append(errs, a.Tools.Close())
	}
	if a.Browser != nil {
		errs = append(errs, a.Browser.Close())
	}
	if a.LSP != nil {
		errs = append(errs, a.LSP.Close())
	}
	if a.DAP != nil {
		errs = append(errs, a.DAP.Close())
	}
	// Stop background embedding and memory sync before the database they
	// write to closes.
	if a.Index != nil {
		errs = append(errs, a.Index.Close())
	}
	if a.RemoteSync != nil {
		errs = append(errs, a.RemoteSync.Close())
	}
	if a.StateDB != nil {
		errs = append(errs, a.StateDB.Close())
	}
	if a.WorkspaceRoot != nil {
		errs = append(errs, a.WorkspaceRoot.Close())
	}
	if a.logCloser != nil {
		errs = append(errs, a.logCloser.Close())
	}
	return errors.Join(errs...)
}

func runApp(ctx context.Context, opts cliOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	if opts.ShowVersion {
		_, err := io.WriteString(stdout, currentVersion().String()+"\n")
		return err
	}

	outputFormat, err := normalizeOutputFormat(opts.OutputFormat)
	if err != nil {
		return err
	}
	hasPrintPrompt := strings.TrimSpace(opts.PrintPrompt) != ""
	jsonMode := outputFormat != outputFormatText
	if jsonMode && !hasPrintPrompt {
		return errors.New("--output-format json and stream-json require -p/--print")
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	startedAt := nowFn()

	instance, err := newApp(opts)
	if err != nil {
		if hasPrintPrompt && jsonMode {
			writeStartupErrorJSON(stdout, startedAt, nowFn, err)
		}
		return wrapScrubbedError(nil, err)
	}
	defer func() { _ = instance.Close() }()

	ctx = logging.WithLogger(ctx, instance.Logger)
	logging.FromContext(ctx).Debug("kode initialized",
		zap.String("repo_id", instance.Workspace.RepoID),
		zap.String("worktree_root", instance.Workspace.WorktreeRoot),
	)

	noColor := instance.Config.NoColor || !isTerminalWriter(stdout)
	styles := ui.NewStyles(noColor)
	renderer := ui.NewRenderer(stdout, styles)

	if opts.RunInit {
		return runInitCommand(ctx, instance, renderer, styles, stdin, stdout, opts)
	}

	if hasPrintPrompt {
		approver := &headlessApprover{w: stderr}
		// Tool activity goes to stderr as plain done lines, so stdout carries
		// only the answer. Structured JSON modes never emit ANSI on stderr either.
		status := ui.NewRenderer(stderr, ui.NewStyles(jsonMode || instance.Config.NoColor || !isTerminalWriter(stderr)))
		for _, n := range instance.Config.Notices {
			status.Warn(n)
		}
		activity := ui.NewActivity(status, false, nil)
		if jsonMode {
			return runStructuredOneShotPrint(ctx, instance, approver, status, activity, stdout, outputFormat, opts.ResumeSession, opts.PrintPrompt, startedAt, nowFn)
		}
		if err := instance.attachTools(ctx, approver, activity); err != nil {
			return err
		}
		return runOneShotPrint(ctx, instance, approver, renderer, status, activity, opts.ResumeSession, opts.PrintPrompt)
	}

	return runInteractiveREPL(ctx, instance, renderer, styles, stdin, stdout, opts)
}

func (a *app) fireSessionStart(ctx context.Context, sess *agent.Session, source string) error {
	if a == nil || a.Tools == nil {
		return nil
	}
	extraCtx, err := a.Tools.RunSessionStart(ctx, source)
	if err != nil {
		return err
	}
	if extraCtx != "" && sess != nil {
		sess.AddUserContext(extraCtx)
	}
	return nil
}

func (a *app) newAgentLoop(approver tools.Approver, subHooks agent.TurnHooks) (*agent.Session, *agent.Loop, error) {
	var skillsLoader func() []agent.SkillSummary
	if a.Skills != nil {
		skillsLoader = a.Skills.AutoSummaries
	}
	var agentsLoader func() []agent.CustomAgent
	if a.Agents != nil {
		agentsLoader = a.Agents.Active
	}
	var lifecycle agent.LifecycleHooks
	if a.Tools != nil {
		lifecycle = a.Tools.LifecycleHooks()
	}
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(a.Tools), agent.SubagentOptions{
		Router:             a.LLMRouter,
		ParentAuthorizer:   a.Authorizer,
		HomeKodeDir:        a.Workspace.HomeDir,
		UserHomeDir:        a.Workspace.UserHomeDir,
		WorktreeRoot:       a.Workspace.WorktreeRoot,
		ProjectStateDir:    a.Workspace.ProjectStateDir,
		SkillsLoader:       skillsLoader,
		CustomAgentsLoader: agentsLoader,
		ScopeBinder:        tools.BindSubagentScope,
		WorktreeFactory:    a.newGitWorktreeFactory(approver),
		Hooks:              subHooks,
		LifecycleHooks:     lifecycle,
	})
	a.Subagents = fullExec

	basePrompt := agent.DefaultSystemPrompt
	if a.isHeadless(approver) {
		basePrompt = agent.HeadlessSystemPrompt
	}
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: basePrompt,
			HomeKodeDir:      a.Workspace.HomeDir,
			UserHomeDir:      a.Workspace.UserHomeDir,
			WorktreeRoot:     a.Workspace.WorktreeRoot,
			ProjectStateDir:  a.Workspace.ProjectStateDir,
			Tools:            fullExec.Specs(),
			ToolsLoader:      fullExec.Specs,
			SkillsLoader:     skillsLoader,
		},
		LifecycleHooks: lifecycle,
	})
	if err != nil {
		return nil, nil, err
	}

	loop := agent.NewLoop(agent.LoopOptions{
		AgentName:          "main",
		MaxTurnInputTokens: a.Config.Agent.MaxTurnInputTokens,
		DisableAutoRecall:  !a.Config.Memory.AutoRecall,
		Session:            sess,
		Router:             a.LLMRouter,
		Executor:           fullExec,
		LifecycleHooks:     lifecycle,
		ScopeContext: func(parentCtx context.Context) context.Context {
			return tools.WithAgentContext(parentCtx, tools.AgentContext{
				Name:        "main",
				Authorizer:  a.Authorizer,
				ReadTracker: a.ReadTracker,
			})
		},
	})
	return sess, loop, nil
}

// activityHooks reports tool progress and budget actions through activity.
// budgetTag prefixes budget lines; sub-agents pass a tag because a
// BudgetAction does not name its agent.
func activityHooks(activity *ui.Activity, budgetTag string) agent.TurnHooks {
	call := func(ev agent.ToolEvent) ui.ToolCall {
		label := ev.Summary
		if strings.TrimSpace(label) == "" {
			label = ev.ToolName
		}
		return ui.ToolCall{Agent: ev.AgentName, Label: label, Step: ev.Step, Index: ev.Index, Count: ev.Count}
	}
	return agent.TurnHooks{
		OnToolStart: func(ev agent.ToolEvent) { activity.Start(call(ev)) },
		OnToolDone: func(ev agent.ToolEvent, res agent.ToolResult) {
			summary := strings.TrimSpace(res.Summary)
			if res.IsError && summary == "" {
				summary = firstLineSummary(res.Content, 80)
			}
			c := call(ev)
			if res.UserRejected {
				c.Declined = true
				summary = "Declined"
				if note := strings.TrimSpace(res.Feedback); note != "" {
					summary += ": " + firstLineSummary(note, 120)
				}
			}
			activity.Done(c, summary, res.IsError)
		},
		OnBudgetAction: func(act agent.BudgetAction) {
			if act.Summary != "" {
				activity.Info(budgetTag + act.Summary)
			}
		},
		OnSubagent: func(ev agent.SubagentEvent) {
			switch ev.Kind {
			case agent.SubagentStarted:
				activity.SubagentStart(call(ev.Parent), ev.Name)
			case agent.SubagentProgress:
				activity.SubagentTokens(ev.Name, ev.Tokens)
			case agent.SubagentFinished:
				if ev.Tokens > 0 {
					activity.SubagentTokens(ev.Name, ev.Tokens)
				}
				activity.SubagentEnd(ev.Name, ev.Final, subagentFailure(ev))
			}
		},
	}
}

// subagentFailure says why a sub-agent ended without an answer, or "" when
// it answered.
func subagentFailure(ev agent.SubagentEvent) string {
	switch {
	case ev.Err != nil && (errors.Is(ev.Err, context.Canceled) || errors.Is(ev.Err, ui.ErrInputInterrupted)):
		return "Interrupted"
	case ev.Err != nil:
		return "Error: " + firstLineSummary(ev.Err.Error(), 120)
	case ev.StoppedByUser:
		return "Stopped: an action was declined"
	}
	return ""
}

func firstLineSummary(content string, maxRunes int) string {
	for line := range strings.SplitSeq(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		runes := []rune(trimmed)
		if len(runes) > maxRunes {
			return string(runes[:maxRunes-1]) + "…"
		}
		return trimmed
	}
	return ""
}

// modelErrorHint points at /model when the provider rejected the model
// itself (unknown or retired), and is "" for every other error.
func modelErrorHint(err error) string {
	apiErr, ok := errors.AsType[*llm.APIError](err)
	if !ok || !apiErr.ModelUnavailable {
		return ""
	}
	name := "the model"
	if apiErr.Model != "" {
		name = `the model "` + apiErr.Model + `"`
	}
	return name + " is not available — pick another with /model or set models.main.model in ~/.kode/config.yaml"
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// activeSession is the persisted identity of the conversation in this
// process: its session row, the revision last saved, and the token usage
// that belongs to it rather than to the whole process.
type activeSession struct {
	mu       sync.Mutex
	id       string
	revision int64
	// usageBase is the usage stored with a resumed session; routerBase is the
	// router total when this session started (resume or /clear).
	usageBase      memory.SessionUsage
	routerBase     memory.SessionUsage
	router         *llm.Router
	lastCheckpoint string
	turnCount      int
	turnSnaps      map[int]turnStateSnapshot
}

func newActiveSession() *activeSession {
	return &activeSession{id: memory.NewUUIDv7()}
}

func routerUsage(r *llm.Router) memory.SessionUsage {
	if r == nil {
		return memory.SessionUsage{}
	}
	sum := r.Summary()
	return memory.SessionUsage{
		InputTokens:       sum.InputTokens,
		CachedInputTokens: sum.CachedInputTokens,
		OutputTokens:      sum.OutputTokens,
	}
}

// reset starts a new session after /clear.
func (s *activeSession) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.id = memory.NewUUIDv7()
	s.revision = 0
	s.usageBase = memory.SessionUsage{}
	s.routerBase = routerUsage(s.router)
	s.lastCheckpoint = ""
	s.turnCount = 0
	s.turnSnaps = nil
}

// currentID is the session's id, saved or not.
func (s *activeSession) currentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// savedID is the session's id once it has been saved, which --resume takes.
func (s *activeSession) savedID() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id, s.revision > 0
}

// resumed adopts a stored session, so later saves update it in place and its
// usage keeps counting from what was stored.
func (s *activeSession) resumed(a *app, stored memory.StoredSession) {
	histTurns := len(extractHistoryTurns(stored.History))
	diskMax := 0
	if a != nil && a.Checkpoints != nil {
		diskMax = a.Checkpoints.MaxTurn(stored.Summary.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.router = a.LLMRouter
	s.id = stored.Summary.ID
	s.revision = stored.Revision
	s.usageBase = stored.Summary.Usage
	s.routerBase = routerUsage(s.router)
	s.lastCheckpoint = memory.CheckpointSummary(stored.History)
	s.turnCount = max(histTurns, diskMax)
	s.turnSnaps = nil
}

// saveBestEffort persists the session after a turn or /compact and records a
// new compaction summary as a memory episode. Failures never stop the REPL;
// they are logged and shown once.
func (s *activeSession) saveBestEffort(parentCtx context.Context, a *app, sess *agent.Session) {
	if s == nil || a == nil || sess == nil {
		return
	}
	hist := sess.History()
	if len(hist) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
	defer cancel()
	s.recordCheckpoint(ctx, a, hist)
	if a.Sessions == nil {
		return
	}

	s.mu.Lock()
	if s.router == nil {
		s.router = a.LLMRouter
	}
	now := routerUsage(s.router)
	in := memory.SaveSessionInput{
		ID:           s.id,
		Revision:     s.revision,
		CWD:          a.Workspace.CWD,
		WorktreeRoot: a.Workspace.WorktreeRoot,
		Prefix:       sess.Prefix(),
		History:      hist,
		Todos:        a.Todos.MainItems(),
		Usage: memory.SessionUsage{
			InputTokens:       s.usageBase.InputTokens + now.InputTokens - s.routerBase.InputTokens,
			CachedInputTokens: s.usageBase.CachedInputTokens + now.CachedInputTokens - s.routerBase.CachedInputTokens,
			OutputTokens:      s.usageBase.OutputTokens + now.OutputTokens - s.routerBase.OutputTokens,
		},
	}
	s.mu.Unlock()

	res, err := a.Sessions.Save(ctx, in)
	if err != nil {
		a.warnOnce("session not saved: " + err.Error())
		return
	}
	s.mu.Lock()
	s.id, s.revision = res.ID, res.Revision
	s.mu.Unlock()
	if res.Notice != "" {
		a.warnOnce(res.Notice)
	}
}

// recordCheckpoint stores each new compaction summary (automatic at 80% or
// /compact) as a memory episode; in sync mode the graph also queues it,
// scrubbed, for kode server.
func (s *activeSession) recordCheckpoint(ctx context.Context, a *app, hist []llm.Message) {
	summary := memory.CheckpointSummary(hist)
	s.mu.Lock()
	if summary == "" || summary == s.lastCheckpoint {
		s.mu.Unlock()
		return
	}
	s.lastCheckpoint = summary
	id := s.id
	s.mu.Unlock()
	if a.MemoryGraph == nil {
		return
	}
	if err := a.MemoryGraph.RecordEpisode(ctx, memory.EpisodeInput{SessionID: id, Content: summary}); err != nil {
		a.warnOnce("compaction summary not saved to memory: " + err.Error())
		return
	}
	if a.RemoteSync != nil {
		a.RemoteSync.Kick()
	}
}

type replSessionController struct {
	session   *agent.Session
	active    *activeSession
	skills    *slash.Catalog
	agents    *agent.CustomAgentsCatalog
	subagents *agent.SubagentExecutor
	mcp       *mcp.Manager
	tools     *tools.Registry
	todos     *tools.TodoStore
	reads     *tools.ReadTracker
	dap       *dap.Manager
	browser   *browser.Manager
	activity  *ui.Activity
	warn      func(string)
}

func (c *replSessionController) ClearHistory() {
	if c.skills != nil {
		if err := c.skills.Reload(); err != nil && c.warn != nil {
			c.warn("skills reload failed, keeping the previous list: " + err.Error())
		}
	}
	if c.agents != nil {
		if err := c.agents.Reload(); err != nil && c.warn != nil {
			c.warn("agents reload failed, keeping the previous list: " + err.Error())
		}
	}
	if c.subagents != nil {
		c.subagents.ReloadCustomAgents()
	}
	// A new session takes the MCP tools connected now (servers trusted,
	// enabled or reconnected during the last one); the old session never saw
	// its prefix change.
	if c.mcp != nil {
		if err := c.mcp.RefreshFrozenTools(c.tools); err != nil && c.warn != nil {
			c.warn("mcp tools refresh failed, keeping the previous list: " + err.Error())
		}
	}
	if c.session != nil {
		c.session.ClearHistory()
	}
	if c.todos != nil {
		c.todos.Clear()
	}
	if c.reads != nil {
		c.reads.Reset()
	}
	if c.dap != nil {
		c.dap.Reset()
	}
	if c.browser != nil {
		_ = c.browser.Close()
	}
	if c.activity != nil {
		c.activity.RestoreTodos(nil)
		c.activity.SetDebugPause(ui.DebugPauseState{})
	}
	if c.active != nil {
		c.active.reset()
	}
}

func renderMentionNotices(r *ui.Renderer, notices []tools.MentionNotice) {
	if r == nil {
		return
	}
	for _, n := range notices {
		if n.Refused {
			r.AttachmentRefused(n.Path, n.Detail)
		} else {
			r.AttachmentRead(n.Path, n.Detail)
		}
	}
}

// expandLeadingSlash turns a -p prompt that starts with /init or a skill
// command into the turn it stands for; notice is the line /init shows first.
// For /init, guard (when set) asks before the turn replaces the root
// AGENTS.md.
// Any other prompt is returned unchanged with matched == false.
func expandLeadingSlash(cat *slash.Catalog, guard *tools.Registry, worktreeRoot, prompt string) (expanded, notice string, matched bool, err error) {
	name, args, ok := slash.ParseSlash(prompt)
	if !ok || name == "" {
		return prompt, "", false, nil
	}
	if name == "init" {
		exp, initNote, initErr := slash.InitPrompt(worktreeRoot, args)
		if initErr == nil && guard != nil {
			// The one -p turn is the /init turn, so the guard stays on.
			_ = guard.AskBeforeReplacing(slash.InitRulesFile)
		}
		return exp, initNote, true, initErr
	}
	if cat == nil {
		return prompt, "", false, nil
	}
	expanded, matched, err = cat.InvokeSlash(name, args)
	if !matched {
		return prompt, "", false, nil
	}
	if err != nil {
		return "", "", true, err
	}
	return expanded, "", true, nil
}

type appSessionResumer struct {
	app     *app
	session *agent.Session
	active  *activeSession
	// transcript reprints the restored conversation; nil with -p, whose
	// stdout carries only the answer.
	transcript *ui.Renderer
}

func (r *appSessionResumer) List(ctx context.Context) ([]memory.SessionSummary, error) {
	if r.app == nil || r.app.Sessions == nil {
		return nil, nil
	}
	return r.app.Sessions.ListByCWD(ctx, r.app.Workspace.CWD, 20)
}

func (r *appSessionResumer) Resume(ctx context.Context, selector string) (string, error) {
	if r.app == nil || r.app.Sessions == nil || r.session == nil {
		return "", errors.New("session store is not initialized")
	}
	res, err := r.app.Sessions.Resume(ctx, r.app.Workspace.CWD, selector, r.session.PrefixOptionsSnapshot())
	if err != nil {
		return "", err
	}
	r.session.Restore(res.ActivePrefix, res.Session.History)
	if r.app.Todos != nil {
		_ = r.app.Todos.SetMainItems(res.Session.Todos)
	}
	if r.app.activity != nil {
		r.app.activity.RestoreTodos(res.Session.Todos)
	}
	if r.active != nil {
		r.active.resumed(r.app, res.Session)
	}
	if r.transcript != nil {
		// The notice heads the reprinted conversation, as the result of the
		// command, instead of trailing it.
		r.transcript.CommandResult(res.Notice)
		r.transcript.BlankLine()
		r.transcript.Transcript(res.Session.History, r.app.toolCallLabel)
		if len(res.Session.Todos) > 0 {
			r.transcript.BlankLine()
			r.transcript.TodoList(res.Session.Todos)
		}
		return "", nil
	}
	return res.Notice, nil
}

// toolCallLabel is the one-line label the live status line shows for a tool
// call; tools outside the registry (sub-agents) show their name.
func (a *app) toolCallLabel(name, args string) string {
	if a.Tools == nil {
		return name
	}
	_, label := a.Tools.Risk(name, json.RawMessage(args))
	return label
}

func (a *app) footerDetail() string {
	var detail string
	if a.LLMRouter != nil {
		main := a.LLMRouter.ModelsSnapshot().Main
		detail = main.Model
		if main.ReasoningEffort != "" {
			detail += " · " + main.ReasoningEffort
		}
	}
	if reg := a.toolsRef.Load(); reg != nil {
		if n := reg.RunningBackgroundCount(); n > 0 {
			if detail != "" {
				detail += fmt.Sprintf(" · %d bg", n)
			} else {
				detail = fmt.Sprintf("%d bg", n)
			}
		}
	}
	return detail
}

type appBackgroundAdapter struct {
	app *app
}

func toSlashBackgroundInfo(s tools.BackgroundSnapshot) slash.BackgroundProcessInfo {
	return slash.BackgroundProcessInfo{
		ID:        s.ID,
		Command:   s.Command,
		Running:   s.Running,
		ExitCode:  s.ExitCode,
		Killed:    s.Killed,
		TimedOut:  s.TimedOut,
		StartedAt: s.StartedAt,
		EndedAt:   s.EndedAt,
		Tail:      s.Tail,
		Dropped:   s.Dropped,
	}
}

func (b appBackgroundAdapter) ListBackground() []slash.BackgroundProcessInfo {
	if b.app == nil || b.app.Tools == nil {
		return nil
	}
	snaps := b.app.Tools.ListBackground()
	out := make([]slash.BackgroundProcessInfo, len(snaps))
	for i, s := range snaps {
		out[i] = toSlashBackgroundInfo(s)
	}
	return out
}

func (b appBackgroundAdapter) GetBackground(id string) (slash.BackgroundProcessInfo, bool) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, false
	}
	s, ok := b.app.Tools.GetBackground(id)
	if !ok {
		return slash.BackgroundProcessInfo{}, false
	}
	return toSlashBackgroundInfo(s), true
}

func (b appBackgroundAdapter) KillBackground(id string) (slash.BackgroundProcessInfo, error) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, errors.New("background process manager is not initialized")
	}
	s, err := b.app.Tools.KillBackground(id)
	if err != nil {
		return slash.BackgroundProcessInfo{}, err
	}
	return toSlashBackgroundInfo(s), nil
}

// memoryGraphReader is the memory graph for /memory, a nil interface (not a
// typed nil) when there is none.
func (a *app) memoryGraphReader() memory.GraphReader {
	if a.MemoryGraph == nil {
		return nil
	}
	return a.MemoryGraph
}

func (a *app) memoryDoctorStatus(ctx context.Context) (string, error) {
	_, pinnedLines, err := a.PinnedMemory.Load()
	if err != nil {
		return "", err
	}
	var st memory.GraphStats
	if a.MemoryGraph != nil {
		st, err = a.MemoryGraph.Stats(ctx)
		if err != nil {
			return "", err
		}
	}
	remoteDesc := "remote=local"
	if a.Config.Remote.Mode == "sync" {
		redacted := a.Config.Remote.URL
		if u, pErr := url.Parse(redacted); pErr == nil {
			redacted = u.Redacted()
		}
		remoteDesc = fmt.Sprintf("remote=sync (%s, %s)", redacted, st.OutboxSummary())
	}
	return fmt.Sprintf("MEMORY.md %d/%d lines, %s, %s",
		pinnedLines, memory.MaxPinnedLines, st.FactsSummary(), remoteDesc), nil
}

type remoteRepoApprover interface {
	CanAnswer() bool
	ApproveRemoteRepo(ctx context.Context, req ui.RemoteRepoPrompt) (bool, error)
	// ApproveDropRemotePending asks whether to drop memory writes still queued for
	// another remote_repo_key (keep = they stay bound to that key).
	ApproveDropRemotePending(ctx context.Context, req ui.RemoteRepoPrompt) (bool, error)
	// ApproveCodeUpload asks, separately from memory trust, whether source code
	// may be uploaded to the server for remote semantic_search.
	ApproveCodeUpload(ctx context.Context, req ui.CodeUploadPrompt) (bool, error)
}

// remoteConfirmerAdapter answers the memory syncer's trust questions. In
// auto mode it trusts a new remote_repo_key and consents to the code upload
// without asking, with a notice; a key that replaces another one trusted in
// this checkout, or memory writes still queued for another key, are the
// critical case (one project's memory could reach another) and are still
// asked, or left untrusted when no one can answer (-p).
type remoteConfirmerAdapter struct {
	approver remoteRepoApprover // nil in -p
	auto     func() bool
	notify   func(string)
}

func (r remoteConfirmerAdapter) canAsk() bool {
	return r.approver != nil && r.approver.CanAnswer()
}

func (r remoteConfirmerAdapter) isAuto() bool {
	return r.auto != nil && r.auto()
}

func (r remoteConfirmerAdapter) notice(text string) {
	if r.notify != nil {
		r.notify(text)
	}
}

func (r remoteConfirmerAdapter) CanAnswer() bool {
	return r.canAsk() || r.isAuto()
}

func (r remoteConfirmerAdapter) ConfirmCodeUpload(ctx context.Context, req remotesync.CodeUploadRequest) (bool, error) {
	if r.isAuto() {
		r.notice("code index: uploading to " + serverHost(req.RemoteURL) + " (auto mode); secret files never sent")
		return true, nil
	}
	if !r.canAsk() {
		return false, nil
	}
	return r.approver.ApproveCodeUpload(ctx, ui.CodeUploadPrompt{
		WorktreeRoot:  req.WorktreeRoot,
		RemoteURL:     req.RemoteURL,
		RemoteRepoKey: req.RemoteRepoKey,
	})
}

func (r remoteConfirmerAdapter) ConfirmRemoteRepo(ctx context.Context, req remotesync.ConfirmRequest) (remotesync.ConfirmDecision, error) {
	prompt := ui.RemoteRepoPrompt{
		WorktreeRoot:  req.WorktreeRoot,
		RemoteURL:     req.RemoteURL,
		RemoteRepoKey: req.RemoteRepoKey,
		PreviousKey:   req.PreviousKey,

		PendingForPreviousKey: req.PendingForPreviousKey,
	}
	if prompt.PreviousKey == "" && prompt.PendingForPreviousKey > 0 {
		// Rows queued before keys were recorded: the old key is unknown.
		prompt.PreviousKey = "another key"
	}
	critical := prompt.PreviousKey != "" && prompt.PreviousKey != req.RemoteRepoKey
	if r.isAuto() && !critical {
		r.notice("memory sync: trusted " + req.RemoteRepoKey + " (auto mode)")
		return remotesync.ConfirmDecision{Trust: true}, nil
	}
	if !r.canAsk() {
		r.notice("memory sync: not trusting " + req.RemoteRepoKey + ": this checkout synced with " +
			prompt.PreviousKey + " before; confirm in an interactive session")
		return remotesync.ConfirmDecision{}, nil
	}
	trust, err := r.approver.ApproveRemoteRepo(ctx, prompt)
	if err != nil || !trust {
		return remotesync.ConfirmDecision{}, err
	}
	decision := remotesync.ConfirmDecision{Trust: true}
	if req.PendingForPreviousKey > 0 {
		drop, err := r.approver.ApproveDropRemotePending(ctx, prompt)
		if err != nil {
			return remotesync.ConfirmDecision{}, err
		}
		decision.DropPrevious = drop
	}
	return decision, nil
}

type sessionCompactorAdapter struct {
	app     *app
	session *agent.Session
	router  *llm.Router
	active  *activeSession
}

func (s sessionCompactorAdapter) Compact(ctx context.Context) (string, error) {
	summary, err := s.session.Compact(ctx, s.router)
	if err != nil {
		return "", err
	}
	// Saving also records the new checkpoint as a memory episode.
	if s.active != nil {
		s.active.saveBestEffort(ctx, s.app, s.session)
	}
	return summary, nil
}

type authorizerSlashAdapter struct {
	auth *agent.Authorizer
}

// Mode and CycleMode name the mode the way the footer does ("accept edits").
func (a authorizerSlashAdapter) Mode() string {
	if a.auth == nil {
		return modeView(agent.ModeDefault, false).label
	}
	return modeView(a.auth.Mode(), a.auth.SandboxAvailable()).label
}

func (a authorizerSlashAdapter) CycleMode() string {
	if a.auth == nil {
		return modeView(agent.ModeDefault, false).label
	}
	return modeView(a.auth.CycleMode(), a.auth.SandboxAvailable()).label
}

// permissionModes are the modes in shift+tab order.
var permissionModes = []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModePlan}

func (a authorizerSlashAdapter) Modes() []string {
	out := make([]string, len(permissionModes))
	for i, m := range permissionModes {
		out[i] = modeView(m, true).label
	}
	return out
}

func (a authorizerSlashAdapter) SetMode(name string) error {
	for _, m := range permissionModes {
		if modeView(m, true).label == name {
			if a.auth == nil {
				return errors.New("permission controller is not initialized")
			}
			return a.auth.SetMode(m)
		}
	}
	return fmt.Errorf("unknown permission mode %q", name)
}

func (a authorizerSlashAdapter) Rules() []config.PermissionRule {
	if a.auth == nil {
		return nil
	}
	return a.auth.Rules()
}

func (a authorizerSlashAdapter) RuleFile(src config.RuleSource) string {
	if a.auth == nil {
		return ""
	}
	return a.auth.RuleFile(src)
}

func (a authorizerSlashAdapter) EditRule(src config.RuleSource, from, to config.RuleList, prefix string) error {
	if a.auth == nil {
		return errors.New("permission controller is not initialized")
	}
	return a.auth.EditRule(src, from, to, prefix)
}

func (a authorizerSlashAdapter) Domains() []config.DomainRule {
	if a.auth == nil {
		return nil
	}
	return a.auth.Domains()
}

func (a authorizerSlashAdapter) EditDomain(src config.RuleSource, from, to config.RuleList, domain string) error {
	if a.auth == nil {
		return errors.New("permission controller is not initialized")
	}
	return a.auth.EditDomain(src, from, to, domain)
}

// screenCopier is /cwd copy's clipboard writer: the screen's OSC 52 plus
// the system clipboard, nil without a terminal.
func screenCopier(screen *ui.Screen) func(string) error {
	if screen == nil {
		return nil
	}
	return screen.CopyText
}

// appRemoteTrust shows and revokes this checkout's remote.yaml for
// /permissions, through the syncer when memory sync runs so its prompts and
// the revocation do not interleave.
type appRemoteTrust struct {
	app *app
}

func (t appRemoteTrust) RemoteTrust() (slash.RemoteTrust, error) {
	rt, err := remotesync.LoadRemoteTrust(t.app.Workspace.ProjectStateDir)
	if err != nil {
		return slash.RemoteTrust{}, err
	}
	return slash.RemoteTrust{Key: rt.RemoteRepoKey, Server: rt.ServerURL, Trusted: rt.Trusted, Code: rt.Code}, nil
}

func (t appRemoteTrust) RevokeRemoteTrust() error {
	if t.app.RemoteSync != nil {
		return t.app.RemoteSync.RevokeTrust()
	}
	return remotesync.RevokeRemoteTrust(t.app.Workspace.ProjectStateDir)
}

func promptForMode(_ agent.Mode) string {
	return "> "
}

// workspaceLinkResolver turns a file reference from the model into an absolute
// path for a link or an inline image, only when the file exists inside the
// worktree and outside git metadata and the kode home.
func workspaceLinkResolver(ws config.WorkspacePaths) func(string) (string, bool) {
	guard, err := pathguard.New(ws.WorktreeRoot, ws.HomeDir)
	if err != nil {
		return nil
	}
	return func(ref string) (string, bool) {
		p := ref
		if !filepath.IsAbs(p) {
			p = filepath.Join(ws.WorktreeRoot, p)
		}
		loc, err := guard.Locate(p)
		if err != nil || !loc.InWorktree || loc.InGitMetadata || loc.InKodeHome {
			return "", false
		}
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		return filepath.Clean(p), true
	}
}

func imageProtocol(name string) ui.ImageProtocol {
	switch name {
	case "kitty":
		return ui.ImageKitty
	case "iterm2":
		return ui.ImageITerm2
	}
	return ui.ImageNone
}

// modeInfo is how a permission mode shows in the editor: its short label at
// the right of the footer, the tone that colors it and the prompt, and the
// placeholder sentence in the empty input.
type modeInfo struct {
	label, placeholder string
	tone               ui.Tone
}

func modeView(mode agent.Mode, sandbox bool) modeInfo {
	switch mode {
	case agent.ModeAcceptEdits:
		return modeInfo{"accept edits", "accept edits: file edits run without asking, commands ask (shift+tab to cycle)", ui.ToneAccept}
	case agent.ModeAuto:
		if !sandbox {
			return modeInfo{"auto", "auto: file edits run without asking, commands ask without an OS sandbox (shift+tab to cycle)", ui.ToneAuto}
		}
		return modeInfo{"auto", "auto: file edits and sandboxed commands run without asking (shift+tab to cycle)", ui.ToneAuto}
	case agent.ModePlan:
		return modeInfo{"plan", "plan: no file edits, commands ask (shift+tab to cycle)", ui.TonePlan}
	default:
		return modeInfo{"default", "default: ask before file edits and commands (shift+tab to cycle)", ui.ToneNormal}
	}
}

// approvalGrants applies a grant ("don't ask again", "allow all edits")
// given in any agent's dialog to the session before the next queued dialog
// shows. That dialog's Recheck then finds the same request from a parallel
// sub-agent allowed and runs it without a second question.
type approvalGrants struct {
	auth *agent.Authorizer
}

func (a *app) approvalGrants() approvalGrants {
	return approvalGrants{auth: a.Authorizer}
}

// authorizer is the asking agent's view of the policy, carried by the tool's ctx.
func (g approvalGrants) authorizer(ctx context.Context) *agent.Authorizer {
	return tools.AgentFromContext(ctx, g.auth, nil).Authorizer
}

// grantShell and grantEdits record the answer the way the tools do; a
// read-only sub-agent cannot widen the policy, and its error changes nothing.
func (g approvalGrants) grantShell(ctx context.Context, req ui.ShellPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		_ = auth.PersistShellPrefixes(req.PersistPrefixes)
	}
}

func (g approvalGrants) grantEdits(ctx context.Context, _ ui.EditPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		_ = auth.EnableAcceptEdits()
	}
}

func (g approvalGrants) grantWeb(ctx context.Context, req ui.WebPrompt) {
	if auth := g.authorizer(ctx); auth != nil {
		_ = auth.PersistWebDomain(req.Domain)
	}
}

func (g approvalGrants) grantMCP(ctx context.Context, req ui.MCPToolPrompt) {
	if auth := g.authorizer(ctx); auth != nil && auth.CanPersistMCPTool() {
		_ = auth.PersistMCPTool(req.Tool)
	}
}

// headlessApprover answers approval prompts in -p mode, where no person can:
// every answer is a denial plus one line on stderr naming what was denied and
// how to permit it next time. CanAnswer is true because that denial is a real,
// reported answer, so tools route each ask here instead of refusing silently.
type headlessApprover struct {
	mu sync.Mutex
	w  io.Writer
}

const headlessFeedback = "denied automatically: no one can approve in -p mode; the user can rerun with --allow or --permission-mode"

func (h *headlessApprover) CanAnswer() bool { return true }

func (h *headlessApprover) ApproveEdit(_ context.Context, req ui.EditPrompt) (ui.ApprovalResult, error) {
	op := req.Operation
	if op == "" {
		op = "edit_file"
	}
	hint := "rerun with --permission-mode acceptEdits"
	if req.NoAutoEdit {
		// A MEMORY.md pin asks in every mode but auto; only an interactive
		// session or auto mode can pin.
		hint = "pin it from an interactive session or rerun with --permission-mode auto"
	}
	h.notice("denied %s %s (no one can approve in -p mode; %s)", op, oneLine(req.Path), hint)
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveShell(_ context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error) {
	hint := "rerun with --allow <command prefix>"
	if len(req.PersistPrefixes) > 0 {
		hint = fmt.Sprintf("rerun with --allow %q", req.PersistPrefixes[0])
	}
	h.notice("denied bash: %s (no one can approve in -p mode; %s)", oneLine(req.Command), oneLine(hint))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveExternalRead(_ context.Context, req ui.ExternalReadPrompt) (ui.ReadScope, error) {
	h.notice("denied reading %s outside the workspace (no one can approve in -p mode)", oneLine(req.TargetPath))
	return ui.ReadDenied, nil
}

func (h *headlessApprover) ApproveProjectHooks(_ context.Context, req ui.ProjectHooksPrompt) (bool, error) {
	h.notice("skipped untrusted project hooks in %s (no one can approve in -p mode)", oneLine(req.WorktreeRoot))
	return false, nil
}

func (h *headlessApprover) ApproveRemoteRepo(_ context.Context, req ui.RemoteRepoPrompt) (bool, error) {
	h.notice("skipped remote memory sync for %s (%s not confirmed; confirm once in interactive mode)", oneLine(req.WorktreeRoot), oneLine(req.RemoteRepoKey))
	return false, nil
}

func (h *headlessApprover) AskUser(_ context.Context, _ ui.AskPrompt) (ui.AskResult, error) {
	h.notice("skipped interactive ask_user prompt (no one can answer in -p mode)")
	return ui.AskResult{Cancelled: true, Headless: true}, nil
}

func (h *headlessApprover) ApproveWeb(_ context.Context, req ui.WebPrompt) (ui.ApprovalResult, error) {
	tool := req.Tool
	if tool == "" {
		tool = "web_fetch"
	}
	h.notice("denied %s to %s (no one can approve in -p mode; allow %q in /permissions or permissions.allow_domains)", tool, oneLine(req.Domain), oneLine(req.Domain))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

// attachTools finds the debugger approver by type assertion, so a missing
// method would silently leave debug_start untrusted everywhere.
var (
	_ dap.Approver = (*ui.Prompter)(nil)
	_ dap.Approver = (*headlessApprover)(nil)
)

func (h *headlessApprover) ApproveDebug(_ context.Context, req ui.DebugTrustPrompt) (bool, error) {
	h.notice("skipped untrusted debugger %s (%s) in %s (no one can approve in -p mode; trust once in an interactive session)",
		oneLine(req.Adapter), oneLine(req.Binary), oneLine(req.WorktreeRoot))
	return false, nil
}

func (h *headlessApprover) ApproveDebugStart(_ context.Context, req ui.DebugStartPrompt) (ui.ApprovalResult, error) {
	h.notice("denied debug_start %s %s (no one can approve in -p mode; rerun with --permission-mode auto after trusting the project)",
		oneLine(req.Mode), oneLine(req.Target))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveDebugEval(_ context.Context, req ui.DebugEvalPrompt) (ui.ApprovalResult, error) {
	tool := req.Tool
	if tool == "" {
		tool = "debug_eval"
	}
	h.notice("denied %s %q (no one can approve side-effecting debugger expressions in -p mode)", tool, oneLine(req.Expression))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) ApproveMCPTool(_ context.Context, req ui.MCPToolPrompt) (ui.ApprovalResult, error) {
	h.notice("denied MCP tool %s (no one can approve in -p mode; add it to permissions.allow_mcp_tools or allow it once from an interactive session)", oneLine(req.Tool))
	return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo, Feedback: headlessFeedback}, nil
}

func (h *headlessApprover) notice(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, _ = fmt.Fprintf(h.w, "kode: "+format+"\n", args...)
}

// oneLine makes untrusted text safe for a one-line notice: newlines are shown
// as ⏎, controls are escaped, and long text is cut to 120 runes.
func oneLine(s string) string {
	return oneLineMax(s, 120)
}

// oneLineMax is oneLine with a limit of n runes.
func oneLineMax(s string, n int) string {
	safe := []rune(ui.TermSafe(strings.ReplaceAll(s, "\n", "⏎")))
	if len(safe) > n {
		return string(safe[:n]) + "…"
	}
	return string(safe)
}

// fileMascot keeps the banner mascot in ~/.kode/mascot.txt. Loading reads it
// like a config file (regular, at most 1 MiB) and validates it again, so a
// hand-edited or tampered file falls back to the default instead of reaching
// the terminal raw.
type fileMascot struct {
	path string
}

func (m fileMascot) Load() string {
	if art, ok := m.custom(); ok {
		return art
	}
	return ui.DefaultMascot
}

// custom returns the user's own mascot when one is saved and still valid.
func (m fileMascot) custom() (string, bool) {
	raw, err := config.ReadRegularFile(m.path)
	if err != nil {
		return "", false
	}
	art, err := ui.ValidateMascot(string(raw))
	return art, err == nil
}

// pickStartupMascot chooses the banner mascot: the user's own (set with
// /mascot) first, then the color axolotl when colors are on, else the ASCII
// default.
func pickStartupMascot(m fileMascot, styles ui.Styles) ui.BannerInfo {
	if art, ok := m.custom(); ok {
		return ui.BannerInfo{Mascot: art}
	}
	if sprite := ui.AxolotlWelcome(styles); sprite != nil {
		return ui.BannerInfo{Art: sprite, ArtWidth: ui.AxolotlWidth()}
	}
	return ui.BannerInfo{Mascot: ui.DefaultMascot}
}

// Save writes art atomically with mode 0600 (os.CreateTemp's default).
func (m fileMascot) Save(art string) error {
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".mascot-*")
	if err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(art + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("save mascot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	if err := os.Rename(tmp.Name(), m.path); err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	return nil
}

func (m fileMascot) Reset() error {
	if err := os.Remove(m.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reset mascot: %w", err)
	}
	return nil
}
