package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestWebClientFetchStopsAtEarlyChecks(t *testing.T) {
	t.Parallel()

	publicOnly := httpclient.NewWebClient(httpclient.WebOptions{
		LookupAddr: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dialer should not run")
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := publicOnly.Fetch(ctx, httpclient.WebRequest{URL: "https://public.test/"}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Fetch error = %v, want context.Canceled", err)
	}
	hopErr := errors.New("person said no")
	_, err := publicOnly.Fetch(context.Background(), httpclient.WebRequest{
		URL:   "https://public.test/",
		OnHop: func(context.Context, *url.URL, bool) error { return hopErr },
	})
	if !errors.Is(err, hopErr) {
		t.Errorf("OnHop refusal error = %v, want %v", err, hopErr)
	}
	if _, err := publicOnly.Fetch(context.Background(), httpclient.WebRequest{
		URL:    "https://public.test/",
		Method: "BAD METHOD",
	}); err == nil || !strings.Contains(err.Error(), "build request") {
		t.Errorf("invalid method error = %v, want build request failure", err)
	}
}

func TestWebClientFetchSendsBodyAndDropsCookieHeader(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("Cookie header reached server: %q", r.Header.Get("Cookie"))
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "payload" {
			t.Errorf("body = %q, want payload", body)
		}
		_, _ = io.WriteString(w, "done")
	}))
	t.Cleanup(srv.Close)

	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true})
	resp, err := client.Fetch(context.Background(), httpclient.WebRequest{
		URL:     srv.URL + "/",
		Method:  http.MethodPost,
		Body:    []byte("payload"),
		Headers: map[string]string{"Cookie": "session=secret", "X-Test": "yes"},
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(resp.Body) != "done" {
		t.Fatalf("response body = %q", resp.Body)
	}
}

func TestWebClientFetchRefusesOversizedEventStream(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Repeat("x", 256)+"\n\n")
	}))
	t.Cleanup(srv.Close)

	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, MaxBodyBytes: 64})
	_, err := client.Fetch(context.Background(), httpclient.WebRequest{
		URL: srv.URL + "/",
		OnEventStream: func(_ http.Header, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		},
	})
	if !errors.Is(err, httpclient.ErrBodyTooLarge) {
		t.Fatalf("event stream error = %v, want ErrBodyTooLarge", err)
	}
}
