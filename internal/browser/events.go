package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// What Chrome reports about the pages, unasked.

func (m *Manager) handleCDPEvent(connCtx context.Context, ev cdpEvent) {
	switch ev.Method {
	case "Fetch.requestPaused":
		op := m.getOp()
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

	case "Page.javascriptDialogOpening":
		m.answerDialog(connCtx, ev)

	case "Page.frameNavigated":
		m.noteNavigated(ev.SessionID, ev.Params)

	case "Target.attachedToTarget":
		m.closePopup(connCtx, ev)

	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Type        string          `json:"type"`
				Value       json.RawMessage `json:"value"`
				Description string          `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				if len(a.Value) > 0 {
					var s string
					if json.Unmarshal(a.Value, &s) == nil {
						parts = append(parts, s)
						continue
					}
					parts = append(parts, string(a.Value))
				} else if a.Description != "" {
					parts = append(parts, a.Description)
				}
			}
			lvl := p.Type
			if lvl == "" {
				lvl = "log"
			}
			m.stateMu.Lock()
			m.console.add(fmt.Sprintf("[console.%s] %s", lvl, strings.Join(parts, " ")))
			m.stateMu.Unlock()
		}

	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
				Exception  struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			desc := p.ExceptionDetails.Exception.Description
			if desc == "" {
				desc = p.ExceptionDetails.Text
			}
			loc := httpclient.RedactURL(p.ExceptionDetails.URL)
			if loc != "" {
				desc += fmt.Sprintf(" (%s:%d)", loc, p.ExceptionDetails.LineNumber+1)
			}
			m.stateMu.Lock()
			m.console.add("[exception] " + desc)
			m.stateMu.Unlock()
		}

	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Level string `json:"level"`
				Text  string `json:"text"`
				URL   string `json:"url"`
			} `json:"entry"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && strings.TrimSpace(p.Entry.Text) != "" {
			msg := p.Entry.Text
			if u := httpclient.RedactURL(p.Entry.URL); u != "" {
				msg += " (" + u + ")"
			}
			lvl := p.Entry.Level
			if lvl == "" {
				lvl = "info"
			}
			m.stateMu.Lock()
			m.console.add(fmt.Sprintf("[log.%s] %s", lvl, msg))
			m.stateMu.Unlock()
		}

	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.RequestID != "" && p.Request.URL != "" {
			safeURL := httpclient.RedactURL(p.Request.URL)
			m.stateMu.Lock()
			if len(m.netURLs) >= maxTrackedNetRequests {
				clear(m.netURLs)
			}
			m.netURLs[p.RequestID] = safeURL
			m.stateMu.Unlock()
		}

	case "Network.loadingFailed":
		var p struct {
			RequestID     string `json:"requestId"`
			ErrorText     string `json:"errorText"`
			BlockedReason string `json:"blockedReason"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			m.stateMu.Lock()
			reqURL := m.netURLs[p.RequestID]
			delete(m.netURLs, p.RequestID)
			reason := p.ErrorText
			if p.BlockedReason != "" {
				reason += " (" + p.BlockedReason + ")"
			}
			if reqURL != "" {
				m.console.add(fmt.Sprintf("[network failed] %s: %s", reqURL, reason))
			} else if reason != "" {
				m.console.add("[network failed] " + reason)
			}
			m.stateMu.Unlock()
		}

	case "Network.responseReceived":
		var p struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			safeURL := httpclient.RedactURL(p.Response.URL)
			m.stateMu.Lock()
			delete(m.netURLs, p.RequestID)
			if p.Response.Status >= 400 {
				m.console.add(fmt.Sprintf("[network HTTP %d] %s", p.Response.Status, safeURL))
			}
			m.stateMu.Unlock()
		}
	}
}
