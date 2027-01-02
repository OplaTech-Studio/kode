package stream_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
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
	for name, tc := range map[string]struct {
		status   int
		fallback bool
	}{
		"no connection":                      {},
		"no connection, with another model":  {fallback: true},
		"a gateway that misses the provider": {status: http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFlaky(t, tc.status)
			e, build := endpointAt(f.srv.URL)
			req := llm.ChatRequest{Model: "m", Patient: true, HasFallback: tc.fallback}
			if _, err := e.Chat(t.Context(), req, nil, build, readText); err != nil {
				t.Fatal(err)
			}
			f.leave()
			tries := 0
			ctx := llm.WithRetryNotice(t.Context(), func(next llm.Retry) {
				// The first request may still go out on a connection that is dead by now.
				if tries++; tries > 1 && (next.Attempt != 0 || next.Most != 0 || next.Left < time.Hour) {
					t.Errorf("try %d is announced as %d of %d (%v)", tries, next.Attempt, next.Most, next.Err)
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

// A gateway whose upstream has gone ends the HTTP/2 stream in the middle of an
// answer. Whoever can be shown another try gets one, and the night goes on.
func TestAnAnswerCutOnHTTP2IsAskedForAgain(t *testing.T) {
	t.Parallel()
	var tries atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", testType)
		if tries.Add(1) < 3 {
			_, _ = io.WriteString(w, "hel")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "hello")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	e, build := endpointAt(srv.URL)
	e.HTTPClient = httpclient.New(httpclient.WithTransport(srv.Client().Transport))
	ctx := llm.WithRetryNotice(t.Context(), func(llm.Retry) {})
	resp, err := e.Chat(ctx, llm.ChatRequest{Model: "m", Patient: true}, nil, build, readText)
	if err != nil || resp.Message.Content != "hello" || tries.Load() != 3 {
		t.Errorf("after %d tries: %q, %v", tries.Load(), resp.Message.Content, err)
	}
}

// One answer that went wrong hours into a turn is no reason to end it.
func TestAnAnswerThatWentWrongIsAskedForAgain(t *testing.T) {
	t.Parallel()
	page := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>bad gateway</html>")
	}
	stalled := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", testType)
		_, _ = io.WriteString(w, "hel")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(400 * time.Millisecond)
	}
	say := func(text string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", testType)
			_, _ = io.WriteString(w, text)
		}
	}
	busy := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	for name, tc := range map[string]struct {
		wrong    func(http.ResponseWriter)
		first    bool // it has never answered before
		times    int  // it goes wrong
		fallback bool
		asked    int // until there is an answer, or an error
		fails    bool
	}{
		"a page of a gateway":            {wrong: page, times: 2, asked: 3},
		"a page at a wrong address":      {wrong: page, times: 9, first: true, asked: 1, fails: true},
		"it goes on and on":              {wrong: page, times: 9, asked: 3, fails: true},
		"it stops in the middle":         {wrong: stalled, times: 1, asked: 2},
		"it stops, and another is there": {wrong: stalled, times: 1, fallback: true, asked: 1, fails: true},
		"it cannot be read":              {wrong: say("garbled"), times: 1, asked: 2},
		"it says how long it is away":    {wrong: busy, times: 1, asked: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Int32
			good := atomic.Bool{}
			good.Store(!tc.first)
			e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				if n := asked.Add(1); good.Load() || int(n) > tc.times {
					say("hello")(w)
					return
				}
				tc.wrong(w)
			})
			e.IdleTimeout = 150 * time.Millisecond
			read := func(body io.Reader, reply *stream.Reply) error {
				data, err := io.ReadAll(body)
				if err == nil && string(data) == "garbled" {
					err = json.Unmarshal(data, new(any))
				}
				if err != nil {
					return err
				}
				return reply.Emit(llm.StreamEvent{TextDelta: string(data)})
			}
			req := llm.ChatRequest{Model: "m", Patient: true, HasFallback: tc.fallback}
			if !tc.first {
				if _, err := e.Chat(t.Context(), req, nil, build, read); err != nil {
					t.Fatal(err)
				}
				good.Store(false)
				asked.Store(0)
			}
			resp, err := e.Chat(t.Context(), req, nil, build, read)
			if (err != nil) != tc.fails || !tc.fails && resp.Message.Content != "hello" || int(asked.Load()) != tc.asked {
				t.Errorf("after %d requests: %q, %v; want %d", asked.Load(), resp.Message.Content, err, tc.asked)
			}
		})
	}
}

func TestWhoIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answered bool // before it went away
		status   int
		req      llm.ChatRequest
		last     [2]int // the last try that was announced, of how many
	}{
		// Its address may be wrong, which has to be said soon.
		"one that never answered":                {req: llm.ChatRequest{Patient: true}, last: [2]int{3, 3}},
		"one whose answer nobody needs":          {answered: true, last: [2]int{3, 3}},
		"a gateway, when another model is there": {answered: true, status: http.StatusBadGateway, req: llm.ChatRequest{Patient: true, HasFallback: true}, last: [2]int{3, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFlaky(t, tc.status)
			e, build := endpointAt(f.srv.URL)
			tc.req.Model = "m"
			if tc.answered {
				if _, err := e.Chat(t.Context(), tc.req, nil, build, readText); err != nil {
					t.Fatal(err)
				}
			}
			f.leave()
			var last [2]int
			ctx := llm.WithRetryNotice(t.Context(), func(next llm.Retry) {
				last = [2]int{next.Attempt, next.Most}
			})
			if _, err := e.Chat(ctx, tc.req, nil, build, readText); err == nil || last != tc.last {
				t.Errorf("%v after try %v, want an error after try %v", err, last, tc.last)
			}
		})
	}
}

// Where another model takes over, nobody waits as long as the provider asks for.
func TestALongPauseIsNoReasonToWaitBesideAnotherModel(t *testing.T) {
	t.Parallel()
	for retryAfter, want := range map[string]int{"30": 1, "0": 3} {
		asked := 0
		e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
			asked++
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
		})
		if _, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m", Patient: true, HasFallback: true}, nil, build, readText); err == nil || asked != want {
			t.Errorf("Retry-After %s: %d requests and %v, want %d", retryAfter, asked, err, want)
		}
	}
}

// A provider that takes the request and then says nothing is left after a while for the
// model that takes over. Without one it is given the time that it needs.
func TestSilenceIsNotWaitedOutBesideAnotherModel(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		headers, fallback bool
		alive             string // what comes before the silence
		want              error
	}{
		"no answer at all":      {fallback: true, want: llm.ErrSilent},
		"an answer of nothing":  {headers: true, fallback: true, want: llm.ErrSilent},
		"signs of life only":    {headers: true, fallback: true, alive: ": keep-alive\n\n: wait\n\n", want: llm.ErrSilent},
		"it thinks unseen":      {headers: true, fallback: true, alive: ": keep-alive\n\nevent: start\n\n"},
		"nobody else to answer": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			silence := 50 * time.Millisecond
			if tc.want == nil {
				silence = time.Second // a busy machine needs a while to begin its answer
			}
			var asked atomic.Int32
			e, build := endpointFor(t, func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if tc.headers {
					w.Header().Set("Content-Type", testType)
					_, _ = io.WriteString(w, tc.alive)
					_ = http.NewResponseController(w).Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(silence + 250*time.Millisecond):
				}
				w.Header().Set("Content-Type", testType)
				_, _ = io.WriteString(w, "hello")
			})
			e.MaxSilence = silence
			resp, err := e.Chat(t.Context(), llm.ChatRequest{Model: "m", Patient: true, HasFallback: tc.fallback}, nil, build, readText)
			if !errors.Is(err, tc.want) || asked.Load() > 1 || // none where it was left before it had begun
				(tc.want == nil) != strings.HasSuffix(resp.Message.Content, "hello") {
				t.Errorf("after %d requests: %q, %v; want %v", asked.Load(), resp.Message.Content, err, tc.want)
			}
		})
	}
}

// A plan has a window, such as five hours. Whoever left kode at work wants it to
// go on when the next one begins.
func TestAUsedUpQuotaIsWaitedForWhenNobodyIsThere(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		nobody     bool
		body       string
		retryAfter string
		refusals   int
		want       string // in the error, "" for an answer
	}{
		"the quota comes back":           {nobody: true, refusals: 30},
		"it says when":                   {nobody: true, retryAfter: "3600", refusals: 1, want: "deadline"},
		"it comes back only next week":   {nobody: true, retryAfter: "600000", refusals: 1, want: "429"},
		"a person is there":              {refusals: 30, want: "429"},
		"the account has no credit left": {nobody: true, body: `{"error":{"code":"insufficient_quota"}}`, refusals: 30, want: "429"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asked := 0
			e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				if asked++; asked > tc.refusals {
					w.Header().Set("Content-Type", testType)
					_, _ = io.WriteString(w, "hello")
					return
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			})
			e.QuotaPause = time.Millisecond
			ctx, cancel := context.WithTimeout(llm.WithQuotaWait(t.Context(), func() bool { return tc.nobody }), 2*time.Second)
			defer cancel()
			resp, err := e.Chat(ctx, llm.ChatRequest{Model: "m", Patient: true}, nil, build, readText)
			if tc.want == "" {
				if err != nil || resp.Message.Content != "hello" {
					t.Errorf("after %d requests: %q, %v", asked, resp.Message.Content, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("after %d requests: %v, want an error with %q", asked, err, tc.want)
			}
		})
	}
}

// Whoever waits hears how long it can go on: the pause that begins now, and the longest
// that each one after it can be.
func TestARetrySaysHowLongItGoesOn(t *testing.T) {
	t.Parallel()
	e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	e.RetryBaseDelay, e.RetryMaxDelay = time.Millisecond, 4*time.Millisecond
	later := map[int]time.Duration{}
	ctx := llm.WithRetryNotice(t.Context(), func(next llm.Retry) { later[next.Attempt] = next.Left - next.Delay })
	if _, err := e.Chat(ctx, llm.ChatRequest{Model: "m"}, nil, build, readText); err == nil {
		t.Fatal("the fault went away")
	}
	for attempt, want := range map[int]time.Duration{2: 30 * time.Millisecond, 9: 4 * time.Millisecond, 10: 0} {
		if got, told := later[attempt]; !told || got != want {
			t.Errorf("before try %d there are %s to come after its pause, want %s", attempt, got, want)
		}
	}
}

func TestNoCredit429DoesNotRetryOrWaitQuota(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"insufficient_quota":                `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota."}}`,
		"credit_balance_exhausted":          `{"error":{"code":"credit_balance_exhausted","message":"Your credit balance is too low."}}`,
		"organization_spend_limit_exceeded": `{"error":{"code":"organization_spend_limit_exceeded","message":"Spend limit reached."}}`,
		"project_spend_limit_exceeded":      `{"error":{"code":"project_spend_limit_exceeded","message":"Project spend limit reached."}}`,
		"api_key_spend_limit_exceeded":      `{"error":{"code":"api_key_spend_limit_exceeded","message":"Key spend limit reached."}}`,
		"organization_usage_limit_exceeded": `{"error":{"code":"organization_usage_limit_exceeded","message":"Usage limit reached."}}`,
		"billing_hard_limit_reached":        `{"error":{"code":"billing_hard_limit_reached","message":"Billing hard limit reached."}}`,
		"enforced_spend_limit_reached":      `{"type":"error","error":{"type":"rate_limit_error","message":"Spend limit reached","details":{"error_code":"enforced_spend_limit_reached"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Int32
			e, build := endpointFor(t, func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, body)
			})
			e.QuotaPause = time.Millisecond
			ctx, cancel := context.WithTimeout(llm.WithQuotaWait(t.Context(), func() bool { return true }), 200*time.Millisecond)
			defer cancel()
			_, err := e.Chat(ctx, llm.ChatRequest{Model: "m", Patient: true}, nil, build, readText)
			if err == nil {
				t.Fatal("expected 429 error")
			}
			if got := asked.Load(); got != 1 {
				t.Errorf("asked %d times, want 1", got)
			}
			if !llm.Refused(err) {
				t.Errorf("llm.Refused(%v) = false, want true", err)
			}
			if !llm.NoCredit(err) {
				t.Errorf("llm.NoCredit(%v) = false, want true", err)
			}
			if wait := llm.NextTry(llm.LaterTries, 0, err); wait < 15*time.Minute {
				t.Errorf("NextTry = %s, want >= 15m", wait)
			}
		})
	}
}
