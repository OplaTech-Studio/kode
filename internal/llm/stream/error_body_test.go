package stream_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// A gateway that begins to say what is wrong and then stops must not hold kode up.
func TestAnErrorWhoseBodyStallsEnds(t *testing.T) {
	t.Parallel()
	c, build := stalledErrorEndpoint(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.Chat(context.Background(), llm.ChatRequest{Model: "m"}, nil, build, readText)
		done <- err
	}()
	select {
	case err := <-done:
		if status, ok := errors.AsType[*httpclient.StatusError](err); !ok || status.StatusCode != http.StatusBadGateway {
			t.Errorf("the error is %v, want the 502", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for the rest of the error")
	}
}

// stalledErrorEndpoint answers every request with a 502 whose body says nine
// bytes and then brings nothing, like a gateway whose upstream died mid-answer.
// The body ends only where the request's context ends, as a socket does.
func stalledErrorEndpoint(t *testing.T) (*stream.Endpoint, func(context.Context, llm.ChatRequest) (*http.Request, error)) {
	t.Helper()
	e := stream.New(stream.Endpoint{
		BaseURL: "http://provider.invalid", APIKey: config.NewSecret(testKey),
		IdleTimeout: 100 * time.Millisecond, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
		HTTPClient: httpclient.New(httpclient.WithTransport(roundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       &stalledBody{more: []byte(`{"error":`), ctx: req.Context()},
					Request:    req,
				}, nil
			}))),
	})
	return e, func(ctx context.Context, _ llm.ChatRequest) (*http.Request, error) {
		return stream.Post(ctx, e.BaseURL+"/chat", testType, http.Header{}, []byte("{}"))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// stalledBody hands out more and then blocks until its context ends.
type stalledBody struct {
	more []byte
	ctx  context.Context
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if len(b.more) > 0 {
		n := copy(p, b.more)
		b.more = b.more[n:]
		return n, nil
	}
	<-b.ctx.Done()
	return 0, errors.Join(io.ErrUnexpectedEOF, b.ctx.Err())
}

func (b *stalledBody) Close() error { return nil }
