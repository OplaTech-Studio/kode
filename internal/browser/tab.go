package browser

// The state of one page.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

var errNoOpenTab = errors.New("no tab is open for this agent; call browser_open first")

const (
	blankPage = "about:blank"
	// failedPage begins the address of what Chrome shows in place of a page that it did not get.
	failedPage = "chrome-error:"
	// maxTabs bounds the memory of the pages: each has a renderer of its own.
	maxTabs = 8
)

// tab is one page of the browser. The manager's stateMu guards what changes.
type tab struct {
	number              int // what the model calls it
	owner               string
	targetID, sessionID string

	currentURL string
	refs       map[string]map[string]elementTarget // per-agent refs from each agent's latest snapshot
	load       *loadWatch
	// leaving is set while a navigation of the page has been let through and
	// has neither committed a page nor ended without one.
	leaving bool
	// posted is set while the page is the answer to a form that was sent.
	posted, posting bool
	// status is the HTTP status of the page, and answered that of the latest answer to a
	// navigation, which the page may yet become.
	status, answered int
	// crashed is set while the process that drew the page is gone.
	crashed bool
	// dialogs counts those opened since the latest call or new document.
	dialogs int
	// op is the call at work on the page. What the page does without one may
	// not ask the user anything.
	op          *activeBrowserOp
	frames      []*frameSession
	console     consoleRing
	requests    []*netRequest // the latest, oldest first
	lastRequest int
}

// createTab makes an empty page and turns on what kode needs to watch and guard
// it, before it loads anything.
func (m *Manager) createTab(ctx context.Context, cdp *cdpClient) (*tab, error) {
	m.stateMu.Lock()
	profile := m.contextID
	m.stateMu.Unlock()
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": blankPage, "browserContextId": profile}, &created); err != nil {
		return nil, fmt.Errorf("create page target: %w", err)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": created.TargetID,
		"flatten":  true,
	}, &attached); err != nil || attached.SessionID == "" {
		return nil, fmt.Errorf("attach to page target: %w", err)
	}
	if err := watchDocument(ctx, cdp, attached.SessionID); err != nil {
		return nil, err
	}
	_ = cdp.Call(ctx, attached.SessionID, "Page.setInterceptFileChooserDialog", map[string]any{"enabled": true}, nil)
	if err := guardPage(ctx, cdp, attached.SessionID); err != nil {
		return nil, err
	}
	if err := watchFrames(ctx, cdp, attached.SessionID); err != nil {
		return nil, err
	}
	return &tab{targetID: created.TargetID, sessionID: attached.SessionID, currentURL: blankPage}, nil
}

// watchDocument has Chrome report what happens in the documents of session.
func watchDocument(ctx context.Context, cdp *cdpClient, session string) error {
	for _, method := range []string{"Inspector.enable", "Page.enable", "Runtime.enable", "Log.enable", "DOM.enable", "Accessibility.enable"} {
		if err := cdp.Call(ctx, session, method, nil, nil); err != nil {
			return err
		}
	}
	return cdp.Call(ctx, session, "Network.enable", networkLimits, nil)
}

// lockTab returns the page an event of sessionID is about with stateMu held,
// or nil without it when that page is gone. Without a session it is the page
// that calls act on.
func (m *Manager) lockTab(sessionID string) *tab {
	m.stateMu.Lock()
	if sessionID == "" && m.tab != nil {
		return m.tab
	}
	for _, t := range m.tabs {
		if t.sessionID == sessionID {
			return t
		}
	}
	m.stateMu.Unlock()
	return nil
}

// addTab makes t the page that calls act on. The caller holds stateMu.
func (m *Manager) addTab(t *tab) {
	m.lastTab++
	t.number = m.lastTab
	m.tabs, m.tab = append(m.tabs, t), t
	if m.opened == nil {
		m.opened = make(map[string]bool)
	}
	m.opened[t.targetID] = true
}

// newTab opens an empty tab beside the others and makes it the one that calls
// act on.
func (m *Manager) newTab(ctx context.Context, cdp *cdpClient, owner string) (*tab, error) {
	m.newTabMu.Lock()
	defer m.newTabMu.Unlock()
	m.stateMu.Lock()
	open := len(m.tabs)
	m.stateMu.Unlock()
	if open >= maxTabs {
		return nil, fmt.Errorf("%d tabs are open, which is the most; close one with browser_act close_tab", open)
	}
	t, err := m.createTab(ctx, cdp)
	if err != nil {
		return nil, err // closePopup closes what is no tab
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	t.owner = owner
	m.addTab(t)
	return t, nil
}

// closeTab closes t and, when agent was on it, moves agent to another tab of
// its own (or leaves it with none instead of falling onto another agent's tab).
func (m *Manager) closeTab(ctx context.Context, cdp *cdpClient, t *tab, agent string) error {
	m.stateMu.Lock()
	at := slices.Index(m.tabs, t)
	if at < 0 || len(m.tabs) == 1 {
		m.stateMu.Unlock()
		return errors.New("it is the only tab; browser_close closes the browser")
	}
	m.tabs = slices.Delete(m.tabs, at, at+1)
	var next *tab
	if agent != "" && m.at[agent] == t {
		for i, other := range m.tabs {
			if other.owner == agent && (next == nil || i < at) {
				next = other
			}
		}
		m.at[agent] = next
		if next != nil {
			delete(next.refs, agent)
		}
	}
	if m.tab == t {
		switch {
		case next != nil:
			m.tab = next
		case agent != "" && slices.Contains(m.tabs, m.at[agent]):
			m.tab = m.at[agent]
		default:
			m.tab = m.tabs[max(at-1, 0)]
		}
	}
	front := m.tab
	m.stateMu.Unlock()
	err := cdp.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": t.targetID}, nil)
	return cmp.Or(cdp.Call(ctx, front.sessionID, "Page.bringToFront", nil, nil), err)
}

// closeAgentTabs closes every tab owned by agent when another agent still holds
// a tab, keeping the browser running for the others. It returns keepOpen=false
// when no other agent holds a tab so the caller can shut the browser down.
// The caller holds opMu.
func (m *Manager) closeAgentTabs(ctx context.Context, cdp *cdpClient, agent string) (closed int, keepOpen bool, err error) {
	m.stateMu.Lock()
	var mine, remaining []*tab
	hasOthers := false
	for _, t := range m.tabs {
		if t.owner == agent {
			mine = append(mine, t)
			continue
		}
		if t.owner != "" {
			hasOthers = true
		}
		remaining = append(remaining, t)
	}
	if !hasOthers {
		m.stateMu.Unlock()
		return 0, false, nil
	}
	m.tabs = remaining
	for _, t := range m.tabs {
		delete(t.refs, agent)
	}
	if m.at == nil {
		m.at = make(map[string]*tab)
	}
	m.at[agent] = nil
	var front *tab
	if !slices.Contains(m.tabs, m.tab) && len(m.tabs) > 0 {
		m.tab = m.tabs[len(m.tabs)-1]
		front = m.tab
	}
	m.stateMu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()
	var closeErr error
	for _, t := range mine {
		if err := cdp.Call(callCtx, "", "Target.closeTarget", map[string]any{"targetId": t.targetID}, nil); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if front != nil {
		if err := cdp.Call(callCtx, front.sessionID, "Page.bringToFront", nil, nil); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return len(mine), true, closeErr
}

// showTab makes t the page that ac acts on. References that ac has from a
// snapshot of either page end: they would name elements of the other.
func (m *Manager) showTab(ctx context.Context, cdp *cdpClient, ac tools.AgentContext, t *tab) error {
	m.stateMu.Lock()
	if prev := m.tabOf(ac); prev != nil && prev != t {
		delete(prev.refs, ac.Name)
		delete(t.refs, ac.Name)
	}
	if m.at == nil {
		m.at = make(map[string]*tab)
	}
	m.at[ac.Name] = t
	m.tab = t
	m.stateMu.Unlock()
	// A page behind another gets no frames to draw.
	return cdp.Call(ctx, t.sessionID, "Page.bringToFront", nil, nil)
}

// tabOf returns the tab that ac works on: two that use the browser at the same time would
// otherwise click in the page of the other. A sub-agent that has never used a tab sees the tab
// of the agent that sent it rather than whichever sister acted last; the main agent sees the
// current tab if it has never bound one. One whose tab was closed has none until it opens
// another. The caller holds stateMu.
func (m *Manager) tabOf(ac tools.AgentContext) *tab {
	if t, bound := m.at[ac.Name]; bound {
		if slices.Contains(m.tabs, t) {
			return t
		}
		return nil
	}
	if ac.IsSubagent || ac.Parent != "" {
		parent := cmp.Or(ac.Parent, "main")
		if parent == ac.Name {
			return nil
		}
		if t, bound := m.at[parent]; bound && slices.Contains(m.tabs, t) {
			return t
		}
		return nil
	}
	return m.tab
}

// unownedBlankTab returns the initial blank page created at Chrome startup
// before any agent claims it. The caller holds stateMu.
func (m *Manager) unownedBlankTab() *tab {
	for _, t := range m.tabs {
		if t.owner == "" && t.currentURL == blankPage {
			return t
		}
	}
	return nil
}

// bindTab returns tabOf(ac) and pins ac to it when it has one, without
// changing the tab's owner. The caller holds stateMu.
func (m *Manager) bindTab(ac tools.AgentContext) *tab {
	t := m.tabOf(ac)
	if t != nil {
		if m.at == nil {
			m.at = make(map[string]*tab)
		}
		m.at[ac.Name] = t
	}
	return t
}

// turnTo makes the tab of ac the one that calls act on. The caller holds opMu.
func (m *Manager) turnTo(ctx context.Context, cdp *cdpClient, ac tools.AgentContext) *tab {
	m.stateMu.Lock()
	t := m.bindTab(ac)
	if t == nil {
		m.stateMu.Unlock()
		return nil
	}
	moved := t != m.tab
	m.tab = t
	m.stateMu.Unlock()
	if moved {
		_ = cdp.Call(ctx, t.sessionID, "Page.bringToFront", nil, nil)
	}
	return t
}

// worksOn notes that agent is on t now.
func (m *Manager) worksOn(agent string, t *tab) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.at == nil {
		m.at = make(map[string]*tab)
	}
	m.at[agent] = t
}

// markNoTab records that agent has no open tab when it is not yet on one,
// so a failed first browser_open cannot later fall onto another agent's tab.
func (m *Manager) markNoTab(agent string) {
	if agent == "" {
		return
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if _, bound := m.at[agent]; !bound {
		if m.at == nil {
			m.at = make(map[string]*tab)
		}
		m.at[agent] = nil
	}
}

// claimTab gives agent ownership of an unowned tab and notes that agent is on t.
func (m *Manager) claimTab(agent string, t *tab) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if t.owner == "" {
		t.owner = agent
	}
	if m.at == nil {
		m.at = make(map[string]*tab)
	}
	m.at[agent] = t
}

// isOfAnother reports whether another agent owns t.
func (m *Manager) isOfAnother(t *tab, agent string) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return t.owner != "" && t.owner != agent
}

// findTab returns the tab of that number.
func (m *Manager) findTab(value string) (*tab, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	number, err := strconv.Atoi(strings.TrimSpace(value))
	at := slices.IndexFunc(m.tabs, func(t *tab) bool { return t.number == number })
	if err != nil || at < 0 {
		return nil, errors.New("no tab has that number; browser_act tab without a value lists them")
	}
	return m.tabs[at], nil
}

// listTabs names the open tabs that ac may use, or nothing while there is at
// most one.
func (m *Manager) listTabs(ac tools.AgentContext) string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	cur := m.tabOf(ac)
	var visible []*tab
	for _, t := range m.tabs {
		if t == cur || t.owner == "" || t.owner == ac.Name {
			visible = append(visible, t)
		}
	}
	if len(visible) < 2 {
		return ""
	}
	lines := make([]string, len(visible))
	for i, t := range visible {
		lines[i] = fmt.Sprintf("tab %d: %s", t.number, ui.ClipOneLine(httpclient.RedactURL(t.currentURL), 200))
		if t == cur {
			lines[i] += " (current)"
		}
	}
	return strings.Join(lines, "\n")
}

// useTab does the actions of browser_act that are about the tabs. They do not
// ask the page that is open first: it may be the one that is stuck.
func (m *Manager) useTab(ctx context.Context, ac tools.AgentContext, action, value string) (tools.CallOutput, error) {
	if out := m.checkModeAllowed(ac, "browser_act"); out != nil {
		return *out, nil
	}
	done, hasPage, err := m.changeTab(ctx, ac, action, value)
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return refusal("browser_act: "+action+" failed: "+ui.ClipOneLine(err.Error(), 220), action+" failed"), nil
	}
	if !hasPage {
		return tools.CallOutput{
			Content: done + "; call browser_open to open a new page.",
			Summary: action,
		}, nil
	}
	return m.onPage(ctx, ac, "browser_act", func(c *pageCall) (tools.CallOutput, error) {
		return tools.CallOutput{
			Content: done + "; the current page is:\n" + untrustedPageBlock(c.url, c.title, m.listTabs(ac)),
			Summary: action,
		}, nil
	})
}

func (m *Manager) changeTab(ctx context.Context, ac tools.AgentContext, action, value string) (done string, hasPage bool, err error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cdp, ok := m.client()
	if !ok {
		return "", false, errors.New("browser is not open; call browser_open first")
	}
	ctx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()
	var t *tab
	if value == "" {
		m.stateMu.Lock()
		t = m.tabOf(ac)
		m.stateMu.Unlock()
		if t == nil {
			return "", false, errNoOpenTab
		}
	} else if t, err = m.findTab(value); err != nil {
		return "", false, err
	}
	switch {
	case action == "close_tab":
		if m.isOfAnother(t, ac.Name) {
			return "", false, fmt.Errorf("tab %d belongs to another agent", t.number)
		}
		if err := m.closeTab(ctx, cdp, t, ac.Name); err != nil {
			return "", false, err
		}
		m.stateMu.Lock()
		hasPage = m.tabOf(ac) != nil
		m.stateMu.Unlock()
		return fmt.Sprintf("Closed tab %d", t.number), hasPage, nil
	case value == "":
		m.turnTo(ctx, cdp, ac)
		return "Listed the tabs", true, nil
	}
	if m.isOfAnother(t, ac.Name) {
		return "", false, fmt.Errorf("tab %d belongs to another agent", t.number)
	}
	return fmt.Sprintf("Changed to tab %d; its elements need a new browser_snapshot", t.number), true, m.showTab(ctx, cdp, ac, t)
}
