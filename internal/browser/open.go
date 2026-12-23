package browser

import (
	"context"
	"strings"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Opening a page, and checking the address one is on.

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

	cdp, t, err := m.ensureStarted(ctx)
	if err != nil {
		safeErr := ui.ClipOneLine(err.Error(), 220)
		return tools.CallOutput{
			Content: "browser_open failed: " + safeErr,
			Summary: "launch failed",
			IsError: true,
		}, nil
	}

	initialDom, _ := config.NormalizeDomain(parsedURL.Hostname())
	ctx, navCtx, cancel := withBudget(ctx, m.opts.LoadTimeout)
	defer cancel()
	op := &activeBrowserOp{
		ctx:             ctx,
		ac:              ac,
		toolName:        "browser_open",
		initialDomain:   initialDom,
		rejectedDomains: make(map[string]bool),
	}
	m.stateMu.Lock()
	t.refs = nil
	m.activeOp = op
	t.leaving = false
	m.stateMu.Unlock()
	defer func() {
		op.fetches.wait()
		m.setOp(nil)
	}()

	watch := m.watchLoad(t)
	var navResp struct {
		FrameID   string `json:"frameId"`
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	err = cdp.Call(navCtx, t.sessionID, "Page.navigate", map[string]any{
		"url": parsedURL.String(),
	}, &navResp)
	op.fetches.wait()

	if blocked := op.takeBlocked(); blocked != nil {
		return blockedResult(ctx, "browser_open", "browser_open blocked", blocked)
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

	opened := m.awaitOpened(navCtx, t, watch, navResp.LoaderID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return tools.CallOutput{}, ctxErr
	}

	// navCtx is used up when the load limit ended the wait.
	verifyCtx, cancelVerify := nextLimit(ctx, m.opts.CallTimeout)
	defer cancelVerify()
	title, finalURL, verifyOut := m.verifyCommittedPage(verifyCtx, ac, cdp, t, "browser_open")
	if verifyOut != nil {
		if out, ok := m.openedAndLeaving(ctx, ac, t, op, verifyOut); ok {
			return out, nil
		}
		return *verifyOut, ctx.Err()
	}

	safeTitle := ui.ClipOneLine(title, 200)
	if safeTitle == "" {
		safeTitle = "(untitled)"
	}

	return tools.CallOutput{
		Content: opened + "; use browser_snapshot to inspect interactive elements." + op.note() + "\n" + untrustedPageBlock(finalURL, title, ""),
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
		"expression":    `String(document.title || "")`,
		"returnByValue": true,
	}, &evalResp); err == nil {
		title = evalResp.Result.Value
	}

	if pageURL == "" || pageURL == "about:blank" {
		return title, pageURL, nil
	}

	// Verify the active committed frame URL never escaped scheme/IP/domain policy.
	err := m.checkAddress(ctx, ac, toolName, pageURL)
	if err != nil && ctx.Err() != nil {
		// The time ran out before the check did: that says nothing of the URL.
		return "", "", notResponding(toolName, context.Cause(ctx))
	}
	if err != nil {
		_ = cdp.Call(ctx, t.sessionID, "Page.navigate", map[string]any{"url": "about:blank"}, nil)
		m.stateMu.Lock()
		t.currentURL = "about:blank"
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
