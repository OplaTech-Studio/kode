package httpclient_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestRetryPauseAndCallbackOptions(t *testing.T) {
	t.Parallel()

	transient := &httpclient.StatusError{StatusCode: 503}

	t.Run("custom pause can stop retrying", func(t *testing.T) {
		t.Parallel()
		attempts := 0
		err := httpclient.Retry(context.Background(), func(context.Context) error {
			attempts++
			return transient
		},
			httpclient.WithMaxAttempts(4),
			httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) { return 0, false }),
		)
		if !errors.Is(err, transient) || attempts != 1 {
			t.Fatalf("err = %v, attempts = %d; want the error after one try", err, attempts)
		}
	})

	t.Run("callback sees each upcoming retry and its delay", func(t *testing.T) {
		t.Parallel()
		var attempts []int
		var maxes []int
		var delays []time.Duration
		var causes []error
		err := httpclient.Retry(context.Background(), func(context.Context) error { return transient },
			httpclient.WithMaxAttempts(3),
			httpclient.WithBaseDelay(time.Millisecond),
			httpclient.WithMaxDelay(2*time.Millisecond),
			httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) { return time.Millisecond, true }),
			httpclient.WithSleep(func(context.Context, time.Duration) error { return nil }),
			httpclient.WithOnRetry(func(attempt, maxAttempts int, delay time.Duration, err error) {
				attempts = append(attempts, attempt)
				maxes = append(maxes, maxAttempts)
				delays = append(delays, delay)
				causes = append(causes, err)
			}),
		)
		if !errors.Is(err, transient) {
			t.Fatalf("err = %v, want transient error", err)
		}
		if len(attempts) != 2 || attempts[0] != 2 || attempts[1] != 3 || maxes[0] != 3 {
			t.Fatalf("callback attempts = %v, max %v; want [2 3], max 3", attempts, maxes)
		}
		if delays[0] != time.Millisecond || !errors.Is(causes[0], transient) {
			t.Fatalf("callback delays = %v, causes = %v", delays, causes)
		}
	})

	t.Run("context canceled by callback before sleep ends the retry", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		err := httpclient.Retry(ctx, func(context.Context) error {
			attempts++
			return transient
		},
			httpclient.WithMaxAttempts(3),
			httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) {
				cancel()
				return 0, true
			}),
			httpclient.WithSleep(func(context.Context, time.Duration) error { return nil }),
		)
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("err = %v after %d attempts, want context.Canceled after one", err, attempts)
		}
	})

	t.Run("operation canceling its own context stops before pause", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		err := httpclient.Retry(ctx, func(context.Context) error {
			attempts++
			cancel()
			return transient
		}, httpclient.WithMaxAttempts(3), httpclient.WithSleep(func(context.Context, time.Duration) error { return nil }))
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("err = %v after %d attempts, want cancellation", err, attempts)
		}
	})
}

func TestRetryBackoffCeilingsAndDefaultSleep(t *testing.T) {
	t.Parallel()

	t.Run("base delay above the maximum is capped", func(t *testing.T) {
		t.Parallel()
		var slept []time.Duration
		err := httpclient.Retry(context.Background(), func(context.Context) error {
			return &httpclient.StatusError{StatusCode: 503}
		},
			httpclient.WithMaxAttempts(4),
			httpclient.WithBaseDelay(10*time.Second),
			httpclient.WithMaxDelay(2*time.Second),
			httpclient.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}),
		)
		if err == nil || len(slept) != 3 {
			t.Fatalf("err = %v, slept %v; want three waits", err, slept)
		}
		for _, d := range slept {
			if d < 0 || d > 2*time.Second {
				t.Errorf("waited %v, want at most the 2s ceiling", d)
			}
		}
	})

	t.Run("zero delay uses the context without a timer", func(t *testing.T) {
		t.Parallel()
		attempts := 0
		err := httpclient.Retry(context.Background(), func(context.Context) error {
			attempts++
			return &httpclient.StatusError{StatusCode: 503}
		},
			httpclient.WithMaxAttempts(2),
			httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) { return 0, true }),
		)
		if err == nil || attempts != 2 {
			t.Fatalf("err = %v after %d attempts, want two immediate attempts", err, attempts)
		}
	})

	t.Run("canceled context interrupts a real delay", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- httpclient.Retry(ctx, func(context.Context) error {
				return &httpclient.StatusError{StatusCode: 503}
			},
				httpclient.WithMaxAttempts(2),
				httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) {
					cancel()
					return time.Hour, true
				}),
			)
		}()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled during sleep", err)
		}
	})

	t.Run("a short delay finishes through the timer", func(t *testing.T) {
		t.Parallel()
		attempts := 0
		err := httpclient.Retry(context.Background(), func(context.Context) error {
			attempts++
			return &httpclient.StatusError{StatusCode: 503}
		},
			httpclient.WithMaxAttempts(2),
			httpclient.WithPause(func(time.Duration, error) (time.Duration, bool) { return time.Millisecond, true }),
		)
		if err == nil || attempts != 2 {
			t.Fatalf("err = %v after %d attempts, want two attempts", err, attempts)
		}
	})

	t.Run("PauseFor keeps ordinary delays", func(t *testing.T) {
		t.Parallel()
		delay, ok := httpclient.PauseFor(3*time.Second, errors.New("ordinary"))
		if delay != 3*time.Second || !ok {
			t.Fatalf("PauseFor = (%v, %v), want (3s, true)", delay, ok)
		}
	})
}
