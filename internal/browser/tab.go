package browser

// The state of one page.

import (
	"context"
	"fmt"
)

// tab is one page of the browser. The manager's stateMu guards what changes.
type tab struct {
	targetID, sessionID string

	currentURL string
	refs       map[string]elementTarget
	load       *loadWatch
	// leaving is set while a navigation of the page has been let through and
	// has neither committed a page nor ended without one.
	leaving bool
	// posted is set while the page is the answer to a form that was sent.
	posted, posting bool
	// dialogs counts those opened since the latest call or new document.
	dialogs int
}

// openTab attaches to a page target and turns on what kode needs to watch and
// guard it, before it loads anything.
func openTab(ctx context.Context, cdp *cdpClient, targetID string) (*tab, error) {
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &attached); err != nil || attached.SessionID == "" {
		return nil, fmt.Errorf("attach to page target: %w", err)
	}
	for _, method := range []string{
		"Page.enable",
		"Runtime.enable",
		"Log.enable",
		"Network.enable",
		"DOM.enable",
		"Accessibility.enable",
	} {
		if err := cdp.Call(ctx, attached.SessionID, method, nil, nil); err != nil {
			return nil, err
		}
	}
	_ = cdp.Call(ctx, attached.SessionID, "Page.setInterceptFileChooserDialog", map[string]any{"enabled": true}, nil)
	if err := guardPage(ctx, cdp, attached.SessionID); err != nil {
		return nil, err
	}
	return &tab{targetID: targetID, sessionID: attached.SessionID, currentURL: "about:blank"}, nil
}

// lockTab returns the page an event of sessionID is about with stateMu held,
// or nil without it when that page is gone.
func (m *Manager) lockTab(sessionID string) *tab {
	m.stateMu.Lock()
	if m.tab == nil || (sessionID != "" && sessionID != m.tab.sessionID) {
		m.stateMu.Unlock()
		return nil
	}
	return m.tab
}
