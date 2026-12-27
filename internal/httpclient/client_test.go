package httpclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestClientDoJSON(t *testing.T) {
	t.Parallel()

	t.Run("sends JSON payload and decodes 200 response", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true,"count":7}`)
		}))
		t.Cleanup(srv.Close)

		c := httpclient.New()
		var out struct {
			OK    bool `json:"ok"`
			Count int  `json:"count"`
		}
		err := c.DoJSON(context.Background(), http.MethodPost, srv.URL, map[string]string{"q": "hello"}, &out)
		if err != nil {
			t.Fatalf("DoJSON: %v", err)
		}
		if !out.OK || out.Count != 7 {
			t.Errorf("out = %+v", out)
		}
	})

	t.Run("classifies retryable vs non-retryable upstream HTTP statuses", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/429" {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			http.Error(w, "bad payload", http.StatusBadRequest)
		}))
		t.Cleanup(srv.Close)

		c := httpclient.New()
		err429 := c.DoJSON(context.Background(), http.MethodGet, srv.URL+"/429", nil, nil)
		if !httpclient.IsRetryableError(err429) {
			t.Errorf("expected 429 error to be retryable, got %v", err429)
		}

		err400 := c.DoJSON(context.Background(), http.MethodGet, srv.URL+"/400", nil, nil)
		if httpclient.IsRetryableError(err400) {
			t.Errorf("expected 400 error not to be retryable, got %v", err400)
		}
	})

	t.Run("enforces the 10 MiB body cap", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat("a", 10<<20+1))
		}))
		t.Cleanup(srv.Close)

		c := httpclient.New()
		err := c.DoJSON(context.Background(), http.MethodGet, srv.URL, nil, nil)
		if !errors.Is(err, httpclient.ErrBodyTooLarge) {
			t.Fatalf("got %v, want ErrBodyTooLarge", err)
		}
	})
}

type slowByteReader struct {
	data []byte
	pos  int
}

func (r *slowByteReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	// Feed at most 3 bytes per Read to exercise arbitrary TCP chunk boundaries.
	n := min(3, len(r.data)-r.pos, len(p))
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func TestSSEScanner(t *testing.T) {
	t.Parallel()

	t.Run("parses chunked events comments CRLF multiline data and DONE sentinel", func(t *testing.T) {
		t.Parallel()
		stream := ": keep-alive comment\r\n" +
			"event: message\r\n" +
			"data: {\"delta\":\"hel\"}\r\n\r\n" +
			"data: line1\n" +
			"data: line2\n\n" +
			"data: [DONE]\n\n" +
			"data: ignored-after-done\n\n"

		sc := httpclient.NewSSEScanner(&slowByteReader{data: []byte(stream)}, 4096)

		var events []httpclient.SSEEvent
		for sc.Next() {
			events = append(events, sc.Event())
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("sc.Err(): %v", err)
		}
		if !sc.Done() {
			t.Errorf("expected Done() == true after [DONE]")
		}
		if len(events) != 2 {
			t.Fatalf("len(events) = %d, want 2 (%+v)", len(events), events)
		}
		if events[0].Event != "message" || events[0].Data != `{"delta":"hel"}` {
			t.Errorf("events[0] = %+v", events[0])
		}
		if events[1].Data != "line1\nline2" {
			t.Errorf("events[1].Data = %q, want %q", events[1].Data, "line1\nline2")
		}
	})

	t.Run("reports a stream cut before DONE instead of ending cleanly", func(t *testing.T) {
		t.Parallel()
		cases := map[string]struct {
			stream string
			want   []string
		}{
			"between events":                {stream: "data: a\n\n", want: []string{"a"}},
			"inside a line":                 {stream: "data: a\n\ndata: {\"delta\":\"hel", want: []string{"a"}},
			"before the closing blank line": {stream: "data: a\n\ndata: b\n", want: []string{"a"}},
			"proxy answered without SSE":    {stream: "{\"error\":\"streaming unsupported\"}", want: nil},
		}
		for name, tc := range cases {
			sc := httpclient.NewSSEScanner(strings.NewReader(tc.stream), 4096)
			var got []string
			for sc.Next() {
				got = append(got, sc.Event().Data)
			}
			if !errors.Is(sc.Err(), io.ErrUnexpectedEOF) || sc.Done() {
				t.Errorf("%s: Err() = %v, Done() = %v; want io.ErrUnexpectedEOF, false", name, sc.Err(), sc.Done())
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("%s: events = %q, want %q", name, got, tc.want)
			}
		}
	})

	t.Run("accepts DONE when the server closes without the final blank line", func(t *testing.T) {
		t.Parallel()
		for _, stream := range []string{"data: a\n\ndata: [DONE]\n", "data: a\n\ndata: [DONE]"} {
			sc := httpclient.NewSSEScanner(strings.NewReader(stream), 4096)
			n := 0
			for sc.Next() {
				n++
			}
			if sc.Err() != nil || !sc.Done() || n != 1 {
				t.Errorf("%q: Err() = %v, Done() = %v, events = %d; want nil, true, 1", stream, sc.Err(), sc.Done(), n)
			}
		}
	})

	t.Run("passes through read errors such as a canceled request", func(t *testing.T) {
		t.Parallel()
		sc := httpclient.NewSSEScanner(io.MultiReader(strings.NewReader("data: a\n\n"), iotest.ErrReader(context.Canceled)), 4096)
		for sc.Next() {
		}
		if !errors.Is(sc.Err(), context.Canceled) {
			t.Fatalf("Err() = %v, want context.Canceled", sc.Err())
		}
	})

	t.Run("rejects oversized single line exceeding maxEventBytes", func(t *testing.T) {
		t.Parallel()
		huge := "data: " + strings.Repeat("x", 1024) + "\n\n"
		sc := httpclient.NewSSEScanner(strings.NewReader(huge), 128)
		for sc.Next() {
		}
		if !errors.Is(sc.Err(), httpclient.ErrSSEEventTooLarge) {
			t.Fatalf("got %v, want ErrSSEEventTooLarge", sc.Err())
		}
	})
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	// Go forwards Authorization on a same-host redirect even from https to http,
	// and a 307 resends the body, so a redirect could leak the key and the prompt.
	var hit bool
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(tlsSrv.Close)

	c := httpclient.New(httpclient.WithTransport(tlsSrv.Client().Transport))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, tlsSrv.URL+"/v1/chat/completions", strings.NewReader(`{"prompt":"source"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sk-live")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("StatusCode = %d, want the 307 itself", resp.StatusCode)
	}
	if err := c.DoJSON(context.Background(), http.MethodPost, tlsSrv.URL, map[string]string{"prompt": "source"}, nil); err == nil {
		t.Fatal("DoJSON followed or accepted a redirect, want a StatusError")
	}
	if hit {
		t.Fatal("redirect target was contacted")
	}
}

// cutStreams is a server that ends every HTTP/2 stream without an answer, as a
// gateway does whose upstream has gone.
func cutStreams(t *testing.T) (*http.Client, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Client(), srv.URL
}

func TestIsRetryableErrorOnlyMatchesTransientTransportFailures(t *testing.T) {
	t.Parallel()

	send := func(c *http.Client, url string) error {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := c.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"connection refused":   {send(http.DefaultClient, closedURL), true},
		"unsupported scheme":   {send(http.DefaultClient, "ftp://example.invalid/x"), false},
		"untrusted TLS cert":   {send(http.DefaultClient, untrusted.URL), false},
		"connection cut early": {&url.Error{Op: "Post", URL: "https://x", Err: io.ErrUnexpectedEOF}, true},
		"canceled":             {&url.Error{Op: "Post", URL: "https://x", Err: context.Canceled}, false},
		"an HTTP/2 stream cut": {send(cutStreams(t)), true},
		"closed while idle":    {&url.Error{Op: "Post", URL: "https://x", Err: errors.New("http: server closed idle connection")}, true},
		"HTTP/2 going away":    {&url.Error{Op: "Post", URL: "https://x", Err: errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR")}, true},
		"text that names it":   {errors.New("the model says: http2: server sent GOAWAY"), false},
	} {
		if tc.err == nil {
			t.Fatalf("%s: expected an error to classify", name)
		}
		if got := httpclient.IsRetryableError(tc.err); got != tc.want {
			t.Errorf("%s: IsRetryableError(%v) = %v, want %v", name, tc.err, got, tc.want)
		}
	}
}
