package remotesync_test

import (
	"errors"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// An off syncer answers every manual action with nothing to do and sends no
// request, so the user's turn never waits on a remote it did not configure.
func TestAnOffSyncerIgnoresManualActions(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/off.git", 2*time.Second)
	off := remotesync.New(remotesync.Options{
		Workspace:  fx.ws,
		Remote:     config.RemoteConfig{Mode: "off", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key")},
		HTTPClient: httpclient.New(),
		Store:      fx.graph,
		Confirmer:  fx.confirmer,
		Keys:       fx.keys,
		Work:       fx.work,
	})
	t.Cleanup(func() { _ = off.Close() })
	ctx := t.Context()

	off.Refresh()
	off.WorkChanged(time.Minute)
	off.Settle(ctx)
	off.Leave(ctx)
	if err := off.SyncNow(ctx); err != nil {
		t.Errorf("SyncNow on an off syncer = %v, want nil", err)
	}
	if err := off.Connect(ctx); err != nil {
		t.Errorf("Connect on an off syncer = %v, want nil", err)
	}
	if facts, _, err := off.SearchFacts(ctx, "what changed", 5, false); facts != nil || err != nil {
		t.Errorf("SearchFacts on an off syncer = %v, %v; want nothing", facts, err)
	}
	if _, err := off.OpenSession(ctx, "session-1"); !errors.Is(err, remotesync.ErrNoSharedWork) {
		t.Errorf("OpenSession on an off syncer = %v, want ErrNoSharedWork", err)
	}
	if err := off.ShareWork(ctx, true); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("ShareWork on an off syncer = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if off.HintAtWork(ctx) {
		t.Error("HintAtWork on an off syncer = true")
	}
	if got := fakeSrv.httpRequests.Load(); got != 0 {
		t.Errorf("an off syncer sent %d requests", got)
	}
}

// Without a repository key, search and opening a shared session report the key
// error instead of asking the server.
func TestSearchAndOpenSessionWithoutARepoKey(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "", 2*time.Second)
	ctx := t.Context()

	if facts, _, err := fx.syncer.SearchFacts(ctx, "what changed", 5, false); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) || facts != nil {
		t.Errorf("SearchFacts without a repo key = %v, %v; want ErrNoRemoteRepoKey", facts, err)
	}
	if _, err := fx.syncer.OpenSession(ctx, "session-1"); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("OpenSession without a repo key = %v, want ErrNoRemoteRepoKey", err)
	}
	if err := fx.syncer.Connect(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("Connect without a repo key = %v, want ErrNoRemoteRepoKey", err)
	}
	if got := fakeSrv.httpRequests.Load(); got != 0 {
		t.Errorf("a checkout without a key sent %d requests", got)
	}
}
