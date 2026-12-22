package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// OnEventStream reads a successful event stream while the server still has it
// open, under the body size limit. Any other response is collected as usual.
func TestWebClientStreamsEventResponses(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		switch r.URL.Path {
		case "/refused":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "gone")
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", 2048))
		default:
			_, _ = io.WriteString(w, "data: first\n")
			_ = http.NewResponseController(w).Flush()
			<-release
		}
	}))
	t.Cleanup(srv.Close)
	client := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, Timeout: 5 * time.Second, MaxBodyBytes: 1024})

	var streamed string
	fetch := func(path string) (httpclient.WebResponse, error) {
		streamed = ""
		return client.Fetch(context.Background(), httpclient.WebRequest{
			URL: srv.URL + path,
			OnEventStream: func(_ http.Header, body io.Reader) error {
				line := make([]byte, len("data: first\n"))
				n, err := io.ReadFull(body, line)
				streamed = string(line[:n])
				if path == "/open" {
					close(release) // only now may the server end the stream
					return err
				}
				_, err = io.Copy(io.Discard, body)
				return err
			},
		})
	}

	resp, err := fetch("/open")
	if err != nil || streamed != "data: first\n" || len(resp.Body) != 0 || resp.StatusCode != http.StatusOK {
		t.Fatalf("open stream: streamed %q, response %+v, err %v", streamed, resp, err)
	}
	resp, err = fetch("/refused")
	if err != nil || streamed != "" || string(resp.Body) != "gone" {
		t.Fatalf("error response: streamed %q, body %q, err %v", streamed, resp.Body, err)
	}
	if _, err = fetch("/large"); !errors.Is(err, httpclient.ErrBodyTooLarge) {
		t.Fatalf("oversized stream: err %v, want ErrBodyTooLarge", err)
	}
}

// A server that sends its headers only when its work is done needs a header
// timeout as long as that work.
func TestWebClientHeaderTimeout(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	cases := []struct {
		name          string
		headerTimeout time.Duration
		wantErr       bool
	}{
		{"shorter than the server's work", 50 * time.Millisecond, true},
		{"longer than the server's work", 2 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := httpclient.NewWebClient(httpclient.WebOptions{
				AllowLoopback: true, Timeout: 5 * time.Second, HeaderTimeout: tc.headerTimeout,
			})
			_, err := client.Fetch(context.Background(), httpclient.WebRequest{URL: srv.URL})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
		})
	}
}
