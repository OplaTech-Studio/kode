package browser

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// What Chrome reports about the pages, unasked.

// handleCDPEvent runs on the loop that reads Chrome's messages, so it must not
// wait for an answer from Chrome.
func (m *Manager) handleCDPEvent(connCtx context.Context, ev cdpEvent) {
	switch ev.Method {
	case "Fetch.requestPaused":
		op := m.opOf(ev.SessionID)
		if op != nil {
			op.fetches.add()
		}
		go func() {
			defer crash.Recover()
			if op != nil {
				defer op.fetches.done()
			}
			select {
			case m.fetchSem <- struct{}{}:
				defer func() { <-m.fetchSem }()
			case <-connCtx.Done():
				return
			}
			m.handleFetchPaused(connCtx, op, ev)
		}()

	case "Page.loadEventFired":
		m.noteLoad(ev.SessionID)
	case "Page.frameStoppedLoading":
		m.noteStopped(ev.SessionID, ev.Params)
	case "Page.navigatedWithinDocument":
		m.noteWithinDocument(ev.SessionID, ev.Params)
	case "Page.frameNavigated":
		m.noteNavigated(ev.SessionID, ev.Params)
	case "Page.javascriptDialogOpening":
		m.answerDialog(connCtx, ev)
	case "Page.windowOpen":
		m.noteWindow(ev.SessionID, ev.Params)
	case "Page.downloadWillBegin", "Page.fileChooserOpened":
		m.noteRefused(ev)
	case "Inspector.targetCrashed":
		m.noteCrash(ev.SessionID)
	case "Target.attachedToTarget":
		m.noteAttached(connCtx, ev)
	case "Target.detachedFromTarget":
		m.detachFrame(ev.Params)

	case "Network.requestWillBeSent":
		m.noteRequest(ev.SessionID, ev.Params)
	case "Network.responseReceived":
		m.noteResponse(ev.SessionID, ev.Params)
	case "Network.loadingFinished":
		m.noteRequestFinished(ev.SessionID, ev.Params)
	case "Network.loadingFailed":
		m.noteRequestFailed(ev.SessionID, ev.Params)

	default:
		if line := consoleLine(ev); line != "" {
			m.logTo(ev.SessionID, line)
		}
	}
}

// logTo adds a line to the console of the page that sessionID belongs to.
func (m *Manager) logTo(sessionID, line string) {
	if t := m.lockSession(sessionID); t != nil {
		t.console.add(line)
		m.stateMu.Unlock()
	}
}

// consoleLine is what the console shows for ev, or "".
func consoleLine(ev cdpEvent) string {
	var p struct {
		// Runtime.consoleAPICalled
		Type string `json:"type"`
		Args []struct {
			Value       json.RawMessage `json:"value"`
			Description string          `json:"description"`
		} `json:"args"`
		// Runtime.exceptionThrown
		ExceptionDetails struct {
			Text       string `json:"text"`
			URL        string `json:"url"`
			LineNumber int    `json:"lineNumber"`
			Exception  struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
		// Log.entryAdded
		Entry struct {
			Level string `json:"level"`
			Text  string `json:"text"`
			URL   string `json:"url"`
		} `json:"entry"`
	}
	switch ev.Method {
	case "Runtime.consoleAPICalled", "Runtime.exceptionThrown", "Log.entryAdded":
		if json.Unmarshal(ev.Params, &p) != nil {
			return ""
		}
	}
	switch ev.Method {
	case "Runtime.consoleAPICalled":
		var parts []string
		for _, a := range p.Args {
			var s string
			switch {
			case len(a.Value) == 0 && a.Description == "":
				continue
			case len(a.Value) == 0:
				s = a.Description
			case json.Unmarshal(a.Value, &s) != nil:
				s = string(a.Value)
			}
			parts = append(parts, s)
		}
		return fmt.Sprintf("[console.%s] %s", cmp.Or(p.Type, "log"), strings.Join(parts, " "))
	case "Runtime.exceptionThrown":
		line := "[exception] " + cmp.Or(p.ExceptionDetails.Exception.Description, p.ExceptionDetails.Text)
		if loc := httpclient.RedactURL(p.ExceptionDetails.URL); loc != "" {
			line += fmt.Sprintf(" (%s:%d)", loc, p.ExceptionDetails.LineNumber+1)
		}
		return line
	case "Log.entryAdded":
		// kode tells of failed requests itself, and the warning is about its own sandbox.
		if text := strings.TrimSpace(p.Entry.Text); text == "" || strings.HasPrefix(text, "Failed to load resource:") || strings.HasPrefix(text, "An iframe which has both allow-scripts and allow-same-origin") {
			return ""
		}
		line := fmt.Sprintf("[log.%s] %s", cmp.Or(p.Entry.Level, "info"), p.Entry.Text)
		if u := httpclient.RedactURL(p.Entry.URL); u != "" {
			line += " (" + u + ")"
		}
		return line
	}
	return ""
}
