package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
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
	resp, err := c.postJSON(ctx, rpcOutgoing{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	c.captureSessionID(resp.Header)
	return nil
}

func (c *httpClient) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	resp, err := c.postJSON(ctx, rpcOutgoing{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	c.captureSessionID(resp.Header)

	mediaType := parseHTTPMediaType(resp.ContentType)
	var env rpcEnvelope
	switch mediaType {
	case "text/event-stream":
		parsed, sseErr := c.extractResponseFromSSE(resp.Body, id)
		if sseErr != nil {
			return c.scrubErr(sseErr)
		}
		env = parsed
	default:
		if err := json.Unmarshal(bytes.TrimSpace(resp.Body), &env); err != nil {
			return fmt.Errorf("decode %s HTTP JSON-RPC response: %w", method, c.scrubErr(err))
		}
		gotID, ok := parseRPCID(env.ID)
		if !ok || gotID != id {
			return fmt.Errorf("mismatched JSON-RPC response id on %s", method)
		}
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

func (c *httpClient) postJSON(ctx context.Context, payload any) (httpclient.WebResponse, error) {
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
		Method:      http.MethodPost,
		URL:         c.endpointURL,
		Headers:     headers,
		Body:        body,
		NoRedirects: true,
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

func (c *httpClient) extractResponseFromSSE(body []byte, wantID int64) (rpcEnvelope, error) {
	reader := bufio.NewReader(bytes.NewReader(body))
	var dataBuf strings.Builder
	hasData := false
	var matched *rpcEnvelope

	processEvent := func() {
		if !hasData {
			return
		}
		raw := strings.TrimSpace(dataBuf.String())
		dataBuf.Reset()
		hasData = false
		if raw == "" || raw == "[DONE]" {
			return
		}
		var env rpcEnvelope
		if json.Unmarshal([]byte(raw), &env) != nil {
			return
		}
		if env.Method == "notifications/tools/list_changed" && c.onToolsChanged != nil {
			c.onToolsChanged()
		}
		if len(env.ID) > 0 && env.Method == "" {
			if gotID, ok := parseRPCID(env.ID); ok && gotID == wantID {
				cp := env
				matched = &cp
			}
		}
	}

	for {
		lineBytes, err := readBoundedJSONLine(reader, MaxMCPFrameBytes)
		if len(lineBytes) > 0 {
			line := strings.TrimRight(string(lineBytes), "\r\n")
			switch {
			case line == "":
				processEvent()
			case strings.HasPrefix(line, ":"):
				// SSE comment / heartbeat
			default:
				field, val, found := strings.Cut(line, ":")
				if found {
					val = strings.TrimPrefix(val, " ")
				}
				if field == "data" {
					if hasData {
						dataBuf.WriteByte('\n')
					}
					dataBuf.WriteString(val)
					hasData = true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			processEvent()
			break
		}
		if err != nil {
			return rpcEnvelope{}, err
		}
	}

	if matched == nil {
		return rpcEnvelope{}, errors.New("SSE stream ended without matching JSON-RPC response")
	}
	return *matched, nil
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

func parseHTTPMediaType(contentType string) string {
	trimmed := strings.TrimSpace(contentType)
	if trimmed == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		if semi := strings.IndexByte(trimmed, ';'); semi >= 0 {
			trimmed = trimmed[:semi]
		}
		return strings.ToLower(strings.TrimSpace(trimmed))
	}
	return strings.ToLower(strings.TrimSpace(mt))
}
