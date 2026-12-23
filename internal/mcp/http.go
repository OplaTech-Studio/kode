package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	mcpHTTPUserAgent    = "kode-mcp/1.0"
	mcpHTTPAcceptHeader = "application/json, text/event-stream"
	mcpSessionIDHeader  = "Mcp-Session-Id"
	maxMCPSessionIDLen  = 256
	maxHTTPErrorPreview = 200
	// trailingGrace is how long a reply stream is still read after the reply.
	trailingGrace = 100 * time.Millisecond
)

type httpClient struct {
	endpointURL    string
	originScheme   string
	originHost     string
	apiKey         config.Secret
	web            *httpclient.WebClient
	onToolsChanged func()
	scrub          func(string) string

	nextID atomic.Int64
	// leftStream is set once a reply stream had to be left before the server
	// ended it. What the server says on it goes unread, a tools/list_changed
	// too, so from then on every call leaves the tool list due for a check.
	leftStream atomic.Bool

	mu        sync.RWMutex
	sessionID string
	closed    bool
}

func newHTTPClient(
	rawURL string,
	apiKey config.Secret,
	timeout time.Duration,
	baseWebOpts httpclient.WebOptions,
	allowPrivate bool,
	onToolsChanged func(),
	scrub func(string) string,
) (*httpClient, error) {
	trimmed := strings.TrimSpace(rawURL)
	if err := config.CheckBaseURL(trimmed); err != nil {
		return nil, err
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid MCP HTTP URL %q", httpclient.RedactURL(trimmed))
	}
	if parsed.User != nil {
		return nil, httpclient.ErrCredentialsInURL
	}
	if timeout <= 0 {
		timeout = config.DefaultMCPTimeout.Std()
	}

	opts := baseWebOpts
	opts.Timeout = timeout
	opts.HeaderTimeout = timeout // a plain JSON reply sends its headers when the tool is done
	opts.MaxBodyBytes = MaxMCPFrameBytes
	opts.NoRedirects = true
	// A server the user configured in ~/.kode/config.yaml may live on a
	// private network; one a repository defines may not reach into it.
	opts.AllowPrivate = allowPrivate
	opts.AllowLoopback = config.IsLoopbackURL(trimmed)

	return &httpClient{
		endpointURL:    parsed.String(),
		originScheme:   strings.ToLower(parsed.Scheme),
		originHost:     strings.ToLower(parsed.Host),
		apiKey:         apiKey,
		web:            httpclient.NewWebClient(opts),
		onToolsChanged: onToolsChanged,
		scrub:          scrub,
	}, nil
}

func (c *httpClient) Dead() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

func (c *httpClient) Close() error {
	c.mu.Lock()
	c.closed = true
	c.sessionID = ""
	c.mu.Unlock()
	return nil
}

func (c *httpClient) Initialize(ctx context.Context) error {
	var initRes json.RawMessage
	if err := c.call(ctx, "initialize", initializeParams(), &initRes); err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return fmt.Errorf("mcp initialized notification: %w", err)
	}
	return nil
}

func (c *httpClient) ListTools(ctx context.Context) ([]wireToolDef, error) {
	var all []wireToolDef
	cursor := ""
	for page := range maxToolListPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var pageRes wireListToolsResult
		if err := c.call(ctx, "tools/list", params, &pageRes); err != nil {
			return nil, fmt.Errorf("mcp tools/list: %w", err)
		}
		all = append(all, pageRes.Tools...)
		if len(all) > MaxToolsPerServer {
			return nil, fmt.Errorf("server advertised more than %d tools", MaxToolsPerServer)
		}
		if pageRes.NextCursor == "" || pageRes.NextCursor == cursor {
			return all, nil
		}
		if page == maxToolListPages-1 {
			return nil, fmt.Errorf("mcp tools/list exceeded %d pagination pages", maxToolListPages)
		}
		cursor = pageRes.NextCursor
	}
	return all, nil
}

func (c *httpClient) CallTool(ctx context.Context, name string, args json.RawMessage) (wireCallToolResult, error) {
	var parsedArgs any = map[string]any{}
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &parsedArgs); err != nil {
			return wireCallToolResult{}, fmt.Errorf("invalid tool arguments JSON: %w", err)
		}
	}
	params := map[string]any{
		"name":      name,
		"arguments": parsedArgs,
	}
	var out wireCallToolResult
	if err := c.call(ctx, "tools/call", params, &out); err != nil {
		return wireCallToolResult{}, err
	}
	return out, nil
}

func (c *httpClient) notify(ctx context.Context, method string, params any) error {
	return c.postOnly(ctx, rpcOutgoing{JSONRPC: "2.0", Method: method, Params: params})
}

// postOnly sends a message that has no reply; a stream the server opens for it
// is dropped unread.
func (c *httpClient) postOnly(ctx context.Context, msg any) error {
	resp, err := c.postJSON(ctx, msg, func(http.Header, io.Reader) error { return nil })
	if err != nil {
		return err
	}
	c.captureSessionID(resp.Header)
	return nil
}

func (c *httpClient) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	streamCtx, stop := context.WithCancel(ctx)
	defer stop()
	var env *rpcEnvelope
	resp, err := c.postJSON(streamCtx, rpcOutgoing{JSONRPC: "2.0", ID: id, Method: method, Params: params},
		func(header http.Header, body io.Reader) (err error) {
			c.captureSessionID(header) // a request on this stream is answered under its session
			env, err = c.readReply(streamCtx, stop, body, id)
			return err
		})
	if err != nil {
		return err
	}
	c.captureSessionID(resp.Header)
	if c.leftStream.Load() {
		c.toolsChanged()
	}

	if env == nil { // a plain JSON reply
		msgs, err := decodeMessages(resp.Body)
		if err != nil {
			return fmt.Errorf("decode %s HTTP JSON-RPC response: %w", method, c.scrubErr(err))
		}
		i := slices.IndexFunc(msgs, func(m rpcEnvelope) bool { return isReplyTo(m, id) })
		if i < 0 {
			return fmt.Errorf("mismatched JSON-RPC response id on %s", method)
		}
		env = &msgs[i]
	}

	if env.Error != nil {
		return c.scrubErr(env.Error)
	}
	if out != nil && len(env.Result) > 0 && string(bytes.TrimSpace(env.Result)) != "null" {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("decode %s result: %w", method, c.scrubErr(err))
		}
	}
	return nil
}

func (c *httpClient) postJSON(ctx context.Context, payload any, onStream func(http.Header, io.Reader) error) (httpclient.WebResponse, error) {
	if c.Dead() {
		return httpclient.WebResponse{}, errClientClosed
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return httpclient.WebResponse{}, fmt.Errorf("marshal mcp http request: %w", err)
	}
	if len(body) > MaxMCPFrameBytes {
		return httpclient.WebResponse{}, errFrameTooLarge
	}

	headers := map[string]string{
		"User-Agent":   mcpHTTPUserAgent,
		"Content-Type": "application/json",
		"Accept":       mcpHTTPAcceptHeader,
	}
	if !c.apiKey.IsEmpty() {
		headers["Authorization"] = "Bearer " + c.apiKey.Value()
	}
	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	if sid != "" {
		headers[mcpSessionIDHeader] = sid
	}

	resp, err := c.web.Fetch(ctx, httpclient.WebRequest{
		Method:        http.MethodPost,
		URL:           c.endpointURL,
		Headers:       headers,
		Body:          body,
		NoRedirects:   true,
		OnEventStream: onStream,
		OnHop: func(_ context.Context, target *url.URL, isRedirect bool) error {
			if isRedirect {
				return errors.New("HTTP redirects are refused for MCP endpoints")
			}
			if target == nil ||
				!strings.EqualFold(target.Scheme, c.originScheme) ||
				!strings.EqualFold(target.Host, c.originHost) {
				return errors.New("MCP request target origin does not match configured endpoint")
			}
			return nil
		},
	})
	if err != nil {
		return httpclient.WebResponse{}, c.scrubErr(err)
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return httpclient.WebResponse{}, fmt.Errorf("HTTP %d redirect from %s is refused", resp.StatusCode, httpclient.RedactURL(c.endpointURL))
	}
	if resp.StatusCode == http.StatusNotFound && sid != "" {
		// The server forgot this session: the next call reconnects and
		// initializes a new one.
		c.mu.Lock()
		c.closed = true
		c.sessionID = ""
		c.mu.Unlock()
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		preview := c.cleanPreview(string(resp.Body))
		if preview != "" {
			return httpclient.WebResponse{}, fmt.Errorf("MCP HTTP %d from %s: %s", resp.StatusCode, httpclient.RedactURL(c.endpointURL), preview)
		}
		return httpclient.WebResponse{}, fmt.Errorf("MCP HTTP %d from %s", resp.StatusCode, httpclient.RedactURL(c.endpointURL))
	}
	return resp, nil
}

func (c *httpClient) captureSessionID(hdr http.Header) {
	if hdr == nil {
		return
	}
	raw := strings.TrimSpace(hdr.Get(mcpSessionIDHeader))
	if raw == "" || len(raw) > maxMCPSessionIDLen {
		return
	}
	for _, r := range raw {
		if r < 0x21 || r > 0x7e || unicode.IsControl(r) {
			return
		}
	}
	c.mu.Lock()
	if !c.closed {
		c.sessionID = raw
	}
	c.mu.Unlock()
}

func isReplyTo(env rpcEnvelope, id int64) bool {
	gotID, ok := parseRPCID(env.ID)
	return ok && gotID == id && env.Method == ""
}

// readReply returns the reply to wantID as soon as it arrives. A server may keep
// the stream open after it, so stop cuts the stream trailingGrace later: long
// enough for a server to send a tools/list_changed behind the reply and end the
// stream. Requests of the server are answered meanwhile, since it may wait for
// the answer.
func (c *httpClient) readReply(ctx context.Context, stop context.CancelFunc, body io.Reader, wantID int64) (*rpcEnvelope, error) {
	var reply *rpcEnvelope
	// The blank line ends a last event that the server left unterminated.
	events := httpclient.NewSSEScanner(io.MultiReader(body, strings.NewReader("\n\n")), MaxMCPFrameBytes)
	for events.Next() {
		msgs, err := decodeMessages([]byte(events.Event().Data))
		if err != nil {
			continue
		}
		for _, env := range msgs {
			switch {
			case env.Method == "notifications/tools/list_changed":
				c.toolsChanged()
			case env.Method != "" && len(env.ID) > 0:
				_ = c.postOnly(ctx, serverRequestReply(env)) // a server that misses it fails the call
			case reply == nil && isReplyTo(env, wantID):
				reply = &env
				defer time.AfterFunc(trailingGrace, stop).Stop()
			}
		}
	}
	if reply != nil {
		// Without [DONE] the scanner reports the end of the stream this way.
		if !errors.Is(events.Err(), io.ErrUnexpectedEOF) {
			c.leftStream.Store(true)
		}
		return reply, nil
	}
	// An MCP stream ends without the "[DONE]" the scanner waits for.
	if err := events.Err(); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, c.scrubErr(err)
	}
	return nil, errors.New("SSE stream ended without matching JSON-RPC response")
}

func (c *httpClient) toolsChanged() {
	if c.onToolsChanged != nil {
		c.onToolsChanged()
	}
}

func (c *httpClient) cleanPreview(raw string) string {
	clean := c.scrubText(raw)
	clean = ui.ClipOneLine(clean, maxHTTPErrorPreview)
	return clean
}

func (c *httpClient) scrubText(s string) string {
	if !c.apiKey.IsEmpty() && s != "" {
		s = strings.ReplaceAll(s, c.apiKey.Value(), "[REDACTED]")
	}
	if c.scrub != nil && s != "" {
		s = c.scrub(s)
	}
	return s
}

func (c *httpClient) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	clean := c.scrubText(err.Error())
	if clean == err.Error() {
		return err
	}
	return errors.New(clean)
}
