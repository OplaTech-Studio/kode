package remotesync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	var times [8]atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if int(n) <= len(times) {
			times[n-1].Store(time.Now().UnixNano())
		}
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
	s.retryBase = 40 * time.Millisecond
	s.Start(t.Context())
	t.Cleanup(func() { _ = s.Close() })

	deadline := time.Now().Add(3 * time.Second)
	for attempts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if attempts.Load() < 3 {
		t.Fatalf("background sync did not retry a 503 on its own (attempts=%d)", attempts.Load())
	}
	gap1 := time.Duration(times[1].Load() - times[0].Load())
	gap2 := time.Duration(times[2].Load() - times[1].Load())
	if gap1 < 35*time.Millisecond || gap2 < 2*gap1-20*time.Millisecond {
		t.Fatalf("retry gaps %v, %v: want >= base and doubling", gap1, gap2)
	}
	if s.LastError() == nil {
		t.Fatalf("LastError must report the failing sync")
	}
}
