package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxDevToolsPortFileBytes = 4 << 10
	maxInlineDataURLBytes    = 256 << 10
)

type promptAbortError struct{ err error }

func (e *promptAbortError) Error() string { return e.err.Error() }
func (e *promptAbortError) Unwrap() error { return e.err }

type userRejectedDomainError struct {
	domain   string
	feedback string
}

func (e *userRejectedDomainError) Error() string {
	return "network access to " + e.domain + " was not approved"
}

type policyDeniedError struct{ reason string }

func (e *policyDeniedError) Error() string { return e.reason }

type approvalRequiredError struct {
	domain string
	reason string
}

func (e *approvalRequiredError) Error() string { return e.reason }

// parseDevToolsActivePort reads <profileDir>/DevToolsActivePort without following
// symlinks and constructs a strictly validated ws://127.0.0.1:<port>/devtools/... URL.
func parseDevToolsActivePort(profileDir string) (string, error) {
	p := filepath.Join(profileDir, "DevToolsActivePort")
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("DevToolsActivePort is not a regular file")
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxDevToolsPortFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxDevToolsPortFileBytes {
		return "", errors.New("DevToolsActivePort exceeds maximum size")
	}

	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return "", errors.New("DevToolsActivePort incomplete")
	}
	portStr := strings.TrimSpace(lines[0])
	wsPath := strings.TrimSpace(lines[1])
	if portStr == "" || wsPath == "" {
		return "", errors.New("DevToolsActivePort incomplete")
	}

	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid DevToolsActivePort port %q", portStr)
	}
	if !strings.HasPrefix(wsPath, "/devtools/") || strings.Contains(wsPath, "://") ||
		strings.ContainsAny(wsPath, " \t\r\n@") {
		return "", errors.New("invalid DevToolsActivePort websocket path")
	}

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath)
	if _, _, err := validateLoopbackWSURL(wsURL); err != nil {
		return "", err
	}
	return wsURL, nil
}

// isSafeSubresourceDataURL permits bounded inline data:image/* or data:font/*
// subresources while rejecting data: on top-level documents, scripts, or HTML.
func isSafeSubresourceDataURL(rawURL, resourceType string) bool {
	if len(rawURL) > maxInlineDataURLBytes {
		return false
	}
	switch resourceType {
	case "Image", "Font":
	default:
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	return strings.HasPrefix(lower, "data:image/") || strings.HasPrefix(lower, "data:font/")
}

func hasForbiddenSchemePrefix(rawURL string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(rawURL))
	for _, pfx := range []string{
		"file:", "chrome:", "chrome-extension:", "devtools:",
		"view-source:", "javascript:", "vbscript:", "ftp:", "data:", "blob:",
		"ws:", "wss:",
	} {
		if strings.HasPrefix(trimmed, pfx) {
			return true
		}
	}
	return false
}

func (m *Manager) validateTargetURL(ctx context.Context, rawURL string) (*url.URL, error) {
	allowPriv := m.opts.Config.Web.AllowPrivate
	return httpclient.ValidateWebTargetURL(ctx, rawURL, allowPriv, allowPriv, m.opts.LookupAddr)
}

func (m *Manager) authorizeDomain(
	ctx context.Context,
	ac tools.AgentContext,
	toolName string,
	target *url.URL,
	isCrossOriginOrRedirect bool,
	interactive bool,
) error {
	if target == nil {
		return &policyDeniedError{reason: "missing target URL"}
	}
	if ac.Authorizer == nil {
		return &policyDeniedError{reason: "permission authorizer is not configured"}
	}
	if ac.Authorizer.Mode() == agent.ModePlan {
		return &policyDeniedError{reason: toolName + " is blocked in plan/read-only mode"}
	}

	domain, err := config.NormalizeDomain(target.Hostname())
	if err != nil {
		return &policyDeniedError{reason: err.Error()}
	}
	dec, reason := ac.Authorizer.EvaluateDomain(domain)
	if dec == agent.DecisionAsk && m.sessionApproved(domain) {
		// One approval covers the page's later requests to the same domain
		// until browser_close, instead of a prompt per subresource.
		dec = agent.DecisionAllow
	}
	if dec == agent.DecisionAllow {
		if askReason := tools.HookForceAskFromContext(ctx); askReason != "" && !isCrossOriginOrRedirect {
			dec = agent.DecisionAsk
			reason = "PreToolUse hook: " + askReason
		}
	}
	switch dec {
	case agent.DecisionAllow:
		return nil
	case agent.DecisionDeny:
		return &policyDeniedError{reason: reason}
	}

	if !interactive {
		return &approvalRequiredError{domain: domain, reason: reason}
	}
	wa, ok := m.opts.Approver.(tools.WebApprover)
	if !ok || wa == nil || !wa.CanAnswer() {
		return &approvalRequiredError{domain: domain, reason: reason}
	}

	if isCrossOriginOrRedirect {
		reason = "cross-domain browser request (" + reason + ")"
	}
	if ac.Authorizer.Mode() == agent.ModeAuto {
		reason = "critical in auto mode: " + reason
	}

	if m.opts.NotifyApproval != nil {
		m.opts.NotifyApproval(ctx, toolName+" requires approval for domain: "+domain)
	}
	res, err := wa.ApproveWeb(ctx, ui.WebPrompt{
		AgentName:        ac.Name,
		IsSubagent:       ac.IsSubagent,
		Tool:             toolName,
		Domain:           domain,
		URL:              httpclient.RedactURL(target.String()),
		Reason:           reason,
		CanPersistDomain: ac.Authorizer.CanPersistDomain(),
		Recheck: func() bool {
			d, _ := ac.Authorizer.EvaluateDomain(domain)
			return d == agent.DecisionAllow
		},
	})
	if err != nil {
		return &promptAbortError{err: err}
	}
	if !res.Approved {
		return &userRejectedDomainError{domain: domain, feedback: res.Feedback}
	}
	if res.Choice == ui.ChoicePersist && ac.Authorizer.CanPersistDomain() {
		_ = ac.Authorizer.PersistWebDomain(domain)
	}
	m.stateMu.Lock()
	if m.approved == nil {
		m.approved = make(map[string]bool)
	}
	m.approved[domain] = true
	m.stateMu.Unlock()
	return nil
}

// proxyAllow is the egress proxy's domain check. It cannot prompt (no tool
// call owns a WebSocket or worker connection), so it admits a domain only
// when the rules allow it or the user approved it earlier in this browser
// session; deny rules and plan mode always refuse.
func (m *Manager) proxyAllow(host string) error {
	auth := m.opts.Authorizer
	if auth == nil {
		return &policyDeniedError{reason: "permission authorizer is not configured"}
	}
	if auth.Mode() == agent.ModePlan {
		return &policyDeniedError{reason: "browser network access is blocked in plan/read-only mode"}
	}
	domain, err := config.NormalizeDomain(host)
	if err != nil {
		return &policyDeniedError{reason: err.Error()}
	}
	dec, reason := auth.EvaluateDomain(domain)
	switch dec {
	case agent.DecisionAllow:
		return nil
	case agent.DecisionDeny:
		return &policyDeniedError{reason: reason}
	}
	if m.sessionApproved(domain) {
		return nil
	}
	return &approvalRequiredError{domain: domain, reason: reason}
}

func (m *Manager) sessionApproved(domain string) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.approved[domain]
}

func (m *Manager) proxyBlocked(host string, err error) {
	m.stateMu.Lock()
	m.console.add(fmt.Sprintf("[network blocked] %s: %s", host, err.Error()))
	m.stateMu.Unlock()
}

func (m *Manager) checkRemoteIPAllowed(rawIP string) bool {
	trimmed := strings.TrimSpace(rawIP)
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	if trimmed == "" {
		return true
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return false
	}
	allowPriv := m.opts.Config.Web.AllowPrivate
	return !httpclient.IsBlockedIP(addr, allowPriv, allowPriv)
}

func classifyBrowserPolicyError(toolName string, err error, callerCtx context.Context) (out tools.CallOutput, abortErr error, handled bool) {
	if abort, ok := errors.AsType[*promptAbortError](err); ok {
		return tools.CallOutput{}, fmt.Errorf("%s: approval: %w", toolName, abort.err), true
	}
	if rej, ok := errors.AsType[*userRejectedDomainError](err); ok {
		msg := fmt.Sprintf("network access to %s was not approved", oneLineSafe(rej.domain, 120))
		if strings.TrimSpace(rej.feedback) != "" {
			msg += "; feedback: " + oneLineSafe(rej.feedback, 200)
		}
		return tools.CallOutput{
			Content:      msg,
			Summary:      "rejected",
			IsError:      true,
			UserRejected: true,
			Feedback:     rej.feedback,
		}, nil, true
	}
	if den, ok := errors.AsType[*policyDeniedError](err); ok {
		return tools.CallOutput{
			Content: toolName + " denied by policy: " + oneLineSafe(den.reason, 200),
			Summary: "denied",
			IsError: true,
		}, nil, true
	}
	if req, ok := errors.AsType[*approvalRequiredError](err); ok {
		return tools.CallOutput{
			Content: fmt.Sprintf("network access to %s requires interactive approval (%s)", oneLineSafe(req.domain, 120), oneLineSafe(req.reason, 200)),
			Summary: "approval required",
			IsError: true,
		}, nil, true
	}
	if errors.Is(err, httpclient.ErrCredentialsInURL) {
		return tools.CallOutput{
			Content: toolName + ": credentials in URL are not allowed",
			Summary: "credentials refused",
			IsError: true,
		}, nil, true
	}
	if errors.Is(err, httpclient.ErrDisallowedScheme) || errors.Is(err, httpclient.ErrDisallowedAddress) {
		return tools.CallOutput{
			Content: toolName + " blocked: " + oneLineSafe(err.Error(), 220),
			Summary: "blocked",
			IsError: true,
		}, nil, true
	}
	if callerCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted)) {
		return tools.CallOutput{}, callerCtx.Err(), true
	}
	return tools.CallOutput{}, nil, false
}
