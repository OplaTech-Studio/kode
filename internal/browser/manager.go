package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/logging"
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

type activeBrowserOp struct {
	ctx           context.Context
	ac            tools.AgentContext
	toolName      string
	initialDomain string

	promptMu        sync.Mutex
	rejectedDomains map[string]bool

	errMu      sync.Mutex
	blockedErr error

	fetches fetchCount
}

// fetchCount counts in-flight Fetch.requestPaused handlers. A CDP event can
// start one while the tool call waits for the earlier ones, which
// sync.WaitGroup forbids (Add from zero concurrent with Wait).
type fetchCount struct {
	mu   sync.Mutex
	idle sync.Cond
	n    int
}

func (f *fetchCount) add() {
	f.mu.Lock()
	f.n++
	f.mu.Unlock()
}

func (f *fetchCount) done() {
	f.mu.Lock()
	if f.n--; f.n == 0 && f.idle.L != nil {
		f.idle.Broadcast()
	}
	f.mu.Unlock()
}

// wait returns once no handler is in flight.
func (f *fetchCount) wait() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idle.L == nil {
		f.idle.L = &f.mu
	}
	for f.n > 0 {
		f.idle.Wait()
	}
}

func (o *activeBrowserOp) recordBlocked(err error) {
	if o == nil || err == nil {
		return
	}
	o.errMu.Lock()
	if o.blockedErr == nil {
		o.blockedErr = err
	}
	o.errMu.Unlock()
}

func (o *activeBrowserOp) takeBlocked() error {
	if o == nil {
		return nil
	}
	o.errMu.Lock()
	defer o.errMu.Unlock()
	return o.blockedErr
}

// Manager lazily starts an isolated headless Chrome instance on the first
// approved browser_open call and tears down the entire process group and
// temporary profile on browser_close or Close.
type Manager struct {
	opts     ManagerOptions
	fetchSem chan struct{}

	opMu sync.Mutex

	stateMu     sync.Mutex
	proc        *procgroup.Background
	proxy       *egressProxy
	cdp         *cdpClient
	sessionID   string
	targetID    string
	profileDir  string
	tmpDir      string
	currentURL  string
	refs        map[string]elementTarget
	console     consoleRing
	netURLs     map[string]string
	loadWaiters []chan struct{}
	activeOp    *activeBrowserOp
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
	return m.proc != nil && m.cdp != nil && m.proc.State().Running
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
	m.sessionID = ""
	m.targetID = ""
	m.profileDir = ""
	m.tmpDir = ""
	m.currentURL = ""
	m.refs = nil
	m.activeOp = nil
	m.console.reset()
	clear(m.netURLs)
	for _, ch := range m.loadWaiters {
		close(ch)
	}
	m.loadWaiters = nil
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

func (m *Manager) subscribeLoad() chan struct{} {
	ch := make(chan struct{}, 1)
	m.stateMu.Lock()
	m.loadWaiters = append(m.loadWaiters, ch)
	m.stateMu.Unlock()
	return ch
}

func (m *Manager) notifyLoad() {
	m.stateMu.Lock()
	waiters := m.loadWaiters
	m.loadWaiters = nil
	m.stateMu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) ensureStarted(ctx context.Context) (*cdpClient, string, error) {
	m.stateMu.Lock()
	if m.cdp != nil && m.proc != nil && m.proc.State().Running && m.sessionID != "" {
		cdp, sid := m.cdp, m.sessionID
		m.stateMu.Unlock()
		return cdp, sid, nil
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
		return nil, "", err
	}

	profileBase := m.profileParentDir()
	if err := os.MkdirAll(profileBase, 0o700); err != nil {
		return nil, "", fmt.Errorf("prepare browser temp dir: %w", err)
	}
	if err := os.Chmod(profileBase, 0o700); err != nil {
		return nil, "", fmt.Errorf("chmod browser temp dir: %w", err)
	}

	profileDir, err := os.MkdirTemp(profileBase, "profile-*")
	if err != nil {
		return nil, "", fmt.Errorf("create browser profile dir: %w", err)
	}
	if err := os.Chmod(profileDir, 0o700); err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, "", fmt.Errorf("chmod browser profile dir: %w", err)
	}
	tmpDir, err := os.MkdirTemp(chromeTempBase(), "kchrome-*")
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return nil, "", fmt.Errorf("create browser temp dir: %w", err)
	}
	removeDirs := func() {
		_ = os.RemoveAll(profileDir)
		_ = os.RemoveAll(tmpDir)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		removeDirs()
		return nil, "", fmt.Errorf("chmod browser temp dir: %w", err)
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
		return nil, "", fmt.Errorf("start browser egress proxy: %w", err)
	}

	// Chrome reads CDP from fd 3 (toChrome) and writes to fd 4 (fromChrome).
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		proxy.Close()
		removeDirs()
		return nil, "", fmt.Errorf("create devtools pipe: %w", err)
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		_ = toChromeR.Close()
		_ = toChromeW.Close()
		proxy.Close()
		removeDirs()
		return nil, "", fmt.Errorf("create devtools pipe: %w", err)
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
		return nil, "", fmt.Errorf("launch headless chrome: %w", err)
	}

	abortLaunch := func(cause error) (*cdpClient, string, error) {
		_ = proc.Kill()
		proxy.Close()
		removeDirs()
		return nil, "", cause
	}

	startCtx, cancel := context.WithTimeout(ctx, m.opts.StartupTimeout)
	defer cancel()

	cdp := newCDPClient(ctx, conn, m.handleCDPEvent)
	targetID, sessionID, err := m.initializeCDPSession(startCtx, cdp)
	if err != nil {
		_ = cdp.Close()
		return abortLaunch(chromeExitDetail(proc, err))
	}

	m.stateMu.Lock()
	m.proc = proc
	m.proxy = proxy
	m.cdp = cdp
	m.targetID = targetID
	m.sessionID = sessionID
	m.profileDir = profileDir
	m.tmpDir = tmpDir
	m.currentURL = "about:blank"
	m.refs = nil
	m.stateMu.Unlock()

	return cdp, sessionID, nil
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

// chromeLaunchArgs routes all traffic, loopback included, through the egress
// proxy; QUIC and non-proxied WebRTC UDP are off so nothing leaves around it,
// and Chrome's own resolver answers nothing, so a path that skipped the proxy
// could not resolve a host either.
func chromeLaunchArgs(profileDir, proxyAddr string) []string {
	return []string{
		"--headless=new",
		"--user-data-dir=" + profileDir,
		"--remote-debugging-pipe",
		"--proxy-server=http://" + proxyAddr,
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-sync",
		"--disable-background-networking",
		"--disable-popup-blocking",
		"--incognito",
		"about:blank",
	}
}

// chromeTempBase is where Chrome's private TMPDIR is created. Chrome binds its
// singleton socket at $TMPDIR/com.google.Chrome.XXXXXX/SingletonSocket and a
// unix socket path must fit sun_path (104 bytes on macOS, 108 on Linux), which
// a TMPDIR under a deep project state dir does not; neither does a deep system
// temp dir, so that falls back to /tmp.
func chromeTempBase() string {
	base := os.TempDir()
	if len(base+"/kchrome-0000000000/com.google.Chrome.XXXXXX/SingletonSocket") >= 104 {
		return "/tmp"
	}
	return base
}

func browserChildEnv(tmpDir string) []string {
	base := config.MinimalChildEnv()
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "TMPDIR=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "TMPDIR="+tmpDir)
	return out
}

// chromeExitDetail adds Chrome's last output to a startup failure caused by
// Chrome exiting (a closed pipe), so a bad binary or flag is diagnosable.
func chromeExitDetail(proc *procgroup.Background, cause error) error {
	select {
	case <-proc.Done():
	case <-time.After(250 * time.Millisecond):
		return cause
	}
	tail, _ := proc.Tail(512)
	if detail := ui.ClipOneLine(string(tail), 200); detail != "" {
		return fmt.Errorf("headless chrome exited during startup: %s: %w", detail, cause)
	}
	return fmt.Errorf("headless chrome exited during startup: %w", cause)
}

func (m *Manager) initializeCDPSession(ctx context.Context, cdp *cdpClient) (targetID, sessionID string, err error) {
	// 1. Deny downloads browser-wide immediately upon connection.
	if err := cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
		"behavior": "deny",
	}, nil); err != nil {
		return "", "", fmt.Errorf("deny browser downloads: %w", err)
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
	var browserCtxID string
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
			return "", "", fmt.Errorf("create page target: %w", err)
		}
		targetID = createResp.TargetID
	}
	if browserCtxID != "" {
		_ = cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
			"behavior":         "deny",
			"browserContextId": browserCtxID,
		}, nil)
	}

	var attachResp struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &attachResp); err != nil || attachResp.SessionID == "" {
		return "", "", fmt.Errorf("attach to page target: %w", err)
	}
	sessionID = attachResp.SessionID

	// 3. Enable required inspection and request-interception domains before any navigation.
	for _, method := range []string{
		"Page.enable",
		"Runtime.enable",
		"Log.enable",
		"Network.enable",
		"DOM.enable",
		"Accessibility.enable",
	} {
		if err := cdp.Call(ctx, sessionID, method, nil, nil); err != nil {
			return "", "", err
		}
	}
	_ = cdp.Call(ctx, sessionID, "Page.setInterceptFileChooserDialog", map[string]any{"enabled": true}, nil)

	if err := cdp.Call(ctx, sessionID, "Fetch.enable", map[string]any{
		"patterns": []map[string]any{
			{"urlPattern": "*"},
		},
	}, nil); err != nil {
		return "", "", fmt.Errorf("enable Fetch request interceptor: %w", err)
	}

	// Best-effort auto-attach so unexpected popup windows are closed immediately.
	_ = cdp.Call(ctx, "", "Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, nil)

	return targetID, sessionID, nil
}

func (m *Manager) handleCDPEvent(connCtx context.Context, ev cdpEvent) {
	switch ev.Method {
	case "Fetch.requestPaused":
		op := m.getOp()
		if op != nil {
			op.fetches.add()
		}
		go func() {
			defer crash.Recover()
			if op != nil {
				defer op.fetches.done()
			}
			select {
			case m.fetchSem <- struct{}{}:
				defer func() { <-m.fetchSem }()
			case <-connCtx.Done():
				return
			}
			m.handleFetchPaused(connCtx, op, ev)
		}()

	case "Page.loadEventFired":
		m.notifyLoad()

	case "Page.frameNavigated":
		var p struct {
			Frame struct {
				ParentID string `json:"parentId"`
				URL      string `json:"url"`
			} `json:"frame"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.Frame.ParentID == "" && p.Frame.URL != "" {
			m.stateMu.Lock()
			m.currentURL = p.Frame.URL
			m.stateMu.Unlock()
		}

	case "Target.attachedToTarget":
		var p struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
			m.stateMu.Lock()
			mainTarget := m.targetID
			cdp := m.cdp
			m.stateMu.Unlock()
			if mainTarget != "" && p.TargetInfo.TargetID != "" && p.TargetInfo.TargetID != mainTarget && cdp != nil {
				go func(tid string) {
					defer crash.Recover()
					cCtx, cancel := context.WithTimeout(connCtx, 2*time.Second)
					defer cancel()
					_ = cdp.Call(cCtx, "", "Target.closeTarget", map[string]any{"targetId": tid}, nil)
				}(p.TargetInfo.TargetID)
			}
		}

	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Type        string          `json:"type"`
				Value       json.RawMessage `json:"value"`
				Description string          `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				if len(a.Value) > 0 {
					var s string
					if json.Unmarshal(a.Value, &s) == nil {
						parts = append(parts, s)
						continue
					}
					parts = append(parts, string(a.Value))
				} else if a.Description != "" {
					parts = append(parts, a.Description)
				}
			}
			lvl := p.Type
			if lvl == "" {
				lvl = "log"
			}
			m.stateMu.Lock()
			m.console.add(fmt.Sprintf("[console.%s] %s", lvl, strings.Join(parts, " ")))
			m.stateMu.Unlock()
		}

	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
				Exception  struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			desc := p.ExceptionDetails.Exception.Description
			if desc == "" {
				desc = p.ExceptionDetails.Text
			}
			loc := httpclient.RedactURL(p.ExceptionDetails.URL)
			if loc != "" {
				desc += fmt.Sprintf(" (%s:%d)", loc, p.ExceptionDetails.LineNumber+1)
			}
			m.stateMu.Lock()
			m.console.add("[exception] " + desc)
			m.stateMu.Unlock()
		}

	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Level string `json:"level"`
				Text  string `json:"text"`
				URL   string `json:"url"`
			} `json:"entry"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && strings.TrimSpace(p.Entry.Text) != "" {
			msg := p.Entry.Text
			if u := httpclient.RedactURL(p.Entry.URL); u != "" {
				msg += " (" + u + ")"
			}
			lvl := p.Entry.Level
			if lvl == "" {
				lvl = "info"
			}
			m.stateMu.Lock()
			m.console.add(fmt.Sprintf("[log.%s] %s", lvl, msg))
			m.stateMu.Unlock()
		}

	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.RequestID != "" && p.Request.URL != "" {
			safeURL := httpclient.RedactURL(p.Request.URL)
			m.stateMu.Lock()
			if len(m.netURLs) >= maxTrackedNetRequests {
				clear(m.netURLs)
			}
			m.netURLs[p.RequestID] = safeURL
			m.stateMu.Unlock()
		}

	case "Network.loadingFailed":
		var p struct {
			RequestID     string `json:"requestId"`
			ErrorText     string `json:"errorText"`
			BlockedReason string `json:"blockedReason"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			m.stateMu.Lock()
			reqURL := m.netURLs[p.RequestID]
			delete(m.netURLs, p.RequestID)
			reason := p.ErrorText
			if p.BlockedReason != "" {
				reason += " (" + p.BlockedReason + ")"
			}
			if reqURL != "" {
				m.console.add(fmt.Sprintf("[network failed] %s: %s", reqURL, reason))
			} else if reason != "" {
				m.console.add("[network failed] " + reason)
			}
			m.stateMu.Unlock()
		}

	case "Network.responseReceived":
		var p struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL             string `json:"url"`
				Status          int    `json:"status"`
				RemoteIPAddress string `json:"remoteIPAddress"`
			} `json:"response"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			safeURL := httpclient.RedactURL(p.Response.URL)
			m.stateMu.Lock()
			delete(m.netURLs, p.RequestID)
			if p.Response.Status >= 400 {
				m.console.add(fmt.Sprintf("[network HTTP %d] %s", p.Response.Status, safeURL))
			}
			cdp := m.cdp
			sid := m.sessionID
			op := m.activeOp
			m.stateMu.Unlock()

			if !m.checkRemoteIPAllowed(p.Response.RemoteIPAddress) {
				err := fmt.Errorf("%w: remote IP %s is non-public", httpclient.ErrDisallowedAddress, p.Response.RemoteIPAddress)
				op.recordBlocked(err)
				m.stateMu.Lock()
				m.console.add(fmt.Sprintf("[network blocked] %s resolved to non-public IP", safeURL))
				m.stateMu.Unlock()
				if cdp != nil && sid != "" {
					go func() {
						defer crash.Recover()
						rCtx, cancel := context.WithTimeout(connCtx, 2*time.Second)
						defer cancel()
						_ = cdp.Call(rCtx, sid, "Page.navigate", map[string]any{"url": "about:blank"}, nil)
					}()
				}
			}
		}
	}
}

func (m *Manager) handleFetchPaused(connCtx context.Context, op *activeBrowserOp, ev cdpEvent) {
	var paused struct {
		RequestID    string `json:"requestId"`
		ResourceType string `json:"resourceType"`
		Request      struct {
			URL string `json:"url"`
		} `json:"request"`
	}
	if err := json.Unmarshal(ev.Params, &paused); err != nil || paused.RequestID == "" {
		return
	}

	m.stateMu.Lock()
	cdp := m.cdp
	sid := ev.SessionID
	if sid == "" {
		sid = m.sessionID
	}
	m.stateMu.Unlock()
	if cdp == nil {
		return
	}

	failReq := func(cause error) {
		isDoc := paused.ResourceType == "" || strings.EqualFold(paused.ResourceType, "Document")
		if isDoc {
			op.recordBlocked(cause)
		}
		m.stateMu.Lock()
		m.console.add(fmt.Sprintf("[network blocked] %s", httpclient.RedactURL(paused.Request.URL)))
		m.stateMu.Unlock()

		fCtx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = cdp.Call(fCtx, sid, "Fetch.failRequest", map[string]any{
			"requestId":   paused.RequestID,
			"errorReason": "BlockedByClient",
		}, nil)
	}

	continueReq := func() {
		cCtx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = cdp.Call(cCtx, sid, "Fetch.continueRequest", map[string]any{
			"requestId": paused.RequestID,
		}, nil)
	}

	rawURL := strings.TrimSpace(paused.Request.URL)
	if rawURL == "about:blank" || isSafeSubresourceDataURL(rawURL, paused.ResourceType) {
		continueReq()
		return
	}
	if hasForbiddenSchemePrefix(rawURL) {
		failReq(fmt.Errorf("%w: %s", httpclient.ErrDisallowedScheme, httpclient.RedactURL(rawURL)))
		return
	}

	evalCtx := connCtx
	if op != nil && op.ctx != nil && op.ctx.Err() == nil {
		evalCtx = op.ctx
	}
	checkCtx, cancel := context.WithTimeout(evalCtx, 5*time.Second)
	parsedURL, err := m.validateTargetURL(checkCtx, rawURL)
	cancel()
	if err != nil {
		failReq(err)
		return
	}

	domain, dErr := config.NormalizeDomain(parsedURL.Hostname())
	if dErr != nil {
		failReq(&policyDeniedError{reason: dErr.Error()})
		return
	}

	if op != nil {
		op.promptMu.Lock()
		alreadyRejected := op.rejectedDomains[domain]
		var authErr error
		if alreadyRejected {
			authErr = &userRejectedDomainError{domain: domain}
		} else {
			isCross := op.initialDomain == "" || !strings.EqualFold(domain, op.initialDomain)
			authErr = m.authorizeDomain(op.ctx, op.ac, op.toolName, parsedURL, isCross, true, "")
			if authErr != nil {
				if op.rejectedDomains == nil {
					op.rejectedDomains = make(map[string]bool)
				}
				op.rejectedDomains[domain] = true
			}
		}
		op.promptMu.Unlock()
		if authErr != nil {
			failReq(authErr)
			return
		}
		continueReq()
		return
	}

	// Background request outside an active tool invocation: allow only pre-approved domains.
	bgAC := tools.AgentContext{Name: "main", Authorizer: m.opts.Authorizer}
	if authErr := m.authorizeDomain(connCtx, bgAC, "browser", parsedURL, true, false, ""); authErr != nil {
		failReq(authErr)
		return
	}
	continueReq()
}

// Open validates and authorizes rawURL, lazily launches headless Chrome if not
// yet running, navigates, waits for load, and returns the sanitized title and URL.
func (m *Manager) Open(ctx context.Context, ac tools.AgentContext, rawURL string) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_open"); out != nil {
		return *out, nil
	}

	parsedURL, err := m.validateTargetURL(ctx, rawURL)
	if err != nil {
		if out, abortErr, ok := classifyBrowserPolicyError("browser_open", err, ctx); ok {
			return out, abortErr
		}
		return tools.CallOutput{
			Content: "browser_open blocked: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "blocked",
			IsError: true,
		}, nil
	}

	if err := m.authorizeDomain(ctx, ac, "browser_open", parsedURL, false, true, tools.HookForceAskFromContext(ctx)); err != nil {
		if out, abortErr, ok := classifyBrowserPolicyError("browser_open", err, ctx); ok {
			return out, abortErr
		}
		return tools.CallOutput{
			Content: "browser_open denied: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "denied",
			IsError: true,
		}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	log := logging.FromContext(ctx)
	safeInputURL := httpclient.RedactURL(parsedURL.String())
	log.Debug("browser_open start", zap.String("url", safeInputURL), zap.String("agent", ac.Name))

	cdp, sid, err := m.ensureStarted(ctx)
	if err != nil {
		safeErr := ui.ClipOneLine(err.Error(), 220)
		return tools.CallOutput{
			Content: "browser_open failed: " + safeErr,
			Summary: "launch failed",
			IsError: true,
		}, nil
	}

	initialDom, _ := config.NormalizeDomain(parsedURL.Hostname())
	op := &activeBrowserOp{
		ctx:             ctx,
		ac:              ac,
		toolName:        "browser_open",
		initialDomain:   initialDom,
		rejectedDomains: make(map[string]bool),
	}
	m.stateMu.Lock()
	m.refs = nil
	m.activeOp = op
	m.stateMu.Unlock()
	defer func() {
		op.fetches.wait()
		m.setOp(nil)
	}()

	loadCh := m.subscribeLoad()
	navCtx, cancel := context.WithTimeout(ctx, m.opts.LoadTimeout)
	defer cancel()

	var navResp struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	err = cdp.Call(navCtx, sid, "Page.navigate", map[string]any{
		"url": parsedURL.String(),
	}, &navResp)
	op.fetches.wait()

	if blocked := op.takeBlocked(); blocked != nil {
		if out, abortErr, ok := classifyBrowserPolicyError("browser_open", blocked, ctx); ok {
			return out, abortErr
		}
		return tools.CallOutput{
			Content: "browser_open blocked: " + ui.ClipOneLine(blocked.Error(), 220),
			Summary: "blocked",
			IsError: true,
		}, nil
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_open failed: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "navigate failed",
			IsError: true,
		}, nil
	}
	if strings.TrimSpace(navResp.ErrorText) != "" {
		return tools.CallOutput{
			Content: "browser_open failed: " + ui.ClipOneLine(navResp.ErrorText, 220),
			Summary: "navigate failed",
			IsError: true,
		}, nil
	}

	select {
	case <-loadCh:
	case <-navCtx.Done():
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		// Bounded load timeout elapsed: proceed to inspect committed page if valid.
	}

	title, finalURL, verifyOut := m.verifyCommittedPage(navCtx, ac, cdp, sid, "browser_open")
	if verifyOut != nil {
		return *verifyOut, nil
	}
	if finalURL == "" || finalURL == "about:blank" {
		finalURL = parsedURL.String()
	}

	safeTitle := ui.ClipOneLine(title, 200)
	if safeTitle == "" {
		safeTitle = "(untitled)"
	}

	return tools.CallOutput{
		Content: "Opened the page; use browser_snapshot to inspect interactive elements.\n" + untrustedPageBlock(finalURL, title, ""),
		Summary: safeTitle,
	}, nil
}

// Snapshot captures the live Accessibility tree with deterministic e1..eN refs.
func (m *Manager) Snapshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_snapshot"); out != nil {
		return *out, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, sid, ok := m.activeSession()
	if !ok {
		return tools.CallOutput{
			Content: "browser_snapshot: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	title, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, sid, "browser_snapshot")
	if verifyOut != nil {
		return *verifyOut, nil
	}

	var axResp struct {
		Nodes []axNode `json:"nodes"`
	}
	if err := cdp.Call(callCtx, sid, "Accessibility.getFullAXTree", nil, &axResp); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_snapshot failed: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "snapshot failed",
			IsError: true,
		}, nil
	}

	formatted, refs, count := formatAXSnapshot(curURL, title, axResp.Nodes)
	m.stateMu.Lock()
	m.refs = refs
	m.stateMu.Unlock()

	return tools.CallOutput{
		Content: formatted,
		Summary: fmt.Sprintf("%d nodes · %d refs", count, len(refs)),
	}, nil
}

// Click resolves ref from the latest snapshot, verifies any link/form target
// against URL/SSRF/domain policy, and dispatches a click.
func (m *Manager) Click(ctx context.Context, ac tools.AgentContext, rawRef string) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_click"); out != nil {
		return *out, nil
	}

	ref := normalizeRef(rawRef)
	if ref == "" {
		return tools.CallOutput{Content: "browser_click: ref is required", Summary: "missing ref", IsError: true}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, sid, ok := m.activeSession()
	if !ok {
		return tools.CallOutput{
			Content: "browser_click: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}

	target, found := m.lookupRef(ref)
	if !found {
		return tools.CallOutput{
			Content: fmt.Sprintf("browser_click: unknown element ref %q; run browser_snapshot to refresh refs", ui.ClipOneLine(ref, 32)),
			Summary: "unknown ref",
			IsError: true,
		}, nil
	}
	backendID := target.backendNodeID

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	_, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, sid, "browser_click")
	if verifyOut != nil {
		return *verifyOut, nil
	}

	initialDom := ""
	if u, err := url.Parse(curURL); err == nil && u.Hostname() != "" {
		initialDom, _ = config.NormalizeDomain(u.Hostname())
	}

	objID, candidateHrefs := m.inspectElementTargets(callCtx, cdp, sid, backendID, target.axURL)
	// A PreToolUse "ask" joins the first link target's domain dialog; once
	// that dialog is answered the hook's ask is too.
	hookAsk := tools.HookForceAskFromContext(ctx)
	for _, targetHref := range candidateHrefs {
		if targetHref == "" || strings.HasPrefix(targetHref, "#") {
			continue
		}
		if hasForbiddenSchemePrefix(targetHref) {
			return tools.CallOutput{
				Content: "browser_click blocked: disallowed link or form scheme",
				Summary: "blocked",
				IsError: true,
			}, nil
		}
		resolvedHref := resolveRelativeTarget(curURL, targetHref)
		if resolvedHref == "" {
			continue
		}
		parsedTarget, vErr := m.validateTargetURL(callCtx, resolvedHref)
		if vErr != nil {
			if out, abortErr, handled := classifyBrowserPolicyError("browser_click", vErr, ctx); handled {
				return out, abortErr
			}
			return tools.CallOutput{
				Content: "browser_click blocked: " + ui.ClipOneLine(vErr.Error(), 220),
				Summary: "blocked",
				IsError: true,
			}, nil
		}
		targetDom, _ := config.NormalizeDomain(parsedTarget.Hostname())
		isCross := initialDom == "" || !strings.EqualFold(targetDom, initialDom)
		if authErr := m.authorizeDomain(ctx, ac, "browser_click", parsedTarget, isCross, true, hookAsk); authErr != nil {
			if out, abortErr, handled := classifyBrowserPolicyError("browser_click", authErr, ctx); handled {
				return out, abortErr
			}
			return tools.CallOutput{
				Content: "browser_click denied: " + ui.ClipOneLine(authErr.Error(), 200),
				Summary: "denied",
				IsError: true,
			}, nil
		}
		hookAsk = ""
	}
	if hookAsk != "" {
		confirmer, _ := m.opts.Approver.(tools.HookAskConfirmer)
		var notify func(string)
		if m.opts.NotifyApproval != nil {
			notify = func(msg string) { m.opts.NotifyApproval(ctx, msg) }
		}
		if out, err := tools.ConfirmHookAsk(ctx, confirmer, notify, "browser_click", "browser_click "+ref, hookAsk); err != nil || out != nil {
			if err != nil {
				return tools.CallOutput{}, err
			}
			return *out, nil
		}
	}

	op := &activeBrowserOp{
		ctx:             ctx,
		ac:              ac,
		toolName:        "browser_click",
		initialDomain:   initialDom,
		rejectedDomains: make(map[string]bool),
	}
	m.setOp(op)
	defer func() {
		op.fetches.wait()
		m.setOp(nil)
	}()

	_ = cdp.Call(callCtx, sid, "DOM.scrollIntoViewIfNeeded", map[string]any{"backendNodeId": backendID}, nil)

	clicked, clickErr := m.dispatchMouseClick(callCtx, cdp, sid, backendID)
	if !clicked && objID != "" {
		clickErr = cdp.Call(callCtx, sid, "Runtime.callFunctionOn", map[string]any{
			"objectId":            objID,
			"functionDeclaration": `function() { if (typeof this.click === "function") { this.click(); } }`,
			"returnByValue":       true,
		}, nil)
		clicked = clickErr == nil
	}
	if !clicked {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		msg := "element is not clickable"
		if clickErr != nil {
			msg = ui.ClipOneLine(clickErr.Error(), 200)
		}
		return tools.CallOutput{
			Content: "browser_click failed: " + msg,
			Summary: "click failed",
			IsError: true,
		}, nil
	}

	// Give triggered asynchronous fetches or navigations a brief moment to start
	// and wait for any paused Fetch checks to complete.
	select {
	case <-time.After(40 * time.Millisecond):
	case <-ctx.Done():
		return tools.CallOutput{}, ctx.Err()
	}
	op.fetches.wait()

	if blocked := op.takeBlocked(); blocked != nil {
		if out, abortErr, ok := classifyBrowserPolicyError("browser_click", blocked, ctx); ok {
			return out, abortErr
		}
		return tools.CallOutput{
			Content: "browser_click blocked: " + ui.ClipOneLine(blocked.Error(), 220),
			Summary: "blocked",
			IsError: true,
		}, nil
	}

	title, afterURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, sid, "browser_click")
	if verifyOut != nil {
		return *verifyOut, nil
	}
	return tools.CallOutput{
		Content: fmt.Sprintf("Clicked [%s]; the page is now:\n%s", ref, untrustedPageBlock(afterURL, title, "")),
		Summary: "clicked " + ref,
	}, nil
}

// Type focuses ref, inserts text without logging it to kode.log, and optionally
// presses Enter when submit is true.
func (m *Manager) Type(ctx context.Context, ac tools.AgentContext, rawRef, text string, submit bool) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_type"); out != nil {
		return *out, nil
	}

	ref := normalizeRef(rawRef)
	if ref == "" {
		return tools.CallOutput{Content: "browser_type: ref is required", Summary: "missing ref", IsError: true}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, sid, ok := m.activeSession()
	if !ok {
		return tools.CallOutput{
			Content: "browser_type: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}

	target, found := m.lookupRef(ref)
	if !found {
		return tools.CallOutput{
			Content: fmt.Sprintf("browser_type: unknown element ref %q; run browser_snapshot to refresh refs", ui.ClipOneLine(ref, 32)),
			Summary: "unknown ref",
			IsError: true,
		}, nil
	}
	backendID := target.backendNodeID

	// Never log text to kode.log.
	logging.FromContext(ctx).Debug("browser_type",
		zap.String("ref", ref),
		zap.Int("runes", utf8.RuneCountInString(text)),
		zap.Bool("submit", submit),
	)

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	_, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, sid, "browser_type")
	if verifyOut != nil {
		return *verifyOut, nil
	}

	initialDom := ""
	if u, err := url.Parse(curURL); err == nil && u.Hostname() != "" {
		initialDom, _ = config.NormalizeDomain(u.Hostname())
	}

	op := &activeBrowserOp{
		ctx:             ctx,
		ac:              ac,
		toolName:        "browser_type",
		initialDomain:   initialDom,
		rejectedDomains: make(map[string]bool),
	}
	m.setOp(op)
	defer func() {
		op.fetches.wait()
		m.setOp(nil)
	}()

	_ = cdp.Call(callCtx, sid, "DOM.scrollIntoViewIfNeeded", map[string]any{"backendNodeId": backendID}, nil)
	focusErr := cdp.Call(callCtx, sid, "DOM.focus", map[string]any{"backendNodeId": backendID}, nil)

	var resolveResp struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if rErr := cdp.Call(callCtx, sid, "DOM.resolveNode", map[string]any{"backendNodeId": backendID}, &resolveResp); rErr == nil && resolveResp.Object.ObjectID != "" {
		jsErr := cdp.Call(callCtx, sid, "Runtime.callFunctionOn", map[string]any{
			"objectId":            resolveResp.Object.ObjectID,
			"functionDeclaration": `function() { if (typeof this.focus === "function") { this.focus(); } if ("value" in this && typeof this.select === "function") { this.select(); } }`,
			"returnByValue":       true,
		}, nil)
		if focusErr != nil && jsErr == nil {
			focusErr = nil
		}
	}
	if focusErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_type failed to focus element: " + ui.ClipOneLine(focusErr.Error(), 200),
			Summary: "focus failed",
			IsError: true,
		}, nil
	}

	if err := cdp.Call(callCtx, sid, "Input.insertText", map[string]any{"text": text}, nil); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_type failed: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "type failed",
			IsError: true,
		}, nil
	}

	if submit {
		for _, evType := range []string{"keyDown", "keyUp"} {
			params := map[string]any{
				"type":                  evType,
				"key":                   "Enter",
				"code":                  "Enter",
				"windowsVirtualKeyCode": 13,
				"nativeVirtualKeyCode":  13,
			}
			if evType == "keyDown" {
				params["text"] = "\r"
				params["unmodifiedText"] = "\r"
			}
			_ = cdp.Call(callCtx, sid, "Input.dispatchKeyEvent", params, nil)
		}
		select {
		case <-time.After(40 * time.Millisecond):
		case <-ctx.Done():
			return tools.CallOutput{}, ctx.Err()
		}
		op.fetches.wait()
		if blocked := op.takeBlocked(); blocked != nil {
			if out, abortErr, ok := classifyBrowserPolicyError("browser_type", blocked, ctx); ok {
				return out, abortErr
			}
			return tools.CallOutput{
				Content: "browser_type submit blocked: " + ui.ClipOneLine(blocked.Error(), 220),
				Summary: "blocked",
				IsError: true,
			}, nil
		}
	}

	runes := utf8.RuneCountInString(text)
	action := fmt.Sprintf("Typed %d characters into [%s]", runes, ref)
	sum := fmt.Sprintf("typed %d chars into %s", runes, ref)
	if submit {
		action += " and pressed Enter"
		sum += " + Enter"
	}
	return tools.CallOutput{
		Content: action,
		Summary: sum,
	}, nil
}

// Screenshot captures a PNG screenshot and stores it strictly in the project's
// 0600/0700 artifact.Store via ImportMedia.
func (m *Manager) Screenshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_screenshot"); out != nil {
		return *out, nil
	}
	if m.opts.Artifacts == nil {
		return tools.CallOutput{
			Content: "browser_screenshot: artifact store is not configured",
			Summary: "no artifact store",
			IsError: true,
		}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, sid, ok := m.activeSession()
	if !ok {
		return tools.CallOutput{
			Content: "browser_screenshot: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	if _, _, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, sid, "browser_screenshot"); verifyOut != nil {
		return *verifyOut, nil
	}

	var shotResp struct {
		Data string `json:"data"`
	}
	if err := cdp.Call(callCtx, sid, "Page.captureScreenshot", map[string]any{
		"format": "png",
	}, &shotResp); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_screenshot failed: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "screenshot failed",
			IsError: true,
		}, nil
	}
	if shotResp.Data == "" {
		return tools.CallOutput{
			Content: "browser_screenshot failed: empty screenshot payload",
			Summary: "empty screenshot",
			IsError: true,
		}, nil
	}
	if len(shotResp.Data) > maxScreenshotB64Bytes {
		return tools.CallOutput{
			Content: "browser_screenshot failed: screenshot exceeds size limit",
			Summary: "too large",
			IsError: true,
		}, nil
	}

	pngBytes, err := base64.StdEncoding.DecodeString(shotResp.Data)
	if err != nil || !bytes.HasPrefix(pngBytes, pngMagic) {
		return tools.CallOutput{
			Content: "browser_screenshot failed: invalid PNG data from browser",
			Summary: "invalid png",
			IsError: true,
		}, nil
	}

	meta, err := m.opts.Artifacts.ImportMedia("browser-screenshot.png", bytes.NewReader(pngBytes))
	if err != nil {
		return tools.CallOutput{
			Content: "browser_screenshot: save media artifact: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "save failed",
			IsError: true,
		}, nil
	}

	mediaPath, err := m.opts.Artifacts.MediaPath(meta.ID)
	if err != nil {
		return tools.CallOutput{
			Content: "browser_screenshot: resolve media artifact: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "save failed",
			IsError: true,
		}, nil
	}
	_ = os.Chmod(filepath.Dir(mediaPath), 0o700)
	_ = os.Chmod(mediaPath, 0o600)

	return tools.CallOutput{
		Content: fmt.Sprintf("Saved browser screenshot as media artifact %q (id: %s, %d bytes); inspect via /artifacts.",
			ui.ClipOneLine(meta.Name, 80), ui.ClipOneLine(meta.ID, 40), meta.Size),
		Summary: fmt.Sprintf("artifact %s · %d KB", ui.ClipOneLine(meta.ID, 24), (meta.Size+1023)/1024),
	}, nil
}

// Console returns the bounded ring buffer of console messages, JS exceptions,
// and failed network requests wrapped in <untrusted_browser_console>.
func (m *Manager) Console(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_console"); out != nil {
		return *out, nil
	}

	m.stateMu.Lock()
	lines := m.console.snapshot()
	m.stateMu.Unlock()

	return tools.CallOutput{
		Content: formatConsoleBlock(lines),
		Summary: fmt.Sprintf("%d entries", len(lines)),
	}, nil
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

func (m *Manager) activeSession() (*cdpClient, string, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.cdp == nil || m.proc == nil || !m.proc.State().Running || m.sessionID == "" {
		return nil, "", false
	}
	return m.cdp, m.sessionID, true
}

func (m *Manager) lookupRef(ref string) (elementTarget, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.refs == nil {
		return elementTarget{}, false
	}
	t, ok := m.refs[ref]
	return t, ok
}

func normalizeRef(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	s = strings.TrimSpace(s)
	if len(s) < 2 || (s[0] != 'e' && s[0] != 'E') {
		return ""
	}
	num, err := strconv.Atoi(s[1:])
	if err != nil || num <= 0 {
		return ""
	}
	return "e" + strconv.Itoa(num)
}

func resolveRelativeTarget(baseURL, href string) string {
	trimmed := strings.TrimSpace(href)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if u.IsAbs() {
		return u.String()
	}
	base, bErr := url.Parse(baseURL)
	if bErr != nil || !base.IsAbs() {
		return trimmed
	}
	return base.ResolveReference(u).String()
}

func (m *Manager) inspectElementTargets(ctx context.Context, cdp *cdpClient, sid string, backendID int64, axURL string) (objectID string, hrefs []string) {
	addHref := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" && !slices.Contains(hrefs, v) {
			hrefs = append(hrefs, v)
		}
	}
	addHref(axURL)

	var descResp struct {
		Node struct {
			Attributes []string `json:"attributes"`
		} `json:"node"`
	}
	if err := cdp.Call(ctx, sid, "DOM.describeNode", map[string]any{
		"backendNodeId": backendID,
	}, &descResp); err == nil {
		attrs := descResp.Node.Attributes
		for i := 0; i+1 < len(attrs); i += 2 {
			switch strings.ToLower(attrs[i]) {
			case "href", "action", "formaction":
				addHref(attrs[i+1])
			}
		}
	}

	var resolveResp struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := cdp.Call(ctx, sid, "DOM.resolveNode", map[string]any{
		"backendNodeId": backendID,
	}, &resolveResp); err != nil || resolveResp.Object.ObjectID == "" {
		return "", hrefs
	}
	objectID = resolveResp.Object.ObjectID

	var evalResp struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	const jsInspectHref = `function() {
  const el = this && this.nodeType === 1 ? this : (this && this.parentElement ? this.parentElement : null);
  if (!el || typeof el.closest !== "function") return "";
  const link = el.closest("a[href], area[href]");
  if (link) {
    const raw = (link.getAttribute("href") || "").trim();
    if (/^(javascript|vbscript|data|file|chrome|chrome-extension|devtools|view-source|ftp|blob):/i.test(raw)) {
      return raw;
    }
    return link.href || raw;
  }
  const form = el.closest("form[action]");
  if (form) {
    const raw = (form.getAttribute("action") || "").trim();
    if (/^(javascript|vbscript|data|file|chrome|chrome-extension|devtools|view-source|ftp|blob):/i.test(raw)) {
      return raw;
    }
    return form.action || raw;
  }
  return "";
}`
	if err := cdp.Call(ctx, sid, "Runtime.callFunctionOn", map[string]any{
		"objectId":            objectID,
		"functionDeclaration": jsInspectHref,
		"returnByValue":       true,
	}, &evalResp); err == nil {
		addHref(evalResp.Result.Value)
	}
	return objectID, hrefs
}

func (m *Manager) dispatchMouseClick(ctx context.Context, cdp *cdpClient, sid string, backendID int64) (bool, error) {
	var boxResp struct {
		Model struct {
			Border []float64 `json:"border"`
		} `json:"model"`
	}
	if err := cdp.Call(ctx, sid, "DOM.getBoxModel", map[string]any{
		"backendNodeId": backendID,
	}, &boxResp); err != nil {
		return false, err
	}
	b := boxResp.Model.Border
	if len(b) < 8 {
		return false, errors.New("empty box model")
	}
	minX := slices.Min([]float64{b[0], b[2], b[4], b[6]})
	maxX := slices.Max([]float64{b[0], b[2], b[4], b[6]})
	minY := slices.Min([]float64{b[1], b[3], b[5], b[7]})
	maxY := slices.Max([]float64{b[1], b[3], b[5], b[7]})
	if maxX <= minX || maxY <= minY {
		return false, errors.New("zero-area element")
	}
	cx := (b[0] + b[2] + b[4] + b[6]) / 4.0
	cy := (b[1] + b[3] + b[5] + b[7]) / 4.0

	events := []map[string]any{
		{"type": "mouseMoved", "x": cx, "y": cy},
		{"type": "mousePressed", "x": cx, "y": cy, "button": "left", "clickCount": 1},
		{"type": "mouseReleased", "x": cx, "y": cy, "button": "left", "clickCount": 1},
	}
	for _, ev := range events {
		if err := cdp.Call(ctx, sid, "Input.dispatchMouseEvent", ev, nil); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (m *Manager) verifyCommittedPage(
	ctx context.Context,
	ac tools.AgentContext,
	cdp *cdpClient,
	sid string,
	toolName string,
) (title, pageURL string, denied *tools.CallOutput) {
	var treeResp struct {
		FrameTree struct {
			Frame struct {
				URL string `json:"url"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := cdp.Call(ctx, sid, "Page.getFrameTree", nil, &treeResp); err == nil {
		pageURL = strings.TrimSpace(treeResp.FrameTree.Frame.URL)
	}

	var evalResp struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := cdp.Call(ctx, sid, "Runtime.evaluate", map[string]any{
		"expression":    `JSON.stringify({title: String(document.title || ""), url: String(location.href || "")})`,
		"returnByValue": true,
	}, &evalResp); err == nil && evalResp.Result.Value != "" {
		var meta struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		}
		if json.Unmarshal([]byte(evalResp.Result.Value), &meta) == nil {
			title = meta.Title
			if pageURL == "" {
				pageURL = strings.TrimSpace(meta.URL)
			}
		}
	}

	if pageURL == "" || pageURL == "about:blank" {
		return title, pageURL, nil
	}

	// Verify the active committed frame URL never escaped scheme/IP/domain policy.
	parsed, err := m.validateTargetURL(ctx, pageURL)
	if err == nil {
		err = m.authorizeDomain(ctx, ac, toolName, parsed, false, false, "")
	}
	if err != nil {
		_ = cdp.Call(ctx, sid, "Page.navigate", map[string]any{"url": "about:blank"}, nil)
		m.stateMu.Lock()
		m.currentURL = "about:blank"
		m.refs = nil
		m.stateMu.Unlock()
		return "", "", &tools.CallOutput{
			Content: toolName + " blocked: committed page URL is not permitted (" + ui.ClipOneLine(err.Error(), 180) + ")",
			Summary: "blocked",
			IsError: true,
		}
	}

	m.stateMu.Lock()
	m.currentURL = pageURL
	m.stateMu.Unlock()
	return title, pageURL, nil
}
