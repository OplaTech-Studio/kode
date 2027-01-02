package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Opening a page, and checking the address one is on.

// Open validates and authorizes rawURL, lazily launches headless Chrome if not
// yet running, navigates, waits for load, and returns the sanitized title and
// URL. With beside set, the page that is open stays so in a tab of its own.
func (m *Manager) Open(ctx context.Context, ac tools.AgentContext, rawURL string, beside bool) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_open"); out != nil {
		return *out, nil
	}

	parsedURL, err := m.mayOpen(ctx, ac, "browser_open", rawURL, tools.HookForceAskFromContext(ctx))
	if err != nil {
		m.markNoTab(ac.Name)
		return blockedResult(ctx, "browser_open", "browser_open blocked", err)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	log := logging.FromContext(ctx)
	safeInputURL := httpclient.RedactURL(parsedURL.String())
	log.Debug("browser_open start", zap.String("url", safeInputURL), zap.String("agent", ac.Name))

	cdp, _, err := m.ensureStarted(ctx)
	if err != nil {
		safeErr := ui.ClipOneLine(err.Error(), 220)
		return tools.CallOutput{
			Content: "browser_open failed: " + safeErr,
			Summary: "launch failed",
			IsError: true,
		}, nil
	}

	limited, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()
	m.stateMu.Lock()
	t := m.tabOf(ac)
	if t == nil {
		t = m.unownedBlankTab()
	}
	blank := t != nil && t.currentURL == blankPage
	m.stateMu.Unlock()
	if t == nil || m.isOfAnother(t, ac.Name) {
		return m.openBeside(ctx, ac, "browser_open", cdp, parsedURL)
	}
	m.claimTab(ac.Name, t)
	t = m.turnTo(limited, cdp, ac)
	if blank {
		return m.load(ctx, ac, "browser_open", cdp, t, parsedURL)
	}
	if beside {
		return m.openBeside(ctx, ac, "browser_open", cdp, parsedURL)
	}
	return m.load(ctx, ac, "browser_open", cdp, m.notStuck(limited, cdp, ac.Name, t), parsedURL)
}

// notStuck returns t, or a new tab in its place when its page answers nothing: one that hangs in
// a loop of its own can be left in no other way.
func (m *Manager) notStuck(ctx context.Context, cdp *cdpClient, agent string, t *tab) *tab {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := cdp.Call(probe, t.sessionID, "Runtime.evaluate", map[string]any{"expression": "1"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || m.hasCrashed(t) {
		return t
	}
	fresh, err := m.newTab(ctx, cdp, agent)
	if err != nil {
		return t
	}
	m.worksOn(agent, fresh)
	_ = m.closeTab(ctx, cdp, t, agent)
	return fresh
}

// mayOpen checks an address and asks for its domain if that takes asking.
func (m *Manager) mayOpen(ctx context.Context, ac tools.AgentContext, toolName, rawURL, hookAsk string) (*url.URL, error) {
	address, err := m.validateOpenURL(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if err := m.authorizeDomain(ctx, ac, toolName, address, false, true, hookAsk); err != nil {
		return nil, err
	}
	if key := m.localPort(address.Hostname(), portOf(address)); key != "" {
		m.approve(key)
	}
	return address, nil
}

// openBeside opens a page in a tab of its own, which goes away again when that
// fails. The caller holds opMu.
func (m *Manager) openBeside(ctx context.Context, ac tools.AgentContext, toolName string, cdp *cdpClient, address *url.URL) (tools.CallOutput, error) {
	limited, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()
	t, err := m.newTab(limited, cdp, ac.Name)
	if err != nil {
		m.markNoTab(ac.Name)
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return refusal(toolName+" failed to open a tab: "+ui.ClipOneLine(err.Error(), 220), "no new tab"), nil
	}
	out, err := m.load(ctx, ac, toolName, cdp, t, address)
	if err != nil || out.IsError {
		m.markNoTab(ac.Name)
		dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = m.closeTab(dropCtx, cdp, t, ac.Name)
	}
	return out, err
}

// load goes to an address that was found to be permitted. The caller holds opMu.
func (m *Manager) load(ctx context.Context, ac tools.AgentContext, toolName string, cdp *cdpClient, t *tab, address *url.URL) (tools.CallOutput, error) {
	initialDom, _ := config.NormalizeDomain(address.Hostname())
	ctx, navCtx, cancel := withBudget(ctx, m.opts.LoadTimeout)
	defer cancel()
	op := &activeBrowserOp{
		ctx:             ctx,
		ac:              ac,
		toolName:        toolName,
		initialDomain:   initialDom,
		rejectedDomains: make(map[string]bool),
	}
	m.stateMu.Lock()
	t.refs = nil
	t.op = op
	t.leaving = false
	m.stateMu.Unlock()
	defer func() {
		op.fetches.wait()
		m.setOp(t, nil)
	}()

	watch := m.watchLoad(t)
	var navResp struct {
		FrameID    string `json:"frameId"`
		LoaderID   string `json:"loaderId"`
		ErrorText  string `json:"errorText"`
		IsDownload bool   `json:"isDownload"`
	}
	err := cdp.Call(navCtx, t.sessionID, "Page.navigate", map[string]any{
		"url": address.String(),
	}, &navResp)
	op.fetches.wait()

	if blocked := op.takeBlocked(); blocked != nil {
		return blockedResult(ctx, toolName, toolName+" blocked", blocked)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		why := err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			why = fmt.Sprintf("the server has not answered within %s", m.opts.LoadTimeout)
		}
		return refusal(toolName+" failed: "+ui.ClipOneLine(why, 220), "navigate failed"), nil
	}
	if navResp.IsDownload { // the event for it may come later
		op.download.Store(true)
	}
	if failed := strings.TrimSpace(navResp.ErrorText); failed != "" {
		return refusal(toolName+" failed: "+ui.ClipOneLine(m.notOpened(t, op, address, failed), 220), "navigate failed"), nil
	}

	opened := m.awaitOpened(navCtx, t, watch, navResp.LoaderID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return tools.CallOutput{}, ctxErr
	}

	// navCtx is used up when the load limit ended the wait.
	verifyCtx, cancelVerify := nextLimit(ctx, m.opts.CallTimeout)
	defer cancelVerify()
	title, finalURL, verifyOut := m.verifyCommittedPage(verifyCtx, ac, cdp, t, toolName)
	if verifyOut != nil {
		if out, ok := m.openedAndLeaving(ctx, ac, t, op, verifyOut); ok {
			return out, nil
		}
		return *verifyOut, ctx.Err()
	}

	m.claimTab(ac.Name, t)
	safeTitle := ui.ClipOneLine(title, 200)
	if safeTitle == "" {
		safeTitle = "(untitled)"
	}

	return tools.CallOutput{
		Content: opened + m.badStatus(t) + "; use browser_snapshot to inspect interactive elements." + op.note() + "\n" + untrustedPageBlock(finalURL, title, m.listTabs(ac)),
		Summary: safeTitle,
	}, nil
}

// checkAddress applies the policy to an address a page is on, without asking.
func (m *Manager) checkAddress(ctx context.Context, ac tools.AgentContext, toolName, pageURL string) error {
	parsed, err := m.validateTargetURL(ctx, pageURL)
	if err != nil {
		return err
	}
	return m.authorizeDomain(ctx, ac, toolName, parsed, false, false, "")
}

func (m *Manager) verifyCommittedPage(
	ctx context.Context,
	ac tools.AgentContext,
	cdp *cdpClient,
	t *tab,
	toolName string,
) (title, pageURL string, denied *tools.CallOutput) {
	if m.hasCrashed(t) {
		out := refusal(toolName+": "+errCrashed.Error(), "page crashed")
		return "", "", &out
	}
	var treeResp struct {
		FrameTree struct {
			Frame struct {
				URL string `json:"url"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	// An address that cannot be read cannot be checked against the policy.
	if err := cdp.Call(ctx, t.sessionID, "Page.getFrameTree", nil, &treeResp); err != nil {
		return "", "", notResponding(toolName, err)
	}
	pageURL = strings.TrimSpace(treeResp.FrameTree.Frame.URL)

	var evalResp struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := cdp.Call(ctx, t.sessionID, "Runtime.evaluate", map[string]any{
		"expression":    `String(document.title || "").slice(0, 1000)`,
		"returnByValue": true,
	}, &evalResp); err == nil {
		title = evalResp.Result.Value
	}

	if pageURL == "" || pageURL == blankPage {
		return title, pageURL, nil
	}
	if strings.HasPrefix(pageURL, failedPage) {
		out := refusal(toolName+": the page could not be loaded, and there is none to work on; browser_console says why", pageNotLoaded)
		return "", "", &out
	}

	// Verify the active committed frame URL never escaped scheme/IP/domain policy.
	err := m.checkAddress(ctx, ac, toolName, pageURL)
	if err != nil && ctx.Err() != nil {
		// The time ran out before the check did: that says nothing of the URL.
		return "", "", notResponding(toolName, context.Cause(ctx))
	}
	if err != nil {
		_ = cdp.Call(ctx, t.sessionID, "Page.navigate", map[string]any{"url": blankPage}, nil)
		m.stateMu.Lock()
		t.currentURL = blankPage
		t.refs = nil
		m.stateMu.Unlock()
		return "", "", &tools.CallOutput{
			Content: toolName + " blocked: committed page URL is not permitted (" + ui.ClipOneLine(err.Error(), 180) + ")",
			Summary: "blocked",
			IsError: true,
		}
	}

	m.stateMu.Lock()
	t.currentURL = pageURL
	m.stateMu.Unlock()
	return title, pageURL, nil
}
