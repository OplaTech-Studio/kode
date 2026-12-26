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

// flaky is a provider that can be made to go away, with its connection or
// behind a gateway that answers status for it.
type flaky struct {
	srv    *httptest.Server
	status int
	away   atomic.Bool
}

func newFlaky(t *testing.T, status int) *flaky {
	f := &flaky{status: status}
	f.srv = httptest.NewServer(f)
	t.Cleanup(func() { f.srv.Close() })
	return f
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if f.away.Load() {
		w.WriteHeader(f.status)
		return
	}
	w.Header().Set("Content-Type", testType)
	_, _ = io.WriteString(w, "hello")
}

func (f *flaky) leave() {
	f.away.Store(true)
	if f.status == 0 {
		f.srv.Close()
	}
}

func (f *flaky) comeBack(t *testing.T) {
	f.away.Store(false)
	if f.status != 0 {
		return
	}
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", f.srv.Listener.Addr().String())
	if err != nil {
		t.Error(err)
		return
	}
	f.srv = &httptest.Server{Listener: l, Config: &http.Server{Handler: f, ReadHeaderTimeout: time.Second}}
	f.srv.Start()
}

// A run that lasts all night outlives a network that is gone for a while.
func TestAProviderThatAnsweredBeforeIsWaitedFor(t *testing.T) {
	t.Parallel()

	const gone = 25 // more failures than any other request is given
	for name, status := range map[string]int{"no connection": 0, "a gateway without the provider": http.StatusBadGateway} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFlaky(t, status)
			e, build := endpointAt(f.srv.URL)
			req := llm.ChatRequest{Model: "m"}
			if _, err := e.Chat(t.Context(), req, nil, build, readText); err != nil {
				t.Fatal(err)
			}
			f.leave()
			tries := 0
			ctx := llm.WithRetryNotice(t.Context(), func(attempt, maxAttempts int, _ time.Duration, err error) {
				// The first request may still go out on a connection that is dead by now.
				if tries++; tries > 1 && (attempt != 0 || maxAttempts != 0) {
					t.Errorf("try %d is announced as %d of %d (%v)", tries, attempt, maxAttempts, err)
				}
				if tries == gone {
					f.comeBack(t)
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
