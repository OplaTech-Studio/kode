package remotesync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestRetryBackoffDoublesAndCaps(t *testing.T) {
	t.Parallel()
	base := 2 * time.Second
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for i, w := range want {
		if got := retryBackoff(base, i+1); got != w {
			t.Fatalf("retryBackoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	if got := retryBackoff(base, 50); got != maxRetryBackoff {
		t.Fatalf("retryBackoff(50) = %v, want cap %v", got, maxRetryBackoff)
	}
}

func TestRetryClassification(t *testing.T) {
	t.Parallel()
	status := func(code int) error { return fmt.Errorf("push: %w", &httpclient.StatusError{StatusCode: code}) }
	cases := []struct {
		err   error
		retry bool
	}{
		{errors.New("dial tcp: connection refused"), true},
		{context.DeadlineExceeded, true},
		{status(500), true},
		{status(503), true},
		{status(408), true},
		{status(429), true},
		{status(400), false},
		{status(401), false},
		{status(422), false},
		{fmt.Errorf("%w for https://x", errMissingAPIKey), false},
	}
	for _, tc := range cases {
		if got := isRetryable(tc.err); got != tc.retry {
			t.Errorf("isRetryable(%v) = %v, want %v", tc.err, got, tc.retry)
		}
	}
}

// emptyStore is a MirrorStore with nothing queued and nothing mirrored.
type emptyStore struct{ memory.MirrorStore }

func (emptyStore) ClaimUnkeyedOutbox(context.Context, string) error { return nil }

func TestBackgroundSyncRetriesTransientFailuresWithBackoff(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/org/repo.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Options{
		Workspace: config.WorkspacePaths{ProjectStateDir: dir, WorktreeRoot: dir},
		Remote:    config.RemoteConfig{Mode: "sync", URL: srv.URL, SyncTimeout: config.Duration(time.Second)},
		Store:     emptyStore{},
	})
	if err := SaveRemoteTrust(filepath.Join(dir, remoteTrustFileName), "github.com/org/repo", ProjectIDForKey("github.com/org/repo"), srv.URL); err != nil {
		t.Fatal(err)
	}
	// A frozen clock makes each scheduled wait exactly the backoff, and the
	// recorded sleeps return at once, so scheduler latency cannot skew them.
	const base = 40 * time.Millisecond
	frozen := time.Now()
	var mu sync.Mutex
	var waits []time.Duration
	s.retryBase = base
	s.now = func() time.Time { return frozen }
	s.sleep = func(ctx context.Context, d time.Duration) {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		if ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	s.Start(t.Context())
	t.Cleanup(func() { _ = s.Close() })

	deadline := time.Now().Add(30 * time.Second)
	for attempts.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if attempts.Load() < 4 {
		t.Fatalf("background sync did not retry a 503 on its own (attempts=%d)", attempts.Load())
	}
	if s.LastError() == nil {
		t.Fatalf("LastError must report the failing sync")
	}
	_ = s.Close()
	mu.Lock()
	got := slices.Clone(waits)
	mu.Unlock()
	want := []time.Duration{base, 2 * base, 4 * base}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("scheduled retry waits = %v, want %v first (doubling from base)", got, want)
	}
}
