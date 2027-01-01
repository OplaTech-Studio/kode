package stream_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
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

// Some providers refuse with status 200 and a JSON object, or a proxy answers with a page of its
// own. Only the body says what is wrong.
func TestARefusalWithStatus200SaysWhy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, body, want string }{
		{"application/json; charset=utf-8", `{"error":{"code":"1113","message":"Insufficient balance. Please recharge ` + testKey + `."}}`, "Insufficient balance. Please recharge"},
		{"application/json", `{"base_resp":{"status_code":1008,"status_msg":"insufficient balance"}}`, "insufficient balance"},
		{"text/html", `<html><head><title>Sign in to the hotel network</title></head></html>`, "Sign in to the hotel network"},
	} {
		e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", tc.kind)
			_, _ = io.WriteString(w, tc.body)
		})
		_, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m"}, nil, build, readText)
		if !errors.Is(err, llm.ErrInvalidStreamContentType) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: %v", tc.kind, err)
		}
	}
}

// OpenAI and Groq say in words when to come back, and Google only there. To ask sooner is refused
// again, and each time counts against the limit.
func TestTheBodySaysWhenToComeBack(t *testing.T) {
	t.Parallel()
	const google = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You exceeded your current quota. Please retry in 45.064s.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"%s"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"45s"}]}}`
	for name, tc := range map[string]struct {
		body   string
		header string
		want   time.Duration // 0 for a pause of less than a second, -time.Second for no other try
	}{
		"OpenAI":                    {body: `{"error":{"message":"Rate limit reached for gpt-6.2. Limit 30000, Used 29000. Please try again in 8.123s. Visit the docs.","code":"rate_limit_exceeded"}}`, want: 8123 * time.Millisecond},
		"milliseconds":              {body: `{"error":{"message":"Please try again in 1250ms."}}`, want: 1250 * time.Millisecond},
		"longer than a while":       {body: `{"error":{"message":"Please try again in 7m12.5s."}}`, want: -time.Second},
		"Google":                    {body: strings.Replace(google, "%s", "GenerateRequestsPerMinutePerProjectPerModel-FreeTier", 1), want: 45064 * time.Millisecond},
		"only its details":          {body: `{"error":{"details":[{"retryDelay": "34s"}]}}`, want: 34 * time.Second},
		"a quota of the day":        {body: strings.Replace(google, "%s", "GenerateRequestsPerDayPerProjectPerModel-FreeTier", 1)},
		"the header counts":         {body: `{"error":{"message":"Please try again in 50s."}}`, header: "3", want: 3 * time.Second},
		"more than a minute allows": {body: `{"error":{"message":"Request too large for gpt-6.2 on tokens per min (TPM): Limit 30000, Requested 43236."}}`, want: -time.Second},
		"other words":               {body: `{"error":{"message":"Please try again in a few minutes."}}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asked := 0
			e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				asked++
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pause := -time.Second
			ctx = llm.WithRetryNotice(ctx, func(next llm.Retry) {
				pause = next.Delay
				cancel()
			})
			_, err := e.Chat(ctx, llm.ChatRequest{Model: "m"}, nil, build, readText)
			if err == nil || asked != 1 || pause.Truncate(time.Millisecond) != tc.want && (tc.want != 0 || pause < 0 || pause > time.Second) {
				t.Errorf("waits %v after %d requests, want %v; %v", pause, asked, tc.want, err)
			}
		})
	}
}
