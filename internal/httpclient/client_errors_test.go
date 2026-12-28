package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStatusErrorTextAndDefaults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  *httpclient.StatusError
		want string
	}{
		{"without body", &httpclient.StatusError{StatusCode: 503}, "upstream http status 503"},
		{"with body", &httpclient.StatusError{StatusCode: 400, Body: "bad input"}, "upstream http status 400: bad input"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("%s: Error() = %q, want %q", tc.name, got, tc.want)
		}
	}
	if tr := httpclient.DefaultTransport(0); tr.ResponseHeaderTimeout != 30*time.Second {
		t.Errorf("DefaultTransport(0) header timeout = %v, want 30s", tr.ResponseHeaderTimeout)
	}
}

func TestDoJSONReportsRequestAndResponseFailures(t *testing.T) {
	t.Parallel()

	okBody := func(body io.Reader) roundTripFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}, nil
		}
	}
	notFound := func(body io.Reader) roundTripFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(body)}, nil
		}
	}
	transportErr := errors.New("connection refused")
	longBody := strings.Repeat("é", 300)

	tests := []struct {
		name      string
		base      string
		method    string
		body      any
		transport http.RoundTripper
		want      string
	}{
		{"request body cannot be marshaled", "https://example.test", http.MethodPost, map[string]any{"ch": make(chan int)}, nil, "marshal request"},
		{"URL cannot be built", "://missing-host", http.MethodGet, nil, nil, "build request"},
		{"transport refuses connection", "https://example.test", http.MethodGet, nil, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, transportErr }), transportErr.Error()},
		{"response body is unreadable", "https://example.test", http.MethodGet, nil, okBody(iotest.ErrReader(errors.New("disk gone"))), "read response"},
		{"response is not JSON", "https://example.test", http.MethodGet, nil, okBody(strings.NewReader("{not json")), "decode response"},
		{"error body is cut to 256 runes", "https://example.test", http.MethodGet, nil, notFound(strings.NewReader(longBody)), "status 400"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var c *httpclient.Client
			if tt.transport != nil {
				c = httpclient.New(httpclient.WithTransport(tt.transport))
			} else {
				c = httpclient.New()
			}
			var out any
			err := c.DoJSON(context.Background(), tt.method, tt.base, tt.body, &out)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DoJSON error = %v, want it to mention %q", err, tt.want)
			}
			if tt.name == "error body is cut to 256 runes" {
				status, ok := errors.AsType[*httpclient.StatusError](err)
				if !ok || utf8.RuneCountInString(status.Body) != 256 || !utf8.ValidString(status.Body) {
					t.Fatalf("StatusError = %#v, want 256 valid runes", err)
				}
			}
		})
	}
}
