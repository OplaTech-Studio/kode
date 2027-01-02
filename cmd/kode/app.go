package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/OplaTech-Studio/kode/internal/fleet"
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
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/team"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// cliOptions holds parsed command-line execution parameters.
type cliOptions struct {
	// Remote has a background session show itself on the page of kode web, and Arrives is what
	// it takes along from the terminal where it was.
	Remote  bool
	Arrives *arrival

	CWD           string
	HomeDir       string
	ModelOverride string
	PrintPrompt   string
	Images        []string      // --image paths, attached to the -p prompt
	AnswerSchema  *answerSchema // --json-schema
	// ReadStdin (a lone - at the end of a -p command) reads standard input to
	// its end, however long that takes.
	ReadStdin    bool
	OutputFormat string // --output-format: text (default), json or stream-json
	// InitialPrompt, given as a plain argument, is sent as the first message
	// of the interactive session.
	InitialPrompt  string
	ResumeSession  string
	PermissionMode string   // --permission-mode; overrides permissions.default_mode
	Allow          []string // --allow prefixes; this session only, never persisted
	// MaxSteps (--max-steps) caps the steps of one turn of the main agent;
	// 0 keeps the default.
	MaxSteps int
	// SystemPrompt replaces kode's own instructions and AppendSystemPrompt
	// follows them; rules, memory and skills come after either way.
	SystemPrompt, AppendSystemPrompt string
	// MaxBudgetUSD stops model requests once this run has cost so much; 0 is
	// no cap.
	MaxBudgetUSD float64
	// PinMemory (--pin-memory) lets the model pin facts to MEMORY.md with -p,
	// where nobody can approve them.
	PinMemory bool
	// AllowedTools (--tools or deprecated --allowed-tools) and DisallowedTools
	// narrow the tools the session offers; see tools.ParseToolNames.
	AllowedTools, DisallowedTools []string
	AllowedToolsDeprecated        bool
	AddDirs                       []string // --add-dir
	ShowVersion                   bool
	RunInit                       bool
	InterruptCh                   <-chan os.Signal
	Interrupt                     func() // does to a turn what Ctrl+C does
	WakeSources                   []wakeSource
	DialogQuiet                   time.Duration // see ui.EditorOptions
	Terminal                      ui.Terminal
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
	// EffortOverride is the reasoning effort of the main model.
	EffortOverride string
	// SessionID is the id of a conversation that begins now.
	SessionID string
	// Background is set in the process of a background session.
	Background *bgSession
	Fleet      fleetOptions
	Web        webOptions
	// LaunchSession replaces how the process of a background session is started,
	// for tests; nil starts it.
	LaunchSession func(ctx context.Context, row fleet.Session) error
	GitWritePaths []string // see config.WorkspacePaths
	// SaveEvery replaces sessionSaves, for tests.
	SaveEvery time.Duration
	after     *afterwards
}

// app owns the hand-wired dependencies for a CLI invocation.
type app struct {
	Config    config.Config
	Workspace config.WorkspacePaths
	// worktreeSweep runs the leftover-worktree sweep once, on the first task
	// that asks for a worktree, to keep it off the startup path.
	worktreeSweep  sync.Once
	taskWorktrees  sync.Map // the taskWorktree made in this session for each directory
	WorkspaceRoot  *os.Root
	SelfExecutable string
	SandboxStatus  sandbox.Status
	Authorizer     *agent.Authorizer
	ReadTracker    *tools.ReadTracker
	Todos          *tools.TodoStore
	Checkpoints    *tools.CheckpointStore
	// maxSteps comes from --max-steps.
	maxSteps   int
	pinMemory  bool             // --pin-memory
	userPrompt agent.UserPrompt // --system-prompt and --append-system-prompt
	// toolSelection is which tools the session offers the model.
	toolSelection *tools.Selection
	toolsFlag     string // "--tools" or "--allowed-tools", for notices
	Tools         *tools.Registry
	toolsRef      atomic.Pointer[tools.Registry]
	interrupts    <-chan os.Signal // esc and ctrl+c of the user, nil when no one is there
	// Files is the lazy workspace path cache backing the "@" mention menu.
	Files *codeindex.FileList
	// Index is the code index of the main worktree, for /doctor.
	Index       *codeindex.Indexer
	LSP         *lsp.Manager
	DAP         *dap.Manager
	MCP         *mcp.Manager
	Skills      *slash.Catalog
	Agents      *agent.CustomAgentsCatalog
	Subagents   *agent.SubagentExecutor
	swarmRef    atomic.Pointer[swarm]      // see swarm()
	teamworkRef atomic.Pointer[teamworkUI] // see teamwork()
	// confirmHere asks the user about a list of things; nil where nobody can answer.
	confirmHere  func(ctx context.Context, title, question string, items []string, note string) (bool, error)
	modeWish     atomic.Pointer[string]      // the command that the model asks for with start_mode
	commands     atomic.Pointer[ownCommands] // what kode_info runs
	commandWish  atomic.Pointer[string]      // the command that the model gave for the end of its turn
	userSpoke    atomic.Bool                 // the user has written in the turn that runs, and nobody else began it
	modeStarted  atomic.Bool                 // it has got one since the user last wrote
	tasksRunning atomic.Int32                // the tasks in the background
	turnsRunning atomic.Int32                // the turns of the conversation, 0 or 1
	taskEnded    atomic.Bool                 // a task in the background ended by itself, see backgroundWake
	wake         *backgroundWake             // nil without a session that can be woken
	later        *laterWake
	pace         *pace
	studyRef     atomic.Pointer[study]        // nil without a session
	loopStatus   atomic.Pointer[string]       // the running /loop; nil without one
	goalState    atomic.Pointer[ui.GoalState] // how the goal stands, or how the last one ended; nil without one
	providerAway atomic.Pointer[goalAway]     // set while the provider of its model does not answer
	goalDropped  atomic.Bool                  // the user has a goal forgotten that was stopped
	unanswered   atomic.Bool                  // the user has said something into the turn, and the model nothing since
	looksAgain   atomic.Pointer[string]       // when the model wakes by itself, see laterWake
	remoteOn     atomic.Bool                  // remote control shows this session to another device
	teamworkOver func()                       // a /goal that waits for the run goes on
	standsIn     atomic.Pointer[string]       // for which model a backup answers and why, shown while it does; nil before the first time
	goalEnds     atomic.Bool                  // the user has ended the goal beside a turn, see stopsWork
	goesOn       atomic.Pointer[string]       // when kode goes on by itself, see goalLoop and goOn; nil while it does not wait to
	dropGoOn     func() bool                  // forgets that turn
	nextCommand  atomic.Pointer[string]       // what the user has to do next, offered once in the input box
	// footerChanged redraws the line under the input box; nil without one.
	footerChanged func()
	// openBoard shows the board of a kind over the conversation, and reports
	// false when the display cannot; nil without a terminal.
	openBoard    func(ctx context.Context, kind string) (shown bool, err error)
	SubdirRules  *memory.SubdirTracker
	PinnedMemory *memory.PinnedStore
	UserMemory   *memory.PinnedStore // what the user wants in every project
	Sessions     *memory.SessionStore
	Work         *memory.SharedWork
	shareAll     atomic.Bool   // the user has just said to share every repository
	sessionID    func() string // of the conversation that is open; nil before there is one
	diary        *diary        // what happens in it, for /recap
	MemoryGraph  *sqlitegraph.Graph
	// Artifacts keeps the plans and documents the agent writes for the user.
	Artifacts      *artifact.Store
	Browser        *browser.Manager
	remoteMu       sync.RWMutex
	RemoteSync     *remotesync.Syncer
	remoteApprover remoteRepoApprover
	remoteCtx      context.Context
	remoteReady    bool
	syncNoticed    atomic.Bool
	RepoKeys       *remotesync.KeyResolver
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
	// chatGPT is the sign-in with ChatGPT; it does nothing until a provider
	// uses it.
	chatGPT   *signin.ChatGPT
	StateDB   *sqlite.LazyDB
	logCloser io.Closer
	// background is cliOptions.Background, fleet the registry of all background
	// sessions, and heldTranscript gives back the lease of the one that is
	// resumed here, heldID.
	background     *bgSession
	fleet          *fleet.Store
	heldTranscript func()
	heldID         string
	marked         string // see markOpen
	unmark         func()
	agentsWaiting  atomic.Int32
	// handOver ends a turn of a session on a terminal between two steps.
	handOver func() bool
	// held keeps what the user decided beside a turn until that is over, see heldBack.
	held      func(do func(ctx context.Context) (string, error)) string
	saveEvery time.Duration // see sessionSaves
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

	dirs, notices, err := addedDirs(ws, opts.AddDirs, cfg.Permissions.AddDirs)
	if err != nil {
		return nil, err
	}
	ws.AddedDirs, cfg.Notices = dirs, append(cfg.Notices, notices...)
	ws.GitWritePaths = opts.GitWritePaths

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

	chatGPT := signin.NewChatGPT(ws.HomeDir, httpclient.WebOptions{})
	httpClients, llmClients := buildProviderClients(cfg, chatGPT)
	llmRouter, err := llm.NewRouter(llmClients, cfg.Models)
	if err == nil && opts.MaxBudgetUSD > 0 {
		if emb := cfg.Models.Embedding; emb.Model != "" && emb.Pricing.InputPer1M <= 0 {
			cfg.Notices = append(cfg.Notices, "models.embedding has no pricing: --max-budget-usd does not count "+emb.Model)
		}
		err = llmRouter.SetSpendCap(opts.MaxBudgetUSD)
	}
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}

	stateDB := sqlite.NewLazy(ws.StateDBPath, allStateMigrations())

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

	_ = os.MkdirAll(ws.SandboxTmpDir, 0o700) // a command names it before the sandbox makes it
	authorizer, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              cfg.Permissions,
		WorktreeRoot:        ws.WorktreeRoot,
		OwnWorktree:         inOwnWorktree(ws),
		AddedDirs:           ws.AddedDirs,
		HomeKodeDir:         ws.HomeDir,
		PackageDirs:         config.PackageDirs(ws.UserHomeDir),
		PermissionsFilePath: ws.PermissionsFilePath,
		SandboxTmpDir:       ws.SandboxTmpDir,
		SandboxAvailable:    sbStatus.Available,
		SandboxOff:          cfg.Permissions.SandboxOff(),
		GlobalConfigPath:    filepath.Join(ws.HomeDir, "config.yaml"),
		RepoRules:           cfg.RepoPermissions,
		SessionAllow:        opts.Allow,
	})
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}
	cfg.Notices = append(cfg.Notices, authorizer.RuleWarnings()...)

	var a *app
	subdirRules, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    authorizer,
		OnLoaded:      func(ctx context.Context, slashRel string) { a.Tools.KnowRuleFile(ctx, slashRel) },
	})
	if err != nil {
		_ = logCloser.Close()
		_ = wsRoot.Close()
		return nil, err
	}
	disallowed := opts.DisallowedTools
	if strings.TrimSpace(opts.PrintPrompt) != "" {
		disallowed = append(slices.Clone(disallowed), "ask_user") // nobody is there to answer
	}
	a = &app{
		saveEvery: cmp.Or(opts.SaveEvery, sessionSaves),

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
		UserMemory:        memory.NewPinnedStore(ws.HomeDir),
		Sessions:          sessionStore,
		MemoryGraph:       memGraph,
		Work:              memory.NewSharedWork(stateDB),
		Artifacts:         artifact.NewStore(filepath.Join(ws.ProjectStateDir, "artifacts")),
		RepoKeys:          repoKeys,
		Logger:            logger,
		HTTPClients:       httpClients,
		LLMRouter:         llmRouter,
		chatGPT:           chatGPT,
		StateDB:           stateDB,
		logCloser:         logCloser,
		commandRunner:     opts.CommandRunner,
		backgroundStarter: opts.BackgroundStarter,
		maxSteps:          opts.MaxSteps,
		pinMemory:         opts.PinMemory,
		userPrompt:        agent.UserPrompt{Replace: opts.SystemPrompt, Append: opts.AppendSystemPrompt},
		toolSelection:     tools.NewSelection(cfg.Tools, opts.AllowedTools, disallowed),
		toolsFlag:         cmp.Or(map[bool]string{true: "--allowed-tools"}[opts.AllowedToolsDeprecated], "--tools"),
		background:        opts.Background,
		fleet:             fleet.Open(ws.HomeDir),
	}
	stateDB.KeepDamaged(a.databaseKept)
	return a, nil
}

func allStateMigrations() []sqlite.Migration {
	return slices.Concat(codeindex.Migrations(), memory.Migrations(), team.Migrations(), teamwork.Migrations())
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

// basePrompt is what the system message starts with unless --system-prompt
// replaces it.
func (a *app) basePrompt(approver tools.Approver, offered []llm.ToolSpec) string {
	base := agent.DefaultSystemPrompt
	if a.isHeadless(approver) {
		base = agent.HeadlessSystemPrompt
	}
	return tools.PromptFor(base, offered)
}

// autoMode reports whether the session goes on without asking now.
func (a *app) autoMode() bool {
	return a.Authorizer != nil && a.Authorizer.Mode().GoesAlone()
}

// notice prints one dim line of untrusted text (made safe) in the
// transcript, or on stderr with -p.
func (a *app) notice(text string) {
	if a.activity != nil {
		a.activity.Info(oneLineMax(text, 300)) // it wraps at the window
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
		a.notices.show(a.activity.Warn, oneLineMax(text, maxWarningRunes))
	}
}

// warnLines is warnOnce for a text whose lines are to stay.
func (a *app) warnLines(text string) {
	if a.Logger != nil {
		a.Logger.Warn(text)
	}
	if a.activity != nil {
		a.notices.show(a.activity.Warn, text)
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

func (n *onceNotices) show(print func(string), text string) {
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
	print(text)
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
	sandbox.RemovePlaceholders() // no command runs any more
	// Stop background embedding and memory sync before the database they
	// write to closes.
	if a.Index != nil {
		errs = append(errs, a.Index.Close())
	}
	a.remoteMu.Lock()
	rs := a.RemoteSync
	a.RemoteSync = nil
	a.remoteMu.Unlock()
	if rs != nil {
		if a.remoteApprover != nil { // someone was here, who may go on elsewhere
			ctx, cancel := context.WithTimeout(context.WithoutCancel(a.remoteCtx), leaveTimeout)
			rs.Leave(ctx)
			cancel()
		}
		errs = append(errs, rs.Close())
	}
	if a.StateDB != nil {
		errs = append(errs, a.StateDB.Close())
	}
	a.releaseTranscript()
	a.markOpen("")
	if a.fleet != nil {
		errs = append(errs, a.fleet.Close())
	}
	if a.WorkspaceRoot != nil {
		errs = append(errs, a.WorkspaceRoot.Close())
	}
	if a.logCloser != nil {
		errs = append(errs, a.logCloser.Close())
	}
	return errors.Join(errs...)
}

// logCols is the width of what is not read in a terminal.
const logCols = 1000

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
	if opts.AllowedToolsDeprecated && stderr != nil {
		_, _ = fmt.Fprintln(stderr, allowedToolsNotice)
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
		go instance.sweep(time.Now())
		approver := &headlessApprover{w: stderr, judge: newAutoJudge(instance).decide}
		instance.Authorizer.UserSaid(opts.PrintPrompt)
		// Tool activity goes to stderr as plain done lines, so stdout carries
		// only the answer. Structured JSON modes never emit ANSI on stderr either.
		status := ui.NewRenderer(stderr, ui.NewStyles(jsonMode || instance.Config.NoColor || !isTerminalWriter(stderr)))
		if !isTerminalWriter(stderr) { // nobody can widen a log to read the rest of a line
			status.SetWidth(logCols)
		}
		for _, n := range instance.Config.Notices {
			status.Warn(n)
		}
		in, err := readPrintInput(ctx, opts, stdin, status, instance.Workspace.UserHomeDir)
		if err != nil {
			if jsonMode {
				writeStartupErrorJSON(stdout, startedAt, nowFn, err)
			}
			return err
		}
		activity := ui.NewActivity(status, false, nil)
		run := oneShotRun{instance: instance, approver: approver, status: status, activity: activity, resume: opts.resumeUnasked(), in: in}
		if jsonMode {
			return runStructuredOneShotPrint(ctx, run, stdout, outputFormat, startedAt, nowFn)
		}
		if err := instance.attachTools(ctx, approver, activity); err != nil {
			return err
		}
		return runOneShotPrint(ctx, run, renderer)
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
	_, headless := approver.(*headlessApprover)
	subHooks.OnUsage = a.swarm().used // what the lead has them do counts for its team
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(a.Tools), agent.SubagentOptions{
		Router:             a.LLMRouter,
		ParentAuthorizer:   a.Authorizer,
		HomeKodeDir:        a.Workspace.HomeDir,
		UserHomeDir:        a.Workspace.UserHomeDir,
		WorktreeRoot:       a.Workspace.WorktreeRoot,
		ProjectStateDir:    a.Workspace.ProjectStateDir,
		SkillsLoader:       skillsLoader,
		CustomAgentsLoader: agentsLoader,
		MaxTurnInputTokens: a.Config.Agent.MaxTurnInputTokens,
		ScopeBinder:        tools.BindSubagentScope,
		WorktreeFactory:    a.newGitWorktreeFactory(approver),
		Keeper:             a.keeper(a.Tools, nil),
		Hooks:              subHooks,
		LifecycleHooks:     lifecycle,
		ConfirmHookAsk:     a.confirmSubagentHookAsk(approver),
		Offers:             a.toolSelection.Offers,
		Tiers:              a.Config.Models.Strong.Model != "",
		// A session with -p ends with its turn.
		Background:       a.Config.Agent.BackgroundTasks && !headless,
		Now:              time.Now,
		OnBackgroundTask: a.onBackgroundTask,
	})
	a.Subagents = fullExec
	a.LLMRouter.OnFailOver(a.tellFailOver)
	for _, entry := range a.toolSelection.Unmatched(slices.Concat(fullExec.Specs(), a.Tools.DeferredSpecs())) {
		a.warnOnce(fmt.Sprintf("%s %s: this session has no such tool; it may need a setting in ~/.kode/config.yaml", cmp.Or(a.toolsFlag, "--tools"), entry))
	}

	withLead := &team.LeadTools{ToolExecutor: fullExec, Crew: func() *team.Crew { return a.swarm().Crew() }}
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: a.basePrompt(approver, fullExec.Specs()),
			UserPrompt:       a.userPrompt,
			HomeKodeDir:      a.Workspace.HomeDir,
			UserHomeDir:      a.Workspace.UserHomeDir,
			WorktreeRoot:     a.Workspace.WorktreeRoot,
			StartedIn:        belowRoot(a.Workspace),
			ReadRules:        a.Authorizer,
			ProjectStateDir:  a.Workspace.ProjectStateDir,
			Tools:            fullExec.Specs(),
			ToolsLoader:      withLead.Specs,
			SkillsLoader:     skillsLoader,
		},
		LifecycleHooks: lifecycle,
		Keeper:         a.keeper(a.Tools, fullExec.BackgroundTasks),
	})
	if err != nil {
		return nil, nil, err
	}

	loop := agent.NewLoop(agent.LoopOptions{
		AgentName:          mainAgent,
		MaxSteps:           a.maxSteps,
		BudgetNotices:      true,
		MaxTurnInputTokens: a.Config.Agent.MaxTurnInputTokens,
		MaxContextTokens:   a.Config.Agent.MaxContextTokens,
		DisableAutoRecall:  !a.Config.Memory.AutoRecall,
		Session:            sess,
		Router:             a.LLMRouter,
		Executor:           withLead,
		LifecycleHooks:     lifecycle,
		Planning:           a.planning,
		UnrunNotebook:      a.Tools.UnrunNotebook,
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

// confirmSubagentHookAsk puts a PreToolUse "ask" about a task or
// explore_codebase call to the confirmation the tool registry uses.
func (a *app) confirmSubagentHookAsk(approver tools.Approver) func(context.Context, string, string, string) (*agent.ToolResult, error) {
	return func(ctx context.Context, name, label, reason string) (*agent.ToolResult, error) {
		confirmer, _ := approver.(tools.HookAskConfirmer)
		notify := func(msg string) { a.Tools.NotifyApprovalNeeded(ctx, msg) }
		out, err := tools.ConfirmHookAsk(ctx, confirmer, notify, name, label, reason)
		if err != nil || out == nil {
			return nil, err
		}
		return &agent.ToolResult{Content: out.Content, Summary: out.Summary, IsError: out.IsError, UserRejected: out.UserRejected}, nil
	}
}

// compactingLine stands in the status line while a summary is written.
const compactingLine = "Compacting the conversation…"

// showCompacting says so also at the start of a turn, before its first step has begun.
func showCompacting(activity *ui.Activity) {
	activity.Thinking(0)
	activity.Detail(compactingLine)
}

// activityHooks reports tool progress and budget actions through activity.
func activityHooks(activity *ui.Activity, book *diary) agent.TurnHooks {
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
			if res.IsError && (summary == "" || summary == "denied") { // the reason says more
				summary = ui.FailureReason(res.Content)
			}
			c := call(ev)
			if res.UserRejected {
				c.Declined, summary = true, declinedSummary(ev.ToolName, res.Feedback)
			}
			if res.IsError && res.Summary == agent.StoppedSummary {
				c.Declined, summary = true, "Stopped"
			}
			c.Printed, c.Screen, c.Changes = res.Printed, res.Screen, res.Changes
			for _, img := range res.Images {
				c.Images = append(c.Images, img.Data)
			}
			activity.Done(c, summary, res.IsError)
		},
		OnCompacting: func() { showCompacting(activity) },
		OnPause: func(wait time.Duration, steps int) {
			activity.Thinking(0)
			activity.Detail(fmt.Sprintf("%d steps brought nothing new; the next one comes in %s · %s", steps, wait, activity.StopHelp()))
		},
		OnBudgetAction: func(act agent.BudgetAction) {
			if act.Summary != "" {
				activity.Info(act.Summary)
			}
		},
		OnSubagent: func(ev agent.SubagentEvent) {
			switch ev.Kind {
			case agent.SubagentStarted:
				activity.SubagentStart(call(ev.Parent), ev.Name, team.Shown(ev.Text), ev.Background)
			case agent.SubagentSaid:
				activity.SubagentSaid(ev.Name, team.Shown(ev.Text))
			case agent.SubagentTold:
				activity.SubagentTold(ev.Name, ev.Text)
			case agent.SubagentProgress:
				activity.SubagentTokens(ev.Name, ev.Tokens)
			case agent.SubagentWriting:
				activity.SubagentWriting(ev.Name, ev.Text, ev.Written)
			case agent.SubagentFinished:
				if ev.Tokens > 0 {
					activity.SubagentTokens(ev.Name, ev.Tokens)
				}
				if ev.Idle {
					activity.SubagentIdle(ev.Name)
					return
				}
				activity.SubagentEnd(ev.Name, ev.Text, subagentFailure(ev))
				book.note(happened{Kind: diaryAgent, What: cmp.Or(describedAs(ev.Parent), ev.Name), Why: subagentFailure(ev), Bad: subagentFailure(ev) != ""})
			}
		},
	}
}

// declinedSummary says what became of a call that the user said no to.
func declinedSummary(tool, note string) string {
	if tool == "ask_user" || tool == "plan_submit" && strings.TrimSpace(note) == "" {
		return "Not answered"
	}
	return ui.Declined(note)
}

// subagentFailure says why a sub-agent ended without an answer, or "" when
// it answered.
func subagentFailure(ev agent.SubagentEvent) string {
	switch {
	case ev.Err != nil && (errors.Is(ev.Err, context.Canceled) || errors.Is(ev.Err, ui.ErrInputInterrupted)):
		return "Interrupted"
	case ev.Err != nil:
		return "Error: " + firstLineSummary(ev.Err.Error(), 120)
	case ev.StoppedByUser, ev.Failure == "stopped by "+team.ByUser:
		return "Stopped by you"
	case ev.Failure != "":
		return firstLineSummary(strings.ToUpper(ev.Failure[:1])+ev.Failure[1:], 120)
	case ev.Declined:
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

func isTerminalWriter(w io.Writer) bool {
	if t, ok := w.(interface{ IsTerminal() bool }); ok {
		return t.IsTerminal() // that of a background session
	}
	f, ok := w.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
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
func expandLeadingSlash(ctx context.Context, cat *slash.Catalog, guard *tools.Registry, worktreeRoot, prompt string) (expanded, notice string, matched bool, err error) {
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
	if name == "challenge" { // such as in CI, about the commits of a branch
		return slash.ChallengePrompt(args), "", true, nil
	}
	if slash.IsBuiltin(name) { // the model would only guess what it means
		return "", "", true, fmt.Errorf("/%s works in an interactive session only; start kode without -p", name)
	}
	if cat == nil {
		return prompt, "", false, nil
	}
	expanded, matched, err = cat.InvokeSlash(ctx, name, args)
	if !matched {
		return prompt, "", false, nil
	}
	if err != nil {
		return "", "", true, err
	}
	return expanded, "", true, nil
}

// runAsUser runs a command for one of the user's, as in bash mode.
func (a *app) runAsUser(ctx context.Context, command string) (tools.UserCommand, error) {
	return a.Tools.RunUserCommand(ctx, command)
}

// toolCallLabel is the one-line label the live status line shows for a tool
// call; tools outside the registry (sub-agents) show their name.
func (a *app) toolCallLabel(name, args string) string {
	if label, ok := team.Label(name, json.RawMessage(args)); ok || a.Tools == nil {
		return cmp.Or(label, name)
	}
	_, label := a.Tools.Risk(name, json.RawMessage(args))
	return label
}

type remoteRepoApprover interface {
	CanAnswer() bool
	ApproveRemoteRepo(ctx context.Context, req ui.RemoteRepoPrompt) (trust, renamed bool, err error)
	// ApproveDropRemotePending asks whether to drop memory writes still queued for
	// another remote_repo_key (keep = they stay bound to that key).
	ApproveDropRemotePending(ctx context.Context, req ui.RemoteRepoPrompt) (bool, error)
	// ApproveCodeUpload asks, separately from memory trust, whether source code and
	// conversations may go to the server, and whether to ask about other repositories.
	ApproveCodeUpload(ctx context.Context, req ui.CodeUploadPrompt) (share, everywhere bool, err error)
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
	// everywhere reports whether the user shares every repository, and shareAll keeps
	// that they do.
	everywhere func() bool
	shareAll   func() error
}

func (r remoteConfirmerAdapter) unasked() bool {
	return r.isAuto() || r.everywhere != nil && r.everywhere()
}

func (r remoteConfirmerAdapter) ShareUnasked(remoteURL string) bool {
	if !r.unasked() {
		return false
	}
	r.notice("conversations and plans of this repository are shared with your machines through " + serverHost(remoteURL) + " · /memory changes that")
	return true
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
	return r.canAsk() || r.unasked()
}

func (r remoteConfirmerAdapter) ConfirmCodeUpload(ctx context.Context, req remotesync.CodeUploadRequest) (bool, error) {
	if r.unasked() {
		why := ""
		if r.isAuto() {
			why = " (auto mode)"
		}
		r.notice("code index: uploading to " + serverHost(req.RemoteURL) + why + "; secret files never sent")
		return true, nil
	}
	if !r.canAsk() {
		return false, nil
	}
	share, everywhere, err := r.approver.ApproveCodeUpload(ctx, ui.CodeUploadPrompt{
		WorktreeRoot:  req.WorktreeRoot,
		RemoteURL:     req.RemoteURL,
		RemoteRepoKey: req.RemoteRepoKey,
	})
	if everywhere && err == nil && r.shareAll != nil {
		if err := r.shareAll(); err != nil {
			r.notice("the answer is kept for this repository only: " + err.Error())
		}
	}
	return share, err
}

func (r remoteConfirmerAdapter) ConfirmRemoteRepo(ctx context.Context, req remotesync.ConfirmRequest) (remotesync.ConfirmDecision, error) {
	prompt := ui.RemoteRepoPrompt{
		WorktreeRoot:  req.WorktreeRoot,
		RemoteURL:     req.RemoteURL,
		RemoteRepoKey: req.RemoteRepoKey,
		PreviousKey:   req.PreviousKey,

		PendingForPreviousKey: req.PendingForPreviousKey,
		ServerFacts:           req.ServerFacts,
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
	trust, renamed, err := r.approver.ApproveRemoteRepo(ctx, prompt)
	if err != nil || !trust {
		return remotesync.ConfirmDecision{}, err
	}
	decision := remotesync.ConfirmDecision{Trust: true, Renamed: renamed}
	if req.PendingForPreviousKey > 0 && !renamed {
		drop, err := r.approver.ApproveDropRemotePending(ctx, prompt)
		if err != nil {
			return remotesync.ConfirmDecision{}, err
		}
		decision.DropPrevious = drop
	}
	return decision, nil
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
// the right of the footer, what it does and the tone that colors it and the prompt.
type modeInfo struct {
	label, does string
	tone        ui.Tone
}

// placeholder is the sentence in the empty input, and shorter ones for a narrow window,
// which has the label in its footer.
func (m modeInfo) placeholder() string {
	whole := m.label + ": " + m.does
	return strings.Join([]string{whole + " (shift+tab to cycle)", whole + " (shift+tab)", whole, m.does, "shift+tab changes the mode"}, "\n")
}

// modeView is how the screen shows mode; auth, if there is one, knows of the sandbox.
func modeView(mode agent.Mode, auth *agent.Authorizer) modeInfo {
	switch mode {
	case agent.ModeAcceptEdits:
		return modeInfo{"accept edits", "asks only before commands", ui.ToneAccept}
	case agent.ModeAuto:
		switch {
		case auth != nil && auth.SandboxOff():
			return modeInfo{"auto", "the sandbox is off: builds and tests run, a second model judges the rest", ui.ToneAuto}
		case auth != nil && !auth.SandboxAvailable():
			return modeInfo{"auto", "no sandbox here, so it asks before commands", ui.ToneAuto}
		}
		return modeInfo{"auto", "edits and runs commands without asking", ui.ToneAuto}
	case agent.ModeBypass:
		return modeInfo{"bypass permissions", "runs everything without asking anybody", ui.ToneBypass}
	case agent.ModePlan:
		return modeInfo{"plan", "changes no files, asks before commands", ui.TonePlan}
	default:
		return modeInfo{"default", "asks before edits and commands", ui.ToneNormal}
	}
}

// modeName is what the screen calls mode, such as "accept edits".
func modeName(mode string) string { return modeView(agent.Mode(mode), nil).label }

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
