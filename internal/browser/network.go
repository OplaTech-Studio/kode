package browser

// The requests of the pages, as Chrome reports them.

import (
	"encoding/json"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func (m *Manager) noteRequest(sessionID string, params json.RawMessage) {
	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" || p.Request.URL == "" {
		return
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if len(t.netURLs) >= maxTrackedNetRequests {
		clear(t.netURLs)
	}
	t.netURLs[p.RequestID] = httpclient.RedactURL(p.Request.URL)
}

func (m *Manager) noteResponse(sessionID string, params json.RawMessage) {
	var p struct {
		RequestID string `json:"requestId"`
		Response  struct {
			URL    string `json:"url"`
			Status int    `json:"status"`
		} `json:"response"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	delete(t.netURLs, p.RequestID)
	if p.Response.Status >= 400 {
		t.console.add(fmt.Sprintf("[network HTTP %d] %s", p.Response.Status, httpclient.RedactURL(p.Response.URL)))
	}
}

func (m *Manager) noteRequestFailed(sessionID string, params json.RawMessage) {
	var p struct {
		RequestID     string `json:"requestId"`
		ErrorText     string `json:"errorText"`
		BlockedReason string `json:"blockedReason"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	reason := p.ErrorText
	if p.BlockedReason != "" {
		reason += " (" + p.BlockedReason + ")"
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	reqURL := t.netURLs[p.RequestID]
	delete(t.netURLs, p.RequestID)
	switch {
	case reqURL != "":
		t.console.add(fmt.Sprintf("[network failed] %s: %s", reqURL, reason))
	case reason != "":
		t.console.add("[network failed] " + reason)
	}
}
