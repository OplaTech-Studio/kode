package browser

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const maxInlineDataURLBytes = 256 << 10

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

// validateTargetURL checks an address that a page goes to or asks for.
func (m *Manager) validateTargetURL(ctx context.Context, rawURL string) (*url.URL, error) {
	target, err := m.validateOpenURL(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return target, m.localRefused(target.Hostname(), portOf(target))
}

// validateOpenURL checks an address given to browser_open. It may be one of this
// machine, where the server of the project at work runs: that is asked for.
func (m *Manager) validateOpenURL(ctx context.Context, rawURL string) (*url.URL, error) {
	if u, err := url.Parse(rawURL); err == nil && m.isFiles(u) {
		return u, nil
	}
	return httpclient.ValidateWebTargetURL(ctx, rawURL, true, m.opts.Config.Web.AllowPrivate, m.opts.LookupAddr)
}

func portOf(u *url.URL) string {
	if u.Port() == "" && u.Scheme == "http" {
		return "80"
	}
	return cmp.Or(u.Port(), "443")
}

// localPort names a port of this machine, which is what one approval covers
// there: the page at work is no reason to reach the database beside it. It is ""
// for any other address, and with web.allow_private, which opens them all.
func (m *Manager) localPort(host, port string) string {
	if m.opts.Config.Web.AllowPrivate || host == m.filesHost || !httpclient.IsLoopbackHost(host) {
		return ""
	}
	return "localhost:" + port
}

// localRefused keeps pages from the servers of this machine but those that
// browser_open was let to. A page cannot have the user asked for another.
func (m *Manager) localRefused(host, port string) error {
	if key := m.localPort(host, port); key != "" && !m.sessionApproved(key) {
		return fmt.Errorf("%w: loopback target %s is refused to pages until browser_open opens it", httpclient.ErrDisallowedAddress, net.JoinHostPort(host, port))
	}
	return nil
}

// refusedAddress says why an address may not be opened, whatever the user would
// answer, or nil. It looks nothing up, so no request leaves for a denied domain.
func (m *Manager) refusedAddress(ac tools.AgentContext, toolName, rawURL string) error {
	target, err := httpclient.ParseWebTargetURL(rawURL, true, m.opts.Config.Web.AllowPrivate)
	if err != nil {
		return err
	}
	_, _, _, err = m.judgeDomain(ac, toolName, target)
	return err
}

// judgeDomain is what the mode and the rules say about the domain of target. A
// denied one is an error.
func (m *Manager) judgeDomain(ac tools.AgentContext, toolName string, target *url.URL) (domain string, dec agent.Decision, reason string, err error) {
	refuse := func(reason string) (string, agent.Decision, string, error) {
		return "", agent.DecisionDeny, "", &policyDeniedError{reason: reason}
	}
	switch {
	case target == nil:
		return refuse("missing target URL")
	case ac.Authorizer == nil:
		return refuse("permission authorizer is not configured")
	case ac.Authorizer.Mode() == agent.ModePlan:
		return refuse(toolName + " is blocked in plan/read-only mode")
	case m.isFiles(target):
		return m.filesHost, agent.DecisionAllow, "", nil
	}
	if domain, err = config.NormalizeDomain(target.Hostname()); err != nil {
		return refuse(err.Error())
	}
	if dec, reason = ac.Authorizer.EvaluateDomain(domain); dec == agent.DecisionDeny {
		return refuse(reason)
	}
	return domain, dec, reason, nil
}

func (m *Manager) authorizeDomain(
	ctx context.Context,
	ac tools.AgentContext,
	toolName string,
	target *url.URL,
	isCrossOriginOrRedirect bool,
	interactive bool,
	hookAsk string,
) error {
	domain, dec, reason, err := m.judgeDomain(ac, toolName, target)
	if err != nil {
		return err
	}
	covered := cmp.Or(m.localPort(target.Hostname(), portOf(target)), domain)
	if dec == agent.DecisionAsk && m.sessionApproved(covered) {
		// One approval covers the page's later requests to the same domain
		// until browser_close, instead of a prompt per subresource.
		dec = agent.DecisionAllow
	}
	// A non-empty hookAsk is a PreToolUse "ask" for this tool call. It shares
	// this dialog (one answer covers both), even when the policy allows the
	// domain; a Recheck never approves it and only the policy part persists.
	policyAsks := dec == agent.DecisionAsk
	switch {
	case dec == agent.DecisionAllow && hookAsk == "":
		return nil
	case dec == agent.DecisionAllow:
		reason = ""
	}

	if !interactive {
		return &approvalRequiredError{domain: domain, reason: tools.HookAskReason(hookAsk, reason)}
	}
	wa, ok := m.opts.Approver.(tools.WebApprover)
	if !ok || !ui.CanAsk(ctx, wa) {
		return &approvalRequiredError{domain: domain, reason: tools.HookAskReason(hookAsk, reason)}
	}

	if policyAsks {
		if isCrossOriginOrRedirect {
			reason = "cross-domain browser request (" + reason + ")"
		}
		if ac.Authorizer.Mode() == agent.ModeAuto {
			reason = "critical in auto mode: " + reason
		}
	}
	reason = tools.HookAskReason(hookAsk, reason)
	var recheck func() bool
	if hookAsk == "" {
		recheck = func() bool {
			d, _ := ac.Authorizer.EvaluateDomain(domain)
			return d == agent.DecisionAllow
		}
	}

	// Neither the Notification hooks nor the answer is the page's time.
	defer pauseBudget(ctx)()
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
		CanPersistDomain: policyAsks && ac.Authorizer.CanPersistDomain(),
		Recheck:          recheck,
	})
	if err != nil {
		return &promptAbortError{err: err}
	}
	if !res.Approved {
		return &userRejectedDomainError{domain: domain, feedback: res.Feedback}
	}
	if res.Choice == ui.ChoicePersist && policyAsks && ac.Authorizer.CanPersistDomain() {
		_ = ac.Authorizer.PersistWebDomain(domain)
	}
	if dec, reason := ac.Authorizer.EvaluateDomain(domain); dec == agent.DecisionDeny { // by a rule made while the question was open
		return &policyDeniedError{reason: reason}
	}
	m.approve(covered)
	return nil
}

func (m *Manager) approve(covered string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.approved == nil {
		m.approved = make(map[string]bool)
	}
	m.approved[covered] = true
}

// confirmHookAsk asks about a PreToolUse hook's "ask" for a click that no
// domain dialog has covered.
func (m *Manager) confirmHookAsk(ctx context.Context, ref, hookAsk string) (*tools.CallOutput, error) {
	defer pauseBudget(ctx)()
	confirmer, _ := m.opts.Approver.(tools.HookAskConfirmer)
	var notify func(string)
	if m.opts.NotifyApproval != nil {
		notify = func(msg string) { m.opts.NotifyApproval(ctx, msg) }
	}
	return tools.ConfirmHookAsk(ctx, confirmer, notify, "browser_click", "browser_click "+ref, hookAsk)
}

// proxyAllow is the egress proxy's check of a host:port. It cannot prompt (no tool
// call owns a WebSocket or worker connection), so it admits a domain only
// when the rules allow it or the user approved it earlier in this browser
// session; deny rules and plan mode always refuse.
func (m *Manager) proxyAllow(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return &policyDeniedError{reason: err.Error()}
	}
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
	if dec == agent.DecisionDeny {
		return &policyDeniedError{reason: reason}
	}
	if err := m.localRefused(host, port); err != nil {
		return err
	}
	if dec == agent.DecisionAllow || m.sessionApproved(cmp.Or(m.localPort(host, port), domain)) {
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
	// Chrome asks these by itself, which says nothing of the page.
	if host == "accounts.google.com" || host == "update.googleapis.com" {
		return
	}
	t := m.lockTab("")
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	what := "blocked"
	if _, tried := errors.AsType[*net.OpError](err); tried {
		what = "failed"
	}
	t.console.add(fmt.Sprintf("[network %s] %s: %s", what, host, err.Error()))
	if domain, _ := config.NormalizeDomain(host); t.op != nil && domain == t.op.initialDomain {
		t.op.errMu.Lock()
		t.op.unreached = err
		t.op.errMu.Unlock()
	}
}

func classifyBrowserPolicyError(toolName string, err error, callerCtx context.Context) (out tools.CallOutput, abortErr error, handled bool) {
	if abort, ok := errors.AsType[*promptAbortError](err); ok {
		return tools.CallOutput{}, fmt.Errorf("%s: approval: %w", toolName, abort.err), true
	}
	if rej, ok := errors.AsType[*userRejectedDomainError](err); ok {
		msg := fmt.Sprintf("network access to %s was not approved", ui.ClipOneLine(rej.domain, 120))
		if strings.TrimSpace(rej.feedback) != "" {
			msg += "; feedback: " + ui.ClipOneLine(rej.feedback, 200)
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
			Content: toolName + " denied by policy: " + ui.ClipOneLine(den.reason, 200),
			Summary: "denied",
			IsError: true,
		}, nil, true
	}
	if req, ok := errors.AsType[*approvalRequiredError](err); ok {
		return tools.CallOutput{
			Content: fmt.Sprintf("network access to %s requires interactive approval (%s)", ui.ClipOneLine(req.domain, 120), ui.ClipOneLine(req.reason, 200)),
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
			Content: toolName + " blocked: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "blocked",
			IsError: true,
		}, nil, true
	}
	if callerCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted)) {
		return tools.CallOutput{}, callerCtx.Err(), true
	}
	return tools.CallOutput{}, nil, false
}
