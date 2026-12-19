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
	"github.com/OplaTech-Studio/kode/internal/crash"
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
	"github.com/OplaTech-Studio/kode/internal/procgroup"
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

// attachTools builds the tool registry, once per run, with the approver that
// fits how kode runs: the terminal Prompter in the REPL, headlessApprover with -p.
// activity receives code-index progress and notices; it may be nil.
func (a *app) attachTools(ctx context.Context, approver tools.Approver, activity *ui.Activity) error {
	a.activity = activity
	if a.Todos == nil {
		a.Todos = tools.NewTodoStore(nil)
	}
	if a.Checkpoints == nil {
		a.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{
			Dir:       filepath.Join(a.Workspace.ProjectStateDir, "checkpoints"),
			OnWarning: a.warnOnce,
		})
		// ponytail: synchronous project-wide retention; one Lstat when no
		// checkpoints exist, a walk of at most the kept sessions otherwise.
		if _, err := a.Checkpoints.PruneSessions(time.Now()); err != nil {
			a.warnOnce("checkpoint retention: " + err.Error())
		}
	}
	if activity != nil {
		a.Todos.SetOnMainChange(activity.SetTodos)
	} else {
		a.Todos.SetOnMainChange(nil)
	}
	var subdirFn func(context.Context, string) string
	if a.SubdirRules != nil {
		subdirFn = a.SubdirRules.LoadOnce
	}
	skillsCat, err := slash.LoadSkillsCatalog(slash.SkillsOptions{
		Config:        a.Config,
		Workspace:     a.Workspace,
		WorkspaceRoot: a.WorkspaceRoot,
	})
	if err != nil {
		return err
	}
	var modelsSnap func() config.ModelsConfig
	if a.LLMRouter != nil {
		modelsSnap = a.LLMRouter.ModelsSnapshot
	}
	agentsCat, err := agent.LoadCustomAgents(agent.CustomAgentsOptions{
		Workspace:      a.Workspace,
		WorkspaceRoot:  a.WorkspaceRoot,
		Models:         a.Config.Models,
		ModelsSnapshot: modelsSnap,
	})
	if err != nil {
		return err
	}
	// The REPL prompter can trust a project for language servers; headless runs
	// pass nil, so servers that can run repository code are skipped with a hint.
	lspApprover, _ := approver.(lsp.Approver)
	lspMgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        a.Config,
		Workspace:     a.Workspace,
		WorkspaceRoot: a.WorkspaceRoot,
		OnHint:        a.lspHintCallback(),
		Approver:      lspApprover,
	})
	if err != nil {
		return err
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:              a.Config,
		Workspace:           a.Workspace,
		WorkspaceRoot:       a.WorkspaceRoot,
		Authorizer:          a.Authorizer,
		ReadTracker:         a.ReadTracker,
		Todos:               a.Todos,
		Checkpoints:         a.Checkpoints,
		Approver:            approver,
		SandboxStatus:       a.SandboxStatus,
		SelfExecutable:      a.SelfExecutable,
		Runner:              a.commandRunner,
		BackgroundStarter:   a.backgroundStarter,
		SubdirRules:         subdirFn,
		OnHookWarning:       a.notice,
		PostEditDiagnostics: lspMgr.PostEditDiagnostics,
	})
	if err != nil {
		_ = lspMgr.Close()
		return err
	}
	if err := reg.RegisterProvider(ctx, lsp.NewProvider(lspMgr)); err != nil {
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	dapApprover, _ := approver.(dap.Approver)
	var onDebugPause func(ui.DebugPauseState)
	if activity != nil {
		onDebugPause = activity.SetDebugPause
	}
	dapMgr, err := dap.NewManager(dap.ManagerOptions{
		Config:           a.Config,
		Workspace:        a.Workspace,
		WorkspaceRoot:    a.WorkspaceRoot,
		Authorizer:       a.Authorizer,
		Approver:         dapApprover,
		SandboxStatus:    a.SandboxStatus,
		SelfExecutable:   a.SelfExecutable,
		OnPauseChange:    onDebugPause,
		OnApprovalNeeded: reg.NotifyApprovalNeeded,
	})
	if err != nil {
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	if err := reg.RegisterProvider(ctx, dap.NewProvider(dapMgr)); err != nil {
		_ = dapMgr.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	if err := reg.Register(skillsCat.NewTool()); err != nil {
		_ = dapMgr.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	idx, err := a.attachCodeIndex(ctx, reg, a.Workspace, a.WorkspaceRoot, subdirFn, approver, true)
	if err != nil {
		_ = dapMgr.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	if err := a.attachMemoryTools(ctx, reg, approver); err != nil {
		_ = idx.Close()
		_ = dapMgr.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	if err := a.attachArtifactTools(ctx, reg, approver); err != nil {
		_ = idx.Close()
		_ = dapMgr.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	if err := a.attachBrowserTools(ctx, reg, approver); err != nil {
		_ = idx.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	mcpMgr, err := a.attachMCP(ctx, reg, approver)
	if err != nil {
		_ = idx.Close()
		_ = lspMgr.Close()
		_ = reg.Close()
		return err
	}
	a.MCP = mcpMgr
	a.Tools = reg
	a.toolsRef.Store(reg)
	a.Index = idx
	a.LSP = lspMgr
	a.DAP = dapMgr
	a.Skills = skillsCat
	a.Agents = agentsCat
	if n := len(skillsCat.Notices()); n > 0 {
		a.warnOnce(fmt.Sprintf("skills: %d skipped or left out; run /doctor for details", n))
	}
	for _, notice := range agentsCat.Notices() {
		a.warnOnce("agents: " + notice)
	}
	return nil
}

// mcpController is the /mcp controller, a nil interface when MCP is not set up.
func (a *app) mcpController() slash.MCPController {
	if a.MCP == nil {
		return nil
	}
	return a.MCP
}

// attachMCP connects the trusted MCP servers and registers their tools, so
// they are part of the session's frozen prefix. Project servers are asked
// about (folder, then each server) only when a person can answer; with -p
// they are skipped with a notice. Without any MCP server configured it does
// no work.
func (a *app) attachMCP(ctx context.Context, reg *tools.Registry, approver tools.Approver) (*mcp.Manager, error) {
	_, interactive := approver.(*ui.Prompter)
	mgr, err := mcp.NewManager(mcp.ManagerOptions{
		Config:           a.Config,
		Workspace:        a.Workspace,
		WorkspaceRoot:    a.WorkspaceRoot,
		Authorizer:       a.Authorizer,
		Approver:         approver,
		Artifacts:        a.Artifacts,
		SandboxStatus:    a.SandboxStatus,
		SelfExecutable:   a.SelfExecutable,
		GlobalConfigPath: filepath.Join(a.Workspace.HomeDir, "config.yaml"),
		OnNotice:         a.warnOnce,
		OnApprovalNeeded: reg.NotifyApprovalNeeded,
		PromptOnStartup:  interactive,
	})
	if err != nil {
		return nil, err
	}
	if err := mgr.DiscoverStartup(ctx); err != nil {
		_ = mgr.Close()
		return nil, err
	}
	for _, n := range mgr.Notices() {
		a.warnOnce("mcp: " + n)
	}
	reg.AddHookSecrets(mgr.Secrets()...)
	if err := reg.RegisterProvider(ctx, mgr.NewProvider()); err != nil {
		_ = mgr.Close()
		return nil, err
	}
	return mgr, nil
}

func (a *app) lspHintCallback() func(string) {
	act := a.activity
	if act == nil {
		return nil
	}
	return func(hint string) {
		a.notices.show(act, oneLine(strings.TrimPrefix(hint, "hint: ")))
	}
}

func (a *app) attachCodeIndex(
	ctx context.Context,
	reg *tools.Registry,
	ws config.WorkspacePaths,
	wsRoot *os.Root,
	subdirFn func(context.Context, string) string,
	approver tools.Approver,
	allowRemote bool,
) (*codeindex.Indexer, error) {
	var store *codeindex.Store
	if a.StateDB != nil {
		store = codeindex.NewStore(a.StateDB)
	}
	var embedder codeindex.Embedder
	if a.LLMRouter != nil {
		embedder = a.LLMRouter // records embedding usage for /cost
	}
	var remoteSync *codeindex.RemoteSyncer
	if allowRemote {
		remoteSync = codeindex.NewRemoteSyncer(codeindex.RemoteOptions{
			Remote: a.Config.Remote,
			// Its own client: the background upload waits on the server's
			// embedding longer than sync_timeout and search_timeout, which
			// bound each search, and longer than the default transport's
			// 30s response header timeout.
			Client: remotesync.NewClient(remotesync.ClientOptions{
				BaseURL:   a.Config.Remote.URL,
				APIKey:    a.Config.Remote.APIKey,
				APIKeyEnv: a.Config.Remote.APIKeyEnv,
				HTTPClient: httpclient.New(httpclient.WithTransport(
					httpclient.DefaultTransport(codeindex.RemoteUploadRequestTimeout))),
			}),
			// Trust and code-upload consent live in the memory syncer, which
			// attachMemoryTools creates before any search can run.
			RepoKey: func(ctx context.Context, ask bool) (string, error) {
				if a.RemoteSync == nil {
					return "", remotesync.ErrRemoteRepoNotTrusted
				}
				return a.RemoteSync.CodeRepoKey(ctx, ask)
			},
			EnsureProject: func(ctx context.Context) error {
				if a.RemoteSync == nil {
					return remotesync.ErrRemoteRepoNotTrusted
				}
				return a.RemoteSync.EnsureCodeProject(ctx)
			},
			Scrub: memory.ScrubSecrets,
			OnError: func(err error) {
				if a.Logger != nil {
					a.Logger.Warn("code index upload failed", zap.Error(err))
				}
			},
		})
	}
	opts := codeindex.IndexerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Store:         store,
		Embedder:      embedder,
		Remote:        remoteSync,
		SubdirRules:   subdirFn,
	}
	var onWarning func(string)
	if act := a.activity; act != nil {
		opts.OnProgress = func(done, total int) {
			act.Detail(fmt.Sprintf("semantic_search: indexing %d/%d files", done, total))
		}
		opts.OnEmbeddingStart = func(model string) {
			a.notices.show(act, "embeddings: sending file contents to "+oneLine(model)+" for semantic search")
		}
		onWarning = func(warning string) {
			a.notices.show(act, "semantic_search: "+oneLine(warning))
		}
	}
	idx := codeindex.NewIndexer(opts)
	if err := reg.RegisterProvider(ctx, codeindex.NewProvider(idx, onWarning)); err != nil {
		return nil, err
	}
	return idx, nil
}

func (a *app) attachMemoryTools(ctx context.Context, reg *tools.Registry, approver tools.Approver) error {
	graph := a.MemoryGraph
	if a.RepoKeys == nil {
		a.RepoKeys = remotesync.NewWorkspaceKeyResolver(a.Workspace)
	}
	if graph == nil && a.StateDB != nil {
		graph = sqlitegraph.New(sqlitegraph.Options{
			DB:           a.StateDB,
			EnableOutbox: a.Config.Remote.Mode == "sync",
			OutboxKey:    a.RepoKeys.KeyOrEmpty,
		})
		a.MemoryGraph = graph
	}

	var remote memory.RemoteSync
	if a.Config.Remote.Mode == "sync" && graph != nil {
		if a.RemoteSync == nil {
			ra, _ := approver.(remoteRepoApprover)
			confirmer := remoteConfirmerAdapter{approver: ra, auto: a.autoMode, notify: a.notice}
			hc := httpclient.New(
				httpclient.WithTransport(httpclient.DefaultTransport(a.Config.Remote.SyncTimeout.Std())),
			)
			a.RemoteSync = remotesync.New(remotesync.Options{
				Workspace:  a.Workspace,
				Keys:       a.RepoKeys,
				Remote:     a.Config.Remote,
				HTTPClient: hc,
				Store:      graph,
				Confirmer:  confirmer,
				// Background failures go to the log only: the goroutine must
				// not write under the prompt. Memory tools surface them.
				OnError: func(err error) {
					if a.Logger != nil {
						a.Logger.Warn("memory sync failed", zap.Error(err))
					}
				},
			})
		}
		remote = a.RemoteSync
		// Session-start sync; Close stops it.
		a.RemoteSync.Start(ctx)
	}

	var onSyncWarn func(string)
	if act := a.activity; act != nil {
		onSyncWarn = func(w string) {
			a.notices.show(act, "memory sync: "+oneLine(w))
		}
	}

	return reg.RegisterProvider(ctx, memory.NewProvider(memory.ProviderOptions{
		Engine:           graph,
		Pinned:           a.PinnedMemory,
		Approver:         approver,
		Remote:           remote,
		OnSyncWarning:    onSyncWarn,
		OnAutoPin:        func(line string) { a.notice("pinned to MEMORY.md: " + line) },
		OnApprovalNeeded: reg.NotifyApprovalNeeded,
	}))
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

// attachArtifactTools registers artifact_write, artifact_read and
// plan_submit. Headless sessions get artifact_read only and edit directly
// instead of detouring into a plan nobody will approve.
func (a *app) attachArtifactTools(ctx context.Context, reg *tools.Registry, approver tools.Approver) error {
	if a.Artifacts == nil {
		a.Artifacts = artifact.NewStore(filepath.Join(a.Workspace.ProjectStateDir, "artifacts"))
	}
	var reviewer artifact.PlanReviewer
	if p, ok := approver.(*ui.Prompter); ok {
		reviewer = planReviewer{prompter: p, store: a.Artifacts, notify: reg.NotifyApprovalNeeded}
	}
	headless := a.isHeadless(approver)
	return reg.RegisterProvider(ctx, artifact.NewProvider(artifact.ProviderOptions{
		Store:         a.Artifacts,
		Reviewer:      reviewer,
		Headless:      headless,
		WorkspaceRoot: a.WorkspaceRoot,
		Authorizer:    a.Authorizer,
	}))
}

// attachBrowserTools registers the browser_* tools. Chrome starts lazily on
// the first browser_open; screenshots go to the artifact store that
// attachArtifactTools opened, and Close (or a crash) kills Chrome.
func (a *app) attachBrowserTools(ctx context.Context, reg *tools.Registry, approver tools.Approver) error {
	if a.Browser == nil {
		var starter browser.Starter
		if a.backgroundStarter != nil {
			// Tests that replace background starts replace Chrome's too.
			bg := a.backgroundStarter
			starter = func(runCtx context.Context, spec procgroup.Spec, bgOpts procgroup.BackgroundOptions) (*procgroup.Background, error) {
				return bg(runCtx, spec, nil, bgOpts)
			}
		}
		a.Browser = browser.NewManager(browser.ManagerOptions{
			Config:         a.Config,
			Workspace:      a.Workspace,
			Artifacts:      a.Artifacts,
			Authorizer:     a.Authorizer,
			Approver:       approver,
			NotifyApproval: reg.NotifyApprovalNeeded,
			Starter:        starter,
		})
	}
	return reg.RegisterProvider(ctx, browser.NewProvider(a.Browser))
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

// errTurnIncomplete makes -p exit non-zero when the turn has no normal answer.
var errTurnIncomplete = errors.New("turn ended without a final answer")

func runOneShotPrint(ctx context.Context, instance *app, approver tools.Approver, renderer, status *ui.Renderer, activity *ui.Activity, resumeSelector, prompt string) error {
	sess, loop, err := instance.newAgentLoop(approver, activityHooks(activity, "[sub-agent] "))
	if err != nil {
		return err
	}
	activeSess := newActiveSession()
	instance.Artifacts.SetSession(activeSess.currentID)
	instance.Tools.SetSession(activeSess.currentID)
	resumer := &appSessionResumer{app: instance, session: sess, active: activeSess}
	startSource := "startup"
	if strings.TrimSpace(resumeSelector) != "" {
		notice, rErr := resumer.Resume(ctx, resumeSelector)
		if rErr != nil {
			return rErr
		}
		activity.Info(notice)
		startSource = "resume"
	}
	if err := instance.fireSessionStart(ctx, sess, startSource); err != nil {
		return err
	}

	var activeStream *ui.StreamSession
	ensureStream := func() *ui.StreamSession {
		if activeStream == nil {
			activeStream = renderer.BeginStream()
		}
		return activeStream
	}
	flushStream := func() error {
		if activeStream == nil {
			return nil
		}
		s := activeStream
		activeStream = nil
		return s.Finish()
	}

	hooks := activityHooks(activity, "")
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if ev.TextDelta == "" {
			return nil
		}
		return ensureStream().WriteText(ev.TextDelta)
	}
	hooks.OnStepComplete = func(_ int, _ bool) error {
		return flushStream()
	}
	resolvedPrompt, err := expandOneShotPrompt(ctx, instance, status, activity, prompt)
	if err != nil {
		return err
	}
	endTurn := activeSess.beginTurn(instance, sess)
	outcome, err := loop.RunTurn(ctx, resolvedPrompt, hooks)
	endTurn()
	activity.Finish()
	activeSess.saveBestEffort(ctx, instance, sess)
	if err != nil {
		return err
	}
	if err := flushStream(); err != nil {
		return err
	}
	notice, err := oneShotResult(outcome)
	if notice != "" {
		activity.Info(notice)
	}
	return err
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

// oneShotResult maps a -p turn to what the process reports: an error, so a
// non-zero exit, when the turn has no normal answer, otherwise the loop's
// notice (if any) for stderr.
func oneShotResult(outcome agent.TurnOutcome) (string, error) {
	notice := strings.TrimSpace(outcome.Notice)
	if !outcome.Incomplete && !outcome.StoppedByUser {
		return notice, nil
	}
	if notice != "" {
		return "", fmt.Errorf("%w: %s", errTurnIncomplete, notice)
	}
	return "", errTurnIncomplete
}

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
		Terminal: opts.Terminal,
		Screen:   screen,
		Pet:      instance.Pet,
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
		Commands: func() []ui.SlashItem {
			if slashRouter == nil {
				return nil
			}
			specs := slashRouter.Commands()
			items := make([]ui.SlashItem, len(specs))
			for i, s := range specs {
				items[i] = ui.SlashItem{
					Name:        s.Name,
					ArgHint:     s.ArgHint,
					Description: s.Description,
					Project:     s.Project,
				}
			}
			return items
		},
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
		renderer.Info("✓ " + summary)
		for _, n := range notes {
			renderer.Info(n)
		}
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
	if instance.Tools != nil {
		instance.Tools.SetOnBackgroundChange(func() {
			if editor != nil {
				editor.RefreshFooter()
			}
		})
	}

	session, loop, err := instance.newAgentLoop(prompter, activityHooks(activity, "[sub-agent] "))
	if err != nil {
		return err
	}
	activeSess := newActiveSession()
	instance.Artifacts.SetSession(activeSess.currentID)
	instance.Tools.SetSession(activeSess.currentID)
	resumer := &appSessionResumer{app: instance, session: session, active: activeSess, transcript: renderer}
	artifacts := &artifactUI{
		app: instance, store: instance.Artifacts, prompter: prompter, renderer: renderer,
		session: session, active: activeSess, now: nowFn,
		runTerminal: runOnTerminal, openFile: instance.openWithSystem,
	}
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
		if _, rErr := resumer.Resume(ctx, opts.ResumeSession); rErr != nil {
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
		Picker:        prompter,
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
			if !completed {
				return "setup cancelled (no files changed)", nil
			}
			if slashRouter != nil {
				slashRouter.SetConfig(instance.Config)
			}
			out := "✓ " + summary
			for _, n := range notes {
				out += "\n  [info] " + n
			}
			return out, nil
		},
		CheckKey: func(checkCtx context.Context, baseURL string, key config.Secret) ui.KeyCheck {
			return checkProviderKey(checkCtx, opts.KeyCheckTransport, baseURL, key)
		},
		Reload:      func() (config.Config, error) { return instance.reloadProviders(opts) },
		TUI:         tuiCtl,
		MemoryGraph: instance.memoryGraphReader(),
		MemoryKey: func(keyCtx context.Context) string {
			if instance.RepoKeys == nil {
				return ""
			}
			return instance.RepoKeys.KeyOrEmpty(keyCtx)
		},
		GraphView: prompter,
		Artifacts: artifacts.command,
		Rewind:    rewind.command,
	})

	var lastEmptyCtrlC time.Time
	ctxWarn := &contextWarning{}
	turn := func(prompt string, images []llm.Image) {
		// In classic mode the terminal stays in its normal mode during a
		// turn, where ctrl+t would make the macOS kernel print its status
		// line into the transcript; the key waits for the prompt instead.
		if q, ok := tty.(interface{ QuietStatusKey() (func(), error) }); ok {
			if restore, err := q.QuietStatusKey(); err == nil {
				defer restore()
			}
		}
		blocks.reset()
		if n := artifacts.deliverComments(ctx); n > 0 {
			activity.Info(fmt.Sprintf("sent %d artifact %s with this message", n, plural(n, "comment", "comments")))
		}
		if executeInteractiveChatTurn(ctx, instance, session, activeSess, loop, renderer, activity, blocks, ctxWarn, prompt, images, editor.TakeSendNow, opts.InterruptCh) {
			renderer.BlankLine()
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
		drainSignals(opts.InterruptCh)

		var line string
		var images []llm.Image
		bash := false
		if pending != "" {
			line, pending = pending, ""
			editor.Submit(promptForMode(instance.Authorizer.Mode()), line)
		} else {
			var readErr error
			line, readErr = editor.ReadLine(ctx, promptForMode(instance.Authorizer.Mode()))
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
			images = editor.TakeImages()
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

		// Commands such as /mascot call the model, so Ctrl+C cancels them too.
		slashCtx, stopSlash := withInterruptCancel(ctx, opts.InterruptCh)
		slashRes, slashErr := slashRouter.Dispatch(slashCtx, trimmed)
		stopSlash()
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
			renderer.ErrorWithHint(slashErr.Error(), modelErrorHint(slashErr))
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
	turnCtx = llm.WithRetryNotice(turnCtx, func(attempt, maxAttempts int, delay time.Duration, _ error) {
		rounded := delay.Round(100 * time.Millisecond)
		if rounded <= 0 {
			rounded = 100 * time.Millisecond
		}
		activity.Detail(fmt.Sprintf("retrying in %s (%d/%d)", rounded, attempt, maxAttempts))
	})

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
	flushStream := func() error {
		streamMu.Lock()
		s := activeStream
		activeStream = nil
		streamMu.Unlock()
		if s == nil {
			return nil
		}
		return s.Finish()
	}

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
	if sendNow != nil {
		// Each message shows where it joins the conversation: after the
		// step's tool lines, before the model's next reply.
		hooks.TakeUserMessages = func() []string {
			msgs := sendNow()
			texts := make([]string, 0, len(msgs))
			for _, m := range msgs {
				if blocks.enter(blockPrompt) {
					activity.Info("")
				}
				activity.UserMessage(m.Shown)
				text := m.Text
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
			cancel()
		}
	}()

	return turnCtx, func() {
		close(done)
		cancel()
		wg.Wait()
	}
}

func drainSignals(ch <-chan os.Signal) {
	if ch == nil {
		return
	}
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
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

func expandOneShotPrompt(
	ctx context.Context,
	instance *app,
	status *ui.Renderer,
	activity *ui.Activity,
	prompt string,
) (string, error) {
	resolvedPrompt, initNotice, slashMatched, err := expandLeadingSlash(instance.Skills, instance.Tools, instance.Workspace.WorktreeRoot, prompt)
	if err != nil {
		return "", err
	}
	if initNotice != "" && activity != nil {
		activity.Info(initNotice)
	}
	if instance.Tools == nil {
		return resolvedPrompt, nil
	}
	if slashMatched {
		if _, slashArgs, ok := slash.ParseSlash(prompt); ok && strings.ContainsRune(slashArgs, '@') {
			exp := instance.Tools.ExpandMentions(ctx, slashArgs)
			renderMentionNotices(status, exp.Notices)
			if idx := strings.Index(exp.Prompt, "\n\n<attached_files"); idx >= 0 {
				resolvedPrompt += exp.Prompt[idx:]
			}
		}
		return resolvedPrompt, nil
	}
	exp := instance.Tools.ExpandMentions(ctx, resolvedPrompt)
	renderMentionNotices(status, exp.Notices)
	return exp.Prompt, nil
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
