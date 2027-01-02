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

func TestRepeatedRefreshReportsSameSyncErrorOnce(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"id":"kode-p1","name":"github.com/org/repo"}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"feed_after":0,"next_cursor":null,"facts":[],"next_after":0,"has_more":false,"changes":[]}`))
		default:
			_, _ = w.Write([]byte(`{"status":"success"}`))
		}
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
	trustPath := filepath.Join(dir, remoteTrustFileName)
	const key = "github.com/org/repo"
	if err := SaveRemoteTrust(trustPath, key, ProjectIDForKey(key), srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := RevokeRemoteTrust(dir); err != nil {
		t.Fatal(err)
	}

	var errCount atomic.Int32
	connected := make(chan struct{}, 2)
	s := New(Options{
		Workspace:   config.WorkspacePaths{ProjectStateDir: dir, WorktreeRoot: dir},
		Remote:      config.RemoteConfig{Mode: "sync", URL: srv.URL, SyncTimeout: config.Duration(time.Second)},
		Store:       &stubMirrorStore{},
		OnError:     func(error) { errCount.Add(1) },
		OnConnected: func() { connected <- struct{}{} },
	})
	var clockMu sync.Mutex
	cur := time.Now()
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	s.Start(t.Context())
	t.Cleanup(func() { _ = s.Close() })

	if !s.Settle(t.Context()) {
		t.Fatal("initial sync did not settle")
	}
	if got := errCount.Load(); got != 1 {
		t.Fatalf("OnError count after initial start = %d, want 1", got)
	}

	// Simulate 5 minutes of turns calling Refresh() plus explicit Kicks.
	for range 5 {
		clockMu.Lock()
		cur = cur.Add(2 * time.Minute)
		clockMu.Unlock()
		s.Refresh()
		if !s.Settle(t.Context()) {
			t.Fatal("refresh sync did not settle")
		}
	}
	s.Kick()
	if !s.Settle(t.Context()) {
		t.Fatal("kick sync did not settle")
	}
	if got := errCount.Load(); got != 1 {
		t.Fatalf("OnError count after repeated refreshes/kicks = %d, want 1 (never repeated each minute)", got)
	}

	// Re-trusting clears the error state and connects.
	if err := SaveRemoteTrust(trustPath, key, ProjectIDForKey(key), srv.URL); err != nil {
		t.Fatal(err)
	}
	s.Kick()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("did not connect after re-trusting")
	}
	if !s.Settle(t.Context()) {
		t.Fatal("sync after connect did not settle")
	}

	// A new disconnect after a working sync is reported once again.
	if err := RevokeRemoteTrust(dir); err != nil {
		t.Fatal(err)
	}
	s.Kick()
	if !s.Settle(t.Context()) {
		t.Fatal("sync after second revoke did not settle")
	}
	if got := errCount.Load(); got != 2 {
		t.Fatalf("OnError count after recovery and second revoke = %d, want 2", got)
	}
}

type stubMirrorStore struct{ memory.MirrorStore }

func (*stubMirrorStore) ClaimUnkeyedOutbox(context.Context, string) error { return nil }
func (*stubMirrorStore) CountOutboxForOtherKeys(context.Context, string) (int, error) {
	return 0, nil
}
func (*stubMirrorStore) LoadCursor(context.Context, string) (memory.SyncCursor, bool, error) {
	return memory.SyncCursor{}, false, nil
}
func (*stubMirrorStore) PurgeServerFacts(context.Context) error { return nil }
func (*stubMirrorStore) ApplySnapshotPage(context.Context, memory.SyncCursor, []memory.ServerFact) error {
	return nil
}
func (*stubMirrorStore) TakenOutbox(context.Context, string, int) ([]memory.OutboxEntry, error) {
	return nil, nil
}
func (*stubMirrorStore) PendingOutbox(context.Context, string, int) ([]memory.OutboxEntry, error) {
	return nil, nil
}
