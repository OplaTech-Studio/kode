package browser

// Chrome hands a mailto:, news: or snews: address to whatever application the
// user's machine registers for it, without asking, and has no switch or
// preference that stops it. A page reaches that hand-off by a script, a link, a
// form, a refresh or a redirect, from any frame. Three things close it:
//
//   - a redirect that leaves the web is refused before Chrome follows it;
//   - every other document is handed back to Chrome under a sandbox policy that
//     grants no popups and no top navigation, which binds every frame below it,
//     whatever process or origin the frame has;
//   - that policy does not bind the top document's own navigation, so a listener
//     that runs before the page's scripts cancels it.
//
// Registering a web handler for the scheme looks simpler and is not an option:
// Chrome then makes itself the machine's default application for it.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

const (
	pageSandbox  = "sandbox allow-scripts allow-same-origin allow-forms allow-modals allow-pointer-lock allow-downloads"
	stayOnTheWeb = `navigation.addEventListener("navigate",e=>{if(!/^(https?|about|blob|data|javascript):/i.test(e.destination.url))e.preventDefault()})`
	// maxDocumentBytes keeps a document, once base64 encoded, inside one
	// DevTools message.
	maxDocumentBytes  = 8 << 20
	documentReadBytes = 1 << 20
)

// guardPage turns on request interception and the protections above for the
// page's session before it loads anything. Each one must take effect.
func guardPage(ctx context.Context, cdp *cdpClient, sid string) error {
	for _, step := range []struct {
		method string
		params map[string]any
	}{
		// A service worker answers a navigation without kode seeing the document.
		{"Network.setBypassServiceWorker", map[string]any{"bypass": true}},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": stayOnTheWeb}},
		{"Fetch.enable", map[string]any{"patterns": []map[string]any{
			{"urlPattern": "*"},
			{"urlPattern": "*", "resourceType": "Document", "requestStage": "Response"},
		}}},
	} {
		if err := cdp.Call(ctx, sid, step.method, step.params, nil); err != nil {
			return fmt.Errorf("guard the browser page (%s): %w", step.method, err)
		}
	}
	return nil
}

// pausedRequest is Fetch.requestPaused: before a request is sent or, for a
// document, once its response has arrived.
type pausedRequest struct {
	RequestID    string `json:"requestId"`
	ResourceType string `json:"resourceType"`
	FrameID      string `json:"frameId"`
	Request      struct {
		URL    string `json:"url"`
		Method string `json:"method"`
	} `json:"request"`
	ResponseStatusCode  int              `json:"responseStatusCode"`
	ResponseStatusText  string           `json:"responseStatusText"`
	ResponseErrorReason string           `json:"responseErrorReason"`
	ResponseHeaders     []responseHeader `json:"responseHeaders"`
}

type responseHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (p *pausedRequest) answered() bool {
	return p.ResponseStatusCode != 0 || p.ResponseErrorReason != ""
}

func (p *pausedRequest) header(name string) string {
	for _, h := range p.ResponseHeaders {
		if strings.EqualFold(h.Name, name) {
			return strings.TrimSpace(h.Value)
		}
	}
	return ""
}

// staysOnTheWeb reports whether a redirect to location cannot leave HTTP. An
// address Go cannot parse is refused: Chrome drops characters such as a tab
// from a URL before reading its scheme.
func staysOnTheWeb(location string) bool {
	u, err := url.Parse(location)
	return err == nil && slices.Contains([]string{"", "http", "https"}, u.Scheme)
}

// liveContext is the running operation's context while it lasts, so its time
// limit and cancellation hold, else the connection's.
func liveContext(connCtx context.Context, op *activeBrowserOp) context.Context {
	if op != nil && op.ctx != nil && op.ctx.Err() == nil {
		return op.ctx
	}
	return connCtx
}

// passOnDocument delivers a document within the load limit, or refuses it.
func (m *Manager) passOnDocument(ctx context.Context, cdp *cdpClient, sid string, p *pausedRequest, refuse func(error)) {
	ctx, cancel := context.WithTimeout(ctx, m.opts.LoadTimeout)
	defer cancel()
	if err := deliverDocument(ctx, cdp, sid, p); err != nil {
		refuse(err)
	}
}

// deliverDocument passes a document's response on to Chrome: a redirect that
// stays on the web unchanged, a page under pageSandbox. After an error the
// response must not reach the page.
func deliverDocument(ctx context.Context, cdp *cdpClient, sid string, p *pausedRequest) error {
	status := p.ResponseStatusCode
	redirect := status >= 300 && status < 400 && status != http.StatusNotModified
	if redirect && !staysOnTheWeb(p.header("Location")) {
		return fmt.Errorf("%w: redirect to %s", httpclient.ErrDisallowedScheme, httpclient.RedactURL(p.header("Location")))
	}
	// Nothing here becomes a page: no response, no body, or a download.
	if redirect || p.ResponseErrorReason != "" ||
		slices.Contains([]int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified}, status) ||
		strings.HasPrefix(strings.ToLower(p.header("Content-Disposition")), "attachment") {
		return cdp.Call(ctx, sid, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID}, nil)
	}

	body, err := readDocument(ctx, cdp, sid, p.RequestID)
	if err != nil {
		return err
	}
	// The body arrives decoded, so the headers describing its transfer go.
	headers := []responseHeader{{Name: "Content-Security-Policy", Value: pageSandbox}}
	for _, h := range p.ResponseHeaders {
		switch strings.ToLower(h.Name) {
		case "content-length", "content-encoding", "transfer-encoding":
		default:
			headers = append(headers, h)
		}
	}
	phrase := p.ResponseStatusText
	if phrase == "" {
		phrase = http.StatusText(status)
	}
	if phrase == "" {
		phrase = "Status"
	}
	return cdp.Call(ctx, sid, "Fetch.fulfillRequest", map[string]any{
		"requestId":       p.RequestID,
		"responseCode":    status,
		"responsePhrase":  phrase,
		"responseHeaders": headers,
		"body":            base64.StdEncoding.EncodeToString(body),
	}, nil)
}

// readDocument reads a paused response's body, up to maxDocumentBytes.
func readDocument(ctx context.Context, cdp *cdpClient, sid, requestID string) ([]byte, error) {
	var taken struct {
		Stream string `json:"stream"`
	}
	if err := cdp.Call(ctx, sid, "Fetch.takeResponseBodyAsStream", map[string]any{"requestId": requestID}, &taken); err != nil {
		return nil, fmt.Errorf("read the page: %w", err)
	}
	// A stream left open is dropped with the page's session.
	defer func() { _ = cdp.Call(ctx, sid, "IO.close", map[string]any{"handle": taken.Stream}, nil) }()

	var body []byte
	for {
		var chunk struct {
			Data          string `json:"data"`
			Base64Encoded bool   `json:"base64Encoded"`
			EOF           bool   `json:"eof"`
		}
		if err := cdp.Call(ctx, sid, "IO.read", map[string]any{"handle": taken.Stream, "size": documentReadBytes}, &chunk); err != nil {
			return nil, fmt.Errorf("the page did not finish sending: %w", err)
		}
		data := []byte(chunk.Data)
		if chunk.Base64Encoded {
			var err error
			if data, err = base64.StdEncoding.DecodeString(chunk.Data); err != nil {
				return nil, fmt.Errorf("read the page: %w", err)
			}
		}
		if body = append(body, data...); len(body) > maxDocumentBytes {
			return nil, errors.New("the page is larger than 8 MiB")
		}
		if chunk.EOF {
			return body, nil
		}
	}
}
