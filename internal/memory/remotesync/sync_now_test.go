package remotesync_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// SyncNow runs a sync at once, provisions the project on the server, and
// refreshes within the pause does not send the same sync again.
func TestSyncNowAndRefreshRunAUserAskedSync(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/syncnow.git", 2*time.Second)
	ctx := t.Context()

	if err := fx.syncer.SyncNow(ctx); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	key, err := fx.keys.Key(ctx)
	if err != nil {
		t.Fatal(err)
	}
	projectID := remotesync.ProjectIDForKey(key)
	fakeSrv.mu.Lock()
	_, provisioned := fakeSrv.projects[projectID]
	fakeSrv.mu.Unlock()
	if !provisioned {
		t.Errorf("SyncNow did not provision project %s", projectID)
	}
	if err := fx.syncer.LastError(); err != nil {
		t.Errorf("LastError after a good SyncNow = %v", err)
	}

	fx.syncer.Start(ctx)
	fx.syncer.Settle(ctx)
	before := fakeSrv.httpRequests.Load()
	fx.syncer.Refresh()
	fx.syncer.Settle(ctx)
	if after := fakeSrv.httpRequests.Load(); after != before {
		t.Errorf("Refresh right after a sync sent %d more requests", after-before)
	}
}

// A message to the model waits for a sync that runs, not for the next try of one that failed.
func TestNobodyWaitsForTheNextTryOfASync(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	fx := newSyncFixture(t, closed.URL, "https://github.com/acme/away.git", 2*time.Second)
	fx.syncer.Start(t.Context())
	wait, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if fx.syncer.Settle(wait) || wait.Err() != nil || fx.syncer.LastError() == nil {
		t.Errorf("a sync that waits for its next try was waited for (%v) or counts as over; its error is %v", wait.Err(), fx.syncer.LastError())
	}
}

// A failed SyncNow hands the error back and keeps it as LastError.
func TestSyncNowReportsAServerFailure(t *testing.T) {
	t.Parallel()

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	fx := newSyncFixture(t, closed.URL, "https://github.com/acme/failing.git", 2*time.Second)
	err := fx.syncer.SyncNow(t.Context())
	if err == nil {
		t.Fatal("SyncNow against a closed server succeeded")
	}
	if last := fx.syncer.LastError(); last == nil || last.Error() != err.Error() {
		t.Errorf("LastError = %v, want the SyncNow error %v", last, err)
	}
}
