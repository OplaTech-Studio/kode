package mcp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	projectMCPJSONName    = ".mcp.json"
	maxMCPJSONFileBytes   = 1 << 20
	innerTruncateHeadroom = 2048
	maxNoticeRunes        = 400 // what to do about it stands at the end
)

// TrustApprover asks the user whether to trust (or re-trust) a specific MCP server.
type TrustApprover interface {
	CanAnswer() bool
	ApproveMCPServer(ctx context.Context, req ui.MCPServerPrompt) (ui.Choice, error)
}

// ProjectFolderApprover asks whether a repository folder may define project MCP servers.
type ProjectFolderApprover interface {
	ApproveMCPProject(ctx context.Context, req ui.MCPProjectPrompt) (bool, error)
}

// ToolApprover asks the user before executing an mcp__<server>__<tool> call.
type ToolApprover interface {
	CanAnswer() bool
	ApproveMCPTool(ctx context.Context, req ui.MCPToolPrompt) (ui.ApprovalResult, error)
}

// ManagerOptions configures the workspace MCP client Manager.
type ManagerOptions struct {
	Config        config.Config
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	Authorizer    *agent.Authorizer
	// Approver is the session's approver, checked for the optional MCP
	// questions (TrustApprover, ProjectFolderApprover, ToolApprover) only;
	// it is untyped because none of them is required, and a question it
	// does not implement is answered "no".
	Approver         any
	Artifacts        *artifact.Store
	Truncator        *tools.Truncator
	SandboxStatus    sandbox.Status
	SelfExecutable   string
	LookPath         func(string) (string, error)
	StdioStarter     StdioStarter
	HTTPTransport    httpclient.WebOptions
	GlobalConfigPath string
	// OnNotice receives TermSafe one-line notices; servers connect in
	// parallel, so it may be called from several goroutines at once.
	OnNotice         func(string)
	OnApprovalNeeded func(ctx context.Context, message string)
	// OnSecret receives every credential that the user configured for an MCP
	// server, for others that must not show it.
	OnSecret func(...config.Secret)
	// OpenSignIn shows the user the address of a sign-in page and opens it in
	// their browser. The address is good for one sign-in and must not be logged.
	OpenSignIn func(ctx context.Context, address string)
	// OnConnecting hears which servers DiscoverStartup is about to wait for. The
	// context that it returns ends the wait, and done is called after it.
	OnConnecting func(ctx context.Context, servers []string) (wait context.Context, done func())
	// PromptOnStartup lets DiscoverStartup ask the folder and server trust
	// questions for project servers (interactive sessions only).
	PromptOnStartup bool
}

type managedServer struct {
	name      string
	source    ServerSource
	cfg       config.MCPServerConfig
	defDigest string

	// connMu serializes connect and reconnect so two callers never start two
	// processes (or sessions) for one server and leak the first.
	connMu sync.Mutex

	mu        sync.Mutex
	enabled   bool
	trust     TrustState
	declined  bool
	state     ConnState
	lastErr   string
	pin       string // see offer.pin
	network   bool   // the user lets a server in the sandbox use it
	client    rpcConn
	offer     offer     // as it was last checked
	candidate offer     // that the user has to approve first
	challenge challenge // that the server last answered a request with
	given     []string  // tokens it was given in a sign-in, see scrubFrom
	reverify  atomic.Bool
}

// Manager owns configured global and project MCP servers, trust & tool-digest
// pinning, frozen session-start tool snapshots, and /mcp operations.
type Manager struct {
	opts             ManagerOptions
	lookPath         func(string) (string, error)
	guards           []*pathguard.Guard
	projectTrustPath string
	globalTrustPath  string
	globalConfigPath string
	innerTruncator   *tools.Truncator

	secretsMu    sync.RWMutex
	secretValues []string

	mu             sync.Mutex
	servers        map[string]*managedServer
	order          []string
	projectTrusted bool
	folderDeclined bool
	frozenTools    []tools.Tool
	notices        []string
	closed         atomic.Bool
	renewals       sync.WaitGroup // of sign-ins; grows only under mu and before closed
}

// NewManager loads MCP server definitions (global config, project .kode.yaml,
// and confined <repo>/.mcp.json) without starting any processes or making any
// network requests. When no MCP servers exist, it performs zero extra disk I/O.
func NewManager(opts ManagerOptions) (*Manager, error) {
	lookFn := opts.LookPath
	if lookFn == nil {
		lookFn = exec.LookPath
	}
	globalCfgPath := strings.TrimSpace(opts.GlobalConfigPath)
	if globalCfgPath == "" && strings.TrimSpace(opts.Workspace.HomeDir) != "" {
		globalCfgPath = filepath.Join(opts.Workspace.HomeDir, "config.yaml")
	}

	var innerTrunc *tools.Truncator
	if opts.Truncator != nil {
		innerTrunc = opts.Truncator
	} else {
		innerTrunc = tools.NewTruncator(tools.TruncatorOptions{
			MaxBytes: 32*1024 - innerTruncateHeadroom,
			MaxLines: 280,
			TmpDir:   opts.Workspace.TmpDir,
		})
	}

	m := &Manager{
		opts:             opts,
		lookPath:         lookFn,
		projectTrustPath: config.MCPTrustPath(opts.Workspace),
		globalTrustPath:  config.GlobalMCPTrustPath(opts.Workspace),
		globalConfigPath: globalCfgPath,
		innerTruncator:   innerTrunc,
		servers:          make(map[string]*managedServer),
	}
	m.collectConfigSecrets(opts.Config)

	hasJSONFile := false
	if opts.WorkspaceRoot != nil {
		if _, statErr := opts.WorkspaceRoot.Lstat(projectMCPJSONName); statErr == nil {
			hasJSONFile = true
		}
	}

	// Fast path: zero MCP servers configured anywhere -> zero pathguard/trust disk I/O.
	if opts.Config.MCP.IsEmpty() && opts.Config.ProjectMCP.IsEmpty() && !hasJSONFile {
		return m, nil
	}

	if strings.TrimSpace(opts.Workspace.WorktreeRoot) != "" && strings.TrimSpace(opts.Workspace.HomeDir) != "" {
		guards, err := pathguard.NewGuards(opts.Workspace.WorktreeRoot, opts.Workspace.HomeDir, opts.Workspace.UserHomeDir)
		if err != nil {
			return nil, fmt.Errorf("mcp: %w", err)
		}
		m.guards = guards
	}

	var jsonServers map[string]config.MCPServerConfig
	if hasJSONFile {
		parsed, notices, err := m.loadConfinedProjectMCPJSON()
		if err != nil {
			m.addNotice(fmt.Sprintf("project %s ignored: %s", projectMCPJSONName, m.scrubAndSafe(err.Error(), 200)))
		}
		for _, notice := range notices {
			m.addNotice(notice)
		}
		jsonServers = parsed
		for _, srv := range parsed {
			m.addServerSecrets(srv)
		}
	}

	globalTrust, gtErr := config.LoadMCPTrust(m.globalTrustPath)
	if gtErr != nil {
		m.addNotice("global mcp-trust.yaml unreadable, so every global MCP server is untrusted; fix or delete it: " + gtErr.Error())
	}
	projectTrust, ptErr := config.LoadMCPTrust(m.projectTrustPath)
	if ptErr != nil {
		m.addNotice("project mcp-trust.yaml unreadable: " + m.scrubAndSafe(ptErr.Error(), 180))
		projectTrust = config.MCPTrustFile{}
	}
	m.projectTrusted = projectTrust.ProjectTrusted

	// 1. Global servers (~/.kode/config.yaml) always take precedence.
	for _, name := range slices.Sorted(maps.Keys(opts.Config.MCP.Servers)) {
		m.registerGlobalServer(name, opts.Config.MCP.Servers[name], globalTrust, gtErr == nil)
	}

	// 2. Project .kode.yaml servers.
	for _, name := range slices.Sorted(maps.Keys(opts.Config.ProjectMCP.Servers)) {
		if m.ignoreNamesake(name, SourceProjectYAML) {
			continue
		}
		m.registerProjectServer(name, SourceProjectYAML, opts.Config.ProjectMCP.Servers[name], projectTrust)
	}

	// 3. Project .mcp.json servers.
	for _, name := range slices.Sorted(maps.Keys(jsonServers)) {
		if m.ignoreNamesake(name, SourceProjectJSON) {
			continue
		}
		m.registerProjectServer(name, SourceProjectJSON, jsonServers[name], projectTrust)
	}

	m.order = slices.Sorted(maps.Keys(m.servers))
	return m, nil
}

// ignoreNamesake reports, also to the user, that there is a server of this name
// already. Commands, and token files on most disks, do not tell capital letters
// from small ones, so neither does this.
func (m *Manager) ignoreNamesake(name string, source ServerSource) bool {
	for known, srv := range m.servers {
		if strings.EqualFold(known, name) {
			m.addNotice(fmt.Sprintf("%s MCP server %q ignored: shadowed by %s MCP server %q", source, name, srv.source, known))
			return true
		}
	}
	return false
}

// registerGlobalServer adds a server of the user's own configuration. It is
// trusted until the user revokes that. A revocation outlives an edit of the
// definition, and a trust file that is not readable may hold one.
func (m *Manager) registerGlobalServer(name string, cfg config.MCPServerConfig, trustFile config.MCPTrustFile, readable bool) {
	if m.ignoreNamesake(name, SourceGlobal) {
		return
	}
	srv := &managedServer{
		name: name, source: SourceGlobal, cfg: cfg, defDigest: config.MCPServerDefinitionDigest(name, cfg),
		enabled: cfg.IsEnabled(), trust: TrustTrusted, state: ConnDisconnected,
	}
	rec, recorded := trustFile.Servers[name]
	if rec.Enabled != nil {
		srv.enabled = *rec.Enabled
	}
	if !readable || recorded && !rec.Trusted {
		srv.trust = TrustUntrusted
	} else if subtle.ConstantTimeCompare([]byte(rec.DefinitionSHA256), []byte(srv.defDigest)) == 1 {
		srv.pin = rec.ToolsSHA256
	}
	if !srv.enabled {
		srv.state = ConnDisabled
	}
	m.servers[name] = srv
}

func (m *Manager) registerProjectServer(
	name string,
	source ServerSource,
	srvCfg config.MCPServerConfig,
	projectTrust config.MCPTrustFile,
) {
	defSum := config.MCPServerDefinitionDigest(name, srvCfg)
	enabled := srvCfg.IsEnabled()
	trust := TrustUntrusted
	pin := ""

	declined, network := false, false
	if rec, ok := projectTrust.Servers[name]; ok {
		if rec.Enabled != nil {
			enabled = *rec.Enabled
		}
		sameDef := subtle.ConstantTimeCompare([]byte(rec.DefinitionSHA256), []byte(defSum)) == 1
		switch {
		case projectTrust.ProjectTrusted && rec.Trusted && sameDef:
			trust = TrustTrusted
			pin, network = rec.ToolsSHA256, rec.Network
		case rec.Trusted && rec.DefinitionSHA256 != "":
			trust = TrustDefinitionModified
		case !rec.Trusted && sameDef:
			// The user already said no to this exact definition: do not ask
			// again at every start; /mcp trust asks on demand.
			declined = true
		}
	}

	state := ConnDisconnected
	if !enabled {
		state = ConnDisabled
	}
	m.servers[name] = &managedServer{
		name:      name,
		source:    source,
		cfg:       srvCfg,
		defDigest: defSum,
		enabled:   enabled,
		network:   network,
		trust:     trust,
		declined:  declined,
		state:     state,
		pin:       pin,
	}
}

func (m *Manager) loadConfinedProjectMCPJSON() (servers map[string]config.MCPServerConfig, notices []string, err error) {
	raw, err := m.readProjectMCPJSON()
	if err != nil {
		return nil, nil, err
	}
	return config.ParseAndResolveProjectMCPJSON(raw, m.opts.Config)
}

func (m *Manager) readProjectMCPJSON() ([]byte, error) {
	if m.opts.WorkspaceRoot == nil {
		return nil, errors.New("workspace root is not open")
	}
	switch err := pathguard.CheckAll(m.guards, projectMCPJSONName); {
	case errors.Is(err, pathguard.ErrKodeHome), errors.Is(err, pathguard.ErrGitMetadata), errors.Is(err, pathguard.ErrOutsideWorktree):
		return nil, fmt.Errorf("%s escapes workspace confinement", projectMCPJSONName)
	case err != nil:
		return nil, fmt.Errorf("locate %s: %w", projectMCPJSONName, err)
	}

	f, err := m.opts.WorkspaceRoot.OpenFile(projectMCPJSONName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", projectMCPJSONName)
	}
	if info.Size() > maxMCPJSONFileBytes {
		return nil, fmt.Errorf("%s exceeds 1 MiB limit", projectMCPJSONName)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMCPJSONFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxMCPJSONFileBytes {
		return nil, fmt.Errorf("%s exceeds 1 MiB limit", projectMCPJSONName)
	}
	return raw, nil
}

// DiscoverStartup connects enabled, trusted MCP servers at session start and
// freezes the sorted tool snapshot for Prompt Cache invariance. Untrusted
// project servers start zero processes and make zero network requests unless
// PromptOnStartup is set and the user explicitly approves both folder and server.
func (m *Manager) DiscoverStartup(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	names := slices.Clone(m.order)
	promptStartup := m.opts.PromptOnStartup
	m.mu.Unlock()

	if len(names) == 0 {
		return nil
	}

	// Trust questions are asked one at a time; the approved servers then
	// connect in parallel so one slow server does not add up with the others.
	var toConnect []*managedServer
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		srv := m.serverByName(name)
		if srv == nil {
			continue
		}

		srv.mu.Lock()
		enabled := srv.enabled
		trust := srv.trust
		declined := srv.declined
		isProj := srv.source.IsProject()
		srv.mu.Unlock()

		if !enabled {
			continue
		}
		if isProj && trust != TrustTrusted {
			if promptStartup && !declined && (trust == TrustUntrusted || trust == TrustDefinitionModified) {
				approved, promptErr := m.promptAndGrantProjectServer(ctx, srv)
				if promptErr != nil {
					return promptErr
				}
				if !approved {
					m.emitNoticeOnce(fmt.Sprintf("project MCP server %q (%s) skipped (untrusted; run /mcp trust %s)", srv.name, srv.source, srv.name))
					continue
				}
			} else {
				m.emitNoticeOnce(fmt.Sprintf("project MCP server %q (%s) skipped (%s; run /mcp trust %s)", srv.name, srv.source, trust, srv.name))
				continue
			}
		} else if trust != TrustTrusted {
			m.emitNoticeOnce(fmt.Sprintf("global MCP server %q skipped (%s; run /mcp trust %s)", srv.name, trust, srv.name))
			continue
		}
		toConnect = append(toConnect, srv)
	}

	m.connectAll(ctx, toConnect)

	m.mu.Lock()
	m.frozenTools = m.buildActiveToolListLocked()
	m.mu.Unlock()
	return nil
}

// connectAll connects servers side by side and returns when every one has
// answered or failed.
func (m *Manager) connectAll(ctx context.Context, toConnect []*managedServer) {
	if m.opts.OnConnecting != nil && len(toConnect) > 0 {
		waitFor := make([]string, len(toConnect))
		for i, srv := range toConnect {
			waitFor[i] = srv.name
		}
		wait, done := m.opts.OnConnecting(ctx, waitFor)
		defer done()
		ctx = wait
	}
	var wg sync.WaitGroup
	for _, srv := range toConnect {
		wg.Go(func() {
			defer crash.Recover()
			if err := m.connectServer(ctx, srv); err != nil {
				logging.FromContext(ctx).Warn("mcp startup connection failed",
					zap.String("server", srv.name),
					zap.String("error", m.scrubAndSafe(err.Error(), 240)),
				)
			}
		})
	}
	wg.Wait()
}

func (m *Manager) promptAndGrantProjectServer(ctx context.Context, srv *managedServer) (bool, error) {
	ta, ok := m.opts.Approver.(TrustApprover)
	if !ok || ta == nil || !ta.CanAnswer() {
		return false, nil
	}

	m.mu.Lock()
	projTrusted := m.projectTrusted
	declined := m.folderDeclined
	m.mu.Unlock()
	if declined {
		return false, nil
	}

	if !projTrusted {
		folderOK, err := m.approveProjectFolder(ctx)
		if err != nil {
			return false, err
		}
		if !folderOK {
			m.mu.Lock()
			m.folderDeclined = true
			m.mu.Unlock()
			m.recordDeclinedProjectServers()
			return false, nil
		}
	}

	srv.mu.Lock()
	defMod := srv.trust == TrustDefinitionModified
	srv.mu.Unlock()

	prompt := m.buildServerPrompt(srv, defMod, false, offer{})
	choice, err := ta.ApproveMCPServer(ctx, prompt)
	if err != nil {
		return false, err
	}
	if choice == ui.ChoiceNo {
		srv.mu.Lock()
		srv.declined = true
		srv.mu.Unlock()
		m.logPersistErr(m.persistServerTrust(srv, false))
		return false, nil
	}

	srv.mu.Lock()
	srv.trust = TrustTrusted
	srv.declined = false
	srv.pin = ""
	srv.network = choice == ui.ChoiceNetwork
	srv.mu.Unlock()
	m.logPersistErr(m.persistServerTrust(srv, true))
	return true, nil
}

// Describe is what a person has to see of a server before it is added to their own
// configuration: what the trust prompt shows, with the program that would run.
func Describe(ws config.WorkspacePaths, name string, cfg config.MCPServerConfig) ui.MCPServerPrompt {
	m := &Manager{opts: ManagerOptions{Workspace: ws}, lookPath: exec.LookPath}
	shown := m.buildServerPrompt(&managedServer{name: name, source: SourceGlobal, cfg: cfg}, false, false, offer{})
	shown.Source = ""                                                            // it is in none of kode's files yet
	shown.URL = strings.NewReplacer("$%7B", "${", "%7D", "}").Replace(shown.URL) // of a variable
	return shown
}

func (m *Manager) buildServerPrompt(srv *managedServer, defModified, toolsModified bool, preview offer) ui.MCPServerPrompt {
	srv.mu.Lock()
	network, pin := srv.network, srv.pin
	srv.mu.Unlock()
	var changes ui.MCPToolChanges
	if toolsModified {
		changes = preview.changesSince(m.rememberedTools(srv, pin))
	}
	transport := "stdio"
	cmdLine := ""
	rawURL := ""
	if srv.cfg.IsHTTP() {
		transport = "http"
		rawURL = httpclient.RedactURL(srv.cfg.URL)
	} else {
		// Show the binary that would actually run, so a look-alike earlier on
		// PATH cannot hide behind a familiar name.
		bin, missing := srv.cfg.Command, " (not found)"
		if resolved, err := m.resolveStdioBinary(srv); err == nil {
			bin, missing = m.scrubSecrets(resolved), ""
		}
		cmdLine = tools.DescribeCommand(append([]string{bin}, srv.cfg.Args...)) + missing
	}
	var toolLines []string
	for _, first := range []bool{true, false} { // what is new comes first, where it is seen among hundreds
		for _, tl := range preview.tools {
			if changes.Names(tl.RawName) == first {
				toolLines = append(toolLines, m.scrubFromAndSafe(srv, tl.RawName+": "+tl.Description, 160))
			}
		}
	}
	for _, p := range preview.prompts {
		toolLines = append(toolLines, m.scrubFromAndSafe(srv, "/"+p.Command+": "+p.Description, 160))
	}
	return ui.MCPServerPrompt{
		Server:             srv.name,
		Source:             string(srv.source),
		WorktreeRoot:       m.opts.Workspace.WorktreeRoot,
		Transport:          transport,
		Command:            cmdLine,
		URL:                rawURL,
		EnvKeys:            slices.Clone(srv.cfg.EnvKeys),
		Env:                slices.Sorted(maps.Keys(srv.cfg.SetEnv)),
		Headers:            slices.Sorted(maps.Keys(srv.cfg.Headers)),
		Variables:          srv.cfg.Variables(),
		APIKeyEnv:          srv.cfg.APIKeyEnv,
		Sandboxed:          srv.source.IsProject() && srv.cfg.IsStdio(),
		Network:            network,
		DefinitionModified: defModified,
		ToolsModified:      toolsModified,
		ToolChanges:        changes,
		Tools:              toolLines,
	}
}

// RefreshFrozenTools updates the frozen session MCP tool snapshot and replaces
// mcp__* entries in reg. Call only when starting a fresh session (/clear).
func (m *Manager) RefreshFrozenTools(reg *tools.Registry) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	list := m.buildActiveToolListLocked()
	m.frozenTools = list
	m.mu.Unlock()

	if reg == nil {
		return nil
	}
	return reg.ReplaceToolsByPrefix("mcp__", list)
}

func (m *Manager) buildActiveToolListLocked() []tools.Tool {
	var out []tools.Tool
	for _, name := range m.order {
		srv := m.servers[name]
		srv.mu.Lock()
		// A server that only dropped its connection keeps its offer and
		// reconnects on its next call.
		if srv.enabled && srv.trust == TrustTrusted {
			for _, info := range srv.offer.tools {
				out = append(out, &mcpTool{
					mgr:    m,
					server: srv.name,
					info:   info,
				})
			}
		}
		srv.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b tools.Tool) int {
		return cmp.Compare(a.Spec().Name, b.Spec().Name)
	})
	return out
}

// Status returns a deterministic, TermSafe summary of every configured MCP server.
func (m *Manager) Status() []ServerStatus {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	names := slices.Clone(m.order)
	m.mu.Unlock()

	out := make([]ServerStatus, 0, len(names))
	for _, name := range names {
		srv := m.serverByName(name)
		if srv == nil {
			continue
		}
		out = append(out, m.snapshotServerStatus(srv))
	}
	return out
}

func (m *Manager) snapshotServerStatus(srv *managedServer) ServerStatus {
	srv.mu.Lock()
	enabled := srv.enabled
	trust := srv.trust
	state := srv.state
	lastErr := srv.lastErr
	cl := srv.client
	toolsCopy, leftOut, prompts := slices.Clone(srv.offer.tools), slices.Clone(srv.offer.leftOut), slices.Clone(srv.offer.prompts)
	srv.mu.Unlock()

	if state == ConnConnected && (cl == nil || cl.Dead()) {
		state = ConnDisconnected
	}
	if !enabled {
		state = ConnDisabled
	} else if trust == TrustToolsModified {
		state = ConnBlocked
	}

	transport := "stdio"
	endpoint := ""
	authSummary := ""
	if srv.cfg.IsHTTP() {
		transport = "http"
		endpoint = ui.ClipOneLine(httpclient.RedactURL(srv.cfg.URL), 160)
		authSummary = m.signInSummary(srv)
		if srv.cfg.APIKeyEnv != "" {
			if srv.cfg.APIKey.IsEmpty() {
				authSummary = ui.ClipOneLine(srv.cfg.APIKeyEnv, 64) + " (unset)"
			} else {
				authSummary = ui.ClipOneLine(srv.cfg.APIKeyEnv, 64) + " (set)"
			}
		} else if len(srv.cfg.Headers) > 0 && authSummary == "" {
			authSummary = "headers=" + ui.ClipOneLine(strings.Join(slices.Sorted(maps.Keys(srv.cfg.Headers)), ","), 96)
		}
	} else {
		parts := append([]string{srv.cfg.Command}, srv.cfg.Args...)
		endpoint = ui.ClipOneLine(strings.Join(parts, " "), 160)
		if len(srv.cfg.EnvKeys) > 0 {
			authSummary = "env_keys=" + ui.ClipOneLine(strings.Join(srv.cfg.EnvKeys, ","), 96)
		} else if len(srv.cfg.SetEnv) > 0 {
			authSummary = "env=" + ui.ClipOneLine(strings.Join(slices.Sorted(maps.Keys(srv.cfg.SetEnv)), ","), 96)
		}
	}

	return ServerStatus{
		Name:        ui.ClipOneLine(srv.name, 64),
		Source:      srv.source,
		Transport:   transport,
		Endpoint:    endpoint,
		AuthSummary: authSummary,
		Enabled:     enabled,
		Trust:       trust,
		State:       state,
		Error:       m.scrubFromAndSafe(srv, lastErr, maxNoticeRunes),
		TakesSignIn: m.takesSignIn(srv),
		Offline:     srv.offline(),
		Tools:       toolsCopy,
		LeftOut:     leftOut,
		Prompts:     prompts,
	}
}

// ServerTools returns the validated tools of name (re-verifying live digest if connected).
func (m *Manager) ServerTools(ctx context.Context, name string) ([]ToolInfo, ServerStatus, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return nil, ServerStatus{}, err
	}
	srv.mu.Lock()
	cl := srv.client
	enabled := srv.enabled
	trust := srv.trust
	srv.mu.Unlock()

	if enabled && trust == TrustTrusted && cl != nil && !cl.Dead() {
		_, _ = m.ensureConnected(ctx, srv) // a check that fails stays due
	}
	st := m.snapshotServerStatus(srv)
	return st.Tools, st, nil
}

// Reconnect restarts and re-discovers name (or all enabled, trusted servers when name is empty),
// re-verifying pinned tool-list SHA-256 digests against tool poisoning.
func (m *Manager) Reconnect(ctx context.Context, name string) (string, error) {
	if m == nil {
		return "", errors.New("MCP manager is not initialized")
	}
	target := strings.TrimSpace(name)
	if target != "" {
		srv, err := m.findServer(target)
		if err != nil {
			return "", err
		}
		if err := srv.usable(); err != nil {
			return "", err
		}
		if err := m.connectServer(ctx, srv); err != nil {
			return "", errors.New(m.scrubFromAndSafe(srv, err.Error(), 220))
		}
		st := m.snapshotServerStatus(srv)
		return fmt.Sprintf("✓ reconnected MCP server %s (%d tool(s); changes to tool specs apply after /clear or next session)",
			st.Name, len(st.Tools)), nil
	}

	m.mu.Lock()
	names := slices.Clone(m.order)
	m.mu.Unlock()
	if len(names) == 0 {
		return "no MCP servers configured", nil
	}

	reconnected := 0
	var failures []string
	for _, n := range names {
		srv := m.serverByName(n)
		if srv == nil {
			continue
		}
		srv.mu.Lock()
		ok := srv.enabled && srv.trust == TrustTrusted
		srv.mu.Unlock()
		if !ok {
			continue
		}
		if err := m.connectServer(ctx, srv); err != nil {
			failures = append(failures, srv.name+": "+m.scrubFromAndSafe(srv, err.Error(), 160))
			continue
		}
		reconnected++
	}
	summary := fmt.Sprintf("reconnected %d MCP server(s) (changes to tool specs apply after /clear or next session)", reconnected)
	if len(failures) > 0 {
		summary += "\n  [warn] " + strings.Join(failures, "\n  [warn] ")
	}
	return summary, nil
}

// SetEnabled enables or disables name, disconnecting immediately when disabled
// and persisting the toggle in config.yaml (if global) or mcp-trust.yaml.
func (m *Manager) SetEnabled(ctx context.Context, name string, enabled bool) (string, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return "", err
	}

	srv.mu.Lock()
	srv.enabled = enabled
	pinned := srv.pin
	trusted := srv.trust == TrustTrusted
	srv.mu.Unlock()

	// Only the toggle changes: this session's idea of the trust may be older
	// than the record.
	saveErr := m.updateServerTrust(srv, func(rec *config.MCPServerTrust, recorded bool) {
		if !recorded {
			rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256 = trusted, srv.defDigest, pinned
		}
		rec.Enabled = &enabled
	})
	if srv.source == SourceGlobal && m.globalConfigPath != "" {
		_, cfgErr := config.SaveGlobalMCPEnabled(m.globalConfigPath, srv.name, enabled)
		saveErr = errors.Join(saveErr, cfgErr)
	}
	m.logPersistErr(saveErr)

	if !enabled {
		m.disconnectServer(srv, ConnDisabled)
		return fmt.Sprintf("disabled MCP server %s (disconnected; prefix updates after /clear)", srv.name), nil
	}

	srv.mu.Lock()
	canConnect := srv.trust == TrustTrusted
	srv.state = ConnDisconnected
	srv.mu.Unlock()

	if !canConnect {
		return fmt.Sprintf("enabled MCP server %s (still untrusted; run /mcp trust %s)", srv.name, srv.name), nil
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("enabled MCP server %s, but connect failed: %s", srv.name, m.scrubFromAndSafe(srv, err.Error(), 200))
	}
	st := m.snapshotServerStatus(srv)
	return fmt.Sprintf("✓ enabled and connected MCP server %s (%d tool(s); run /clear to expose new tools in this session)", st.Name, len(st.Tools)), nil
}

// TrustServer interactively approves (or re-approves after tool-list / definition
// modification) server name, connects it, and pins its SHA-256 digests (0600).
func (m *Manager) TrustServer(ctx context.Context, name string) (string, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return "", err
	}

	ta, ok := m.opts.Approver.(TrustApprover)
	if !ok || ta == nil || !ta.CanAnswer() {
		return "", errors.New("MCP servers can only be trusted from an interactive terminal")
	}

	srv.mu.Lock()
	curTrust := srv.trust
	candidate, pin := srv.candidate, srv.pin
	srv.mu.Unlock()

	if curTrust == TrustTrusted {
		return fmt.Sprintf("MCP server %s is already trusted", srv.name), nil
	}

	if srv.source.IsProject() {
		m.mu.Lock()
		projTrusted := m.projectTrusted
		m.mu.Unlock()
		if !projTrusted {
			folderOK, err := m.approveProjectFolder(ctx)
			if err != nil {
				return "", err
			}
			if !folderOK {
				return "project MCP folder trust declined", nil
			}
		}
	}

	toolsModified := curTrust == TrustToolsModified
	defModified := curTrust == TrustDefinitionModified
	prompt := m.buildServerPrompt(srv, defModified, toolsModified, candidate)
	choice, err := ta.ApproveMCPServer(ctx, prompt)
	if err != nil {
		return "", err
	}
	if choice == ui.ChoiceNo {
		return fmt.Sprintf("trust declined for MCP server %s", srv.name), nil
	}

	newPin := ""
	if toolsModified {
		newPin = candidate.approve(pin)
	}
	srv.mu.Lock()
	network := srv.network || choice == ui.ChoiceNetwork
	srv.mu.Unlock()
	// Saved first: neither trust nor the network is given when that cannot be saved.
	if err := m.updateServerTrust(srv, func(rec *config.MCPServerTrust, _ bool) {
		rec.Trusted, rec.DefinitionSHA256, rec.ToolsSHA256, rec.Network = true, srv.defDigest, newPin, network
	}); err != nil {
		return "", err
	}
	srv.mu.Lock()
	srv.network = network
	srv.trust = TrustTrusted
	srv.declined = false
	srv.pin = newPin
	wasEnabled := srv.enabled
	srv.mu.Unlock()

	if !wasEnabled {
		return fmt.Sprintf("✓ trusted MCP server %s (currently disabled; run /mcp enable %s)", srv.name, srv.name), nil
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("trusted MCP server %s, but connection failed: %s", srv.name, m.scrubFromAndSafe(srv, err.Error(), 200))
	}
	st := m.snapshotServerStatus(srv)
	return fmt.Sprintf("✓ trusted and connected MCP server %s (%d tool(s); run /clear to refresh session tool specs)", st.Name, len(st.Tools)), nil
}

// AllowNetwork gives a trusted server that runs in the sandbox the network, from
// now on, and starts it again.
func (m *Manager) AllowNetwork(ctx context.Context, name string) (string, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return "", err
	}
	if !srv.offline() {
		return fmt.Sprintf("MCP server %s has network access, or is not trusted yet", srv.name), nil
	}
	if err := m.updateServerTrust(srv, func(rec *config.MCPServerTrust, _ bool) { rec.Network = true }); err != nil {
		return "", err
	}
	srv.mu.Lock()
	srv.network = true
	srv.mu.Unlock()
	return m.Reconnect(ctx, srv.name)
}

// offline reports whether srv is trusted and runs without network access.
func (s *managedServer) offline() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source.IsProject() && s.cfg.IsStdio() && s.trust == TrustTrusted && !s.network
}

// UntrustServer disconnects name immediately and revokes its saved trust.
func (m *Manager) UntrustServer(name string) (string, error) {
	srv, err := m.findServer(name)
	if err != nil {
		return "", err
	}

	// Untrusted before the disconnect, so a connect in flight sees it.
	srv.mu.Lock()
	srv.trust = TrustUntrusted
	srv.offer = offer{}
	srv.pin = ""
	srv.network = false
	srv.mu.Unlock()
	m.disconnectServer(srv, ConnDisconnected)

	// The "no" first: a sign-in about to end looks for it. The tokens go even
	// when it cannot be saved.
	saveErr := m.persistServerTrust(srv, false)
	if _, _, err := signin.Forget(m.tokensPath(srv)); err != nil || saveErr != nil {
		return "", errors.Join(saveErr, err)
	}
	return fmt.Sprintf("revoked trust for MCP server %s (disconnected; tool calls blocked immediately)", srv.name), nil
}

// Notices returns TermSafe, secret-scrubbed startup/discovery warnings.
func (m *Manager) Notices() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.notices)
}

// Close shuts down all active MCP connections and reaps stdio process groups.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	if m.closed.Swap(true) {
		return nil
	}
	m.mu.Lock()
	names := slices.Clone(m.order)
	m.mu.Unlock()

	var clients []rpcConn
	for _, n := range names {
		srv := m.serverByName(n)
		if srv == nil {
			continue
		}
		srv.mu.Lock()
		if srv.client != nil {
			clients = append(clients, srv.client)
			srv.client = nil
		}
		srv.state = ConnDisconnected
		srv.mu.Unlock()
	}

	errs := make([]error, len(clients))
	var wg sync.WaitGroup
	for i, cl := range clients {
		wg.Go(func() {
			defer crash.Recover()
			errs[i] = cl.Close()
		})
	}
	wg.Wait()
	m.awaitRenewals()
	return errors.Join(errs...)
}

func (m *Manager) serverByName(name string) *managedServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[name]
}

func (m *Manager) findServer(name string) (*managedServer, error) {
	if m == nil {
		return nil, errors.New("MCP manager is not initialized")
	}
	srv := m.serverByName(strings.TrimSpace(name))
	if srv == nil {
		return nil, fmt.Errorf("unknown MCP server %q", ui.ClipOneLine(name, 64))
	}
	return srv, nil
}

// usable returns why srv may not be connected, if so.
func (srv *managedServer) usable() error {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !srv.enabled {
		return fmt.Errorf("MCP server %q is disabled; run /mcp enable %s first", srv.name, srv.name)
	}
	if srv.trust != TrustTrusted {
		return fmt.Errorf("MCP server %q is %s; run /mcp trust %s first", srv.name, srv.trust, srv.name)
	}
	return nil
}

func (m *Manager) projectSources() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var seen []string
	for _, n := range m.order {
		src := string(m.servers[n].source)
		if m.servers[n].source.IsProject() && !slices.Contains(seen, src) {
			seen = append(seen, src)
		}
	}
	return seen
}

func (m *Manager) addNotice(msg string) {
	safe := m.scrubAndSafe(msg, 240)
	if safe == "" {
		return
	}
	m.mu.Lock()
	if !slices.Contains(m.notices, safe) {
		m.notices = append(m.notices, safe)
	}
	m.mu.Unlock()
}

func (m *Manager) emitNoticeOnce(msg string) {
	safe := m.scrubAndSafe(msg, maxNoticeRunes)
	if safe == "" {
		return
	}
	m.mu.Lock()
	already := slices.Contains(m.notices, safe)
	if !already {
		m.notices = append(m.notices, safe)
	}
	m.mu.Unlock()
	if !already && m.opts.OnNotice != nil {
		m.opts.OnNotice(NoticeLine(safe))
	}
}

func (m *Manager) collectConfigSecrets(cfg config.Config) {
	for _, p := range cfg.Providers {
		m.recordSecret(p.APIKey)
	}
	m.recordSecret(cfg.Remote.APIKey)
	m.recordSecret(cfg.Web.Search.APIKey)
	for _, mc := range []config.MCPConfig{cfg.MCP, cfg.ProjectMCP} {
		for _, srv := range mc.Servers {
			m.addServerSecrets(srv)
		}
	}
}

func (m *Manager) addServerSecrets(srv config.MCPServerConfig) {
	for _, sec := range srv.Secrets() {
		m.recordSecret(sec)
	}
}

// Secrets returns the credentials of all servers, those of the project's .mcp.json too, which
// nothing may show.
func (m *Manager) Secrets() (all []config.Secret) {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, srv := range m.servers {
		all = append(all, srv.cfg.Secrets()...)
	}
	return all
}

func (m *Manager) recordSecret(s config.Secret) {
	if s.IsEmpty() {
		return
	}
	val := strings.TrimSpace(s.Value())
	if len(val) < 4 {
		return
	}
	if m.opts.OnSecret != nil {
		m.opts.OnSecret(s)
	}
	m.secretsMu.Lock()
	defer m.secretsMu.Unlock()
	if slices.Contains(m.secretValues, val) {
		return
	}
	m.secretValues = append(slices.Clone(m.secretValues), val) // others read the old one
	slices.SortFunc(m.secretValues, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
}

var mcpURLUserInfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/"'<>@]+)@`)

func (m *Manager) scrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	m.secretsMu.RLock()
	vals := m.secretValues
	m.secretsMu.RUnlock()
	for _, sec := range vals {
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return mcpURLUserInfoRe.ReplaceAllString(s, "${1}[REDACTED]@")
}

// scrubFrom is scrubSecrets for what srv says, which may also repeat the tokens
// of the sign-in to it. They are hidden nowhere else: the sign-in server picks
// them, and could pick the very text that a hook or the user has to see.
func (m *Manager) scrubFrom(srv *managedServer, s string) string {
	srv.mu.Lock()
	given := srv.given
	srv.mu.Unlock()
	for _, token := range given {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	return m.scrubSecrets(s)
}

func (m *Manager) scrubAndSafe(s string, maxRunes int) string {
	return ui.ClipOneLine(m.scrubSecrets(s), maxRunes)
}

func (m *Manager) scrubFromAndSafe(srv *managedServer, s string, maxRunes int) string {
	return ui.ClipOneLine(m.scrubFrom(srv, s), maxRunes)
}

func applyScrub(scrub func(string) string, s string) string {
	if scrub != nil && s != "" {
		return scrub(s)
	}
	return s
}

func formatMCPArgsPreview(raw json.RawMessage, scrub func(string) string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "{}" {
		return "{}"
	}
	var compact bytes.Buffer
	if json.Compact(&compact, trimmed) == nil {
		trimmed = compact.Bytes()
	}
	s := string(trimmed)
	if scrub != nil {
		s = scrub(s)
	}
	return s
}

// NoticeLine is a notice as a line of its own, where nothing else says what it is about.
func NoticeLine(notice string) string {
	if strings.Contains(notice, "MCP server ") {
		return notice
	}
	return "mcp: " + notice
}
