package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultStartupTimeout = time.Minute
	defaultLoadTimeout    = 20 * time.Second
	defaultCallTimeout    = 15 * time.Second
	maxScreenshotB64Bytes = (artifact.MaxMediaBytes * 4 / 3) + 1024
	fetchWorkerLimit      = 16
)

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// Starter launches the headless Chrome process in its own process group.
type Starter func(ctx context.Context, spec procgroup.Spec, opts procgroup.BackgroundOptions) (*procgroup.Background, error)

// ManagerOptions configures lazy headless Chrome lifecycle and security policy.
type ManagerOptions struct {
	Config         config.Config
	Workspace      config.WorkspacePaths
	Artifacts      *artifact.Store
	Authorizer     *agent.Authorizer
	Approver       tools.Approver
	NotifyApproval func(ctx context.Context, message string)
	// SavePicture writes a screenshot to a file of the project: a Registry's
	// method of that name.
	SavePicture func(ctx context.Context, op, path string, png []byte) (tools.CallOutput, error)

	LocateBinary func() (string, error)
	Starter      Starter
	LookupAddr   func(ctx context.Context, host string) ([]netip.Addr, error)
	// DialContext replaces the egress proxy's socket dial to an already
	// checked ip:port (tests); nil uses net.Dialer.
	DialContext    func(ctx context.Context, network, ipPort string) (net.Conn, error)
	LoadTimeout    time.Duration
	CallTimeout    time.Duration
	StartupTimeout time.Duration
}

// Manager lazily starts an isolated headless Chrome instance on the first
// approved browser_open call and tears down the entire process group and
// temporary profile on browser_close or Close.
type Manager struct {
	opts     ManagerOptions
	fetchSem chan struct{}

	opMu sync.Mutex
	// newTabMu is held while kode opens a tab, which Chrome announces before
	// kode knows it, as it does a popup.
	newTabMu sync.Mutex

	stateMu    sync.Mutex
	proc       *procgroup.Background
	proxy      *egressProxy
	closes     atomic.Int64 // calls of Close: one that comes while a browser starts ends it
	cdp        *cdpClient
	tabs       []*tab
	tab        *tab            // the one of tabs that calls act on, nil while the browser is closed
	at         map[string]*tab // the one that each agent was last on, by its name
	lastTab    int
	opened     map[string]bool // the targets of all tabs so far
	contextID  string          // the profile of every tab
	profileDir string
	tmpDir     string
	filesHost  string // see files.go
	// approved holds domains the user approved during this browser session,
	// so the egress proxy admits their WebSocket and worker connections.
	approved map[string]bool
}

// NewManager initializes a lazy Browser Manager performing zero disk, process,
// or network I/O at startup.
func NewManager(opts ManagerOptions) *Manager {
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.LoadTimeout <= 0 {
		opts.LoadTimeout = defaultLoadTimeout
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = defaultCallTimeout
	}
	return &Manager{
		opts:      opts,
		fetchSem:  make(chan struct{}, fetchWorkerLimit),
		filesHost: newFilesHost(),
	}
}

// Running reports whether a headless Chrome process is currently active.
func (m *Manager) Running() bool {
	if m == nil {
		return false
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.running()
}

// running is Running for a caller that holds stateMu.
func (m *Manager) running() bool {
	return m.cdp != nil && m.cdp.alive() && m.tab != nil && m.proc != nil && m.proc.State().Running
}

// ProfileDir returns the active 0700 temporary user-data directory, or "" when closed.
func (m *Manager) ProfileDir() string {
	if m == nil {
		return ""
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.profileDir
}

// PID returns the OS process ID (and PGID) of the running Chrome leader, or 0.
func (m *Manager) PID() int {
	if m == nil {
		return 0
	}
	m.stateMu.Lock()
	proc := m.proc
	m.stateMu.Unlock()
	if proc == nil {
		return 0
	}
	return proc.PID()
}

// Close terminates the headless Chrome process group, closes the CDP WebSocket,
// and deletes the temporary profile directory.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.forgetApprovals()
	m.closes.Add(1)
	return m.shutdownBrowser(false)
}

func (m *Manager) forgetApprovals() {
	m.stateMu.Lock()
	m.approved = nil
	m.stateMu.Unlock()
}

func (m *Manager) shutdownBrowser(polite bool) error {
	m.stateMu.Lock()
	cdp := m.cdp
	proc := m.proc
	proxy := m.proxy
	profileDir, tmpDir := m.profileDir, m.tmpDir
	m.cdp = nil
	m.proc = nil
	m.proxy = nil
	for _, t := range m.tabs {
		if t.load != nil {
			close(t.load.signal)
		}
	}
	m.tabs, m.tab, m.at, m.lastTab, m.contextID = nil, nil, nil, 0, ""
	m.profileDir = ""
	m.tmpDir = ""
	m.stateMu.Unlock()

	if polite && cdp != nil && cdp.ctx != nil && cdp.ctx.Err() == nil {
		bCtx, cancel := context.WithTimeout(cdp.ctx, 300*time.Millisecond)
		_ = cdp.Call(bCtx, "", "Browser.close", nil, nil)
		cancel()
	}

	var closeErr error
	if cdp != nil {
		if err := cdp.Close(); err != nil {
			closeErr = err
		}
	}
	if proc != nil {
		_ = proc.Kill()
	}
	proxy.Close()
	for _, dir := range []string{profileDir, tmpDir} {
		if dir == "" {
			continue
		}
		if err := os.RemoveAll(dir); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (m *Manager) setOp(t *tab, op *activeBrowserOp) {
	m.stateMu.Lock()
	t.op = op
	m.stateMu.Unlock()
}

func (m *Manager) opOf(sessionID string) *activeBrowserOp {
	t := m.lockTab(sessionID)
	if t == nil {
		return nil
	}
	defer m.stateMu.Unlock()
	return t.op
}

func (m *Manager) ensureStarted(ctx context.Context) (*cdpClient, *tab, error) {
	closes := m.closes.Load()
	m.stateMu.Lock()
	if m.running() {
		defer m.stateMu.Unlock()
		return m.cdp, m.tab, nil
	}
	m.stateMu.Unlock()

	// Clean up any stale exited handle before starting a fresh instance.
	_ = m.shutdownBrowser(false)

	cdp, t, err := m.start(ctx, closes)
	if errors.Is(err, errChromeExited) && ctx.Err() == nil {
		cdp, t, err = m.start(ctx, closes) // on a busy machine it ends by itself now and then
	}
	return cdp, t, err
}

// start launches the browser, and gives it up when Close was called since closes was read.
func (m *Manager) start(ctx context.Context, closes int64) (*cdpClient, *tab, error) {
	locateFn := m.opts.LocateBinary
	if locateFn == nil {
		locateFn = func() (string, error) {
			return LocateChromeBinary(LocateOptions{Workspace: m.opts.Workspace})
		}
	}
	binPath, err := locateFn()
	if err != nil {
		return nil, nil, err
	}

	profileBase := m.profileParentDir()
	if err := os.MkdirAll(profileBase, 0o700); err != nil {
		return nil, nil, fmt.Errorf("prepare browser temp dir: %w", err)
	}
	if err := os.Chmod(profileBase, 0o700); err != nil {
		return nil, nil, fmt.Errorf("chmod browser temp dir: %w", err)
	}

	profileDir, err := os.MkdirTemp(profileBase, "profile-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create browser profile dir: %w", err)
	}
	if err := os.Chmod(profileDir, 0o700); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, nil, fmt.Errorf("chmod browser profile dir: %w", err)
	}
	tmpDir, err := os.MkdirTemp(chromeTempBase(), "kchrome-*")
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, nil, fmt.Errorf("create browser temp dir: %w", err)
	}
	removeDirs := func() {
		_ = os.RemoveAll(profileDir)
		_ = os.RemoveAll(tmpDir)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		removeDirs()
		return nil, nil, fmt.Errorf("chmod browser temp dir: %w", err)
	}

	proxy, err := startEgressProxy(ctx, httpclient.NewWebClient(httpclient.WebOptions{
		Timeout:       proxyDialTimeout,
		AllowLoopback: true, // but see proxyAllow
		AllowPrivate:  m.opts.Config.Web.AllowPrivate,
		LookupAddr:    m.opts.LookupAddr,
		DialContext:   m.opts.DialContext,
	}), m.proxyAllow, m.proxyBlocked, m.serveFile)
	if err != nil {
		removeDirs()
		return nil, nil, fmt.Errorf("start browser egress proxy: %w", err)
	}

	// Chrome reads CDP from fd 3 (toChrome) and writes to fd 4 (fromChrome).
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		proxy.Close()
		removeDirs()
		return nil, nil, fmt.Errorf("create devtools pipe: %w", err)
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		_ = toChromeR.Close()
		_ = toChromeW.Close()
		proxy.Close()
		removeDirs()
		return nil, nil, fmt.Errorf("create devtools pipe: %w", err)
	}
	conn := newCDPPipe(toChromeW, fromChromeR, maxCDPMessageBytes)

	args := chromeLaunchArgs(profileDir, proxy.Addr())
	env := browserChildEnv(tmpDir)
	workDir := profileDir

	starter := m.opts.Starter
	if starter == nil {
		starter = procgroup.StartBackground
	}
	// The starter owns Chrome's ends of the pipes from here on.
	proc, err := starter(ctx, procgroup.Spec{
		Path:       binPath,
		Args:       args,
		Dir:        workDir,
		Env:        env,
		ExtraFiles: []*os.File{toChromeR, fromChromeW},
	}, procgroup.BackgroundOptions{
		MaxOutputBytes: 256 << 10,
	})
	if err != nil {
		_ = toChromeR.Close()
		_ = fromChromeW.Close()
		_ = conn.Close()
		proxy.Close()
		removeDirs()
		return nil, nil, fmt.Errorf("launch headless chrome: %w", err)
	}

	abortLaunch := func(cause error) (*cdpClient, *tab, error) {
		_ = proc.Kill()
		proxy.Close()
		removeDirs()
		return nil, nil, cause
	}

	startCtx, cancel := context.WithTimeout(ctx, m.opts.StartupTimeout)
	defer cancel()

	cdp := newCDPClient(ctx, conn, m.handleCDPEvent)
	first, err := m.initializeCDPSession(startCtx, cdp)
	if err != nil {
		_ = cdp.Close()
		return abortLaunch(chromeExitDetail(proc, err))
	}

	m.stateMu.Lock()
	if m.closes.Load() != closes {
		m.stateMu.Unlock()
		_ = cdp.Close()
		return abortLaunch(errors.New("the browser was closed while it started"))
	}
	m.proc = proc
	m.proxy = proxy
	m.cdp = cdp
	m.addTab(first)
	m.profileDir = profileDir
	m.tmpDir = tmpDir
	m.stateMu.Unlock()

	return cdp, first, nil
}

func (m *Manager) profileParentDir() string {
	if strings.TrimSpace(m.opts.Workspace.ProjectStateDir) != "" {
		return filepath.Join(m.opts.Workspace.ProjectStateDir, "tmp", "browser")
	}
	if strings.TrimSpace(m.opts.Workspace.TmpDir) != "" {
		return filepath.Join(filepath.Dir(m.opts.Workspace.TmpDir), "browser")
	}
	return filepath.Join(os.TempDir(), "kode-browser")
}

// initializeCDPSession makes the profile that every tab belongs to, which Chrome
// keeps in memory only, and the first tab. The page Chrome starts with is in
// another one, where no more tabs can be opened.
func (m *Manager) initializeCDPSession(ctx context.Context, cdp *cdpClient) (*tab, error) {
	var started struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := cdp.Call(ctx, "", "Target.getTargets", nil, &started); err != nil {
		return nil, fmt.Errorf("list page targets: %w", err)
	}
	var profile struct {
		ID string `json:"browserContextId"`
	}
	if err := cdp.Call(ctx, "", "Target.createBrowserContext", nil, &profile); err != nil {
		return nil, fmt.Errorf("create browser profile: %w", err)
	}
	for _, params := range []map[string]any{
		{"behavior": "deny"},
		{"behavior": "deny", "browserContextId": profile.ID},
	} {
		if err := cdp.Call(ctx, "", "Browser.setDownloadBehavior", params, nil); err != nil {
			return nil, fmt.Errorf("deny browser downloads: %w", err)
		}
	}
	m.stateMu.Lock()
	m.contextID = profile.ID
	m.stateMu.Unlock()
	first, err := m.createTab(ctx, cdp)
	if err != nil {
		return nil, err
	}
	for _, info := range started.TargetInfos {
		if info.Type == "page" {
			_ = cdp.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": info.TargetID}, nil)
		}
	}

	// Best-effort auto-attach so unexpected popup windows are closed immediately.
	_ = cdp.Call(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil)

	return first, nil
}

// CloseTool handles the browser_close tool call. For a sub-agent it closes
// only that agent's own tabs while other agents still hold tabs, shutting down
// Chrome once nobody has a tab left. The main agent may shut down the whole
// browser, including tabs left behind by finished sub-agents.
func (m *Manager) CloseTool(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_close"); out != nil {
		return *out, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, wasRunning := m.client()
	if wasRunning && ac.IsSubagent {
		if out, kept, err := m.closeSubagentTabs(ctx, cdp, ac.Name); kept || err != nil {
			return out, err
		}
	}
	m.forgetApprovals()
	if err := m.shutdownBrowser(true); err != nil {
		return tools.CallOutput{
			Content: "browser_close warning: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "closed with warning",
		}, nil
	}
	if !wasRunning {
		return tools.CallOutput{
			Content: "Browser is already closed.",
			Summary: "already closed",
		}, nil
	}
	return tools.CallOutput{
		Content: "Closed headless browser and removed temporary profile.",
		Summary: "closed",
	}, nil
}

func (m *Manager) closeSubagentTabs(ctx context.Context, cdp *cdpClient, agent string) (tools.CallOutput, bool, error) {
	closed, keepOpen, err := m.closeAgentTabs(ctx, cdp, agent)
	if !keepOpen {
		return tools.CallOutput{}, false, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, true, ctx.Err()
		}
		return tools.CallOutput{
			Content: "browser_close warning: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "closed with warning",
		}, true, nil
	}
	if closed == 0 {
		return tools.CallOutput{
			Content: "This agent has no tabs of its own; the browser stays open for other agents.",
			Summary: "no own tabs",
		}, true, nil
	}
	noun := "tabs"
	if closed == 1 {
		noun = "tab"
	}
	return tools.CallOutput{
		Content: fmt.Sprintf("Closed %d %s; the browser stays open for other agents.", closed, noun),
		Summary: fmt.Sprintf("closed %d %s", closed, noun),
	}, true, nil
}

func (m *Manager) checkModeAllowed(ac tools.AgentContext, toolName string) *tools.CallOutput {
	if ac.Authorizer == nil {
		return &tools.CallOutput{
			Content: toolName + ": permission authorizer is not configured",
			Summary: "no authorizer",
			IsError: true,
		}
	}
	if ac.Authorizer.Mode() == agent.ModePlan {
		return &tools.CallOutput{
			Content: toolName + " is blocked in plan/read-only mode",
			Summary: "denied",
			IsError: true,
		}
	}
	return nil
}

// client is the connection to the browser, if that is open.
func (m *Manager) client() (*cdpClient, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.cdp, m.running()
}
