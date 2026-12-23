package browser

// The requests of the pages, as Chrome reports them.

import (
	"encoding/json"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func (m *Manager) noteRequest(params json.RawMessage) {
	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" || p.Request.URL == "" {
		return
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if len(m.netURLs) >= maxTrackedNetRequests {
		clear(m.netURLs)
	}
	m.netURLs[p.RequestID] = httpclient.RedactURL(p.Request.URL)
}

func (m *Manager) noteResponse(params json.RawMessage) {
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
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	delete(m.netURLs, p.RequestID)
	if p.Response.Status >= 400 {
		m.console.add(fmt.Sprintf("[network HTTP %d] %s", p.Response.Status, httpclient.RedactURL(p.Response.URL)))
	}
}

func (m *Manager) noteRequestFailed(params json.RawMessage) {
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
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	reqURL := m.netURLs[p.RequestID]
	delete(m.netURLs, p.RequestID)
	switch {
	case reqURL != "":
		m.console.add(fmt.Sprintf("[network failed] %s: %s", reqURL, reason))
	case reason != "":
		m.console.add("[network failed] " + reason)
	}
}
