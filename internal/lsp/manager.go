package lsp

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/jsonrpc"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxLSPDocumentBytes = 1 << 20 // 1 MiB max source file sent to LSP
	maxDiagnosticsShown = 20
	maxDiagnosticRunes  = 500
	maxLocationsShown   = 40
	lspBinarySniffBytes = 8192
	// maxAutoRestarts is how many times a crashed server is started again
	// without the user asking; after that it stays down until Restart.
	maxAutoRestarts = 1
	// shutdownWait bounds the polite LSP shutdown/exit exchange before the
	// process group is killed.
	shutdownWait = time.Second
)

// rustAnalyzerInitOptions turn off the rust-analyzer features that compile and
// run repository code, even in trusted projects: build.rs, procedural macros,
// and the cargo check it starts on workspace load (which runs build.rs by
// itself). Diagnostics then come from rust-analyzer's own analysis only, not
// rustc. A repository rust-analyzer.toml cannot turn them back on (checked
// against rust-analyzer 1.98 by the integration tests), but the repository's
// build configuration still runs at workspace load: build.rustc and
// build.rustc-wrapper in .cargo/config.toml, and a rust-toolchain.toml path
// that makes the rustup proxy start a rust-analyzer from the repository. That
// is why these servers need the project trust prompt.
var rustAnalyzerInitOptions = map[string]any{
	"cargo":       map[string]any{"buildScripts": map[string]any{"enable": false}},
	"procMacro":   map[string]any{"enable": false},
	"checkOnSave": false,
}

// ServerSpec describes a supported language server executable and its stdio CLI flags.
type ServerSpec struct {
	Language   string
	LanguageID string
	Binary     string
	BinaryPath string
	Args       []string
	// InitOptions is sent as initializationOptions when non-nil.
	InitOptions any
}

// Starter launches a language server process and returns its stdio stream.
type Starter func(ctx context.Context, spec ServerSpec, dir string, env []string) (io.ReadWriteCloser, error)

// Approver asks the user whether this project may start language servers that
// can run code from the repository. CanAnswer is false when no one can answer.
type Approver interface {
	CanAnswer() bool
	ApproveLanguageServers(ctx context.Context, req ui.LanguageServerPrompt) (bool, error)
}

// ServerStatus summarizes one language family's LSP availability and active state for /lsp.
type ServerStatus struct {
	Language      string
	Binary        string
	BinaryPath    string
	Installed     bool
	Running       bool
	OpenDocuments int
	// Error is set while the server is down after a failed start or repeated
	// crashes; it stays down until Restart.
	Error string
}

// ManagerOptions configures an opportunistic workspace LSP Manager.
type ManagerOptions struct {
	Config        config.Config
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	LookPath      func(string) (string, error)
	Starter       Starter
	DiagWait      time.Duration
	// CallWait bounds initialize, definition and references requests.
	CallWait time.Duration
	OnHint   func(string)
	// Approver is asked once, at the first start of a server that can run
	// repository code. Nil means no one can answer: such servers are skipped
	// with one hint per language.
	Approver Approver
	// MainWorktree is the checkout Workspace is a task worktree of. No server is
	// taken from it either. Empty: Workspace's own.
	MainWorktree string
}

type serverState uint8

const (
	stateStarting serverState = iota
	stateRunning
	stateFailed
)

type trustState uint8

const (
	trustUnknown trustState = iota
	trustGranted
	trustRefused
)

// managedServer is one language's server slot. Its fields change only under
// Manager.mu; ready is closed when a start ends, whatever its outcome.
type managedServer struct {
	state      serverState
	ready      chan struct{}
	spec       ServerSpec
	binaryPath string
	client     *Client
	procCtx    context.Context
	cancelProc context.CancelFunc
	err        error
}

type binaryLookup struct {
	spec  ServerSpec
	path  string
	found bool
}

// unavailableError explains why no server answers for a language (missing,
// disabled, untrusted). lsp_query shows it as plain output, not as a failure.
type unavailableError struct{ msg string }

func (e *unavailableError) Error() string { return e.msg }

// Manager lazily starts available language servers on demand, feeds post-hook
// reformatted buffers for diagnostics, and answers definition/reference queries.
type Manager struct {
	cfg           config.Config
	disabled      string
	ws            config.WorkspacePaths
	wsRoot        *os.Root
	canonWorktree string
	guards        []*pathguard.Guard
	untrusted     []*pathguard.Guard // of the directories no server is taken from
	catalog       []languageEntry
	lookPath      func(string) (string, error)
	starter       Starter
	diagWait      time.Duration
	callWait      time.Duration
	onHint        func(string)
	approver      Approver
	trustPath     string

	// mu guards the maps below and every managedServer field. It is never held
	// across a spawn, a request, a prompt or a callback.
	mu       sync.Mutex
	servers  map[string]*managedServer // language -> server slot
	restarts map[string]int
	binaries map[string]binaryLookup // LookPath results, found or not, until Restart
	hinted   map[string]bool
	closed   bool

	// trustMu serializes the trust decision so concurrent starts ask once.
	trustMu sync.Mutex
	trust   trustState

	docLocks sync.Map // normalized URI -> chan struct{} (1-slot lock)
}

type languageEntry struct {
	language   string
	extensions []string
	// projectFiles are other files whose content changes what the server reports.
	projectFiles []string
	// needsTrust marks servers that can run repository code (build scripts,
	// project-local plugins or compilers), so they start only in trusted projects.
	needsTrust bool
	candidates []ServerSpec
}

// stdioArg makes a language server speak LSP over stdin and stdout.
const stdioArg = "--stdio"

// hintPrefix starts what a hint line says, and untrustedHintKey is what
// hintOnce keys the refusal of every language by.
const (
	hintPrefix       = "hint: "
	untrustedHintKey = "untrusted/"
)

var languageCatalog = []languageEntry{
	{
		language:     "go",
		extensions:   []string{".go"},
		projectFiles: []string{"go.mod", "go.sum", "go.work"},
		candidates: []ServerSpec{
			{Language: "go", LanguageID: "go", Binary: "gopls"},
		},
	},
	{
		language:     "typescript",
		extensions:   []string{".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs"},
		projectFiles: []string{"package.json", "tsconfig.json", "jsconfig.json"},
		needsTrust:   true,
		candidates: []ServerSpec{
			{Language: "typescript", LanguageID: "typescript", Binary: "vtsls", Args: []string{stdioArg}},
			{Language: "typescript", LanguageID: "typescript", Binary: "typescript-language-server", Args: []string{stdioArg}},
		},
	},
	{
		language:     "python",
		extensions:   []string{".py", ".pyi"},
		projectFiles: []string{"pyproject.toml", "pyrightconfig.json"},
		needsTrust:   true,
		candidates: []ServerSpec{
			{Language: "python", LanguageID: "python", Binary: "pyright-langserver", Args: []string{stdioArg}},
		},
	},
	{
		language:     "rust",
		extensions:   []string{".rs"},
		projectFiles: []string{"Cargo.toml", "Cargo.lock"},
		needsTrust:   true,
		candidates: []ServerSpec{
			{Language: "rust", LanguageID: "rust", Binary: "rust-analyzer", InitOptions: rustAnalyzerInitOptions},
		},
	},
}

// catalogFor returns the built-in languages and the user's servers. A server
// of the user's needs trust whatever it is: kode does not know what it runs.
func catalogFor(servers map[string]config.LSPServerConfig) []languageEntry {
	var out []languageEntry
	taken := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		s := servers[name]
		spec := ServerSpec{Language: name, LanguageID: cmp.Or(s.LanguageID, name), Binary: s.Command, Args: s.Args}
		if s.InitOptions != nil {
			spec.InitOptions = s.InitOptions
		}
		for _, ext := range s.Extensions {
			taken[ext] = true
		}
		out = append(out, languageEntry{
			language: name, extensions: s.Extensions, projectFiles: s.ProjectFiles,
			needsTrust: true, candidates: []ServerSpec{spec},
		})
	}
	for _, entry := range languageCatalog {
		if _, replaced := servers[entry.language]; replaced {
			continue
		}
		entry.extensions = slices.DeleteFunc(slices.Clone(entry.extensions), func(ext string) bool { return taken[ext] })
		if len(entry.extensions) > 0 {
			out = append(out, entry)
		}
	}
	return out
}

// entry returns the language named lang, which came from m.classify.
func (m *Manager) entry(lang string) languageEntry {
	i := slices.IndexFunc(m.catalog, func(e languageEntry) bool { return e.language == lang })
	return m.catalog[i]
}

// NewManager constructs an opportunistic LSP Manager without spawning subprocesses at startup.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.WorkspaceRoot == nil {
		return nil, errors.New("lsp: WorkspaceRoot (*os.Root) is required")
	}
	guards, err := pathguard.NewGuards(opts.Workspace.WorktreeRoot, opts.Workspace.HomeDir, opts.Workspace.UserHomeDir)
	if err != nil {
		return nil, fmt.Errorf("lsp: %w", err)
	}
	untrusted, err := pathguard.NewEach(opts.Workspace.HomeDir, append(slices.Clone(opts.Workspace.AddedDirs), opts.Workspace.WorktreeRoot, opts.MainWorktree)...)
	if err != nil {
		return nil, fmt.Errorf("lsp: %w", err)
	}
	lookFn := opts.LookPath
	if lookFn == nil {
		lookFn = exec.LookPath
	}
	startFn := opts.Starter
	if startFn == nil {
		startFn = startProcgroupServer
	}
	waitDur := cmp.Or(opts.DiagWait, defaultDiagWait)
	callDur := cmp.Or(opts.CallWait, defaultCallWait)

	canonWT := filepath.Clean(opts.Workspace.WorktreeRoot)
	if resolved, evalErr := filepath.EvalSymlinks(canonWT); evalErr == nil {
		canonWT = resolved
	}

	disabled := ""
	if !opts.Config.LSP.Enabled {
		disabled = "language servers are disabled (lsp.enabled is false in ~/.kode/config.yaml)"
	}
	return &Manager{
		cfg:           opts.Config,
		disabled:      disabled,
		ws:            opts.Workspace,
		wsRoot:        opts.WorkspaceRoot,
		canonWorktree: canonWT,
		guards:        guards,
		untrusted:     untrusted,
		catalog:       catalogFor(opts.Config.LSP.Servers),
		lookPath:      lookFn,
		starter:       startFn,
		diagWait:      waitDur,
		callWait:      callDur,
		onHint:        opts.OnHint,
		approver:      opts.Approver,
		trustPath:     config.LanguageServerTrustPath(opts.Workspace),
		servers:       make(map[string]*managedServer),
		restarts:      make(map[string]int),
		binaries:      make(map[string]binaryLookup),
		hinted:        make(map[string]bool),
	}, nil
}

// PostEditDiagnostics syncs the post-hook formattedContent B for relPath to the
// matching language server (if installed) and formats any error/warning
// diagnostics for edit_file / write_file's CallOutput, with the error count for
// the status line. Call it after releasing the write locks: it may wait for a
// server to start and for its diagnostics.
func (m *Manager) PostEditDiagnostics(ctx context.Context, relPath string, formattedContent string) (string, int, error) {
	if m == nil || int64(len(formattedContent)) > maxLSPDocumentBytes {
		return "", 0, nil
	}
	slashRel := filepath.ToSlash(filepath.Clean(relPath))
	lang, langID, ok := m.classify(slashRel)
	if !ok {
		return "", 0, nil
	}
	client, binName, err := m.getOrStart(ctx, lang)
	if err != nil || client == nil {
		return "", 0, nil
	}

	opCtx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	uri := m.fileURI(slashRel)
	if _, err := m.syncDisk(opCtx, client, lang, uri); err != nil {
		return m.pendingNote(binName), 0, nil
	}
	unlock, err := m.lockDoc(opCtx, uri)
	if err != nil {
		return "", 0, nil
	}
	// Send B only while it is still what the file holds. Writes release their
	// locks before calling here, so a later write may already have replaced B;
	// sending B then would move the server back to older content than disk.
	// The later write reports its own diagnostics.
	disk, readErr := readTextViaRoot(m.wsRoot, filepath.FromSlash(slashRel), slashRel)
	if readErr != nil || disk != formattedContent {
		unlock()
		return "", 0, nil
	}
	ticket, _, syncErr := client.syncDocument(opCtx, uri, langID, formattedContent)
	unlock()
	if syncErr != nil {
		return "", 0, nil
	}

	diags, ok := client.waitDiagnostics(opCtx, uri, ticket, m.diagWait)
	if !ok {
		return m.pendingNote(binName), 0, nil
	}
	text, errCount := formatPostEditDiagnostics(binName, slashRel, diags)
	return text, errCount, nil
}

func (m *Manager) pendingNote(binName string) string {
	return fmt.Sprintf("lsp diagnostics pending (%s slower than %s)", binName, m.diagWait)
}

// Status reports installed and currently running language servers for /lsp.
// It never waits for a server that is starting.
func (m *Manager) Status() []ServerStatus {
	if m == nil {
		return nil
	}
	type slot struct {
		state      serverState
		spec       ServerSpec
		binaryPath string
		client     *Client
		err        error
	}
	m.mu.Lock()
	active := make(map[string]slot, len(m.servers))
	for lang, srv := range m.servers {
		active[lang] = slot{srv.state, srv.spec, srv.binaryPath, srv.client, srv.err}
	}
	m.mu.Unlock()

	out := make([]ServerStatus, 0, len(m.catalog))
	for _, entry := range m.catalog {
		st := ServerStatus{
			Language: entry.language,
			Binary:   entry.candidates[0].Binary,
		}
		if found := m.findSafeBinary(entry.language); found.found {
			st.Installed = true
			st.Binary = found.spec.Binary
			st.BinaryPath = found.path
		}
		if s, ok := active[entry.language]; ok {
			switch {
			case s.state == stateRunning && !s.client.Dead():
				st.Running = true
				st.Binary = s.spec.Binary
				st.BinaryPath = s.binaryPath
				st.OpenDocuments = s.client.OpenDocumentCount()
			case s.state == stateFailed:
				st.Error = s.err.Error()
			}
		}
		out = append(out, st)
	}
	return out
}

// Restart shuts down all language servers, forgets crash counts, failures and
// PATH lookups, so servers start fresh on next demand. A trust refusal stays
// for the session.
func (m *Manager) Restart() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	old := m.detachLocked()
	clear(m.restarts)
	clear(m.binaries)
	m.mu.Unlock()
	return stopServers(old)
}

// Close shuts down all running language server process groups.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	old := m.detachLocked()
	m.mu.Unlock()
	return stopServers(old)
}

type stopTarget struct {
	client     *Client
	procCtx    context.Context
	cancelProc context.CancelFunc
}

// detachLocked empties the server map and returns what must be stopped. A
// server still starting is only cancelled; its start goroutine sees it was
// detached and closes it.
func (m *Manager) detachLocked() []stopTarget {
	var out []stopTarget
	for _, srv := range m.servers {
		if srv.cancelProc == nil {
			continue
		}
		t := stopTarget{procCtx: srv.procCtx, cancelProc: srv.cancelProc}
		if srv.state == stateRunning {
			t.client = srv.client
		}
		out = append(out, t)
	}
	m.servers = make(map[string]*managedServer)
	return out
}

func stopServers(targets []stopTarget) error {
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			defer crash.Recover()
			errs[i] = stopServer(t)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// stopServer asks the server to shut down and exit, then kills its process
// group. The kill is ours, so the context.Canceled it causes is not an error.
func stopServer(t stopTarget) error {
	if t.client != nil && !t.client.Dead() {
		ctx, cancel := context.WithTimeout(t.procCtx, shutdownWait)
		if t.client.Call(ctx, "shutdown", nil, nil) == nil && t.client.Notify(ctx, "exit", nil) == nil {
			select {
			case <-t.client.Done():
			case <-ctx.Done():
			}
		}
		cancel()
	}
	t.cancelProc()
	if t.client == nil {
		return nil
	}
	if err := t.client.Close(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// getOrStart returns the running client for lang, starting it when needed. A
// start runs in its own goroutine, so the caller stops waiting when ctx ends
// and m.mu is free for Status and Restart meanwhile.
func (m *Manager) getOrStart(ctx context.Context, lang string) (*Client, string, error) {
	if m.disabled != "" {
		return nil, "", &unavailableError{m.disabled}
	}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, "", errors.New("lsp manager is closed")
		}
		srv := m.servers[lang]
		if srv == nil {
			m.mu.Unlock()
			if err := m.startServer(ctx, lang); err != nil {
				return nil, "", err
			}
			continue
		}
		switch srv.state {
		case stateStarting:
			ready := srv.ready
			m.mu.Unlock()
			select {
			case <-ready:
				continue
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
		case stateFailed:
			ready := srv.ready
			m.mu.Unlock()
			if ready != nil { // nil after a crash; a start that failed says so before anybody hears of it here
				select {
				case <-ready:
				case <-ctx.Done():
				}
			}
			return nil, srv.spec.Binary, srv.err
		}
		if !srv.client.Dead() {
			m.mu.Unlock()
			return srv.client, srv.spec.Binary, nil
		}

		// The server crashed: reap it outside the lock and count the restart.
		m.restarts[lang]++
		delete(m.servers, lang)
		var failed error
		if m.restarts[lang] > maxAutoRestarts {
			failed = fmt.Errorf("%s: server crashed; run /lsp restart", srv.spec.Binary)
			m.servers[lang] = &managedServer{state: stateFailed, spec: srv.spec, binaryPath: srv.binaryPath, err: failed}
		}
		m.mu.Unlock()
		_ = stopServer(stopTarget{client: srv.client, procCtx: srv.procCtx, cancelProc: srv.cancelProc})
		if failed != nil {
			m.hint(fmt.Sprintf("hint: %s crashed again; run /lsp restart to start it", srv.spec.Binary))
			return nil, srv.spec.Binary, failed
		}
	}
}

// startServer claims lang's empty slot and launches the start goroutine. It
// returns nil once the slot is no longer empty (claimed here or elsewhere).
func (m *Manager) startServer(ctx context.Context, lang string) error {
	found := m.findSafeBinary(lang)
	entry := m.entry(lang)
	if !found.found {
		var names []string
		for _, cand := range entry.candidates {
			names = append(names, cand.Binary)
		}
		// Said by /lsp and to a tool that asks for it, not in the conversation: most people
		// have none, and to them it reads as if something were broken.
		return &unavailableError{fmt.Sprintf("no language server installed in PATH for %s (expected one of: %s)",
			lang, strings.Join(names, ", "))}
	}
	if entry.needsTrust {
		if err := m.ensureTrusted(ctx, lang, found); err != nil {
			return err
		}
	}

	m.mu.Lock()
	if m.closed || m.servers[lang] != nil {
		m.mu.Unlock()
		return nil
	}
	// Detach the process lifetime from the per-turn ctx so the server stays
	// warm across turns and only exits on Restart or Close.
	procCtx, cancelProc := context.WithCancel(context.WithoutCancel(ctx))
	srv := &managedServer{
		state:      stateStarting,
		ready:      make(chan struct{}),
		spec:       found.spec,
		binaryPath: found.path,
		procCtx:    procCtx,
		cancelProc: cancelProc,
	}
	m.servers[lang] = srv
	m.mu.Unlock()

	go m.runStart(lang, srv)
	return nil
}

func (m *Manager) runStart(lang string, srv *managedServer) {
	defer crash.Recover()
	execSpec := srv.spec
	execSpec.BinaryPath = srv.binaryPath
	var client *Client
	// Stamped before the server reads the files, so a change it misses while
	// it starts is sent with the first request. After an error every file is.
	scanCtx, cancelScan := context.WithTimeout(srv.procCtx, m.callWait)
	disk, _ := m.languageFiles(scanCtx, lang)
	cancelScan()
	transport, err := m.starter(srv.procCtx, execSpec, m.ws.WorktreeRoot, config.ChildEnv(m.cfg))
	if err == nil {
		client = NewClient(transport)
		client.disk = disk
		initCtx, cancelInit := context.WithTimeout(srv.procCtx, m.callWait)
		err = client.Initialize(initCtx, FileURI(m.ws.WorktreeRoot), filepath.Base(m.ws.WorktreeRoot), srv.spec.InitOptions)
		cancelInit()
	}
	if err != nil {
		err = withLastWords(err, transport)
	}

	m.mu.Lock()
	current := !m.closed && m.servers[lang] == srv
	switch {
	case current && err == nil:
		srv.state = stateRunning
		srv.client = client
	case current:
		srv.state = stateFailed
		srv.err = fmt.Errorf("%s failed to start: %w; run /lsp restart", srv.spec.Binary, err)
	}
	failed := srv.err
	m.mu.Unlock()
	// The failure hint goes out before waiters are released, so it is shown
	// before the edit that started the server reports. A successful start is
	// shown only by /lsp: a hint would land between an approval prompt and
	// its tool line in every session.
	if current && failed != nil {
		m.hint(hintPrefix + failed.Error())
	}
	close(srv.ready)

	if !current || err != nil {
		_ = stopServer(stopTarget{client: client, procCtx: srv.procCtx, cancelProc: srv.cancelProc})
	}
}

// ensureTrusted returns nil when this project may start servers that can run
// repository code: a saved trust record, or a yes at the prompt (then saved).
// A no, or no one to ask, holds for the rest of the session.
func (m *Manager) ensureTrusted(ctx context.Context, lang string, found binaryLookup) error {
	m.trustMu.Lock()
	defer m.trustMu.Unlock()

	untrusted := &unavailableError{fmt.Sprintf(
		"%s not started: this project is not trusted to run language servers, which may run code from the repository",
		found.spec.Binary)}
	switch m.trust {
	case trustGranted:
		return nil
	case trustRefused:
		m.hintOnce(untrustedHintKey+lang, hintPrefix+untrusted.msg)
		return untrusted
	}
	if m.trustPath != "" {
		if ok, err := config.IsLanguageServersTrusted(m.trustPath); err == nil && ok {
			m.trust = trustGranted
			return nil
		}
	}
	if !ui.CanAsk(ctx, m.approver) {
		if m.approver != nil && m.approver.CanAnswer() {
			return untrusted // for a background task; the main agent can still ask
		}
		m.trust = trustRefused
		m.hintOnce(untrustedHintKey+lang, hintPrefix+untrusted.msg+" (trust it once from an interactive session)")
		return untrusted
	}
	ok, err := m.approver.ApproveLanguageServers(ctx, ui.LanguageServerPrompt{
		Server:       found.spec.Binary,
		Binary:       found.path,
		WorktreeRoot: m.ws.WorktreeRoot,
	})
	if err != nil {
		return err
	}
	if !ok {
		m.trust = trustRefused
		m.hintOnce(untrustedHintKey+lang, "") // the prompt itself was the notice for this language
		return untrusted
	}
	m.trust = trustGranted
	if m.trustPath != "" {
		if err := config.SaveLanguageServersTrust(m.trustPath); err != nil {
			m.hint(fmt.Sprintf("hint: language server trust applies to this session only (save failed: %v)", err))
		}
	}
	return nil
}

func (m *Manager) hint(msg string) {
	if m.onHint != nil && msg != "" {
		m.onHint(msg)
	}
}

// hintOnce shows msg the first time key is seen; an empty msg only marks key.
func (m *Manager) hintOnce(key, msg string) {
	m.mu.Lock()
	first := !m.hinted[key]
	m.hinted[key] = true
	m.mu.Unlock()
	if first {
		m.hint(msg)
	}
}

// lockDoc serializes reading and sending one document, giving up when ctx ends.
func (m *Manager) lockDoc(ctx context.Context, uri string) (func(), error) {
	v, _ := m.docLocks.LoadOrStore(normalizeURIKey(uri), make(chan struct{}, 1))
	slot := v.(chan struct{})
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// findSafeBinary resolves the first installed server for lang that lies
// outside the untrusted worktree (defeating '.' in PATH trojans), caching the
// answer, found or not, until Restart. It returns the path LookPath gave, so
// shims such as rustup's rust-analyzer symlink run under their own name; both
// that path's directory and its fully resolved target must be outside the worktree.
func (m *Manager) findSafeBinary(lang string) binaryLookup {
	m.mu.Lock()
	cached, ok := m.binaries[lang]
	m.mu.Unlock()
	if ok {
		return cached
	}

	var result binaryLookup
	for _, cand := range m.entry(lang).candidates {
		resolved, err := m.lookPath(cand.Binary)
		if err != nil || strings.TrimSpace(resolved) == "" {
			continue
		}
		absBin, absErr := filepath.Abs(resolved)
		if absErr != nil {
			continue
		}
		if m.insideWorktree(filepath.Dir(absBin)) || m.insideWorktree(absBin) {
			continue
		}
		result = binaryLookup{spec: cand, path: absBin, found: true}
		break
	}

	m.mu.Lock()
	m.binaries[lang] = result
	m.mu.Unlock()
	return result
}

// insideWorktree reports whether p resolves, by file identity, inside a
// directory that agents or the repository write: the worktree, the checkout it
// is a task worktree of, or an added one. An unresolvable path counts as inside,
// failing closed.
func (m *Manager) insideWorktree(p string) bool {
	return slices.ContainsFunc(m.untrusted, func(g *pathguard.Guard) bool {
		loc, err := g.Locate(p)
		return err != nil || loc.InWorktree
	})
}

func (m *Manager) resolveConfinedPath(rawPath string) (relOS string, slashRel string, err error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "", errors.New("path is required")
	}
	candidate := trimmed
	if filepath.IsAbs(candidate) {
		cleanAbs := filepath.Clean(candidate)
		if eval, evalErr := filepath.EvalSymlinks(cleanAbs); evalErr == nil {
			cleanAbs = eval
		}
		rel, relErr := filepath.Rel(m.canonWorktree, cleanAbs)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("path %s is outside workspace root", rawPath)
		}
		candidate = rel
	}
	cleaned := filepath.Clean(candidate)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %s escapes workspace root", rawPath)
	}
	slash := filepath.ToSlash(cleaned)
	for seg := range strings.SplitSeq(slash, "/") {
		if strings.EqualFold(seg, ".git") {
			return "", "", errors.New("access to .git metadata is blocked")
		}
	}
	switch gErr := pathguard.CheckAll(m.guards, cleaned); {
	case errors.Is(gErr, pathguard.ErrGitMetadata), errors.Is(gErr, pathguard.ErrOutsideWorktree):
		return "", "", errors.New("path escapes workspace confinement")
	case gErr != nil:
		return "", "", errors.New("access to protected path (~/.kode or outside workspace) is blocked")
	}
	return cleaned, slash, nil
}

// formatPostEditDiagnostics lists error and warning diagnostics and returns
// the error count; it returns "" when there are none.
func formatPostEditDiagnostics(binName, slashRel string, diags []Diagnostic) (string, int) {
	var relevant []Diagnostic
	errCount, warnCount := 0, 0
	for _, d := range diags {
		// Keep Error (1) and Warning (2) diagnostics; ignore noisy hints.
		switch d.Severity {
		case 0, 1:
			errCount++
			relevant = append(relevant, d)
		case 2:
			warnCount++
			relevant = append(relevant, d)
		}
	}
	if len(relevant) == 0 {
		return "", 0
	}

	slices.SortFunc(relevant, func(a, b Diagnostic) int {
		if a.Severity != b.Severity {
			return cmp.Compare(a.Severity, b.Severity)
		}
		if a.Range.Start.Line != b.Range.Start.Line {
			return cmp.Compare(a.Range.Start.Line, b.Range.Start.Line)
		}
		return cmp.Compare(a.Range.Start.Character, b.Range.Start.Character)
	})

	shown := relevant[:min(len(relevant), maxDiagnosticsShown)]
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "lsp diagnostics (%s: %d errors, %d warnings):", binName, errCount, warnCount)
	for _, d := range shown {
		sev := "error"
		if d.Severity == 2 {
			sev = "warning"
		}
		_, _ = fmt.Fprintf(&b, "\n  %s:%d:%d: [%s] %s",
			sanitizeOneLine(slashRel),
			d.Range.Start.Line+1,
			d.Range.Start.Character+1,
			sev,
			ui.ClipOneLine(printable(d.Message), maxDiagnosticRunes),
		)
	}
	if len(relevant) > len(shown) {
		_, _ = fmt.Fprintf(&b, "\n  ... (%d more diagnostics omitted)", len(relevant)-len(shown))
	}
	return b.String(), errCount
}

func toLSPPosition(content string, line1, col1 int) (Position, error) {
	if line1 <= 0 || col1 <= 0 {
		return Position{}, errors.New("line and column must be >= 1")
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if line1 > len(lines) {
		return Position{}, fmt.Errorf("line %d exceeds file length (%d lines)", line1, len(lines))
	}
	lineText := lines[line1-1]
	utf16Units := 0
	runeIdx := 0
	for _, r := range lineText {
		if runeIdx >= col1-1 {
			break
		}
		if r > 0xFFFF {
			utf16Units += 2
		} else {
			utf16Units++
		}
		runeIdx++
	}
	return Position{
		Line:      line1 - 1,
		Character: utf16Units,
	}, nil
}

// classify returns the language of a file and the languageId to open it with.
func (m *Manager) classify(slashPath string) (language string, languageID string, ok bool) {
	ext := strings.ToLower(path.Ext(slashPath))
	for _, entry := range m.catalog {
		if slices.Contains(entry.extensions, ext) {
			langID := entry.candidates[0].LanguageID
			if langID != "typescript" {
				return entry.language, langID, true
			}
			switch ext {
			case ".tsx":
				langID = "typescriptreact"
			case ".js", ".mjs", ".cjs":
				langID = "javascript"
			case ".jsx":
				langID = "javascriptreact"
			}
			return entry.language, langID, true
		}
	}
	return "", "", false
}

func readTextViaRoot(root *os.Root, relOS, display string) (string, error) {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", display, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", display, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", display)
	}
	if info.Size() > maxLSPDocumentBytes {
		return "", fmt.Errorf("%s exceeds 1 MiB LSP limit", display)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLSPDocumentBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", display, err)
	}
	if int64(len(data)) > maxLSPDocumentBytes {
		return "", fmt.Errorf("%s exceeds 1 MiB LSP limit", display)
	}
	sniff := data[:min(len(data), lspBinarySniffBytes)]
	if bytes.IndexByte(sniff, 0) >= 0 {
		return "", fmt.Errorf("%s appears to be a binary file", display)
	}
	return string(data), nil
}

func sanitizeOneLine(s string) string {
	return strings.Join(strings.Fields(printable(s)), " ")
}

// printable drops the control characters of s but line breaks and tabs.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ReplaceAll(s, "\r", "\n"))
}

type procTransport struct {
	proc    *procgroup.Process
	kill    context.CancelFunc
	said    jsonrpc.LastWords
	saidAll chan struct{} // closed at the end of its stderr
}

// maxLastWords is how much is shown of what a server said last.
const maxLastWords = 200

// withLastWords says of a server that did not start what it has said itself. The one that rustup
// puts in the place of a missing rust-analyzer, for one, names the command that installs it.
func withLastWords(err error, transport io.ReadWriteCloser) error {
	p, ok := transport.(*procTransport)
	if !ok {
		return err
	}
	ended := errors.Is(err, io.EOF)
	if ended {
		select {
		case <-p.saidAll:
		case <-time.After(time.Second): // what it left running may hold it open
		}
	}
	line := ui.ClipOneLine(p.said.Line(), maxLastWords)
	switch {
	case ended && line == "":
		return errors.New("it ended at once, without a word")
	case ended:
		return fmt.Errorf("it ended at once: %s", line)
	case line == "":
		return err
	}
	return fmt.Errorf("%w: %s", err, line)
}

func (p *procTransport) Read(b []byte) (int, error)  { return p.proc.Stdout().Read(b) }
func (p *procTransport) Write(b []byte) (int, error) { return p.proc.Stdin().Write(b) }
func (p *procTransport) Close() error {
	_ = p.proc.Stdin().Close()
	p.kill()
	_, err := p.proc.Wait()
	return err
}

func startProcgroupServer(ctx context.Context, spec ServerSpec, dir string, env []string) (io.ReadWriteCloser, error) {
	bin := spec.BinaryPath
	if bin == "" {
		bin = spec.Binary
	}
	ctx, kill := context.WithCancel(ctx)
	proc, err := procgroup.Start(ctx, procgroup.Spec{
		Path: bin,
		Args: spec.Args,
		Dir:  dir,
		Env:  env,
	})
	if err != nil {
		kill()
		return nil, err
	}
	p := &procTransport{proc: proc, kill: kill, saidAll: make(chan struct{})}
	// Read stderr in background so a chatty language server never blocks on a full pipe.
	go func() {
		defer crash.Recover()
		defer close(p.saidAll)
		_, _ = io.Copy(&p.said, proc.Stderr())
	}()
	return p, nil
}
