package browser

// The state of one page.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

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
	targetID, sessionID string

	currentURL string
	refs       map[string]elementTarget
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
func (m *Manager) newTab(ctx context.Context, cdp *cdpClient) (*tab, error) {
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
	m.addTab(t)
	return t, nil
}

// closeTab closes t and, when calls acted on it, has them act on the tab opened
// before it.
func (m *Manager) closeTab(ctx context.Context, cdp *cdpClient, t *tab) error {
	m.stateMu.Lock()
	at := slices.Index(m.tabs, t)
	if at < 0 || len(m.tabs) == 1 {
		m.stateMu.Unlock()
		return errors.New("it is the only tab; browser_close closes the browser")
	}
	m.tabs = slices.Delete(m.tabs, at, at+1)
	if m.tab == t {
		m.tab = m.tabs[max(at-1, 0)]
	}
	front := m.tab
	m.stateMu.Unlock()
	err := cdp.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": t.targetID}, nil)
	return cmp.Or(m.showTab(ctx, cdp, front), err)
}

// showTab makes t the page that calls act on. References that the model has
// from a snapshot of either page end: they would name elements of the other.
func (m *Manager) showTab(ctx context.Context, cdp *cdpClient, t *tab) error {
	m.stateMu.Lock()
	if m.tab != t {
		m.tab.refs, t.refs = nil, nil
	}
	m.tab = t
	m.stateMu.Unlock()
	// A page behind another gets no frames to draw.
	return cdp.Call(ctx, t.sessionID, "Page.bringToFront", nil, nil)
}

// tabOf returns the tab that agent works on: two that use the browser at the same time would
// otherwise click in the page of the other. One that has opened none sees the current one, as
// that of the agent that sent it. The caller holds stateMu.
func (m *Manager) tabOf(agent string) *tab {
	if t := m.at[agent]; slices.Contains(m.tabs, t) {
		return t
	}
	return m.tab
}

// turnTo makes the tab of agent the one that calls act on. The caller holds opMu.
func (m *Manager) turnTo(ctx context.Context, cdp *cdpClient, agent string) *tab {
	m.stateMu.Lock()
	t := m.tabOf(agent)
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

// isOfAnother reports whether only other agents are on t.
func (m *Manager) isOfAnother(t *tab, agent string) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.at[agent] != t && slices.Contains(slices.Collect(maps.Values(m.at)), t)
}

// findTab returns the tab of that number, or the current one for "".
func (m *Manager) findTab(value string) (*tab, error) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if value == "" {
		return m.tab, nil
	}
	number, err := strconv.Atoi(strings.TrimSpace(value))
	at := slices.IndexFunc(m.tabs, func(t *tab) bool { return t.number == number })
	if err != nil || at < 0 {
		return nil, errors.New("no tab has that number; browser_act tab without a value lists them")
	}
	return m.tabs[at], nil
}

// listTabs names the open tabs, or nothing while there is only one.
func (m *Manager) listTabs() string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if len(m.tabs) < 2 {
		return ""
	}
	lines := make([]string, len(m.tabs))
	for i, t := range m.tabs {
		lines[i] = fmt.Sprintf("tab %d: %s", t.number, ui.ClipOneLine(httpclient.RedactURL(t.currentURL), 200))
		if t == m.tab {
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
	done, err := m.changeTab(ctx, ac.Name, action, value)
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return refusal("browser_act: "+action+" failed: "+ui.ClipOneLine(err.Error(), 220), action+" failed"), nil
	}
	return m.onPage(ctx, ac, "browser_act", func(c *pageCall) (tools.CallOutput, error) {
		return tools.CallOutput{
			Content: done + "; the current page is:\n" + untrustedPageBlock(c.url, c.title, m.listTabs()),
			Summary: action,
		}, nil
	})
}

func (m *Manager) changeTab(ctx context.Context, agent, action, value string) (done string, err error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cdp, ok := m.client()
	if !ok {
		return "", errors.New("browser is not open; call browser_open first")
	}
	ctx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()
	m.turnTo(ctx, cdp, agent)
	t, err := m.findTab(value)
	if err != nil {
		return "", err
	}
	switch {
	case action == "close_tab":
		return fmt.Sprintf("Closed tab %d", t.number), m.closeTab(ctx, cdp, t)
	case value == "":
		return "Listed the tabs", nil
	}
	m.worksOn(agent, t)
	return fmt.Sprintf("Changed to tab %d; its elements need a new browser_snapshot", t.number), m.showTab(ctx, cdp, t)
}
