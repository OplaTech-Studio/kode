package browser

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"go.uber.org/zap"
)

// Clicking and typing.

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

	cdp, t, ok := m.activeTab()
	if !ok {
		return tools.CallOutput{
			Content: "browser_click: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}
	sid := t.sessionID

	target, found := m.lookupRef(t, ref)
	if !found {
		return tools.CallOutput{
			Content: fmt.Sprintf("browser_click: unknown element ref %q; run browser_snapshot to refresh refs", ui.ClipOneLine(ref, 32)),
			Summary: "unknown ref",
			IsError: true,
		}, nil
	}
	backendID := target.backendNodeID

	ctx, callCtx, cancel := withBudget(ctx, m.opts.CallTimeout)
	defer cancel()

	_, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, t, "browser_click")
	if verifyOut != nil {
		return *verifyOut, ctx.Err()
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
		if out, err := m.confirmHookAsk(ctx, ref, hookAsk); err != nil || out != nil {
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

	sent, clickErr := m.sendClick(callCtx, cdp, sid, backendID, objID)
	if !sent {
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
		out, err := blockedResult(ctx, "browser_click", "browser_click blocked", blocked)
		return afterClick(ref, out), err
	}

	title, afterURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, t, "browser_click")
	if verifyOut != nil {
		if verifyOut.Summary == pageNotResponding {
			return unansweredClick(ref, op.note()), ctx.Err()
		}
		return *verifyOut, ctx.Err()
	}
	return tools.CallOutput{
		Content: fmt.Sprintf("Clicked [%s]%s; the page is now:\n%s", ref, op.note(), untrustedPageBlock(afterURL, title, "")),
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

	cdp, t, ok := m.activeTab()
	if !ok {
		return tools.CallOutput{
			Content: "browser_type: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}
	sid := t.sessionID

	target, found := m.lookupRef(t, ref)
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

	ctx, callCtx, cancel := withBudget(ctx, m.opts.CallTimeout)
	defer cancel()

	_, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, t, "browser_type")
	if verifyOut != nil {
		return *verifyOut, ctx.Err()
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
			out, err := blockedResult(ctx, "browser_type", "browser_type submit blocked", blocked)
			return afterClick(ref, out), err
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
		Content: action + op.note(),
		Summary: sum,
	}, nil
}

func (m *Manager) lookupRef(t *tab, ref string) (elementTarget, bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	target, ok := t.refs[ref]
	return target, ok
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
