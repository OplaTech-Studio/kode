// Package httpclient provides pooled outbound HTTP calls, bounded JSON body reads,
// and memory-bounded Server-Sent Events (SSE) scanning.
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMaxBodyBytes = 10 << 20 // 10 MiB
	maxDrainBytes       = 4096
)

// ErrBodyTooLarge is returned when a non-streaming response exceeds 10 MiB.
var ErrBodyTooLarge = errors.New("http response body exceeds limit")

// StatusError reports a non-2xx HTTP status from an upstream endpoint.
type StatusError struct {
	StatusCode int
	Body       string
	// RetryAfter is how long the server asked callers to wait, 0 when it did
	// not say.
	RetryAfter time.Duration
	// ShouldRetry is what the server says of another try, nil when it does not.
	// It knows better than the status: a quota that is used up is a 429 too.
	ShouldRetry *bool
}

// NewStatusError returns the error for resp, whose body starts with body.
func NewStatusError(resp *http.Response, body string) *StatusError {
	e := &StatusError{StatusCode: resp.StatusCode, Body: body, RetryAfter: retryAfter(resp.Header)}
	if again, err := strconv.ParseBool(resp.Header.Get("X-Should-Retry")); err == nil {
		e.ShouldRetry = &again
	}
	return e
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("upstream http status %d", e.StatusCode)
	}
	return fmt.Sprintf("upstream http status %d: %s", e.StatusCode, e.Body)
}

// retryAfter reads the Retry-After header, which holds seconds or a date, and
// before it the exact one of OpenAI.
func retryAfter(h http.Header) time.Duration {
	if ms, err := strconv.ParseInt(h.Get("Retry-After-Ms"), 10, 32); err == nil {
		return max(0, time.Duration(ms)*time.Millisecond)
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if secs, err := strconv.ParseInt(raw, 10, 32); err == nil {
		return max(0, time.Duration(secs)*time.Second)
	}
	if at, err := http.ParseTime(raw); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}

// isRetryableStatus reports whether statusCode is a transient upstream status:
// 408 and 424, with which Amazon Bedrock says that its model timed out or failed,
// 429, or any 5xx but 501, which stays what it is.
func isRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout, http.StatusFailedDependency, http.StatusTooManyRequests:
		return true
	case http.StatusNotImplemented:
		return false
	}
	return statusCode >= http.StatusInternalServerError
}

// IsRetryableError reports whether err represents a transient HTTP or transport failure
// eligible for retry (excluding cancellation). A dial or header timeout of the
// client also matches context.DeadlineExceeded, so a deadline is retryable here;
// Retry itself stops once the caller's context has ended.
func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}

	if err, ok := errors.AsType[*StatusError](err); ok {
		if err.ShouldRetry != nil {
			return *err.ShouldRetry
		}
		return isRetryableStatus(err.StatusCode)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true // server closed the connection mid-response
	}
	// http.Client wraps every failure in *url.Error, which itself satisfies
	// net.Error; look inside it so bad schemes and TLS failures are not retried.
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	_, ok := errors.AsType[net.Error](err)
	return ok || lostConnection(err)
}

// lostConnection reports whether the server or a gateway before it has ended the
// connection or this request on it. net/http does not export the types of these
// errors, and none of them is a net.Error.
func lostConnection(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		text := err.Error()
		if slices.ContainsFunc([]string{"http: server closed idle connection", "http2: ", "stream error: stream ID "}, func(begin string) bool {
			return strings.HasPrefix(text, begin)
		}) {
			return true
		}
	}
	return false
}

// Option configures a Client.
type Option func(*Client)

// WithTransport overrides the underlying http.RoundTripper.
func WithTransport(rt http.RoundTripper) Option {
	return func(c *Client) {
		if rt != nil {
			c.httpClient.Transport = rt
		}
	}
}

// Client is a concurrency-safe pooled HTTP client constructed once in bootstrap.
type Client struct {
	httpClient *http.Client
}

// A connection dies without a word when the computer sleeps, changes its network, or a router forgets it. One
// that has brought nothing for quiet is asked whether it is there, and given up when lost goes by without an
// answer. HTTP/2 puts every request on the one connection that there is, so each new try, and those of all
// agents, went into the dead one too, until the system gave it up after many minutes.
const (
	quiet = 30 * time.Second
	lost  = 15 * time.Second
)

// dialer opens the connections of all clients.
func dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: quiet, Interval: lost / 3, Count: 3}}
}

func askWhenQuiet() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: quiet, PingTimeout: lost}
}

// DefaultTransport returns a pooled http.Transport tuned for both JSON calls and SSE streaming.
func DefaultTransport(responseHeaderTimeout time.Duration) *http.Transport {
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = 30 * time.Second
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer(5 * time.Second).DialContext,
		ForceAttemptHTTP2:     true,
		HTTP2:                 askWhenQuiet(),
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// New constructs a pooled outbound Client.
func New(opts ...Option) *Client {
	c := &Client{
		httpClient: &http.Client{
			Transport: DefaultTransport(30 * time.Second),
			// Never follow redirects: Go keeps Authorization on a same-host
			// https->http hop and a 307 resends the request body. A 3xx comes
			// back as a StatusError instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Do sends req without following redirects. Callers set credentials on each
// request (never as client-wide defaults, which would follow the client to any
// URL) and own closing resp.Body.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	return c.httpClient.Do(req)
}

// DoJSON sends an optional JSON body and decodes a 2xx JSON response into respOut.
func (c *Client) DoJSON(ctx context.Context, method, url string, reqBody, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if respOut != nil {
		req.Header.Set("Accept", "application/json")
	}

	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, defaultMaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if int64(len(data)) > defaultMaxBodyBytes {
		return ErrBodyTooLarge
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := string(data)
		if runes := []rune(snippet); len(runes) > 256 {
			snippet = string(runes[:256])
		}
		return NewStatusError(resp, snippet)
	}
	if respOut != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}
