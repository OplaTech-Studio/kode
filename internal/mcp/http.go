package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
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
	endpointURL  string
	writtenURL   string // with the names of variables in place of their values
	headers      map[string]string
	originScheme string
	originHost   string
	apiKey       config.Secret
	signIn       *tokenSource // instead of apiKey; nil for a server that takes none
	web          *httpclient.WebClient
	onChanged    func()
	scrub        func(string) string

	nextID atomic.Int64
	// leftStream is set once a reply stream had to be left before the server
	// ended it. What the server says on it goes unread, a list_changed too,
	// so from then on every call leaves the offer due for a check.
	leftStream atomic.Bool

	mu        sync.RWMutex
	sessionID string
	closed    bool
}

// webOptions are those of the requests to the server at rawURL and to where it
// signs in.
func webOptions(base httpclient.WebOptions, rawURL string, timeout time.Duration, allowPrivate bool, maxBody int64) httpclient.WebOptions {
	base.Timeout = timeout
	base.HeaderTimeout = timeout // a plain JSON reply sends its headers when the tool is done
	base.MaxBodyBytes = maxBody
	base.NoRedirects = true
	// A server the user configured in ~/.kode/config.yaml may live on a
	// private network; one a repository defines may not reach into it.
	base.AllowPrivate = allowPrivate
	base.AllowLoopback = config.IsLoopbackURL(rawURL)
	return base
}

func (m *Manager) openHTTPClient(srv *managedServer, onChanged func()) (*httpClient, error) {
	if err := srv.cfg.CheckURL(); err != nil {
		return nil, err
	}
	filled := srv.cfg.Filled()
	trimmed := strings.TrimSpace(filled.URL)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid MCP HTTP URL %q", httpclient.RedactURL(srv.cfg.URL))
	}
	if parsed.User != nil {
		return nil, httpclient.ErrCredentialsInURL
	}
	c := &httpClient{
		endpointURL:  parsed.String(),
		writtenURL:   srv.cfg.URL,
		headers:      make(map[string]string, len(filled.Headers)),
		originScheme: strings.ToLower(parsed.Scheme),
		originHost:   strings.ToLower(parsed.Host),
		apiKey:       srv.cfg.APIKey,
		web:          httpclient.NewWebClient(webOptions(m.opts.HTTPTransport, trimmed, callTimeout(srv.cfg), !srv.source.IsProject(), MaxMCPFrameBytes)),
		onChanged:    onChanged,
		scrub:        func(s string) string { return m.scrubFrom(srv, s) },
	}
	for name, value := range filled.Headers {
		c.headers[http.CanonicalHeaderKey(name)] = value.Value()
	}
	if m.takesSignIn(srv) {
		c.signIn = &tokenSource{m: m, srv: srv}
	}
	return c, nil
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
		if ctx.Err() != nil && method != "initialize" { // which may not be cancelled
			c.cancel(ctx, id)
		}
		return err
	}
	c.captureSessionID(resp.Header)
	if c.leftStream.Load() {
		c.offerChanged()
	}

	if env == nil { // a plain JSON reply
		msgs, err := decodeMessages(resp.Body)
		i := slices.IndexFunc(msgs, func(m rpcEnvelope) bool { return isReplyTo(m, id) })
		if i < 0 { // an error about the request as a whole has no id
			i = slices.IndexFunc(msgs, func(m rpcEnvelope) bool { return m.Error != nil })
		}
		if err != nil || i < 0 {
			return addressError{fmt.Errorf("what came from %s is no MCP message: %s", httpclient.RedactURL(c.writtenURL), c.cleanPreview(string(resp.Body)))}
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

	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	resp, err := c.sendSignedIn(ctx, body, sid, onStream)
	if err != nil {
		return httpclient.WebResponse{}, c.scrubErr(err)
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return httpclient.WebResponse{}, addressError{c.movedTo(resp)}
	}
	if sid != "" && forgotSession(resp) {
		// It did not act on the request either: CallTool connects anew and asks again.
		_ = c.Close()
		return httpclient.WebResponse{}, errSessionGone
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		err := fmt.Errorf("MCP HTTP %d from %s", resp.StatusCode, httpclient.RedactURL(c.writtenURL))
		if preview := c.cleanPreview(string(resp.Body)); preview != "" {
			err = fmt.Errorf("%w: %s", err, preview)
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			err = addressError{err}
		}
		return httpclient.WebResponse{}, err
	}
	return resp, nil
}

// addressError is one that a wrong url of the server explains.
type addressError struct{ error }

// movedTo names where a redirect leads, which kode does not follow: the user has to have
// written the address that gets their key. What follows a question mark stays out: it may hold
// a key, encoded in another way than the one that kode would know again.
func (c *httpClient) movedTo(resp httpclient.WebResponse) error {
	if base, err := url.Parse(c.endpointURL); err == nil {
		target, err := base.Parse(resp.Header.Get("Location"))
		if err == nil {
			base.RawQuery, target.RawQuery = "", ""
		}
		if err == nil && target.String() != base.String() {
			return fmt.Errorf("the server is at another address: %s", c.scrubText(httpclient.RedactURL(target.String())))
		}
	}
	return fmt.Errorf("HTTP %d redirect from %s is refused", resp.StatusCode, httpclient.RedactURL(c.writtenURL))
}

// cancelPatience is how long a server may take to hear that a call is cancelled.
const cancelPatience = 5 * time.Second

// cancel has the server stop call id, without waiting for it. A connection that breaks says
// nothing to a server: it may have been the network.
func (c *httpClient) cancel(ctx context.Context, id int64) {
	body, err := json.Marshal(cancelNotice(id))
	if err != nil {
		return
	}
	c.mu.RLock()
	sid := c.sessionID // before the client is closed, as one that timed out is
	c.mu.RUnlock()
	go func() {
		defer crash.Recover()
		ctx, done := context.WithTimeout(context.WithoutCancel(ctx), cancelPatience)
		defer done()
		token, ok := c.apiKey.Value(), true
		if c.signIn != nil { // no token is renewed for this: a server that refused the old one has nothing to stop
			token, ok = c.signIn.atHand()
		}
		if !ok {
			return
		}
		_, _ = c.send(ctx, body, sid, token, func(http.Header, io.Reader) error { return nil })
	}()
}

// forgotSession reports whether a server answers that it does not know the session of a
// request, as after it was started again. The specification has it say 404; servers made
// with the official SDKs say 400, in words. A request is sent again for that, so a tool that
// answers 400 about a session of its own, such as one of a shop, must not be taken for it.
func forgotSession(resp httpclient.WebResponse) bool {
	return resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest && unknownSession.Match(resp.Body)
}

var unknownSession = regexp.MustCompile(`(?i)\bsession[ -]id\b|\bsession not found\b`)

// sendSignedIn sends body with the API key or, for a server that the user signs
// in to, with the token of that. A token that the server does not take is
// renewed once.
func (c *httpClient) sendSignedIn(ctx context.Context, body []byte, sid string, onStream func(http.Header, io.Reader) error) (httpclient.WebResponse, error) {
	if c.signIn == nil {
		return c.send(ctx, body, sid, c.apiKey.Value(), onStream)
	}
	token, err := c.signIn.token(ctx, "")
	if err != nil {
		return httpclient.WebResponse{}, err
	}
	resp, err := c.send(ctx, body, sid, token, onStream)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && token != "" {
		if token, err = c.signIn.token(ctx, token); err != nil {
			return resp, err
		}
		if token != "" {
			resp, err = c.send(ctx, body, sid, token, onStream)
		}
	}
	if err != nil || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return resp, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = c.Close() // the next call connects again, and says what is missing
	}
	return resp, c.signIn.refusedFor(resp.StatusCode, resp.Header)
}

func (c *httpClient) send(ctx context.Context, body []byte, sid, bearer string, onStream func(http.Header, io.Reader) error) (httpclient.WebResponse, error) {
	headers := maps.Clone(c.headers)
	// What the protocol needs is kode's to say, also where the entry names it.
	delete(headers, mcpSessionIDHeader)
	headers["User-Agent"] = mcpHTTPUserAgent
	headers["Content-Type"] = "application/json"
	headers["Accept"] = mcpHTTPAcceptHeader
	if bearer != "" {
		headers["Authorization"] = "Bearer " + bearer
	}
	if sid != "" {
		headers[mcpSessionIDHeader] = sid
	}

	return c.web.Fetch(ctx, httpclient.WebRequest{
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
			case isOfferChange(env.Method):
				c.offerChanged()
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

func (c *httpClient) offerChanged() {
	if c.onChanged != nil {
		c.onChanged()
	}
}

var pageTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// cleanPreview is the start of what a server said, and of a web page its title.
func (c *httpClient) cleanPreview(raw string) string {
	clean := c.scrubText(raw)
	if start := strings.ToLower(strings.TrimSpace(clean)); strings.HasPrefix(start, "<!doctype html") || strings.HasPrefix(start, "<html") {
		title := pageTitle.FindStringSubmatch(clean)
		if clean = "a web page"; title != nil {
			clean += " (" + strings.TrimSpace(title[1]) + ")"
		}
	}
	clean = ui.ClipOneLine(clean, maxHTTPErrorPreview)
	return clean
}

func (c *httpClient) scrubText(s string) string {
	if c.endpointURL != c.writtenURL {
		s = strings.ReplaceAll(s, c.endpointURL, c.writtenURL)
	}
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
