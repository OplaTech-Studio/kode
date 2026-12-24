package httpclient_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestRetrySucceedsAfterTransientFailures(t *testing.T) {
	t.Parallel()

	errTransient := &httpclient.StatusError{StatusCode: 429}
	var attempts int
	var sleeps []time.Duration

	err := httpclient.Retry(
		context.Background(),
		func(context.Context) error {
			attempts++
			if attempts < 3 {
				return errTransient
			}
			return nil
		},
		httpclient.WithMaxAttempts(4),
		httpclient.WithBaseDelay(50*time.Millisecond),
		httpclient.WithMaxDelay(200*time.Millisecond),
		httpclient.WithSleep(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("Retry returned error: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
	if len(sleeps) != 2 {
		t.Errorf("len(sleeps) = %d, want 2", len(sleeps))
	}
}

func TestRetryStopsOnNonRetryableError(t *testing.T) {
	t.Parallel()

	errFatal := errors.New("400 invalid request")
	var attempts int

	err := httpclient.Retry(
		context.Background(),
		func(context.Context) error {
			attempts++
			return errFatal
		},
		httpclient.WithMaxAttempts(5),
		httpclient.WithRetryIf(func(error) bool { return false }),
	)
	if !errors.Is(err, errFatal) {
		t.Fatalf("got %v, want %v", err, errFatal)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
}

func TestRetryRespectsContextBeforeAndDuringSleep(t *testing.T) {
	t.Parallel()

	t.Run("already canceled context does not invoke operation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		called := false
		err := httpclient.Retry(ctx, func(context.Context) error {
			called = true
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if called {
			t.Errorf("operation should not be invoked when context is pre-canceled")
		}
	})

	t.Run("context canceled during backoff wait aborts retry", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var attempts int
		err := httpclient.Retry(
			ctx,
			func(context.Context) error {
				attempts++
				return &httpclient.StatusError{StatusCode: 503}
			},
			httpclient.WithMaxAttempts(4),
			httpclient.WithSleep(func(ctx context.Context, _ time.Duration) error {
				cancel()
				return ctx.Err()
			}),
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
	})
}

func TestRetryDefaultOnlyRetriesTransientFailures(t *testing.T) {
	t.Parallel()

	noSleep := httpclient.WithSleep(func(context.Context, time.Duration) error { return nil })
	for _, tc := range []struct {
		name         string
		err          error
		wantAttempts int
	}{
		{"401 unauthorized is not retried", &httpclient.StatusError{StatusCode: 401}, 1},
		{"400 bad request is not retried", &httpclient.StatusError{StatusCode: 400}, 1},
		{"plain error is not retried", errors.New("decode response: unexpected EOF"), 1},
		{"429 is retried", &httpclient.StatusError{StatusCode: 429}, 3},
		{"408 is retried", &httpclient.StatusError{StatusCode: 408}, 3},
		{"424 is retried", &httpclient.StatusError{StatusCode: 424}, 3},
		{"500 is retried", &httpclient.StatusError{StatusCode: 500}, 3},
		{"503 is retried", &httpclient.StatusError{StatusCode: 503}, 3},
		{"529 is retried", &httpclient.StatusError{StatusCode: 529}, 3},
		{"501 is not retried", &httpclient.StatusError{StatusCode: 501}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts int
			_ = httpclient.Retry(context.Background(), func(context.Context) error {
				attempts++
				return tc.err
			}, noSleep)
			if attempts != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", attempts, tc.wantAttempts)
			}
		})
	}
}

func TestRetryAfterReadsSecondsAndDates(t *testing.T) {
	t.Parallel()
	wait := func(header http.Header) time.Duration {
		return httpclient.NewStatusError(&http.Response{StatusCode: http.StatusTooManyRequests, Header: header}, "").RetryAfter
	}
	for raw, want := range map[string]time.Duration{
		"":                              0,
		"2":                             2 * time.Second,
		"-5":                            0,
		"soon":                          0,
		"Wed, 21 Oct 2015 07:28:00 GMT": 0, // past
	} {
		if got := wait(http.Header{"Retry-After": {raw}}); got != want {
			t.Errorf("RetryAfter(%q) = %v, want %v", raw, got, want)
		}
	}
	in := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	if got := wait(http.Header{"Retry-After": {in}}); got < 25*time.Second || got > 30*time.Second {
		t.Errorf("RetryAfter(%q) = %v, want about 30s", in, got)
	}
	for ms, want := range map[string]time.Duration{"1500": 1500 * time.Millisecond, "-1": 0, "soon": 9 * time.Second, "9223372036854775807": 9 * time.Second} {
		if got := wait(http.Header{"Retry-After": {"9"}, "Retry-After-Ms": {ms}}); got != want {
			t.Errorf("with %q milliseconds: %v, want %v", ms, got, want)
		}
	}
}

// The server knows better than its status whether another try can help.
func TestTheServerDecidesAboutAnotherTry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		header string
		want   bool
	}{
		{http.StatusTooManyRequests, "", true},
		{http.StatusTooManyRequests, "false", false}, // the quota is used up
		{http.StatusConflict, "", false},
		{http.StatusConflict, "true", true},
		{http.StatusConflict, "maybe", false},
		{http.StatusBadGateway, "maybe", true},
	} {
		err := httpclient.NewStatusError(&http.Response{StatusCode: tc.status, Header: http.Header{"X-Should-Retry": {tc.header}}}, "")
		if got := httpclient.IsRetryableError(err); got != tc.want {
			t.Errorf("%d with X-Should-Retry %q: retry = %v, want %v", tc.status, tc.header, got, tc.want)
		}
	}
}

func TestRetryWaitsAsLongAsTheServerAsked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		after    time.Duration
		attempts int
	}{
		{"a short wait is waited for", 7 * time.Second, 2},
		{"a wait of an hour is reported at once", time.Hour, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var slept []time.Duration
			attempts := 0
			err := httpclient.Retry(context.Background(), func(context.Context) error {
				attempts++
				return &httpclient.StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: tc.after}
			}, httpclient.WithMaxAttempts(2), httpclient.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}))
			if err == nil || attempts != tc.attempts || len(slept) != tc.attempts-1 {
				t.Fatalf("attempts = %d, slept %v, err = %v", attempts, slept, err)
			}
			if len(slept) > 0 && slept[0] < tc.after {
				t.Errorf("waited %v, the server asked for %v", slept[0], tc.after)
			}
		})
	}
}
