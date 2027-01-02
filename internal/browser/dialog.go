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

// noteAttached takes note of a frame, and closes every page except kode's own
// tabs: a script or a click may open one, and nothing would watch it.
func (m *Manager) noteAttached(connCtx context.Context, ev cdpEvent) {
	var p struct {
		SessionID  string `json:"sessionId"`
		TargetInfo struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfo"`
	}
	_ = json.Unmarshal(ev.Params, &p)
	switch p.TargetInfo.Type {
	case "iframe":
		m.attachFrame(connCtx, ev.SessionID, p.SessionID, p.TargetInfo.TargetID)
	case "page":
		cdp, open := m.client()
		if tid := p.TargetInfo.TargetID; open && tid != "" && !m.wasTab(tid) {
			go func(popupSession string) {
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
				// A tab that kode is opening is known once this lock is free.
				m.newTabMu.Lock()
				own := m.wasTab(tid)
				m.newTabMu.Unlock()
				if !own {
					call(2*time.Second, "", "Target.closeTarget", map[string]any{"targetId": tid})
				}
			}(p.SessionID)
		}
	}
}

// noteWindow records the address that a click would open in a window of its own.
// The sandbox of the pages refuses them the window, so kode opens a tab.
func (m *Manager) noteWindow(sessionID string, params json.RawMessage) {
	var p struct {
		URL         string `json:"url"`
		UserGesture bool   `json:"userGesture"`
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if json.Unmarshal(params, &p) == nil && p.UserGesture && t.op != nil && t.op.window == "" {
		t.op.window = p.URL
	}
}

// noteRefused records that a page began to save a file, or asked for one of the user. It gets
// neither, and without a word the model took the button of an export for broken.
func (m *Manager) noteRefused(ev cdpEvent) {
	var p struct {
		Name string `json:"suggestedFilename"`
		URL  string `json:"url"`
	}
	_ = json.Unmarshal(ev.Params, &p) // it is refused without a name as well
	t := m.lockSession(ev.SessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	saves := ev.Method == "Page.downloadWillBegin"
	if saves {
		t.console.add(fmt.Sprintf("[download] %q not saved: %s", ui.ClipOneLine(p.Name, 120), scrubURL(p.URL)))
	}
	switch {
	case t.op == nil:
	case saves:
		t.op.download.Store(true)
	default:
		t.op.file.Store(true)
	}
}

// noteCrash records that the process of a page is gone, as when it has used up its memory. Nothing
// sent to it is answered any more.
func (m *Manager) noteCrash(sessionID string) {
	t := m.lockTab(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	t.crashed, t.leaving = true, false
	t.console.add("[crash] the process of the page ended, as when it uses up its memory")
	t.load.settle()
	m.cdp.failSession(sessionID, errCrashed)
}

func (m *Manager) hasCrashed(t *tab) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return t.crashed
}

// wasTab reports whether kode opened targetID, also when that tab is closed by now:
// Chrome may tell of a tab later than it is used.
func (m *Manager) wasTab(targetID string) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.opened[targetID]
}

// maxDialogs is how many dialogs a page may open in one call, or between two.
// Each one Chrome has shown
// makes the next slower to close, and every call waits while it closes: a page
// that kept opening them took half a second for each after thirty.
const maxDialogs = 5

// silenceDialogs makes the page's own dialog functions do nothing, as the
// "prevent additional dialogs" box of a browser does.
// ponytail: a page that kept a copy of the functions goes on; browser_close
// ends that.
const silenceDialogs = `(function silence(w) {
	try {
		w.alert = w.confirm = w.prompt = () => null;
		for (let i = 0; i < w.frames.length; i++) silence(w.frames[i]);
	} catch (_) {}
})(window)`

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

	t := m.lockSession(ev.SessionID)
	if t == nil {
		return
	}
	cdp, op := m.cdp, t.op
	// The message is clipped first so the console keeps kode's answer.
	t.console.add(fmt.Sprintf("[dialog.%s] %s (%s by kode)", p.Type, ui.ClipOneLine(p.Message, 300), answer))
	t.dialogs++
	silence := t.dialogs == maxDialogs
	if silence {
		t.console.add("[dialog] the page keeps opening dialogs; kode has turned them off until it is left")
	}
	m.stateMu.Unlock()
	if op != nil {
		op.dialogs.Add(1)
	}
	// The CDP read loop, which calls this, must not wait for a reply.
	call := func(method string, params map[string]any) {
		defer crash.Recover()
		ctx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = cdp.Call(ctx, ev.SessionID, method, params, nil)
	}
	if silence {
		// The page runs this once its dialog is closed, so it must not hold up
		// the answer that closes it, and must not end with that either.
		go func() {
			defer crash.Recover()
			call("Runtime.evaluate", map[string]any{"expression": silenceDialogs})
		}()
	}
	go func() {
		defer crash.Recover()
		call("Page.handleJavaScriptDialog", map[string]any{"accept": accept})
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
	if o.download.Load() {
		note += " (the page offered a file to download, which kode's browser does not save; browser_console names it)"
	}
	if o.file.Load() {
		note += " (the page asked for a file of this computer to upload, which kode's browser cannot give it)"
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
