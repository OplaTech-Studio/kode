package stream_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// A run that lasts all night outlives a network that is gone for a while.
func TestAProviderThatAnsweredBeforeIsWaitedFor(t *testing.T) {
	t.Parallel()

	const gone = 25 // more failures than any other request is given
	answer := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", testType)
		_, _ = io.WriteString(w, "hello")
	}
	for name, status := range map[string]int{"no connection": 0, "a gateway without the provider": http.StatusBadGateway} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var failing atomic.Bool
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if failing.Load() {
					w.WriteHeader(status)
					return
				}
				answer(w)
			})
			srv := httptest.NewServer(handler)
			t.Cleanup(func() { srv.Close() })
			e, build := endpointAt(srv.URL)
			req := llm.ChatRequest{Model: "m"}
			if _, err := e.Chat(t.Context(), req, nil, build, readText); err != nil {
				t.Fatal(err)
			}

			addr := srv.Listener.Addr().String()
			if status == 0 {
				srv.Close()
			}
			failing.Store(true)
			tries := 0
			ctx := llm.WithRetryNotice(t.Context(), func(attempt, maxAttempts int, _ time.Duration, err error) {
				if tries++; attempt != 0 || maxAttempts != 0 {
					t.Errorf("try %d is announced as %d of %d (%v)", tries, attempt, maxAttempts, err)
				}
				if tries != gone {
					return
				}
				failing.Store(false)
				if status == 0 {
					l, err := net.Listen("tcp", addr)
					if err != nil {
						t.Error(err)
						return
					}
					srv = &httptest.Server{Listener: l, Config: &http.Server{Handler: handler}}
					srv.Start()
				}
			})
			resp, err := e.Chat(ctx, req, nil, build, readText)
			if err != nil || resp.Message.Content != "hello" || tries != gone {
				t.Errorf("after %d tries: %q, %v", tries, resp.Message.Content, err)
			}
		})
	}
}

// A wrong address has to be said soon, and one that never answered may be that.
func TestAProviderThatNeverAnsweredIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	e, build := endpointAt(srv.URL)
	var last [2]int
	ctx := llm.WithRetryNotice(t.Context(), func(attempt, maxAttempts int, _ time.Duration, _ error) {
		last = [2]int{attempt, maxAttempts}
	})
	if _, err := e.Chat(ctx, llm.ChatRequest{Model: "m"}, nil, build, readText); err == nil || last != [2]int{3, 10} {
		t.Errorf("%v after try %v, want an error after the third", err, last)
	}
}
