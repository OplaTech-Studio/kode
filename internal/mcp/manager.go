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
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	projectMCPJSONName    = ".mcp.json"
	maxMCPJSONFileBytes   = 1 << 20
	maxArgsPreviewRunes   = 4000
	innerTruncateHeadroom = 2048
)

// TrustApprover asks the user whether to trust (or re-trust) a specific MCP server.
type TrustApprover interface {
	CanAnswer() bool
	ApproveMCPServer(ctx context.Context, req ui.MCPServerPrompt) (bool, error)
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

	mu                sync.Mutex
	enabled           bool
	trust             TrustState
	declined          bool
	state             ConnState
	lastErr           string
	pinnedToolsDigest string
	client            rpcClient
	tools             []ToolInfo
	candidateTools    []ToolInfo
	candidateDigest   string
	reverifyTools     atomic.Bool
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
	allSecrets   []config.Secret

	mu             sync.Mutex
	servers        map[string]*managedServer
	order          []string
	projectTrusted bool
	folderDeclined bool
	frozenTools    []tools.Tool
	notices        []string
	closed         atomic.Bool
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
		guards, err := buildMCPPathGuards(opts.Workspace)
		if err != nil {
			return nil, err
		}
		m.guards = guards
	}

	var jsonServers map[string]config.MCPServerConfig
	if hasJSONFile {
		parsed, err := m.loadConfinedProjectMCPJSON()
		if err != nil {
			m.addNotice(fmt.Sprintf("project %s ignored: %s", projectMCPJSONName, m.scrubAndSafe(err.Error(), 200)))
		} else {
			jsonServers = parsed
			for _, srv := range parsed {
				m.addServerSecrets(srv)
			}
		}
	}

	globalTrust, gtErr := config.LoadMCPTrust(m.globalTrustPath)
	if gtErr != nil {
		m.addNotice("global mcp-trust.yaml unreadable: " + m.scrubAndSafe(gtErr.Error(), 180))
	}
	projectTrust, ptErr := config.LoadMCPTrust(m.projectTrustPath)
	if ptErr != nil {
		m.addNotice("project mcp-trust.yaml unreadable: " + m.scrubAndSafe(ptErr.Error(), 180))
		projectTrust = config.MCPTrustFile{}
	}
	m.projectTrusted = projectTrust.ProjectTrusted

	// 1. Global servers (~/.kode/config.yaml) always take precedence.
	for _, name := range slices.Sorted(maps.Keys(opts.Config.MCP.Servers)) {
		srvCfg := opts.Config.MCP.Servers[name]
		defSum := config.MCPServerDefinitionDigest(name, srvCfg)
		enabled := srvCfg.IsEnabled()
		trust := TrustTrusted
		pinnedTools := ""
		if rec, ok := globalTrust.Servers[name]; ok {
			if rec.Enabled != nil {
				enabled = *rec.Enabled
			}
			if subtle.ConstantTimeCompare([]byte(rec.DefinitionSHA256), []byte(defSum)) == 1 {
				if !rec.Trusted && rec.DefinitionSHA256 != "" {
					trust = TrustUntrusted
				} else {
					pinnedTools = rec.ToolsSHA256
				}
			}
		}
		state := ConnDisconnected
		if !enabled {
			state = ConnDisabled
		}
		m.servers[name] = &managedServer{
			name:              name,
			source:            SourceGlobal,
			cfg:               srvCfg,
			defDigest:         defSum,
			enabled:           enabled,
			trust:             trust,
			state:             state,
			pinnedToolsDigest: pinnedTools,
		}
	}

	// 2. Project .kode.yaml servers.
	for _, name := range slices.Sorted(maps.Keys(opts.Config.ProjectMCP.Servers)) {
		if _, exists := m.servers[name]; exists {
			m.addNotice(fmt.Sprintf("project .kode.yaml MCP server %q ignored: shadowed by global config", name))
			continue
		}
		m.registerProjectServer(name, SourceProjectYAML, opts.Config.ProjectMCP.Servers[name], projectTrust)
	}

	// 3. Project .mcp.json servers.
	for _, name := range slices.Sorted(maps.Keys(jsonServers)) {
		if existing, exists := m.servers[name]; exists {
			m.addNotice(fmt.Sprintf("project %s MCP server %q ignored: shadowed by %s", projectMCPJSONName, name, existing.source))
			continue
		}
		m.registerProjectServer(name, SourceProjectJSON, jsonServers[name], projectTrust)
	}

	m.order = slices.Sorted(maps.Keys(m.servers))
	return m, nil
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
	pinnedTools := ""

	declined := false
	if rec, ok := projectTrust.Servers[name]; ok {
		if rec.Enabled != nil {
			enabled = *rec.Enabled
		}
		sameDef := subtle.ConstantTimeCompare([]byte(rec.DefinitionSHA256), []byte(defSum)) == 1
		switch {
		case projectTrust.ProjectTrusted && rec.Trusted && sameDef:
			trust = TrustTrusted
			pinnedTools = rec.ToolsSHA256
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
		name:              name,
		source:            source,
		cfg:               srvCfg,
		defDigest:         defSum,
		enabled:           enabled,
		trust:             trust,
		declined:          declined,
		state:             state,
		pinnedToolsDigest: pinnedTools,
	}
}

func (m *Manager) loadConfinedProjectMCPJSON() (map[string]config.MCPServerConfig, error) {
	if m.opts.WorkspaceRoot == nil {
		return nil, errors.New("workspace root is not open")
	}
	for i, g := range m.guards {
		loc, err := g.Locate(projectMCPJSONName)
		if err != nil {
			return nil, fmt.Errorf("locate %s: %w", projectMCPJSONName, err)
		}
		if loc.InKodeHome || loc.InGitMetadata || (i == 0 && !loc.InWorktree) {
			return nil, fmt.Errorf("%s escapes workspace confinement", projectMCPJSONName)
		}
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
	return config.ParseAndResolveProjectMCPJSON(raw, m.opts.Config)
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
			continue
		}
		toConnect = append(toConnect, srv)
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

	m.mu.Lock()
	m.frozenTools = m.buildActiveToolListLocked()
	m.mu.Unlock()
	return nil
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

	prompt := m.buildServerPrompt(srv, defMod, false, nil)
	approved, err := ta.ApproveMCPServer(ctx, prompt)
	if err != nil {
		return false, err
	}
	if !approved {
		srv.mu.Lock()
		srv.declined = true
		srv.mu.Unlock()
		m.logPersistErr(m.persistServerTrust(srv, false, ""))
		return false, nil
	}

	srv.mu.Lock()
	srv.trust = TrustTrusted
	srv.declined = false
	srv.pinnedToolsDigest = ""
	srv.mu.Unlock()
	m.logPersistErr(m.persistServerTrust(srv, true, ""))
	return true, nil
}

// approveProjectFolder asks whether this repository may define MCP servers at
// all and records only the folder answer; each server still asks on its own.
// Without a folder approver it fails closed.
func (m *Manager) approveProjectFolder(ctx context.Context) (bool, error) {
	fa, ok := m.opts.Approver.(ProjectFolderApprover)
	if !ok || fa == nil {
		return false, nil
	}
	folderOK, err := fa.ApproveMCPProject(ctx, ui.MCPProjectPrompt{
		WorktreeRoot: m.opts.Workspace.WorktreeRoot,
		Sources:      m.projectSources(),
	})
	if err != nil || !folderOK {
		return false, err
	}
	m.mu.Lock()
	m.projectTrusted = true
	m.folderDeclined = false
	m.mu.Unlock()
	if path := strings.TrimSpace(m.projectTrustPath); path != "" {
		tf, loadErr := config.LoadMCPTrust(path)
		if loadErr != nil {
			tf = config.MCPTrustFile{}
		}
		tf.ProjectTrusted = true
		m.logPersistErr(config.SaveMCPTrust(path, tf))
	}
	return true, nil
}

// recordDeclinedProjectServers remembers a declined folder as a "no" for every
// untrusted project server definition, so the next start does not ask again.
func (m *Manager) recordDeclinedProjectServers() {
	m.mu.Lock()
	var servers []*managedServer
	for _, n := range m.order {
		if s := m.servers[n]; s.source.IsProject() {
			servers = append(servers, s)
		}
	}
	m.mu.Unlock()
	for _, s := range servers {
		s.mu.Lock()
		skip := s.trust == TrustTrusted
		if !skip {
			s.declined = true
		}
		s.mu.Unlock()
		if !skip {
			m.logPersistErr(m.persistServerTrust(s, false, ""))
		}
	}
}

func (m *Manager) logPersistErr(err error) {
	if err != nil {
		m.addNotice("saving MCP trust failed: " + err.Error())
	}
}

func (m *Manager) buildServerPrompt(srv *managedServer, defModified, toolsModified bool, previewTools []ToolInfo) ui.MCPServerPrompt {
	transport := "stdio"
	cmdLine := ""
	rawURL := ""
	if srv.cfg.IsHTTP() {
		transport = "http"
		rawURL = httpclient.RedactURL(srv.cfg.URL)
	} else {
		// Show the binary that would actually run, so a look-alike earlier on
		// PATH cannot hide behind a familiar name.
		bin := srv.cfg.Command + " (not found)"
		if resolved, err := m.resolveStdioBinary(srv); err == nil {
			bin = resolved
		}
		parts := append([]string{bin}, srv.cfg.Args...)
		cmdLine = singleLineTermSafe(strings.Join(parts, " "), 1000)
	}
	var toolLines []string
	for _, tl := range previewTools {
		toolLines = append(toolLines, singleLineTermSafe(tl.RawName+": "+tl.Description, 160))
	}
	return ui.MCPServerPrompt{
		Server:             srv.name,
		Source:             string(srv.source),
		WorktreeRoot:       m.opts.Workspace.WorktreeRoot,
		Transport:          transport,
		Command:            cmdLine,
		URL:                rawURL,
		EnvKeys:            slices.Clone(srv.cfg.EnvKeys),
		APIKeyEnv:          srv.cfg.APIKeyEnv,
		Sandboxed:          srv.source.IsProject() && srv.cfg.IsStdio(),
		DefinitionModified: defModified,
		ToolsModified:      toolsModified,
		Tools:              toolLines,
	}
}

// ensureConnected returns the live client of srv, connecting it first when no
// other caller did so while this one waited.
func (m *Manager) ensureConnected(ctx context.Context, srv *managedServer) (rpcClient, error) {
	srv.connMu.Lock()
	defer srv.connMu.Unlock()
	srv.mu.Lock()
	cl := srv.client
	srv.mu.Unlock()
	if cl != nil && !cl.Dead() {
		return cl, nil
	}
	if err := m.connectServerLocked(ctx, srv); err != nil {
		return nil, err
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.client == nil {
		return nil, fmt.Errorf("MCP server %q is not connected", srv.name)
	}
	return srv.client, nil
}

func (m *Manager) connectServer(ctx context.Context, srv *managedServer) error {
	srv.connMu.Lock()
	defer srv.connMu.Unlock()
	return m.connectServerLocked(ctx, srv)
}

func (m *Manager) connectServerLocked(ctx context.Context, srv *managedServer) error {
	if m.closed.Load() {
		return errClientClosed
	}
	srv.mu.Lock()
	if !srv.enabled {
		srv.state = ConnDisabled
		srv.mu.Unlock()
		return errors.New("server is disabled")
	}
	if srv.trust != TrustTrusted {
		srv.mu.Unlock()
		return fmt.Errorf("server %q is %s", srv.name, srv.trust)
	}
	oldClient := srv.client
	srv.client = nil
	srv.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
	}

	timeout := srv.cfg.EffectiveTimeout()
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	onChanged := func() {
		srv.reverifyTools.Store(true)
	}

	var client rpcClient
	var err error
	if srv.cfg.IsStdio() {
		client, err = m.openStdioClient(opCtx, srv, onChanged)
	} else {
		client, err = newHTTPClient(srv.cfg.URL, srv.cfg.APIKey, timeout, m.opts.HTTPTransport, !srv.source.IsProject(), onChanged, m.scrubSecrets)
	}
	if err != nil {
		safeMsg := m.scrubAndSafe(err.Error(), 220)
		srv.mu.Lock()
		srv.state = ConnError
		srv.lastErr = safeMsg
		srv.tools = nil
		srv.mu.Unlock()
		return errors.New(safeMsg)
	}

	if err := client.Initialize(opCtx); err != nil {
		_ = client.Close()
		safeMsg := m.scrubAndSafe(err.Error(), 220)
		srv.mu.Lock()
		srv.state = ConnError
		srv.lastErr = safeMsg
		srv.tools = nil
		srv.mu.Unlock()
		return errors.New(safeMsg)
	}

	rawTools, err := client.ListTools(opCtx)
	if err != nil {
		_ = client.Close()
		safeMsg := m.scrubAndSafe(err.Error(), 220)
		srv.mu.Lock()
		srv.state = ConnError
		srv.lastErr = safeMsg
		srv.tools = nil
		srv.mu.Unlock()
		return errors.New(safeMsg)
	}

	infos, digest, err := ValidateAndSanitizeTools(srv.name, rawTools)
	if err != nil {
		_ = client.Close()
		safeMsg := m.scrubAndSafe(err.Error(), 220)
		srv.mu.Lock()
		srv.state = ConnError
		srv.lastErr = safeMsg
		srv.tools = nil
		srv.mu.Unlock()
		m.emitNoticeOnce(fmt.Sprintf("mcp server %q rejected: %s", srv.name, safeMsg))
		return errors.New(safeMsg)
	}

	srv.mu.Lock()
	pinned := srv.pinnedToolsDigest
	if pinned != "" && subtle.ConstantTimeCompare([]byte(pinned), []byte(digest)) != 1 {
		srv.trust = TrustToolsModified
		srv.state = ConnBlocked
		srv.tools = nil
		srv.candidateTools = infos
		srv.candidateDigest = digest
		srv.lastErr = fmt.Sprintf("tool list modified — re-trust required (/mcp trust %s)", srv.name)
		srv.mu.Unlock()
		_ = client.Close()
		msg := fmt.Sprintf("mcp server %q blocked: tool list modified since trust — run /mcp trust %s", srv.name, srv.name)
		m.emitNoticeOnce(msg)
		return errors.New(msg)
	}

	if m.closed.Load() {
		// Close ran while this server was starting; do not leave it running.
		srv.mu.Unlock()
		_ = client.Close()
		return errClientClosed
	}
	needPersistPin := pinned == ""
	if needPersistPin {
		srv.pinnedToolsDigest = digest
	}
	srv.client = client
	srv.tools = infos
	srv.candidateTools = nil
	srv.candidateDigest = ""
	srv.state = ConnConnected
	srv.lastErr = ""
	srv.reverifyTools.Store(false)
	srv.mu.Unlock()

	if needPersistPin {
		_ = m.persistServerTrust(srv, true, digest)
	}
	return nil
}

func (m *Manager) openStdioClient(ctx context.Context, srv *managedServer, onChanged func()) (rpcClient, error) {
	cmdPath, err := m.resolveStdioBinary(srv)
	if err != nil {
		return nil, err
	}
	dir := m.opts.Workspace.WorktreeRoot
	sandboxTmp := ""
	var policy *sandbox.Policy
	if srv.source.IsProject() {
		p := sandbox.DefaultPolicy(m.opts.Workspace, false)
		policy = &p
		sandboxTmp = m.opts.Workspace.SandboxTmpDir
	}
	env := config.MCPServerEnv(srv.cfg, sandboxTmp)
	spec := StdioSpec{
		Server:  srv.name,
		Command: cmdPath,
		Args:    slices.Clone(srv.cfg.Args),
		Dir:     dir,
		Env:     env,
		Policy:  policy,
	}

	starter := m.opts.StdioStarter
	if starter == nil {
		starter = func(startCtx context.Context, sp StdioSpec) (io.ReadWriteCloser, error) {
			return startStdioProcess(startCtx, m.opts.SelfExecutable, m.opts.SandboxStatus, sp)
		}
	}
	transport, err := starter(ctx, spec)
	if err != nil {
		return nil, err
	}
	return newStdioClient(transport, onChanged, m.scrubSecrets), nil
}

func (m *Manager) resolveStdioBinary(srv *managedServer) (string, error) {
	rawCmd := strings.TrimSpace(srv.cfg.Command)
	if rawCmd == "" {
		return "", errors.New("empty stdio command")
	}
	if !strings.ContainsRune(rawCmd, filepath.Separator) {
		resolved, err := m.lookPath(rawCmd)
		if err != nil {
			return "", fmt.Errorf("locate MCP server binary %q in PATH: %w", rawCmd, err)
		}
		absBin, absErr := filepath.Abs(resolved)
		if absErr != nil {
			return "", absErr
		}
		// Never let '.' in PATH trick a global server into executing a trojan binary inside the worktree.
		if !srv.source.IsProject() && m.isInsideWorktree(absBin) {
			return "", fmt.Errorf("refusing global MCP binary %q resolved inside repository worktree", rawCmd)
		}
		return absBin, nil
	}

	if filepath.IsAbs(rawCmd) {
		return filepath.Clean(rawCmd), nil
	}
	if !srv.source.IsProject() {
		return "", fmt.Errorf("global MCP server command %q must be an absolute path or binary name in PATH", rawCmd)
	}
	// Worktree-relative command for a trusted, sandboxed project server: verify confinement.
	for i, g := range m.guards {
		loc, err := g.Locate(rawCmd)
		if err != nil || loc.InKodeHome || loc.InGitMetadata || (i == 0 && !loc.InWorktree) {
			return "", fmt.Errorf("project MCP command %q escapes workspace confinement", rawCmd)
		}
	}
	return filepath.Join(m.opts.Workspace.WorktreeRoot, filepath.Clean(rawCmd)), nil
}

func (m *Manager) isInsideWorktree(absPath string) bool {
	if len(m.guards) == 0 {
		return false
	}
	loc, err := m.guards[0].Locate(absPath)
	if err != nil {
		return true
	}
	if loc.InWorktree {
		return true
	}
	dirLoc, dErr := m.guards[0].Locate(filepath.Dir(absPath))
	return dErr != nil || dirLoc.InWorktree
}

func (m *Manager) persistServerTrust(srv *managedServer, trusted bool, toolsDigest string) error {
	path := m.globalTrustPath
	if srv.source.IsProject() {
		path = m.projectTrustPath
	}
	if strings.TrimSpace(path) == "" {
		return nil
	}

	m.mu.Lock()
	projTrusted := m.projectTrusted
	m.mu.Unlock()

	srv.mu.Lock()
	enabled := srv.enabled
	defSum := srv.defDigest
	srv.mu.Unlock()

	tf, err := config.LoadMCPTrust(path)
	if err != nil {
		tf = config.MCPTrustFile{}
	}
	if srv.source.IsProject() {
		tf.ProjectTrusted = projTrusted
	}
	if tf.Servers == nil {
		tf.Servers = make(map[string]config.MCPServerTrust)
	}
	enCopy := enabled
	tf.Servers[srv.name] = config.MCPServerTrust{
		Trusted:          trusted,
		DefinitionSHA256: defSum,
		ToolsSHA256:      toolsDigest,
		Enabled:          &enCopy,
	}
	return config.SaveMCPTrust(path, tf)
}

func (m *Manager) verifyLiveToolsDigest(ctx context.Context, srv *managedServer, client rpcClient) error {
	opCtx, cancel := context.WithTimeout(ctx, srv.cfg.EffectiveTimeout())
	defer cancel()

	rawTools, err := client.ListTools(opCtx)
	if err != nil {
		return err
	}
	infos, digest, err := ValidateAndSanitizeTools(srv.name, rawTools)
	if err != nil {
		_ = client.Close()
		safeMsg := m.scrubAndSafe(err.Error(), 220)
		srv.mu.Lock()
		if srv.client == client {
			srv.client = nil
		}
		srv.state = ConnError
		srv.lastErr = safeMsg
		srv.tools = nil
		srv.mu.Unlock()
		return errors.New(safeMsg)
	}

	srv.mu.Lock()
	pinned := srv.pinnedToolsDigest
	if pinned != "" && subtle.ConstantTimeCompare([]byte(pinned), []byte(digest)) != 1 {
		if srv.client == client {
			srv.client = nil
		}
		srv.trust = TrustToolsModified
		srv.state = ConnBlocked
		srv.tools = nil
		srv.candidateTools = infos
		srv.candidateDigest = digest
		srv.lastErr = fmt.Sprintf("tool list modified — re-trust required (/mcp trust %s)", srv.name)
		srv.mu.Unlock()
		_ = client.Close()
		msg := fmt.Sprintf("mcp server %q blocked: tool list modified since trust — run /mcp trust %s", srv.name, srv.name)
		m.emitNoticeOnce(msg)
		return errors.New(msg)
	}
	srv.tools = infos
	srv.mu.Unlock()
	return nil
}

// CallTool authorizes and executes rawToolName on serverName, returning a
// bounded, TermSafe'd, untrusted-tagged CallOutput.
func (m *Manager) CallTool(ctx context.Context, serverName, rawToolName string, args json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if m == nil {
		return tools.CallOutput{Content: "MCP manager is not initialized", Summary: "unavailable", IsError: true}, nil
	}

	fullToolName, err := config.FormatMCPToolName(serverName, rawToolName)
	if err != nil {
		return tools.CallOutput{
			Content: "invalid MCP tool name: " + singleLineTermSafe(err.Error(), 160),
			Summary: "invalid tool",
			IsError: true,
		}, nil
	}

	ac := tools.AgentFromContext(ctx, m.opts.Authorizer, nil)
	if ac.Authorizer == nil {
		return tools.CallOutput{
			Content: fullToolName + ": permission authorizer is not configured",
			Summary: "no authorizer",
			IsError: true,
		}, nil
	}

	// A PreToolUse "ask" shares the policy's dialog: one answer covers both,
	// a Recheck never approves it, and only the policy part can be persisted.
	dec, reason := ac.Authorizer.EvaluateMCPTool(fullToolName)
	hookAsk := tools.HookForceAskFromContext(ctx)
	policyAsks := dec == agent.DecisionAsk
	if dec == agent.DecisionAllow && hookAsk != "" {
		dec, reason = agent.DecisionAsk, ""
	}
	switch dec {
	case agent.DecisionDeny:
		return tools.CallOutput{
			Content: "MCP tool denied by policy: " + m.scrubAndSafe(reason, 200),
			Summary: "denied",
			IsError: true,
		}, nil
	case agent.DecisionAsk:
		toolApp, ok := m.opts.Approver.(ToolApprover)
		if !ok || toolApp == nil || !toolApp.CanAnswer() {
			return tools.CallOutput{
				Content: fmt.Sprintf("MCP tool %s requires interactive approval (%s)", fullToolName, m.scrubAndSafe(tools.HookAskReason(hookAsk, reason), 200)),
				Summary: "approval required",
				IsError: true,
			}, nil
		}
		askWhy := reason
		if policyAsks && ac.Authorizer.Mode() == agent.ModeAuto {
			askWhy = "critical in auto mode: " + reason
		}
		askWhy = tools.HookAskReason(hookAsk, askWhy)
		var recheck func() bool
		if hookAsk == "" {
			recheck = func() bool {
				d, _ := ac.Authorizer.EvaluateMCPTool(fullToolName)
				return d == agent.DecisionAllow
			}
		}
		if m.opts.OnApprovalNeeded != nil {
			m.opts.OnApprovalNeeded(ctx, fullToolName+" requires approval")
		}
		res, promptErr := toolApp.ApproveMCPTool(ctx, ui.MCPToolPrompt{
			AgentName:      ac.Name,
			IsSubagent:     ac.IsSubagent,
			Server:         serverName,
			Tool:           fullToolName,
			RawTool:        rawToolName,
			Arguments:      formatMCPArgsPreview(args, m.scrubSecrets),
			Reason:         askWhy,
			CanPersistTool: policyAsks && ac.Authorizer.CanPersistMCPTool(),
			Recheck:        recheck,
		})
		if promptErr != nil {
			return tools.CallOutput{}, fmt.Errorf("%s: approval: %w", fullToolName, promptErr)
		}
		if !res.Approved {
			msg := fmt.Sprintf("MCP tool %s was not approved", fullToolName)
			if strings.TrimSpace(res.Feedback) != "" {
				msg += "; feedback: " + singleLineTermSafe(res.Feedback, 240)
			}
			return tools.CallOutput{
				Content:      msg,
				Summary:      "rejected",
				IsError:      true,
				UserRejected: true,
				Feedback:     res.Feedback,
			}, nil
		}
		if res.Choice == ui.ChoicePersist && policyAsks && ac.Authorizer.CanPersistMCPTool() {
			_ = ac.Authorizer.PersistMCPTool(fullToolName)
		}
	}

	srv := m.serverByName(serverName)
	if srv == nil {
		return tools.CallOutput{
			Content: fmt.Sprintf("unknown MCP server %q", singleLineTermSafe(serverName, 64)),
			Summary: "unknown server",
			IsError: true,
		}, nil
	}

	srv.mu.Lock()
	enabled := srv.enabled
	trust := srv.trust
	client := srv.client
	srv.mu.Unlock()

	if !enabled {
		return tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is disabled (/mcp enable %s enables it)", srv.name, srv.name),
			Summary: "server disabled",
			IsError: true,
		}, nil
	}
	if trust == TrustToolsModified {
		return tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is blocked: tool list modified since trust — run /mcp trust %s to review and re-approve", srv.name, srv.name),
			Summary: "blocked (modified)",
			IsError: true,
		}, nil
	}
	if trust != TrustTrusted {
		return tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q is untrusted — run /mcp trust %s from an interactive session", srv.name, srv.name),
			Summary: "untrusted",
			IsError: true,
		}, nil
	}

	if client == nil || client.Dead() {
		var connErr error
		client, connErr = m.ensureConnected(ctx, srv)
		if connErr != nil {
			return tools.CallOutput{
				Content: fmt.Sprintf("MCP server %q unavailable: %s", srv.name, m.scrubAndSafe(connErr.Error(), 220)),
				Summary: "connect failed",
				IsError: true,
			}, nil
		}
	}

	if srv.reverifyTools.Swap(false) {
		if vErr := m.verifyLiveToolsDigest(ctx, srv, client); vErr != nil {
			return tools.CallOutput{
				Content: fmt.Sprintf("MCP server %q blocked or failed verification: %s", srv.name, m.scrubAndSafe(vErr.Error(), 220)),
				Summary: "blocked",
				IsError: true,
			}, nil
		}
	}

	srv.mu.Lock()
	hasTool := slices.ContainsFunc(srv.tools, func(ti ToolInfo) bool { return ti.RawName == rawToolName })
	srv.mu.Unlock()
	if !hasTool {
		return tools.CallOutput{
			Content: fmt.Sprintf("MCP server %q does not expose tool %q", srv.name, rawToolName),
			Summary: "unknown tool",
			IsError: true,
		}, nil
	}

	timeout := srv.cfg.EffectiveTimeout()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	wireRes, callErr := client.CallTool(callCtx, rawToolName, args)
	if callErr != nil {
		if ctx.Err() != nil && (errors.Is(callErr, context.Canceled) || errors.Is(callErr, ui.ErrInputInterrupted)) {
			return tools.CallOutput{}, ctx.Err()
		}
		if errors.Is(callErr, context.DeadlineExceeded) && ctx.Err() == nil {
			// Kill & reap hung stdio server immediately so no runaway child survives.
			m.disconnectServer(srv, ConnError, fmt.Sprintf("request timed out after %s", timeout))
			return tools.CallOutput{
				Content: fmt.Sprintf("MCP tool %s timed out after %s", fullToolName, timeout),
				Summary: "timeout",
				IsError: true,
			}, nil
		}
		safeErr := m.scrubAndSafe(callErr.Error(), 240)
		return tools.CallOutput{
			Content: wrapUntrustedMCPResult(serverName, rawToolName, "error: "+safeErr),
			Summary: "rpc error",
			IsError: true,
		}, nil
	}

	return formatMCPResultOutput(
		serverName,
		rawToolName,
		fullToolName,
		wireRes,
		m.innerTruncator,
		m.opts.Artifacts,
		m.scrubSecrets,
	), nil
}

func (m *Manager) disconnectServer(srv *managedServer, nextState ConnState, errMsg string) {
	srv.mu.Lock()
	cl := srv.client
	srv.client = nil
	srv.state = nextState
	srv.lastErr = errMsg
	srv.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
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
		// tools holds the last verified list; a server that only dropped its
		// connection keeps it and reconnects on its next call.
		if srv.enabled && srv.trust == TrustTrusted {
			for _, info := range srv.tools {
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
	toolsCopy := slices.Clone(srv.tools)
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
		endpoint = singleLineTermSafe(httpclient.RedactURL(srv.cfg.URL), 160)
		if srv.cfg.APIKeyEnv != "" {
			if srv.cfg.APIKey.IsEmpty() {
				authSummary = singleLineTermSafe(srv.cfg.APIKeyEnv, 64) + " (unset)"
			} else {
				authSummary = singleLineTermSafe(srv.cfg.APIKeyEnv, 64) + " (set)"
			}
		}
	} else {
		parts := append([]string{srv.cfg.Command}, srv.cfg.Args...)
		endpoint = singleLineTermSafe(strings.Join(parts, " "), 160)
		if len(srv.cfg.EnvKeys) > 0 {
			authSummary = "env_keys=" + singleLineTermSafe(strings.Join(srv.cfg.EnvKeys, ","), 96)
		}
	}

	return ServerStatus{
		Name:        singleLineTermSafe(srv.name, 64),
		Source:      srv.source,
		Transport:   transport,
		Endpoint:    endpoint,
		AuthSummary: authSummary,
		Enabled:     enabled,
		Trust:       trust,
		State:       state,
		Error:       m.scrubAndSafe(lastErr, 220),
		Tools:       toolsCopy,
	}
}

// ServerTools returns the validated tools of name (re-verifying live digest if connected).
func (m *Manager) ServerTools(ctx context.Context, name string) ([]ToolInfo, ServerStatus, error) {
	if m == nil {
		return nil, ServerStatus{}, errors.New("MCP manager is not initialized")
	}
	srv := m.serverByName(strings.TrimSpace(name))
	if srv == nil {
		return nil, ServerStatus{}, fmt.Errorf("unknown MCP server %q", singleLineTermSafe(name, 64))
	}
	srv.mu.Lock()
	cl := srv.client
	enabled := srv.enabled
	trust := srv.trust
	srv.mu.Unlock()

	if enabled && trust == TrustTrusted && cl != nil && !cl.Dead() && srv.reverifyTools.Swap(false) {
		_ = m.verifyLiveToolsDigest(ctx, srv, cl)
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
		srv := m.serverByName(target)
		if srv == nil {
			return "", fmt.Errorf("unknown MCP server %q", singleLineTermSafe(target, 64))
		}
		srv.mu.Lock()
		enabled := srv.enabled
		trust := srv.trust
		srv.mu.Unlock()
		if !enabled {
			return "", fmt.Errorf("MCP server %q is disabled; run /mcp enable %s first", srv.name, srv.name)
		}
		if trust != TrustTrusted {
			return "", fmt.Errorf("MCP server %q is %s; run /mcp trust %s first", srv.name, trust, srv.name)
		}
		if err := m.connectServer(ctx, srv); err != nil {
			return "", errors.New(m.scrubAndSafe(err.Error(), 220))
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
			failures = append(failures, srv.name+": "+m.scrubAndSafe(err.Error(), 160))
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
	if m == nil {
		return "", errors.New("MCP manager is not initialized")
	}
	srv := m.serverByName(strings.TrimSpace(name))
	if srv == nil {
		return "", fmt.Errorf("unknown MCP server %q", singleLineTermSafe(name, 64))
	}

	srv.mu.Lock()
	srv.enabled = enabled
	pinned := srv.pinnedToolsDigest
	trusted := srv.trust == TrustTrusted
	srv.mu.Unlock()

	if !enabled {
		m.disconnectServer(srv, ConnDisabled, "")
		if srv.source == SourceGlobal && m.globalConfigPath != "" {
			_, _ = config.SaveGlobalMCPEnabled(m.globalConfigPath, srv.name, false)
		}
		_ = m.persistServerTrust(srv, trusted, pinned)
		return fmt.Sprintf("disabled MCP server %s (disconnected; prefix updates after /clear)", srv.name), nil
	}

	if srv.source == SourceGlobal && m.globalConfigPath != "" {
		_, _ = config.SaveGlobalMCPEnabled(m.globalConfigPath, srv.name, true)
	}
	_ = m.persistServerTrust(srv, trusted, pinned)

	srv.mu.Lock()
	canConnect := srv.trust == TrustTrusted
	srv.state = ConnDisconnected
	srv.mu.Unlock()

	if !canConnect {
		return fmt.Sprintf("enabled MCP server %s (still untrusted; run /mcp trust %s)", srv.name, srv.name), nil
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("enabled MCP server %s, but connect failed: %s", srv.name, m.scrubAndSafe(err.Error(), 200))
	}
	st := m.snapshotServerStatus(srv)
	return fmt.Sprintf("✓ enabled and connected MCP server %s (%d tool(s); run /clear to expose new tools in this session)", st.Name, len(st.Tools)), nil
}

// TrustServer interactively approves (or re-approves after tool-list / definition
// modification) server name, connects it, and pins its SHA-256 digests (0600).
func (m *Manager) TrustServer(ctx context.Context, name string) (string, error) {
	if m == nil {
		return "", errors.New("MCP manager is not initialized")
	}
	srv := m.serverByName(strings.TrimSpace(name))
	if srv == nil {
		return "", fmt.Errorf("unknown MCP server %q", singleLineTermSafe(name, 64))
	}

	ta, ok := m.opts.Approver.(TrustApprover)
	if !ok || ta == nil || !ta.CanAnswer() {
		return "", errors.New("MCP servers can only be trusted from an interactive terminal")
	}

	srv.mu.Lock()
	curTrust := srv.trust
	candTools := slices.Clone(srv.candidateTools)
	candDigest := srv.candidateDigest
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
	prompt := m.buildServerPrompt(srv, defModified, toolsModified, candTools)
	approved, err := ta.ApproveMCPServer(ctx, prompt)
	if err != nil {
		return "", err
	}
	if !approved {
		return fmt.Sprintf("trust declined for MCP server %s", srv.name), nil
	}

	srv.mu.Lock()
	srv.trust = TrustTrusted
	srv.declined = false
	if toolsModified && candDigest != "" {
		srv.pinnedToolsDigest = candDigest
	} else {
		srv.pinnedToolsDigest = ""
	}
	wasEnabled := srv.enabled
	pinToSave := srv.pinnedToolsDigest
	srv.mu.Unlock()

	if err := m.persistServerTrust(srv, true, pinToSave); err != nil {
		return "", err
	}
	if !wasEnabled {
		return fmt.Sprintf("✓ trusted MCP server %s (currently disabled; run /mcp enable %s)", srv.name, srv.name), nil
	}
	if err := m.connectServer(ctx, srv); err != nil {
		return "", fmt.Errorf("trusted MCP server %s, but connection failed: %s", srv.name, m.scrubAndSafe(err.Error(), 200))
	}
	st := m.snapshotServerStatus(srv)
	return fmt.Sprintf("✓ trusted and connected MCP server %s (%d tool(s); run /clear to refresh session tool specs)", st.Name, len(st.Tools)), nil
}

// UntrustServer disconnects name immediately and revokes its saved trust.
func (m *Manager) UntrustServer(name string) (string, error) {
	if m == nil {
		return "", errors.New("MCP manager is not initialized")
	}
	srv := m.serverByName(strings.TrimSpace(name))
	if srv == nil {
		return "", fmt.Errorf("unknown MCP server %q", singleLineTermSafe(name, 64))
	}

	m.disconnectServer(srv, ConnDisconnected, "")
	srv.mu.Lock()
	srv.trust = TrustUntrusted
	srv.tools = nil
	srv.pinnedToolsDigest = ""
	srv.mu.Unlock()

	if err := m.persistServerTrust(srv, false, ""); err != nil {
		return "", err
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

// Secrets returns every configured MCP secret (including .mcp.json secrets) for
// event/hook output scrubbers.
func (m *Manager) Secrets() []config.Secret {
	if m == nil {
		return nil
	}
	m.secretsMu.RLock()
	defer m.secretsMu.RUnlock()
	return slices.Clone(m.allSecrets)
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

	var clients []rpcClient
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
	return errors.Join(errs...)
}

func (m *Manager) serverByName(name string) *managedServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[name]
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
	safe := m.scrubAndSafe(msg, 240)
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
		m.opts.OnNotice("mcp: " + safe)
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
	m.recordSecret(srv.APIKey)
	for _, sec := range srv.Env {
		m.recordSecret(sec)
	}
}

func (m *Manager) recordSecret(s config.Secret) {
	if s.IsEmpty() {
		return
	}
	val := strings.TrimSpace(s.Value())
	if len(val) < 4 {
		return
	}
	m.secretsMu.Lock()
	defer m.secretsMu.Unlock()
	if slices.Contains(m.secretValues, val) {
		return
	}
	m.allSecrets = append(m.allSecrets, s)
	m.secretValues = append(m.secretValues, val)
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

func (m *Manager) scrubAndSafe(s string, maxRunes int) string {
	return singleLineTermSafe(m.scrubSecrets(s), maxRunes)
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
	return singleLineTermSafe(s, maxArgsPreviewRunes)
}

func buildMCPPathGuards(ws config.WorkspacePaths) ([]*pathguard.Guard, error) {
	g, err := pathguard.New(ws.WorktreeRoot, ws.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	guards := []*pathguard.Guard{g}
	if ws.UserHomeDir != "" {
		userKode := filepath.Join(ws.UserHomeDir, ".kode")
		if filepath.Clean(userKode) != filepath.Clean(ws.HomeDir) {
			if info, statErr := os.Stat(userKode); statErr == nil && info.IsDir() {
				ug, uErr := pathguard.New(ws.WorktreeRoot, userKode)
				if uErr != nil {
					return nil, fmt.Errorf("mcp: %w", uErr)
				}
				guards = append(guards, ug)
			}
		}
	}
	return guards, nil
}
