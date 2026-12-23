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
			m.letThrough(sid)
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

	rawURL := strings.TrimSpace(paused.Request.URL)
	if rawURL == "about:blank" || isSafeSubresourceDataURL(rawURL, paused.ResourceType) {
		continueReq()
		return
	}
	if hasForbiddenSchemePrefix(rawURL) {
		failReq(fmt.Errorf("%w: %s", httpclient.ErrDisallowedScheme, httpclient.RedactURL(rawURL)))
		return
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
