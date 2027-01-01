package httpclient

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// maxRetryAfter is the longest Retry-After that is waited for. A server that
// asks for more is reported at once: asking sooner would only be refused again.
const maxRetryAfter = time.Minute

// RetryOption configures Retry behavior.
type RetryOption func(*retryConfig)

type retryConfig struct {
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
	retryIf     func(error) bool
	sleep       func(context.Context, time.Duration) error
	pause       func(delay time.Duration, err error) (time.Duration, bool)
	onRetry     func(attempt, maxAttempts int, delay time.Duration, err error)
}

// WithMaxAttempts sets total attempts including the initial try (default 3).
func WithMaxAttempts(n int) RetryOption {
	return func(c *retryConfig) {
		if n > 0 {
			c.maxAttempts = n
		}
	}
}

// WithBaseDelay sets the initial backoff ceiling before full jitter (default 150ms).
func WithBaseDelay(d time.Duration) RetryOption {
	return func(c *retryConfig) {
		if d > 0 {
			c.baseDelay = d
		}
	}
}

// WithMaxDelay caps the backoff ceiling (default 5s).
func WithMaxDelay(d time.Duration) RetryOption {
	return func(c *retryConfig) {
		if d > 0 {
			c.maxDelay = d
		}
	}
}

// WithRetryIf filters which errors are retryable (default IsRetryableError:
// 429, 5xx and transport errors, never caller cancellation).
func WithRetryIf(fn func(error) bool) RetryOption {
	return func(c *retryConfig) {
		if fn != nil {
			c.retryIf = fn
		}
	}
}

// WithPause changes how long to wait after err, or whether to at all (default
// PauseFor).
func WithPause(fn func(delay time.Duration, err error) (time.Duration, bool)) RetryOption {
	return func(c *retryConfig) { c.pause = fn }
}

// PauseFor is delay, or what the server asked for when that is longer; false when
// it asked for more than maxRetryAfter.
func PauseFor(delay time.Duration, err error) (time.Duration, bool) {
	status, ok := errors.AsType[*StatusError](err)
	if !ok {
		return delay, true
	}
	return max(delay, status.RetryAfter), status.RetryAfter <= maxRetryAfter
}

// WithSleep overrides the backoff wait function (used for deterministic tests).
func WithSleep(fn func(context.Context, time.Duration) error) RetryOption {
	return func(c *retryConfig) {
		if fn != nil {
			c.sleep = fn
		}
	}
}

// WithOnRetry registers a callback fired right before each retry backoff sleep.
// attempt is the 1-based number of the upcoming retry (2..maxAttempts).
func WithOnRetry(fn func(attempt, maxAttempts int, delay time.Duration, err error)) RetryOption {
	return func(c *retryConfig) {
		c.onRetry = fn
	}
}

// Retry executes fn with bounded exponential backoff and full jitter until it
// succeeds, returns a non-retryable error, exhausts attempts, or ctx is canceled.
// It never comes back sooner than a StatusError's RetryAfter.
func Retry(ctx context.Context, fn func(context.Context) error, opts ...RetryOption) error {
	cfg := retryConfig{
		maxAttempts: 3,
		baseDelay:   150 * time.Millisecond,
		maxDelay:    5 * time.Second,
		retryIf:     IsRetryableError,
		sleep:       sleepContext,
		pause:       PauseFor,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	var lastErr error
	for attempt := 0; attempt < cfg.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn(ctx)
		if lastErr == nil || !cfg.retryIf(lastErr) || attempt == cfg.maxAttempts-1 {
			return lastErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		delay, ok := cfg.pause(jitteredBackoff(attempt, cfg.baseDelay, cfg.maxDelay), lastErr)
		if !ok {
			return lastErr
		}
		if cfg.onRetry != nil {
			cfg.onRetry(attempt+2, cfg.maxAttempts, delay, lastErr)
		}
		if err := cfg.sleep(ctx, delay); err != nil {
			return err
		}
	}
	return lastErr
}

// LongestBackoff is the longest that Retry waits after so many failures before the
// last one, when the server asks for nothing longer.
func LongestBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	ceiling := baseDelay
	for range attempt {
		if ceiling >= maxDelay/2 {
			ceiling = maxDelay
			break
		}
		ceiling *= 2
	}
	return min(ceiling, maxDelay)
}

func jitteredBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	ceiling := LongestBackoff(attempt, baseDelay, maxDelay)
	if ceiling <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(ceiling) + 1))
}

func sleepContext(ctx context.Context, d time.Duration) error {
	return SleepUntil(ctx, time.Now().Add(d))
}

// clockLook is how often a wait looks at the clock.
const clockLook = time.Second

// SleepUntil waits for due by the clock on the wall. A timer alone stands still while the computer
// sleeps: an hour that began before the night would be over an hour after the morning.
func SleepUntil(ctx context.Context, due time.Time) error {
	waitUntil(ctx.Done(), due, time.Now)
	return ctx.Err()
}

// waitUntil reports whether due came before stop was closed.
func waitUntil(stop <-chan struct{}, due time.Time, now func() time.Time) bool {
	due = due.Round(0) // without the reading of the clock that stands still
	began, all := time.Now(), due.Sub(now())
	// One that is set back meanwhile makes nobody wait for longer.
	for left := all; left > 0; left = min(due.Sub(now()), all-time.Since(began)) {
		timer := time.NewTimer(min(left, clockLook))
		select {
		case <-stop:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return true
}
