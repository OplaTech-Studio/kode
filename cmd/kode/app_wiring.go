package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/browser"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/desktop"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// openedClosers is what a setup of several steps has opened so far.
type openedClosers []io.Closer

// Close closes everything, newest first.
func (o openedClosers) Close() error {
	var errs []error
	for _, c := range slices.Backward(o) {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

func (a *app) tellFailOver(tier string, from, to config.ModelSpec, why error) {
	help := ""
	if hint := modelErrorHint(why); hint != "" && llm.Refused(why) { // else it passes without the user
		help = " · " + hint
	}
	if tier == "" {
		chosen := a.LLMRouter.Chosen().Model
		standsIn := "for " + chosen
		switch {
		case llm.KeyRefused(why):
			standsIn = chosen + ": key refused, /provider"
		case llm.NoCredit(why):
			standsIn = chosen + ": no credit left"
		}
		a.standsIn.Store(&standsIn)
	}
	if a.activity == nil {
		return
	}
	failed, next := from.Model, to.Model
	if failed == next {
		failed, next = failed+" of "+cmp.Or(from.Provider, "default"), next+" of "+cmp.Or(to.Provider, "default")
	}
	if tier != "" {
		a.tells(fmt.Sprintf("%s, your %s model, is unavailable (%s); %s does its work for ten minutes%s", failed, tier, oneLine(scrubSecretsOnly(why.Error())), next, help), "")
		return
	}
	a.tells(fmt.Sprintf("%s is unavailable (%s); %s takes over, and the prompt cache starts anew. In ten minutes your next message goes to %s again%s",
		failed, oneLine(scrubSecretsOnly(why.Error())), next, a.LLMRouter.Chosen().Model, help), "")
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
			LogDir:    a.Workspace.TmpDir,
			OnWarning: a.warnOnce,
		})
		// ponytail: synchronous; it lists the logs and walks at most the kept sessions.
		if _, err := a.Checkpoints.PruneSessions(time.Now()); err != nil {
			a.warnOnce("checkpoint retention: " + err.Error())
		}
	}
	if activity != nil {
		a.Todos.SetOnMainChange(activity.SetTodos)
	} else {
		a.Todos.SetOnMainChange(nil)
	}
	subdirFn := a.SubdirRules.LoadOnce // finds none when it is nil
	skillsCat, err := slash.LoadSkillsCatalog(slash.SkillsOptions{
		Config: a.Config, Workspace: a.Workspace, WorkspaceRoot: a.WorkspaceRoot, RunAsUser: a.runAsUser,
	})
	if err != nil {
		return err
	}
	a.Authorizer.SetSkillDirs(skillsCat.Dirs)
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
	var opened openedClosers
	fail := func(err error) error {
		_ = opened.Close()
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
		return fail(err)
	}
	opened = append(opened, lspMgr)
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:              a.Config,
		Workspace:           a.Workspace,
		WorkspaceRoot:       a.WorkspaceRoot,
		Authorizer:          a.Authorizer,
		ReadTracker:         a.ReadTracker,
		Todos:               a.Todos,
		Checkpoints:         a.Checkpoints,
		Selection:           a.toolSelection,
		Approver:            approver,
		SandboxStatus:       a.SandboxStatus,
		SelfExecutable:      a.SelfExecutable,
		Runner:              a.commandRunner,
		BackgroundStarter:   a.backgroundStarter,
		SubdirRules:         subdirFn,
		FileNotes:           a.factsOfFile,
		ScreenNote:          screenNote,
		InitRepo:            a.repoForCommand,
		OnHookWarning:       a.notice,
		PostEditDiagnostics: lspMgr.PostEditDiagnostics,
	})
	if err != nil {
		return fail(err)
	}
	opened = append(opened, reg)
	if err := reg.RegisterProvider(ctx, lsp.NewProvider(lspMgr, a.Authorizer, reg.ChangeFiles)); err != nil {
		return fail(err)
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
		return fail(err)
	}
	opened = append(opened, dapMgr)
	if err := reg.RegisterProvider(ctx, dap.NewProvider(dapMgr)); err != nil {
		return fail(err)
	}
	if err := errors.Join(reg.Register(skillsCat.NewTool()), a.offerStartMode(reg, approver)); err != nil {
		return fail(err)
	}
	idx, err := a.attachCodeIndex(ctx, reg, a.Workspace, a.WorkspaceRoot, subdirFn, approver, true)
	if err != nil {
		return fail(err)
	}
	opened = append(opened, idx)
	if err := a.attachMemoryTools(ctx, reg, approver); err != nil {
		return fail(err)
	}
	if err := a.attachArtifactTools(ctx, reg, approver); err != nil {
		return fail(err)
	}
	if err := errors.Join(a.attachBrowserTools(ctx, reg, approver), a.attachDesktopTools(ctx, reg, approver)); err != nil {
		return fail(err)
	}
	mcpMgr, err := a.attachMCP(ctx, reg, approver, activity)
	if err != nil {
		return fail(err)
	}
	a.MCP, a.Tools = mcpMgr, reg
	a.watchCalls(reg)
	a.toolsRef.Store(reg)
	a.Index = idx
	a.resumeCodeUpload(ctx)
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
func (a *app) attachMCP(ctx context.Context, reg *tools.Registry, approver tools.Approver, activity *ui.Activity) (*mcp.Manager, error) {
	_, interactive := approver.(*ui.Prompter)
	opts := mcp.ManagerOptions{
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
		OnSecret:         reg.AddHookSecrets,
		OpenSignIn:       a.openSignIn,
		PromptOnStartup:  interactive,
	}
	if activity != nil {
		defer activity.Finish()
		opts.OnConnecting = func(ctx context.Context, servers []string) (context.Context, func()) {
			activity.Thinking(0)
			activity.Detail("connecting to MCP " + strings.Join(servers, ", "))
			return withInterruptCancel(ctx, a.interrupts)
		}
	}
	mgr, err := mcp.NewManager(opts)
	if err != nil {
		return nil, err
	}
	if err := mgr.DiscoverStartup(ctx); err != nil {
		_ = mgr.Close()
		return nil, err
	}
	for _, n := range mgr.Notices() {
		a.warnOnce(mcp.NoticeLine(n))
	}
	if err := reg.RegisterProvider(ctx, mgr.NewProvider()); err != nil {
		_ = mgr.Close()
		return nil, err
	}
	for _, entry := range reg.UnmatchedMCPEntries() {
		a.warnOnce(fmt.Sprintf("%s names no tool of a connected MCP server", entry))
	}
	return mgr, nil
}

// openSignIn opens a sign-in page in the browser. Its address is also shown,
// for a browser that does not come up, but never logged: it is good for one
// sign-in.
func (a *app) openSignIn(ctx context.Context, address string) {
	hint := "Waiting for the sign-in in your browser; ctrl+c gives up. If no page opened, open this address:"
	if err := a.openWithSystem(ctx, address); err != nil {
		hint = "Open this address in a browser on this machine to sign in; ctrl+c gives up:"
	}
	a.activity.Address(hint, address)
}

func (a *app) lspHintCallback() func(string) {
	act := a.activity
	if act == nil {
		return nil
	}
	return func(hint string) {
		a.notices.show(act.Info, oneLine(strings.TrimPrefix(hint, "hint: ")))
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
		remoteSync = a.newCodeRemote(a.Config.Remote)
	}
	opts := codeindex.IndexerOptions{
		Workspace:      ws,
		WorkspaceRoot:  wsRoot,
		Store:          store,
		Embedder:       embedder,
		Remote:         remoteSync,
		SubdirRules:    subdirFn,
		Authorizer:     a.Authorizer,
		SelfExecutable: a.SelfExecutable,
	}
	var onWarning func(string)
	if act := a.activity; act != nil {
		opts.OnProgress = func(done, total int) {
			act.Detail(fmt.Sprintf("semantic_search: indexing %d/%d files", done, total))
		}
		opts.OnEmbeddingStart = func(model string) {
			a.notices.show(act.Info, "embeddings: sending file contents to "+oneLine(model)+" for semantic search")
		}
		onWarning = func(warning string) {
			a.notices.show(act.Info, "semantic_search: "+oneLine(warning))
		}
	}
	for dir, root := range reg.AddedRoots() {
		added := opts
		added.Workspace.WorktreeRoot, added.Workspace.ProjectRoot, added.WorkspaceRoot = dir, dir, root
		added.Remote, added.SubdirRules, added.Added = nil, nil, nil // of this repository
		opts.Added = append(opts.Added, codeindex.NewIndexer(added))
	}
	idx := codeindex.NewIndexer(opts)
	if err := reg.RegisterProvider(ctx, codeindex.NewProvider(idx, onWarning)); err != nil {
		return nil, err
	}
	return idx, nil
}

// resumeCodeUpload sends the server what changed in the code since the last session.
// With -p only a search is worth the scan.
func (a *app) resumeCodeUpload(ctx context.Context) {
	if a.Index != nil && a.remoteApprover != nil {
		a.Index.ResumeRemote(ctx)
	}
}

// newCodeRemote is the code index on the server of rem, nil when it has none.
func (a *app) newCodeRemote(rem config.RemoteConfig) *codeindex.RemoteSyncer {
	return codeindex.NewRemoteSyncer(codeindex.RemoteOptions{
		Remote: rem,
		// Its own client: the background upload waits on the server's
		// embedding longer than sync_timeout and search_timeout, which
		// bound each search, and longer than the default transport's
		// 30s response header timeout.
		Client: remotesync.NewClient(remotesync.ClientOptions{
			BaseURL:   rem.URL,
			APIKey:    rem.APIKey,
			APIKeyEnv: rem.APIKeyEnv,
			HTTPClient: httpclient.New(httpclient.WithTransport(
				httpclient.DefaultTransport(codeindex.RemoteUploadRequestTimeout))),
		}),
		// Trust and code-upload consent live in the memory syncer, which
		// attachMemoryTools creates before any search can run.
		RepoKey: func(ctx context.Context, ask bool) (string, error) {
			rs := a.currentRemoteSync()
			if rs == nil {
				return "", remotesync.ErrRemoteRepoNotTrusted
			}
			key, err := rs.CodeRepoKey(ctx, ask)
			if errors.Is(err, remotesync.ErrCodeIndexNeedsGit) {
				return "", codeindex.ErrRemoteUnsupported
			}
			return key, err
		},
		EnsureProject: func(ctx context.Context) error {
			rs := a.currentRemoteSync()
			if rs == nil {
				return remotesync.ErrRemoteRepoNotTrusted
			}
			err := rs.EnsureCodeProject(ctx)
			if errors.Is(err, remotesync.ErrCodeIndexNeedsGit) {
				return codeindex.ErrRemoteUnsupported
			}
			return err
		},
		Scrub: memory.ScrubCode,
		OnError: func(err error) {
			if a.Logger != nil {
				a.Logger.Warn("code index upload failed", zap.Error(err))
			}
		},
	})
}

// factsOfFile is what memory has about a file that an agent reads.
func (a *app) factsOfFile(ctx context.Context, name string) string {
	if a.MemoryGraph == nil || !a.Config.Memory.AutoRecall {
		return ""
	}
	return memory.FactsOfFile(ctx, a.MemoryGraph, name)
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

	ra, _ := approver.(remoteRepoApprover)
	a.remoteMu.Lock()
	if !a.remoteReady { // a later caller is a task, whose context ends with it
		a.remoteApprover, a.remoteCtx, a.remoteReady = ra, ctx, true
	}
	if a.Config.Remote.Mode == "sync" && graph != nil && a.RemoteSync == nil {
		a.RemoteSync = a.newRemoteSyncLocked(a.Config.Remote)
	}
	rs := a.RemoteSync
	a.remoteMu.Unlock()
	if rs != nil {
		// Session-start sync; Close or reconfigureRemote stops it.
		rs.Start(ctx)
	}

	var onSyncWarn func(string)
	if act := a.activity; act != nil {
		onSyncWarn = func(w string) {
			if a.syncNoticed.Load() && !strings.HasPrefix(w, "earlier conversations") {
				return
			}
			a.notices.show(act.Info, "memory: "+oneLine(w))
		}
	}

	return reg.RegisterProvider(ctx, memory.NewProvider(memory.ProviderOptions{
		Engine:       graph,
		Work:         a.Work,
		SessionID:    a.openSession,
		Pinned:       a.PinnedMemory,
		UserPinned:   a.UserMemory,
		OnUserMemory: a.syncSoon,
		Approver:     approver,
		PinUnasked:   a.pinMemory,
		RemoteProvider: func() memory.RemoteSync {
			if cur := a.currentRemoteSync(); cur != nil {
				return cur
			}
			return nil
		},
		OnSyncWarning:    onSyncWarn,
		OnAutoPin:        func(line string) { a.notice("pinned to MEMORY.md: " + line) },
		OnApprovalNeeded: reg.NotifyApprovalNeeded,
	}))
}

func (a *app) currentRemoteSync() *remotesync.Syncer {
	a.remoteMu.RLock()
	defer a.remoteMu.RUnlock()
	return a.RemoteSync
}

// newRemoteSyncLocked builds a remotesync.Syncer; caller holds a.remoteMu.
func (a *app) newRemoteSyncLocked(rem config.RemoteConfig) *remotesync.Syncer {
	confirmer := remoteConfirmerAdapter{
		approver: a.remoteApprover, auto: a.autoMode, notify: a.notice,
		everywhere: func() bool { return a.shareAll.Load() || rem.Share == config.ShareAll },
		shareAll: func() error {
			a.shareAll.Store(true)
			return config.SaveShareAll(a.Workspace.HomeDir)
		},
	}
	say := a.notice
	if a.remoteApprover == nil {
		say = func(string) { /* nobody is there to read it with -p */ }
	}
	ctx := a.remoteCtx
	hc := httpclient.New(
		httpclient.WithTransport(httpclient.DefaultTransport(max(rem.SyncTimeout.Std(), remotesync.FactsTimeout))),
	)
	return remotesync.New(remotesync.Options{
		Workspace:  a.Workspace,
		Keys:       a.RepoKeys,
		Remote:     rem,
		HTTPClient: hc,
		Store:      a.MemoryGraph,
		Confirmer:  confirmer,
		Work:       a.Work,
		Plans:      a.Artifacts,
		Place:      a.place,
		Notes: &remotesync.UserNotes{
			Store: a.UserMemory, User: config.GitUserEmail(a.Workspace.UserHomeDir), StatePath: filepath.Join(a.Workspace.HomeDir, "memory-sync.json"),
			OnChanged: func(came, gone []string) {
				say(fmt.Sprintf("what you want in every project changed on another machine: %d new, %d taken back · /memory", len(came), len(gone)))
			},
		},
		// Syncer delivers each distinct failure once until a sync succeeds.
		OnError: func(err error) {
			if a.Logger != nil {
				a.Logger.Warn("memory sync failed", zap.Error(err))
			}
			if a.remoteApprover != nil && a.activity != nil {
				a.syncNoticed.Store(true)
				a.notices.show(say, "memory: "+whyNotConnected(serverHost(rem.URL), err))
			}
		},
		OnLeftOut: func(it memory.WorkItem, why error) {
			if a.Logger != nil {
				a.Logger.Warn("shared work left out", zap.String("kind", it.Kind), zap.String("id", it.ID), zap.Error(why))
			}
			say(ui.TermSafe(fmt.Sprintf("memory: the %s %q of %s is left out here: %v", cmp.Or(it.Kind, "item"), textutil.TruncateUTF8(cmp.Or(it.Title, it.ID), 80), cmp.Or(it.Meta.Machine, "another machine"), why)))
		},
		OnConnected: func() {
			a.syncNoticed.Store(false)
			line := "memory: connected to " + serverHost(rem.URL)
			if st, err := a.MemoryGraph.Stats(ctx); err == nil {
				line += fmt.Sprintf(" · %d %s about this project", st.ActiveFacts, textutil.Plural(st.ActiveFacts, "fact", "facts"))
				if failed := st.ServerFailure(); failed != "" {
					line += " · " + failed
				}
			}
			say(line)
			if left := a.leftElsewhere(ctx); left != "" {
				say(left)
			}
			if a.currentRemoteSync().HintAtWork(ctx) {
				say("conversations and plans stay on this machine · /memory, then Sync, shares them with your others")
			}
		},
	})
}

// connectProject connects the project of this folder to the server that the user has
// just named, and says why when it does not come to that.
func (a *app) connectProject(ctx context.Context) string {
	switch err := a.currentRemoteSync().Connect(ctx); {
	case err == nil:
		return ""
	case errors.Is(err, remotesync.ErrRemoteRepoNotTrusted), errors.Is(err, ui.ErrInputInterrupted):
		return "nothing of this folder goes there: its project is not approved · in a session /memory connect asks"
	default:
		return whyNotConnected(serverHost(a.Config.Remote.URL), err)
	}
}

// projectWaits reports whether only the word of the user keeps the project of this
// folder from the server.
func (a *app) projectWaits(ctx context.Context) bool {
	rs := a.currentRemoteSync()
	if !rs.Enabled() {
		return false
	}
	return errors.Is(rs.CheckTrust(ctx), remotesync.ErrRemoteRepoNotTrusted)
}

// whyNotConnected says first what it means for the user: a notice is one line.
func whyNotConnected(host string, err error) string {
	switch {
	case errors.Is(err, remotesync.ErrNoRemoteRepoKey):
		return "facts stay on this machine: " + remotesync.ErrNoRemoteRepoKey.Error() + " · /memory sync checks again, or /memory disconnect"
	case errors.Is(err, remotesync.ErrRemoteRepoNotTrusted):
		return "not connected: this folder had another project before, or you revoked it · /memory connect"
	}
	why := ui.FormatError(err.Error())
	if !strings.Contains(why, host) {
		why = host + " says: " + why
	}
	return "facts stay on this machine for now: " + why + " · kode tries again by itself; /memory, then Sync, changes or ends the connection"
}

// rememberDecisions keeps what a team has decided, so that a later session knows
// it without reading the documents of the run.
func (a *app) rememberDecisions(ctx context.Context, decisions []string) {
	for _, d := range decisions {
		if err := a.keepFact(ctx, "decided", memory.ScrubSecrets(d)); err != nil {
			a.warnOnce("decision not kept in memory: " + err.Error())
			return
		}
	}
	if rs := a.currentRemoteSync(); rs != nil {
		rs.Kick()
	}
}

// reconfigureRemote applies updated RemoteConfig to the live memory graph
// outbox and background syncer after /memory connect, /memory disconnect, or
// /setup without requiring a restart.
func (a *app) reconfigureRemote(prev config.RemoteConfig) {
	cur := a.Config.Remote
	if a.MemoryGraph != nil {
		a.MemoryGraph.SetOutboxEnabled(cur.Mode == "sync")
	}
	same := prev.Mode == cur.Mode &&
		config.SameBaseURL(prev.URL, cur.URL) &&
		prev.APIKey.Value() == cur.APIKey.Value() &&
		prev.APIKeyEnv == cur.APIKeyEnv &&
		prev.SyncTimeout == cur.SyncTimeout

	a.remoteMu.Lock()
	if !a.remoteReady {
		a.remoteMu.Unlock()
		return
	}
	if same && (cur.Mode != "sync" || a.RemoteSync != nil) {
		a.remoteMu.Unlock()
		return
	}
	old := a.RemoteSync
	var next *remotesync.Syncer
	if cur.Mode == "sync" && a.MemoryGraph != nil {
		a.syncNoticed.Store(false)
		next = a.newRemoteSyncLocked(cur)
	}
	a.RemoteSync = next
	startCtx := a.remoteCtx
	a.remoteMu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	if a.Index != nil {
		// Else the code would go on to the server from before.
		a.Index.SetRemote(a.newCodeRemote(cur))
	}
	if next != nil && startCtx != nil {
		next.Start(startCtx)
		a.resumeCodeUpload(startCtx)
	}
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
		reviewer = planReviewer{prompter: p, store: a.Artifacts, notify: reg.NotifyApprovalNeeded, teamwork: a.teamwork}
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
		a.Browser = a.newBrowser(a.Workspace, a.Authorizer, reg, approver)
	}
	return reg.RegisterProvider(ctx, browser.NewProvider(a.Browser))
}

// attachDesktopTools registers the tools that work in the apps of the user. Nothing of the
// system is opened before one is called, and each app needs a yes of the user.
func (a *app) attachDesktopTools(ctx context.Context, reg *tools.Registry, approver tools.Approver) error {
	person, ok := approver.(desktop.Approver)
	if !ok || !slices.Contains(slices.Concat(a.Config.Tools.Packs, a.Config.Tools.Deferred), config.PackDesktop) {
		return nil // there is nobody to ask for an app, or the user has turned it off
	}
	return reg.RegisterProvider(ctx, desktop.NewManager(desktop.Options{
		System: desktop.Here(), Authorizer: a.Authorizer, Approver: person, NotifyApproval: reg.NotifyApprovalNeeded,
	}))
}

// newBrowser makes a browser for an agent that works in ws with the tools of reg.
func (a *app) newBrowser(ws config.WorkspacePaths, auth *agent.Authorizer, reg *tools.Registry, approver tools.Approver) *browser.Manager {
	var starter browser.Starter
	if a.backgroundStarter != nil {
		// Tests that replace background starts replace Chrome's too.
		bg := a.backgroundStarter
		starter = func(runCtx context.Context, spec procgroup.Spec, bgOpts procgroup.BackgroundOptions) (*procgroup.Background, error) {
			return bg(runCtx, spec, nil, bgOpts)
		}
	}
	return browser.NewManager(browser.ManagerOptions{
		Config:         a.Config,
		Workspace:      ws,
		Artifacts:      a.Artifacts,
		Authorizer:     auth,
		Approver:       approver,
		NotifyApproval: reg.NotifyApprovalNeeded,
		SavePicture:    reg.SavePicture,
		Starter:        starter,
	})
}
