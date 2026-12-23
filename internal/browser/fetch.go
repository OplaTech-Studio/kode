package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Deciding about each request a page makes.

func (m *Manager) handleFetchPaused(connCtx context.Context, op *activeBrowserOp, ev cdpEvent) {
	var paused pausedRequest
	if err := json.Unmarshal(ev.Params, &paused); err != nil || paused.RequestID == "" {
		return
	}

	t := m.lockTab(ev.SessionID)
	if t == nil {
		return
	}
	cdp, sid := m.cdp, t.sessionID
	// Chrome gives a page's main frame the ID of its target.
	inFrame := paused.FrameID != "" && paused.FrameID != t.targetID
	m.stateMu.Unlock()

	isDoc := paused.ResourceType == "" || strings.EqualFold(paused.ResourceType, "Document")
	failReq := func(cause error) {
		if isDoc {
			op.recordBlocked(cause, inFrame)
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
		if isDoc && !inFrame {
			m.letThrough(sid, paused.Request.Method)
		}
		cCtx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = cdp.Call(cCtx, sid, "Fetch.continueRequest", map[string]any{
			"requestId": paused.RequestID,
		}, nil)
	}

	evalCtx := liveContext(connCtx, op)
	if paused.answered() {
		m.passOnDocument(evalCtx, cdp, sid, &paused, failReq)
		return
	}

	if err := m.mayRequest(evalCtx, op, &paused); err != nil {
		failReq(err)
		return
	}
	continueReq()
}

// mayRequest applies the policy to a request of a page. One made during a call
// asks the user about an unknown domain; one the page makes on its own may only
// go to a domain that needs no asking.
func (m *Manager) mayRequest(ctx context.Context, op *activeBrowserOp, paused *pausedRequest) error {
	rawURL := strings.TrimSpace(paused.Request.URL)
	if rawURL == "about:blank" || isSafeSubresourceDataURL(rawURL, paused.ResourceType) {
		return nil
	}
	if hasForbiddenSchemePrefix(rawURL) {
		return fmt.Errorf("%w: %s", httpclient.ErrDisallowedScheme, httpclient.RedactURL(rawURL))
	}

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	parsedURL, err := m.validateTargetURL(checkCtx, rawURL)
	cancel()
	if err != nil {
		return err
	}
	domain, err := config.NormalizeDomain(parsedURL.Hostname())
	if err != nil {
		return &policyDeniedError{reason: err.Error()}
	}
	if op == nil {
		bgAC := tools.AgentContext{Name: "main", Authorizer: m.opts.Authorizer}
		return m.authorizeDomain(ctx, bgAC, "browser", parsedURL, true, false, "")
	}

	op.promptMu.Lock()
	defer op.promptMu.Unlock()
	if op.rejectedDomains[domain] {
		return &userRejectedDomainError{domain: domain}
	}
	isCross := op.initialDomain == "" || !strings.EqualFold(domain, op.initialDomain)
	err = m.authorizeDomain(op.ctx, op.ac, op.toolName, parsedURL, isCross, true, "")
	if err != nil {
		op.rejectedDomains[domain] = true
	}
	return err
}
