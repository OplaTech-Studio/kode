package stream_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

type failingBody struct {
	data []byte
	err  error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	return 0, b.err
}

func (b *failingBody) Close() error { return nil }

func TestGetReturnsBodyAndSendsHeaders(t *testing.T) {
	t.Parallel()
	var got *http.Request
	e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
		got = req
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`[{"id":"m"}]`)),
			Request:    req,
		}, nil
	})
	body, err := e.ListModels(t.Context(), "https://provider.invalid/models", http.Header{"X-Key": {testKey}})
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if string(body) != `[{"id":"m"}]` {
		t.Errorf("body = %q", body)
	}
	if got.Method != http.MethodGet || got.URL.String() != "https://provider.invalid/models" {
		t.Errorf("request = %s %s", got.Method, got.URL)
	}
	if got.Header.Get("X-Key") != testKey || got.Header.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", got.Header)
	}
}

func TestGetReportsStatusTransportAndBodyErrors(t *testing.T) {
	t.Parallel()
	t.Run("status", func(t *testing.T) {
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    req,
			}, nil
		})
		_, err := e.Get(t.Context(), "/models", "https://provider.invalid/models", nil)
		status, ok := errors.AsType[stream.GetStatusError](err)
		if !ok || status.Path != "/models" || status.Status != http.StatusNotFound || err.Error() != "GET /models answered HTTP 404" {
			t.Errorf("Get error = %#v, want a 404 status error", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		e := fakeEndpoint(t, func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})
		if _, err := e.Get(t.Context(), "/models", "https://provider.invalid/models", nil); err == nil || err.Error() != "GET /models timed out" {
			t.Errorf("deadline error = %v", err)
		}
	})
	t.Run("url error", func(t *testing.T) {
		e := fakeEndpoint(t, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial failed")
		})
		if _, err := e.Get(t.Context(), "/models", "https://provider.invalid/models", nil); err == nil || err.Error() != "GET /models: dial failed" {
			t.Errorf("url error = %v", err)
		}
	})
	t.Run("read error", func(t *testing.T) {
		sentinel := errors.New("connection reset")
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       &failingBody{data: []byte(`[`), err: sentinel},
				Request:    req,
			}, nil
		})
		_, err := e.Get(t.Context(), "/models", "https://provider.invalid/models", nil)
		if !errors.Is(err, sentinel) || !strings.HasPrefix(err.Error(), "read GET /models: ") {
			t.Errorf("read error = %v", err)
		}
	})
	t.Run("body too large", func(t *testing.T) {
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 16<<20+1))),
				Request:    req,
			}, nil
		})
		if _, err := e.Get(t.Context(), "/models", "https://provider.invalid/models", nil); err == nil || !strings.Contains(err.Error(), "more than 16 MiB") {
			t.Errorf("oversized body error = %v", err)
		}
	})
	t.Run("cleartext remote refused", func(t *testing.T) {
		called := false
		e := fakeEndpoint(t, func(*http.Request) (*http.Response, error) {
			called = true
			return nil, errors.New("must not be called")
		})
		if _, err := e.Get(t.Context(), "/models", "http://provider.invalid/models", nil); err == nil || called {
			t.Errorf("Get to cleartext remote: err = %v, called = %v", err, called)
		}
	})
}

func TestEmbedDecodesAndReportsFailures(t *testing.T) {
	t.Parallel()
	type embeddingResponse struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	build := func(e *stream.Endpoint) func(context.Context) (*http.Request, error) {
		return func(ctx context.Context) (*http.Request, error) {
			return stream.Post(ctx, e.BaseURL+"/embeddings", "application/json", http.Header{}, []byte(`{"input":"hi"}`))
		}
	}
	t.Run("success", func(t *testing.T) {
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"embedding":[0.5,0.25]}]}`)),
				Request:    req,
			}, nil
		})
		var out embeddingResponse
		if err := e.Embed(t.Context(), "m", &out, build(e)); err != nil {
			t.Fatalf("Embed: %v", err)
		}
		if len(out.Data) != 1 || len(out.Data[0].Embedding) != 2 || out.Data[0].Embedding[0] != 0.5 {
			t.Errorf("decoded = %+v", out)
		}
	})
	t.Run("invalid json", func(t *testing.T) {
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader("not json")),
				Request:    req,
			}, nil
		})
		var out embeddingResponse
		if err := e.Embed(t.Context(), "m", &out, build(e)); err == nil || !strings.Contains(err.Error(), "decode embeddings response") {
			t.Errorf("invalid JSON error = %v", err)
		}
	})
	t.Run("status", func(t *testing.T) {
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"bad model"}}`)),
				Request:    req,
			}, nil
		})
		var out embeddingResponse
		err := e.Embed(t.Context(), "m", &out, build(e))
		api, ok := errors.AsType[*llm.APIError](err)
		if !ok || api.StatusCode != http.StatusBadRequest || api.Message != "bad model" {
			t.Errorf("status error = %#v", err)
		}
	})
	t.Run("build error", func(t *testing.T) {
		sentinel := errors.New("cannot build")
		e := fakeEndpoint(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("request was sent after build failed")
			return nil, nil
		})
		if err := e.Embed(t.Context(), "m", &embeddingResponse{}, func(context.Context) (*http.Request, error) {
			return nil, sentinel
		}); !errors.Is(err, sentinel) {
			t.Errorf("build error = %v", err)
		}
	})
	t.Run("read error", func(t *testing.T) {
		sentinel := errors.New("read broke")
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       &failingBody{data: []byte(`{`), err: sentinel},
				Request:    req,
			}, nil
		})
		var out embeddingResponse
		err := e.Embed(t.Context(), "m", &out, build(e))
		if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "read embeddings response") {
			t.Errorf("read error = %v", err)
		}
	})
}

func TestChatRefusesAMissingKeyButAllowsLoopback(t *testing.T) {
	t.Parallel()
	transport := httpclient.New(httpclient.WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a request was sent without an API key")
		return nil, errors.New("not called")
	})))
	build := func(context.Context, llm.ChatRequest) (*http.Request, error) {
		t.Error("build was called without an API key")
		return nil, errors.New("not called")
	}
	e := stream.New(stream.Endpoint{BaseURL: "https://provider.invalid", APIKeyEnv: "MY_PROVIDER_KEY", HTTPClient: transport})
	if _, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, build, decodeWith(func(*stream.Reply) error { return nil })); !errors.Is(err, llm.ErrNoAPIKey) || !strings.Contains(err.Error(), "MY_PROVIDER_KEY") {
		t.Errorf("Chat missing key = %v", err)
	}
	if err := e.Embed(t.Context(), "m", nil, func(context.Context) (*http.Request, error) {
		t.Error("embed build was called without an API key")
		return nil, errors.New("not called")
	}); !errors.Is(err, llm.ErrNoAPIKey) || !strings.Contains(err.Error(), "MY_PROVIDER_KEY") {
		t.Errorf("Embed missing key = %v", err)
	}

	e = stream.New(stream.Endpoint{BaseURL: "https://provider.invalid", HTTPClient: transport})
	if _, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, build, decodeWith(func(*stream.Reply) error { return nil })); !errors.Is(err, llm.ErrNoAPIKey) || !strings.Contains(err.Error(), "the provider's api_key_env") {
		t.Errorf("Chat missing key with no env name = %v", err)
	}

	local := stream.New(stream.Endpoint{
		BaseURL: "http://127.0.0.1:1",
		HTTPClient: httpclient.New(httpclient.WithTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return okStream(req)
		}))),
	})
	resp, err := local.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(local), decodeWith(func(r *stream.Reply) error {
		return r.Emit(llm.StreamEvent{TextDelta: "local ok"})
	}))
	if err != nil || resp.Message.Content != "local ok" {
		t.Errorf("loopback without key = %q, %v", resp.Message.Content, err)
	}
}

// The first request, too, waits for the network, but not for an address that is wrong.
func TestTheFirstRequestWaitsForANameServer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err    error
		fails  int32
		passes bool
	}{
		"a silent name server":         {&net.DNSError{Err: "i/o timeout", Name: "provider.invalid", IsTimeout: true}, 12, true},
		"no name just after a wake-up": {&net.DNSError{Err: "no such host", Name: "provider.invalid", IsNotFound: true}, 12, true},
		"nobody at the address":        {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, 12, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) <= c.fails {
					return nil, c.err
				}
				return okStream(req)
			})
			_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m", Patient: true}, nil, chatBuild(e), decodeWith(func(r *stream.Reply) error {
				return r.Emit(llm.StreamEvent{TextDelta: "ok"})
			}))
			if (err == nil) != c.passes {
				t.Errorf("after %d requests: %v", calls.Load(), err)
			}
		})
	}
}

func TestAShortPlaceholderKeyIsNotRedactedOutOfEveryMessage(t *testing.T) {
	t.Parallel()
	e := stream.New(stream.Endpoint{
		BaseURL: "https://provider.invalid", APIKey: config.NewSecret("x"),
		RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
		HTTPClient: httpclient.New(httpclient.WithTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader("bad key x")),
				Request:    req,
			}, nil
		}))),
	})
	_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(*stream.Reply) error { return nil }))
	if err == nil || !strings.Contains(err.Error(), "bad key x") || strings.Contains(err.Error(), "[REDACTED]") {
		t.Errorf("short key error = %v", err)
	}
}

func TestAGatewayBadStatusIsRetriedAndSchemaIsDroppedWhenRefused(t *testing.T) {
	t.Parallel()
	t.Run("relay internal failure", func(t *testing.T) {
		var calls atomic.Int32
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"bad_response_status_code","message":"relay failed"}}`)),
					Request:    req,
				}, nil
			}
			return okStream(req)
		})
		resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, chatBuild(e), decodeWith(func(r *stream.Reply) error {
			return r.Emit(llm.StreamEvent{TextDelta: "ok"})
		}))
		if err != nil || resp.Message.Content != "ok" || calls.Load() != 2 {
			t.Errorf("after %d calls: %q, %v", calls.Load(), resp.Message.Content, err)
		}
	})
	t.Run("schema refused then accepted without it", func(t *testing.T) {
		var calls atomic.Int32
		var schemas []bool
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"no schema with tools"}}`)),
					Request:    req,
				}, nil
			}
			return okStream(req)
		})
		base := chatBuild(e)
		build := func(ctx context.Context, req llm.ChatRequest) (*http.Request, error) {
			schemas = append(schemas, len(req.ResponseSchema) > 0)
			return base(ctx, req)
		}
		resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m", ResponseSchema: []byte(`{"type":"object"}`)}, nil, build,
			decodeWith(func(r *stream.Reply) error { return r.Emit(llm.StreamEvent{TextDelta: "ok"}) }))
		if err != nil || resp.Message.Content != "ok" || len(schemas) != 2 || !schemas[0] || schemas[1] {
			t.Errorf("schemas = %v, content = %q, err = %v", schemas, resp.Message.Content, err)
		}
	})
	t.Run("server failure is not a schema refusal", func(t *testing.T) {
		var calls atomic.Int32
		e := fakeEndpoint(t, func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"server down"}}`)),
				Request:    req,
			}, nil
		})
		_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m", ResponseSchema: []byte(`{"type":"object"}`)}, nil, chatBuild(e),
			decodeWith(func(*stream.Reply) error { return nil }))
		if err == nil || !strings.Contains(err.Error(), "API 500") || calls.Load() != 10 {
			t.Errorf("after %d calls: %v", calls.Load(), err)
		}
	})
}

func TestNewFillsDefaultsAndPostBuildsAJSONRequest(t *testing.T) {
	t.Parallel()
	e := stream.New(stream.Endpoint{BaseURL: "  https://api.example.com/v1/  "})
	if e.BaseURL != "https://api.example.com/v1" {
		t.Errorf("BaseURL = %q", e.BaseURL)
	}
	if e.HTTPClient == nil || e.IdleTimeout != 300*time.Second {
		t.Errorf("defaults: client %v, timeout %v", e.HTTPClient, e.IdleTimeout)
	}
	if _, err := stream.Post(t.Context(), "://bad", "application/json", nil, []byte("{}")); err == nil {
		t.Error("Post accepted an invalid URL")
	}
	req, err := stream.Post(t.Context(), "https://provider.invalid/chat", "application/x-test",
		http.Header{"X-Test": {"yes"}, "Accept": {"ignored"}}, []byte("payload"))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil || string(body) != "payload" {
		t.Errorf("body = %q, %v", body, err)
	}
	if req.Method != http.MethodPost || req.Header.Get("X-Test") != "yes" || req.Header.Get("Accept") != "application/x-test" || req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("request = %s, headers %v", req.Method, req.Header)
	}
}
