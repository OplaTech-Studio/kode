package httpclient_test

import (
	"context"
	"errors"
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
		{"503 is retried", &httpclient.StatusError{StatusCode: 503}, 3},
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
