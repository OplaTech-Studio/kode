package browser

// The requests of the pages, as Chrome reports them.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxTrackedRequests = 250
	maxListedRequests  = 100
	maxHeaderRunes     = 600
	maxPostBytes       = 64 << 10
	maxBodyBytes       = 72 << 10
	// scrubMargin is what is left out at the end of a body that is cut, where
	// a secret may have lost what tells that it is one.
	scrubMargin = 8 << 10
)

// networkLimits bounds what Chrome keeps of the bodies. One that is larger
// than a message to kode may be would end the connection.
var networkLimits = map[string]any{"maxPostDataSize": maxPostBytes, "maxResourceBufferSize": 1 << 20, "maxTotalBufferSize": 16 << 20}

// netRequest is a request of a page. One that was redirected is several.
type netRequest struct {
	number      int
	id, session string // what Chrome knows it by
	kind        string
	netSent
	answer        netAnswer
	started, took float64 // in seconds; took is 0 before the end
	bytes         float64 // that went over the network
	failed        string
}

type netSent struct {
	Method   string            `json:"method"`
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers"`
	PostData string            `json:"postData"`
	HasPost  bool              `json:"hasPostData"`
}

type netAnswer struct {
	URL      string            `json:"url"`
	Status   int               `json:"status"`
	MimeType string            `json:"mimeType"`
	Headers  map[string]string `json:"headers"`
}

// netEvent is what the events about a request have in common.
type netEvent struct {
	RequestID string  `json:"requestId"`
	Timestamp float64 `json:"timestamp"`
}

func (m *Manager) noteRequest(sessionID string, params json.RawMessage) {
	var p struct {
		netEvent
		Type             string     `json:"type"`
		Request          netSent    `json:"request"`
		RedirectResponse *netAnswer `json:"redirectResponse"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" || p.Request.URL == "" {
		return
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if before := t.request(p.RequestID); before != nil && p.RedirectResponse != nil {
		before.answer = *p.RedirectResponse
		before.took = p.Timestamp - before.started
	}
	if len(t.requests) >= maxTrackedRequests {
		t.requests = slices.Delete(t.requests, 0, 1)
	}
	t.lastRequest++
	t.requests = append(t.requests, &netRequest{
		number: t.lastRequest, id: p.RequestID, session: sessionID, kind: p.Type, netSent: p.Request, started: p.Timestamp,
	})
}

func (m *Manager) noteResponse(sessionID string, params json.RawMessage) {
	var p struct {
		netEvent
		Type     string    `json:"type"`
		FrameID  string    `json:"frameId"`
		Response netAnswer `json:"response"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	t := m.lockSession(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if r := t.request(p.RequestID); r != nil {
		r.answer = p.Response
	}
	if p.Type == "Document" && p.FrameID == t.targetID {
		t.answered = p.Response.Status
	}
	if p.Response.Status >= 400 {
		t.console.add(fmt.Sprintf("[network HTTP %d] %s", p.Response.Status, scrubURL(p.Response.URL)))
	}
}

func (m *Manager) noteRequestFinished(sessionID string, params json.RawMessage) {
	var p struct {
		netEvent
		EncodedDataLength float64 `json:"encodedDataLength"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	if t := m.lockSession(sessionID); t != nil {
		if r := t.request(p.RequestID); r != nil {
			r.took, r.bytes = p.Timestamp-r.started, p.EncodedDataLength
		}
		m.stateMu.Unlock()
	}
}

func (m *Manager) noteRequestFailed(sessionID string, params json.RawMessage) {
	var p struct {
		netEvent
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
	switch r := t.request(p.RequestID); {
	case r != nil:
		r.failed, r.took = cmp.Or(reason, "failed"), p.Timestamp-r.started
		t.console.add(fmt.Sprintf("[network failed] %s: %s", scrubURL(r.URL), reason))
	case reason != "":
		t.console.add("[network failed] " + reason)
	}
}

// request returns the latest request that Chrome knows by id, or nil. The
// caller holds stateMu.
func (t *tab) request(id string) *netRequest {
	for _, r := range slices.Backward(t.requests) {
		if r.id == id {
			return r
		}
	}
	return nil
}

func (r *netRequest) line() string {
	status := "pending"
	switch {
	case r.failed != "":
		status = "failed: " + r.failed
	case r.answer.Status != 0:
		status = strconv.Itoa(r.answer.Status)
	}
	line := fmt.Sprintf("%d %s %s", r.number, r.Method, status)
	for _, part := range []string{strings.ToLower(r.kind), r.answer.MimeType} {
		if part != "" {
			line += " " + part
		}
	}
	if r.took > 0 {
		line += fmt.Sprintf(" %.0f ms", r.took*1000)
	}
	if r.bytes > 0 {
		line += fmt.Sprintf(" %.0f bytes", r.bytes)
	}
	return ui.ClipOneLine(line, maxAXTextRunes) + " " + ui.ClipOneLine(scrubURL(r.URL), maxAXTextRunes)
}

// listRequests returns a line for each of the latest requests of the page of ac.
func (m *Manager) listRequests(ac tools.AgentContext) []string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	t := m.bindTab(ac)
	if t == nil {
		return nil
	}
	var lines []string
	for _, r := range t.requests[max(0, len(t.requests)-maxListedRequests):] {
		lines = append(lines, r.line())
	}
	return lines
}

// showRequest returns what is known of one request of the page. The values of
// names that say they hold a secret are left out, as is what looks like one.
func (m *Manager) showRequest(ctx context.Context, ac tools.AgentContext, which string) (tools.CallOutput, error) {
	return m.onPage(ctx, ac, "browser_console", func(c *pageCall) (tools.CallOutput, error) {
		m.stateMu.Lock()
		i := slices.IndexFunc(c.tab.requests, func(r *netRequest) bool { return strconv.Itoa(r.number) == which })
		var r netRequest
		if i >= 0 {
			r = *c.tab.requests[i]
		}
		m.stateMu.Unlock()
		if i < 0 {
			return refusal(fmt.Sprintf("browser_console: this tab has no request %q (or no longer); request \"list\" shows them", ui.ClipOneLine(which, 24)), "unknown request"), nil
		}
		body := r.line() + "\n\nrequest headers:\n" + headerLines(r.Headers)
		switch {
		case r.PostData != "":
			body += "\nrequest body:\n" + scrubBody(r.PostData) + "\n"
		case r.HasPost:
			body += fmt.Sprintf("\nrequest body: not shown, as it is no text or longer than %d KiB\n", maxPostBytes>>10)
		}
		if r.answer.Status != 0 {
			body += "\nresponse headers:\n" + headerLines(r.answer.Headers) + "\n" + c.responseBody(&r)
		}
		return tools.CallOutput{Content: formatConsoleBlock(body), Summary: "request " + which}, nil
	})
}

func (c *pageCall) responseBody(r *netRequest) string {
	var resp struct {
		Body          string `json:"body"`
		Base64Encoded bool   `json:"base64Encoded"`
	}
	if err := c.callOn(elementTarget{session: r.session}, "Network.getResponseBody", map[string]any{"requestId": r.id}, &resp); err != nil {
		// Chrome drops the bodies of a page that was left, and large ones.
		return "response body: Chrome does not have it (any more)"
	}
	if resp.Base64Encoded {
		return fmt.Sprintf("response body: not shown, as %s is no text", cmp.Or(r.answer.MimeType, "it"))
	}
	if resp.Body == "" {
		return "response body: empty"
	}
	return "response body:\n" + scrubBody(resp.Body)
}

func headerLines(headers map[string]string) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		value := headers[name]
		if secretHeaderRe.MatchString(name) {
			value = redacted
		}
		b.WriteString(ui.ClipOneLine(memory.ScrubSecrets(scrubPairs(name+": "+value)), maxHeaderRunes) + "\n")
	}
	return b.String()
}

const (
	redacted = "[redacted]"
	// secretName is in the names of what is a secret. Those of URLs and forms
	// have some more, which say something else in JSON.
	secretName = `(?:authoriz|cookie|token|secret|passw|pwd|passphrase|passcode|credential|session|csrf|xsrf|jwt|signature|` +
		`auth(?:[^a-z]|$)|(?:api|auth|access|private|client|subscription)[-_]?key|\botp\b|\bcvv\b|\bcvc\b)`
	secretParam = `(?:[^=&?#\s]*` + secretName + `[^=&?#\s]*|sig|sid|key|code|pin|pass)`
)

var (
	secretHeaderRe = regexp.MustCompile(`(?i)` + secretName)
	secretParamRe  = regexp.MustCompile(`(?im)((?:^|[?&#;])` + secretParam + `=)[^&#\s"'<>]+`)
	// secretFieldRes match the string of a JSON member, the same in a string
	// that holds JSON, the field of a multipart form, and what an element of
	// HTML has before or after its name. The groups stay.
	secretFieldRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)("[^"\\]*` + secretName + `[^"\\]*"\s*:\s*")(?:[^"\\]|\\.)+`),
		regexp.MustCompile(`(?i)(\\"[^"\\]*` + secretName + `[^"\\]*\\"\s*:\s*\\")[^"\\]+`),
		regexp.MustCompile(`(?i)(\bname="[^"]*` + secretName + `[^"]*"[^\r\n]*\r?\n(?:[^\r\n]+\r?\n)*\r?\n)[^\r\n]+`),
		regexp.MustCompile(`(?i)(<[^>]*\bname=["']?[^"'>\s]*` + secretName + `[^>]*\b(?:value|content)=["']?)[^"'>\s]+`),
		regexp.MustCompile(`(?i)(<[^>]*\b(?:value|content)=["']?)[^"'>\s]+(["'\s][^>]*\bname=["']?[^"'>\s]*` + secretName + `)`),
	}
)

func scrubURL(raw string) string {
	return memory.ScrubSecrets(scrubPairs(httpclient.RedactURL(raw)))
}

func scrubPairs(s string) string {
	return secretParamRe.ReplaceAllString(s, "${1}"+redacted)
}

// scrubBody returns the beginning of text without the secrets in it.
func scrubBody(text string) string {
	cut := len(text) > maxBodyBytes
	text = textutil.TruncateUTF8(text, maxBodyBytes)
	for _, re := range secretFieldRes {
		text = re.ReplaceAllString(text, "${1}"+redacted+"${2}")
	}
	text = memory.ScrubSecrets(scrubPairs(text))
	if cut {
		text = textutil.TruncateUTF8(text, max(0, len(text)-scrubMargin)) + "\n... [the rest is not shown]"
	}
	return text
}
