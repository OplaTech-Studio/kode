package browser

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	defaultStartupTimeout = 15 * time.Second
	defaultLoadTimeout    = 20 * time.Second
	defaultCallTimeout    = 15 * time.Second
	maxScreenshotB64Bytes = (artifact.MaxMediaBytes * 4 / 3) + 1024
	maxTrackedNetRequests = 256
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

	stateMu    sync.Mutex
	proc       *procgroup.Background
	proxy      *egressProxy
	cdp        *cdpClient
	tab        *tab // nil while the browser is closed
	profileDir string
	tmpDir     string
	console    consoleRing
	netURLs    map[string]string
	activeOp   *activeBrowserOp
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
		opts:     opts,
		fetchSem: make(chan struct{}, fetchWorkerLimit),
		netURLs:  make(map[string]string),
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
	return m.cdp != nil && m.tab != nil && m.proc != nil && m.proc.State().Running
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
	if m.tab != nil && m.tab.load != nil {
		close(m.tab.load.signal)
	}
	m.tab = nil
	m.profileDir = ""
	m.tmpDir = ""
	m.activeOp = nil
	m.console.reset()
	clear(m.netURLs)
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

func (m *Manager) setOp(op *activeBrowserOp) {
	m.stateMu.Lock()
	m.activeOp = op
	m.stateMu.Unlock()
}

func (m *Manager) getOp() *activeBrowserOp {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.activeOp
}

func (m *Manager) ensureStarted(ctx context.Context) (*cdpClient, *tab, error) {
	m.stateMu.Lock()
	if m.running() {
		defer m.stateMu.Unlock()
		return m.cdp, m.tab, nil
	}
	m.stateMu.Unlock()

	// Clean up any stale exited handle before starting a fresh instance.
	_ = m.shutdownBrowser(false)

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

	allowPriv := m.opts.Config.Web.AllowPrivate
	proxy, err := startEgressProxy(ctx, httpclient.NewWebClient(httpclient.WebOptions{
		Timeout:       proxyDialTimeout,
		AllowLoopback: allowPriv,
		AllowPrivate:  allowPriv,
		LookupAddr:    m.opts.LookupAddr,
		DialContext:   m.opts.DialContext,
	}), m.proxyAllow, m.proxyBlocked)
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
	m.proc = proc
	m.proxy = proxy
	m.cdp = cdp
	m.tab = first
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

func (m *Manager) initializeCDPSession(ctx context.Context, cdp *cdpClient) (*tab, error) {
	// 1. Deny downloads browser-wide immediately upon connection.
	if err := cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
		"behavior": "deny",
	}, nil); err != nil {
		return nil, fmt.Errorf("deny browser downloads: %w", err)
	}

	// 2. Discover existing page target or create one on about:blank.
	var targetsResp struct {
		TargetInfos []struct {
			TargetID         string `json:"targetId"`
			Type             string `json:"type"`
			URL              string `json:"url"`
			Attached         bool   `json:"attached"`
			BrowserContextID string `json:"browserContextId"`
		} `json:"targetInfos"`
	}
	var targetID, browserCtxID string
	if err := cdp.Call(ctx, "", "Target.getTargets", nil, &targetsResp); err == nil {
		for _, info := range targetsResp.TargetInfos {
			if info.Type == "page" && !info.Attached {
				targetID = info.TargetID
				browserCtxID = info.BrowserContextID
				break
			}
		}
	}
	if targetID == "" {
		var createResp struct {
			TargetID string `json:"targetId"`
		}
		if err := cdp.Call(ctx, "", "Target.createTarget", map[string]any{
			"url": "about:blank",
		}, &createResp); err != nil {
			return nil, fmt.Errorf("create page target: %w", err)
		}
		targetID = createResp.TargetID
	}
	if browserCtxID != "" {
		_ = cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
			"behavior":         "deny",
			"browserContextId": browserCtxID,
		}, nil)
	}

	first, err := openTab(ctx, cdp, targetID)
	if err != nil {
		return nil, err
	}

	// Best-effort auto-attach so unexpected popup windows are closed immediately.
	_ = cdp.Call(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil)

	return first, nil
}

// CloseTool handles the browser_close tool call, terminating Chrome and
// deleting its isolated temporary profile directory.
func (m *Manager) CloseTool(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_close"); out != nil {
		return *out, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	wasRunning := m.Running()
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

func (m *Manager) activeTab() (*cdpClient, *tab, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.cdp, m.tab, m.running()
}
