package browser

// What a page opens unasked: popup windows and JavaScript dialogs.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// closePopup closes every page target except kode's own: a script or a click
// may open one, and nothing would watch it.
func (m *Manager) closePopup(connCtx context.Context, ev cdpEvent) {
	var p struct {
		SessionID  string `json:"sessionId"`
		TargetInfo struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfo"`
	}
	if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
		m.stateMu.Lock()
		mainTarget := m.targetID
		cdp := m.cdp
		m.stateMu.Unlock()
		if mainTarget != "" && p.TargetInfo.TargetID != "" && p.TargetInfo.TargetID != mainTarget && cdp != nil {
			go func(popupSession, tid string) {
				defer crash.Recover()
				// Each call has its own limit: a popup still waiting for its
				// server does not answer the first and must be closed all the same.
				call := func(limit time.Duration, sessionID, method string, params any) {
					cCtx, cancel := context.WithTimeout(connCtx, limit)
					defer cancel()
					_ = cdp.Call(cCtx, sessionID, method, params, nil)
				}
				// Auto-attach holds a new popup until it is told to run, and the
				// page that opened it shares the held renderer: closing the popup
				// alone leaves both stopped.
				call(500*time.Millisecond, popupSession, "Runtime.runIfWaitingForDebugger", nil)
				call(2*time.Second, "", "Target.closeTarget", map[string]any{"targetId": tid})
			}(p.SessionID, p.TargetInfo.TargetID)
		}
	}
}

// answerDialog answers a JavaScript dialog, which otherwise stops the page and
// every later call. beforeunload is accepted so the page can be left; anything
// else is dismissed, so a page never gets a yes nobody gave.
func (m *Manager) answerDialog(connCtx context.Context, ev cdpEvent) {
	var p struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(ev.Params, &p) // an unreadable dialog is still dismissed
	accept := p.Type == "beforeunload"
	answer := "dismissed"
	if accept {
		answer = "accepted"
	}

	m.stateMu.Lock()
	cdp, op := m.cdp, m.activeOp
	// The message is clipped first so the console keeps kode's answer.
	m.console.add(fmt.Sprintf("[dialog.%s] %s (%s by kode)", p.Type, ui.ClipOneLine(p.Message, 300), answer))
	m.stateMu.Unlock()
	if op != nil {
		op.dialogs.Add(1)
	}
	if cdp == nil {
		return
	}
	go func() { // the CDP read loop, which calls this, must not wait for a reply
		defer crash.Recover()
		ctx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = cdp.Call(ctx, ev.SessionID, "Page.handleJavaScriptDialog", map[string]any{"accept": accept}, nil)
	}()
}

// note tells the model what else happened during its call: a dialog was
// answered, where a dismissed confirm usually means the page did not do what
// was asked, or a frame of the page was refused.
func (o *activeBrowserOp) note() string {
	var note string
	if o.dialogs.Load() > 0 {
		note = " (the page opened a JavaScript dialog and kode answered it; see browser_console)"
	}
	o.errMu.Lock()
	refused := o.frameErr
	o.errMu.Unlock()
	if refused != nil {
		out, _ := blockedResult(o.ctx, o.toolName, "blocked", refused)
		note += " (a frame was not loaded: " + out.Content + ")"
	}
	return note
}
