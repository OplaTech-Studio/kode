package openai_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

const okStream = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"

// Retry's contract: "429/502/503/504 and transport errors, never caller
// cancellation". A header timeout is a transport error; the caller is alive.
func TestHeaderTimeoutIsRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			<-release
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, okStream)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	client := openai.NewClient(openai.Options{
		BaseURL: srv.URL, APIKey: config.NewSecret("k"), RetryBaseDelay: time.Millisecond,
		HTTPClient: httpclient.New(httpclient.WithTransport(httpclient.DefaultTransport(200 * time.Millisecond))),
	})
	resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("after %d request(s): %v (errors.Is DeadlineExceeded = %v)", calls.Load(), err, errors.Is(err, context.DeadlineExceeded))
	}
	if resp.Message.Content != "ok" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
}

// A 429 that says when to come back must not be given up on before that time.
func TestRetryAfterIsHonored(t *testing.T) {
	t.Parallel()
	start := time.Now()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if time.Since(start) < time.Second {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, okStream)
	}))
	t.Cleanup(srv.Close)
	client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKey: config.NewSecret("k")})
	if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m"}, nil); err != nil {
		t.Fatalf("gave up after %d requests in %v although Retry-After was 1s: %v", calls.Load(), time.Since(start).Round(10*time.Millisecond), err)
	}
}
