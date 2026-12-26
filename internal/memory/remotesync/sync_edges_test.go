package remotesync_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// await takes the next value reported on ch, or reports false after 30 seconds.
func await[T any](ch <-chan T) (T, bool) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v, true
	case <-timer.C:
		var zero T
		return zero, false
	}
}

// newSyncerWithStore builds a syncer for fx over store instead of the graph.
func newSyncerWithStore(t *testing.T, fx *syncFixture, serverURL string, timeout time.Duration, store memory.MirrorStore) *remotesync.Syncer {
	t.Helper()
	s := remotesync.New(remotesync.Options{
		Workspace: fx.ws,
		Remote: config.RemoteConfig{
			Mode:        "sync",
			URL:         serverURL,
			APIKey:      config.NewSecret("mz-fake-key"),
			SyncTimeout: config.Duration(timeout),
		},
		HTTPClient: httpclient.New(),
		Store:      store,
		Confirmer:  fx.confirmer,
		Keys:       fx.keys,
	})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestASyncerThatIsOffOrAbsentDoesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var absent *remotesync.Syncer
	if absent.Enabled() {
		t.Error("an absent syncer reported enabled")
	}
	if absent.Client() != nil {
		t.Error("an absent syncer handed out a client")
	}
	if absent.LastError() != nil {
		t.Error("an absent syncer reported an error")
	}
	if err := absent.Close(); err != nil {
		t.Errorf("Close on an absent syncer = %v", err)
	}
	absent.Start(ctx)
	absent.Kick()
	if err := absent.Confirm(ctx); err != nil {
		t.Errorf("Confirm on an absent syncer = %v, want nothing to do", err)
	}
	if err := absent.Sync(ctx); err != nil {
		t.Errorf("Sync on an absent syncer = %v, want nothing to do", err)
	}
	if _, err := absent.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("CodeRepoKey on an absent syncer = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if err := absent.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("EnsureCodeProject on an absent syncer = %v, want ErrRemoteRepoNotTrusted", err)
	}

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	// The repository has no origin and no commit, so a syncer that is on would
	// refuse every call with ErrNoRemoteRepoKey.
	fx := newSyncFixture(t, srv.URL, "", 2*time.Second)
	off := remotesync.New(remotesync.Options{
		Workspace:  fx.ws,
		Remote:     config.RemoteConfig{Mode: "off", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key")},
		HTTPClient: httpclient.New(),
		Store:      fx.graph,
		Confirmer:  fx.confirmer,
		Keys:       fx.keys,
	})
	t.Cleanup(func() { _ = off.Close() })
	if off.Enabled() {
		t.Fatal("mode off reported enabled")
	}
	if err := off.Confirm(ctx); err != nil {
		t.Errorf("Confirm with mode off = %v, want the unresolvable key not even looked at", err)
	}
	if err := off.Sync(ctx); err != nil {
		t.Errorf("Sync with mode off = %v, want nothing to do", err)
	}
	off.Start(ctx)
	off.Kick()
	if err := off.LastError(); err != nil {
		t.Errorf("LastError with mode off = %v", err)
	}
	if _, err := off.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("CodeRepoKey with mode off = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if err := off.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("EnsureCodeProject with mode off = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if got := fakeSrv.httpRequests.Load(); got != 0 {
		t.Errorf("a syncer that is off sent %d requests", got)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a syncer that is off prompted: %+v", reqs)
	}
	if asked := fx.confirmer.codeSeen(); asked != 0 {
		t.Errorf("a syncer that is off asked about code upload %d times", asked)
	}
}

func TestWithoutARepositoryKeyNothingIsPromptedOrSent(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "", 2*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("Confirm without a repository key = %v, want ErrNoRemoteRepoKey", err)
	}
	if err := fx.syncer.Sync(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("Sync without a repository key = %v, want ErrNoRemoteRepoKey", err)
	}
	if _, err := fx.syncer.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("CodeRepoKey without a repository key = %v, want ErrNoRemoteRepoKey", err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Errorf("EnsureCodeProject without a repository key = %v, want ErrNoRemoteRepoKey", err)
	}
	if got := fakeSrv.httpRequests.Load(); got != 0 {
		t.Errorf("a checkout without a key sent %d requests", got)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a checkout without a key prompted: %+v", reqs)
	}
	if asked := fx.confirmer.codeSeen(); asked != 0 {
		t.Errorf("a checkout without a key asked about code upload %d times", asked)
	}
}

func TestRevokingTrustAsksAgainAndWithdrawsTheCodeConsent(t *testing.T) {
	t.Parallel()

	_, srv := newFakeKodeServer(t, "mz-fake-key")
	const key = "github.com/acme/trusted"
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/trusted.git", 2*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatalf("Confirm of a first key: %v", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Fatalf("a first key asked a person: %+v", reqs)
	}
	fx.confirmer.set(false, false)
	if err := fx.syncer.RevokeTrust(); err != nil {
		t.Fatalf("RevokeTrust: %v", err)
	}
	if err := fx.syncer.Confirm(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("Confirm after the trust was revoked = %v, want a decline", err)
	}
	reqs := fx.confirmer.seen()
	if len(reqs) != 1 || reqs[0].RemoteRepoKey != key || reqs[0].PreviousKey != "" || reqs[0].PendingForPreviousKey != 0 {
		t.Fatalf("prompt after revoke = %+v, want the revoked key asked as a new one", reqs)
	}
	if err := fx.syncer.Confirm(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("second declined Confirm = %v", err)
	}
	if got := len(fx.confirmer.seen()); got != 1 {
		t.Fatalf("a declined key was asked again in the session (%d prompts)", got)
	}

	// Withdrawing the trust once more forgets the refusal of this session.
	if err := fx.syncer.RevokeTrust(); err != nil {
		t.Fatalf("second RevokeTrust: %v", err)
	}
	fx.confirmer.set(true, false)
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatalf("Confirm after the refusal was forgotten: %v", err)
	}
	if got := len(fx.confirmer.seen()); got != 2 {
		t.Fatalf("prompts = %d, want the key asked once more", got)
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync under the renewed trust: %v", err)
	}
	if rt, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || !rt.Trusted || rt.RemoteRepoKey != key || rt.ServerURL != srv.URL {
		t.Errorf("remote.yaml = %+v, %v; want trusted for %s on %s", rt, err, key, srv.URL)
	}

	// The code upload consent goes with the trust.
	fx.confirmer.mu.Lock()
	fx.confirmer.codeApprove = true
	fx.confirmer.mu.Unlock()
	if _, err := fx.syncer.CodeRepoKey(ctx, true); err != nil {
		t.Fatalf("CodeRepoKey with consent: %v", err)
	}
	if got := fx.confirmer.codeSeen(); got != 1 {
		t.Fatalf("code upload prompts = %d, want 1", got)
	}
	if err := fx.syncer.RevokeTrust(); err != nil {
		t.Fatalf("third RevokeTrust: %v", err)
	}
	if _, err := fx.syncer.CodeRepoKey(ctx, true); err != nil {
		t.Fatalf("CodeRepoKey after the trust was revoked: %v", err)
	}
	if got := fx.confirmer.codeSeen(); got != 2 {
		t.Errorf("code upload prompts after revoke = %d, want the consent asked again", got)
	}
}

func TestEnsureCodeProjectRefusesWithoutTrustAndWithACorruptTrustFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const serverURL = "http://127.0.0.1:1"
	fx := newSyncFixture(t, serverURL, "https://github.com/acme/code-only.git", time.Second)
	trustPath := filepath.Join(fx.ws.ProjectStateDir, "remote.yaml")

	// No remote.yaml yet: nobody trusted this checkout, so nothing is provisioned.
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("EnsureCodeProject without a trust record = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if fx.confirmer.codeSeen() != 0 {
		t.Fatal("EnsureCodeProject asked about code upload without trust")
	}

	// Trust recorded for another key: still not this checkout's code.
	const otherKey = "github.com/other/repo"
	if err := remotesync.SaveRemoteTrust(trustPath, otherKey, remotesync.ProjectIDForKey(otherKey), serverURL); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("EnsureCodeProject for another key = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if fx.confirmer.codeSeen() != 0 {
		t.Fatal("EnsureCodeProject asked about code upload for another key")
	}

	// A trust file that cannot be read is reported, not taken as untrusted.
	if err := os.WriteFile(trustPath, []byte("trusted: [unclosed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); err == nil || !strings.Contains(err.Error(), "decode remote trust") {
		t.Fatalf("EnsureCodeProject with a corrupt trust file = %v, want the decode failure", err)
	}
	if err := fx.syncer.Confirm(ctx); err == nil || !strings.Contains(err.Error(), "decode remote trust") {
		t.Fatalf("Confirm with a corrupt trust file = %v, want the decode failure", err)
	}
	if err := fx.syncer.Sync(ctx); err == nil || !strings.Contains(err.Error(), "decode remote trust") {
		t.Fatalf("Sync with a corrupt trust file = %v, want the decode failure", err)
	}
	if _, err := fx.syncer.CodeRepoKey(ctx, true); err == nil || !strings.Contains(err.Error(), "decode remote trust") {
		t.Fatalf("CodeRepoKey with a corrupt trust file = %v, want the decode failure", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a corrupt trust file still prompted: %+v", reqs)
	}
	if fx.confirmer.codeSeen() != 0 {
		t.Error("a corrupt trust file still asked about code upload")
	}
}

func TestACancelledTrustPromptIsReportedAndAskedAgain(t *testing.T) {
	t.Parallel()

	const serverURL = "http://127.0.0.1:1"
	const key = "github.com/acme/cancelled-trust"
	fx := newSyncFixture(t, serverURL, "https://github.com/acme/cancelled-trust.git", time.Second)
	ctx := t.Context()
	trustPath := filepath.Join(fx.ws.ProjectStateDir, "remote.yaml")
	// A revoked trust makes the next memory call ask.
	if err := remotesync.SaveRemoteTrust(trustPath, key, remotesync.ProjectIDForKey(key), serverURL); err != nil {
		t.Fatal(err)
	}
	if err := remotesync.RevokeRemoteTrust(fx.ws.ProjectStateDir); err != nil {
		t.Fatal(err)
	}
	cancelled := errors.New("the dialog was cancelled")
	fx.confirmer.mu.Lock()
	fx.confirmer.trustErr, fx.confirmer.approve = cancelled, true
	fx.confirmer.mu.Unlock()

	if err := fx.syncer.Confirm(ctx); !errors.Is(err, cancelled) {
		t.Fatalf("Confirm with a cancelled dialog = %v, want the cancellation", err)
	}
	if err := fx.syncer.Sync(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("Sync after a cancelled dialog = %v, want ErrRemoteRepoNotTrusted: a background sync never asks", err)
	}
	if rt, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || rt.Trusted {
		t.Fatalf("remote.yaml after a cancelled dialog = %+v, %v; want nothing trusted", rt, err)
	}

	// A cancellation is not a refusal: the next memory call asks again and goes on.
	fx.confirmer.mu.Lock()
	fx.confirmer.trustErr = nil
	fx.confirmer.mu.Unlock()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatalf("Confirm after the dialog works again: %v", err)
	}
	if got := len(fx.confirmer.seen()); got != 2 {
		t.Errorf("trust prompts = %d, want the cancelled one and one more", got)
	}
	if rt, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || !rt.Trusted || rt.RemoteRepoKey != key {
		t.Errorf("remote.yaml = %+v, %v; want the key trusted now", rt, err)
	}
}

func TestACancelledCodeUploadPromptIsReportedAndAskedAgain(t *testing.T) {
	t.Parallel()

	const serverURL = "http://127.0.0.1:1"
	const key = "github.com/acme/cancelled-code"
	fx := newSyncFixture(t, serverURL, "https://github.com/acme/cancelled-code.git", time.Second)
	ctx := t.Context()
	trustPath := filepath.Join(fx.ws.ProjectStateDir, "remote.yaml")
	if err := remotesync.SaveRemoteTrust(trustPath, key, remotesync.ProjectIDForKey(key), serverURL); err != nil {
		t.Fatal(err)
	}
	cancelled := errors.New("the dialog was cancelled")
	fx.confirmer.mu.Lock()
	fx.confirmer.codeErr, fx.confirmer.codeApprove = cancelled, true
	fx.confirmer.mu.Unlock()

	if _, err := fx.syncer.CodeRepoKey(ctx, true); !errors.Is(err, cancelled) {
		t.Fatalf("CodeRepoKey with a cancelled dialog = %v, want the cancellation", err)
	}
	if raw, err := os.ReadFile(trustPath); err != nil || strings.Contains(string(raw), "code:") {
		t.Fatalf("remote.yaml after a cancelled prompt = %q, %v; want no code consent saved", raw, err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrCodeUploadNotConsented) {
		t.Fatalf("EnsureCodeProject after a cancelled prompt = %v, want ErrCodeUploadNotConsented", err)
	}

	// Not a refusal either: the next call asks again and remembers a yes.
	fx.confirmer.mu.Lock()
	fx.confirmer.codeErr = nil
	fx.confirmer.mu.Unlock()
	if got, err := fx.syncer.CodeRepoKey(ctx, true); err != nil || got != remotesync.ProjectIDForKey(key) {
		t.Fatalf("CodeRepoKey after the dialog works again = (%q, %v)", got, err)
	}
	if got := fx.confirmer.codeSeen(); got != 2 {
		t.Errorf("code upload prompts = %d, want the cancelled one and one more", got)
	}
	if raw, err := os.ReadFile(trustPath); err != nil || !strings.Contains(string(raw), "code: true") {
		t.Errorf("remote.yaml = %q, %v; want the code consent saved", raw, err)
	}
}

func TestCodeRepoKeyTrustingTheFirstKeyStartsTheSync(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	// The repository has no origin yet.
	fx := newSyncFixture(t, srv.URL, "", 2*time.Second)
	ctx := t.Context()
	fx.confirmer.mu.Lock()
	fx.confirmer.codeApprove = true
	fx.confirmer.mu.Unlock()
	connected := make(chan struct{}, 4)
	failed := make(chan error, 8)
	s := remotesync.New(remotesync.Options{
		Workspace:   fx.ws,
		Remote:      config.RemoteConfig{Mode: "sync", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key"), SyncTimeout: config.Duration(2 * time.Second)},
		HTTPClient:  httpclient.New(),
		Store:       fx.graph,
		Confirmer:   fx.confirmer,
		Keys:        fx.keys,
		OnConnected: func() { connected <- struct{}{} },
		OnError:     func(err error) { failed <- err },
	})
	t.Cleanup(func() { _ = s.Close() })

	// Start binds the background goroutine; without an origin its first sync
	// fails at the key, which is reported to OnError but not kept as LastError.
	s.Start(ctx)
	firstErr, ok := await(failed)
	if !ok {
		t.Fatal("no error reported for a background sync without a repository key")
	}
	if !errors.Is(firstErr, remotesync.ErrNoRemoteRepoKey) {
		t.Fatalf("first background sync error = %v, want ErrNoRemoteRepoKey", firstErr)
	}
	if err := s.LastError(); err != nil {
		t.Fatalf("LastError for an unresolvable key = %v, want nil: Confirm reports that error", err)
	}

	// The repository gets an origin; trusting the key in CodeRepoKey starts a sync.
	writeGitOriginConfig(t, fx.repoDir, "https://github.com/acme/late-origin.git")
	const key = "github.com/acme/late-origin"
	fakeSrv.putServerFact(remotesync.ProjectIDForKey(key), fakeEdge{
		UUID: "srv-late", Name: "USES", Fact: "Late uses Origin", Source: "Late", Target: "Origin",
		CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z",
	})
	if got, err := s.CodeRepoKey(ctx, true); err != nil || got != remotesync.ProjectIDForKey(key) {
		t.Fatalf("CodeRepoKey = (%q, %v)", got, err)
	}
	if _, ok := await(connected); !ok {
		t.Fatal("trusting the key in CodeRepoKey did not start a background sync")
	}
	hits, err := fx.graph.Search(ctx, "Late", 5)
	if err != nil || len(hits) == 0 || hits[0].ID != "srv-late" {
		t.Errorf("facts after the started sync = %+v, %v; want the server's fact", hits, err)
	}
}

func TestASyncWithoutAConfiguredTimeoutStillGivesUp(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/repo.git", 2*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	s := remotesync.New(remotesync.Options{
		Workspace:  fx.ws,
		Remote:     config.RemoteConfig{Mode: "sync", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key")},
		HTTPClient: httpclient.New(),
		Store:      fx.graph,
		Confirmer:  fx.confirmer,
		Keys:       fx.keys,
	})
	t.Cleanup(func() { _ = s.Close() })

	fakeSrv.setHang(true)
	if err := s.Sync(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Sync with no timeout configured against a hung server = %v, want the default deadline", err)
	}
}

func TestAPermanentFailureIsReportedOnceAndRecoversOnKick(t *testing.T) {
	t.Parallel()

	_, plain := newFakeKodeServer(t, "mz-fake-key")
	var reject atomic.Bool
	reject.Store(true)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if reject.Load() {
			http.Error(w, `{"detail":"project id is not allowed"}`, http.StatusBadRequest)
			return
		}
		plain.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/broken.git", 2*time.Second)
	connected := make(chan struct{}, 4)
	failed := make(chan error, 8)
	s := remotesync.New(remotesync.Options{
		Workspace:   fx.ws,
		Remote:      config.RemoteConfig{Mode: "sync", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key"), SyncTimeout: config.Duration(2 * time.Second)},
		HTTPClient:  httpclient.New(),
		Store:       fx.graph,
		Confirmer:   fx.confirmer,
		Keys:        fx.keys,
		OnConnected: func() { connected <- struct{}{} },
		OnError:     func(err error) { failed <- err },
	})
	t.Cleanup(func() { _ = s.Close() })

	s.Start(t.Context())
	err, ok := await(failed)
	if !ok {
		t.Fatal("a sync the server refused with 400 was never reported")
	}
	var se *httpclient.StatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusBadRequest {
		t.Fatalf("reported failure = %v, want the 400 status", err)
	}
	if last := s.LastError(); last == nil || last.Error() != err.Error() {
		t.Errorf("LastError = %v, want the reported failure %v", last, err)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("a 400 from the server caused %d requests, want no retry on its own", got)
	}
	if got := len(connected); got != 0 {
		t.Errorf("a failed sync reported %d connections", got)
	}

	// Once the server takes the project a kick syncs again and reports the success.
	reject.Store(false)
	s.Kick()
	if _, ok := await(connected); !ok {
		t.Fatal("Kick after the server was fixed did not sync")
	}
	if err := s.LastError(); err != nil {
		t.Errorf("LastError after a good sync = %v, want nil", err)
	}
}

func TestAPullFailureIsReportedAndA404ProvisionsTheProjectAgain(t *testing.T) {
	t.Parallel()

	var posts, snapshotCalls atomic.Int32
	var snapshotStatus, feedStatus atomic.Int32 // 0 means the step works
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects":
			posts.Add(1)
			_, _ = w.Write([]byte(`{"status":"success","id":"kode-p1"}`))
		case strings.HasSuffix(r.URL.Path, "/facts/snapshot"):
			snapshotCalls.Add(1)
			if code := snapshotStatus.Load(); code != 0 {
				http.Error(w, `{"detail":"snapshot unavailable"}`, int(code))
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","feed_after":0,"next_cursor":null,"facts":[]}`))
		case strings.HasSuffix(r.URL.Path, "/facts/feed"):
			if code := feedStatus.Load(); code != 0 {
				http.Error(w, `{"detail":"feed unavailable"}`, int(code))
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","next_after":0,"has_more":false,"changes":[]}`))
		default:
			http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/pull.git", 2*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}

	// A snapshot the server fails at stops the sync with the step named.
	snapshotStatus.Store(http.StatusInternalServerError)
	if err := fx.syncer.Sync(ctx); err == nil || !strings.Contains(err.Error(), "fetch facts snapshot") {
		t.Fatalf("Sync with a failing snapshot = %v, want fetch facts snapshot", err)
	}
	if posts.Load() != 1 {
		t.Fatalf("POST /projects = %d, want 1", posts.Load())
	}

	// Once the snapshot works the feed can still fail; the step is named again.
	snapshotStatus.Store(0)
	feedStatus.Store(http.StatusInternalServerError)
	if err := fx.syncer.Sync(ctx); err == nil || !strings.Contains(err.Error(), "fetch facts feed") {
		t.Fatalf("Sync with a failing feed = %v, want fetch facts feed", err)
	}
	if got := snapshotCalls.Load(); got != 2 {
		t.Errorf("snapshot calls = %d, want one per sync, the second completing it", got)
	}
	if posts.Load() != 1 {
		t.Errorf("the project was provisioned again (%d posts) without a 404", posts.Load())
	}

	// A 404 on the feed means the server lost the project: provision it again.
	feedStatus.Store(http.StatusNotFound)
	if err := fx.syncer.Sync(ctx); err == nil || !strings.Contains(err.Error(), "fetch facts feed") {
		t.Fatalf("Sync with a missing project = %v, want fetch facts feed", err)
	}
	feedStatus.Store(0)
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync after the 404 = %v", err)
	}
	if posts.Load() != 2 {
		t.Fatalf("POST /projects after a 404 on the feed = %d, want the project provisioned again", posts.Load())
	}
}

func TestPagedPullsStopAtThePageLimitAndResume(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var snapshotCursors []string
	finishSnapshot := false
	feedMode := "empty"
	feedCalls := 0
	var feedAfter []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"status":"success","id":"kode-p1"}`))
		case strings.HasSuffix(r.URL.Path, "/facts/snapshot"):
			mu.Lock()
			snapshotCursors = append(snapshotCursors, r.URL.Query().Get("cursor"))
			n := len(snapshotCursors)
			finish := finishSnapshot
			mu.Unlock()
			if finish {
				_, _ = w.Write([]byte(`{"status":"success","feed_after":0,"next_cursor":null,"facts":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","feed_after":0,"next_cursor":"page-%d","facts":[]}`, n)
		case strings.HasSuffix(r.URL.Path, "/facts/feed"):
			mu.Lock()
			feedCalls++
			after := r.URL.Query().Get("after")
			feedAfter = append(feedAfter, after)
			mode := feedMode
			mu.Unlock()
			if mode != "many" {
				_, _ = w.Write([]byte(`{"status":"success","next_after":0,"has_more":false,"changes":[]}`))
				return
			}
			seq, _ := strconv.ParseInt(after, 10, 64)
			seq++
			_, _ = fmt.Fprintf(w, `{"status":"success","next_after":%d,"has_more":true,"changes":[{"seq":%d,"op":"upsert","uuid":"fact-%d","fact":{"uuid":"fact-%d","name":"USES","fact":"fact %d from server","source":"Svc","target":"Host-%d","created_at":"2026-12-15T08:00:00Z","valid_at":"2026-12-15T08:00:00Z"}}]}`, seq, seq, seq, seq, seq, seq)
		default:
			http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/paged.git", 5*time.Second)
	ctx := t.Context()
	const key = "github.com/acme/paged"
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}

	// A snapshot that never ends is read for one sync's worth of pages, and the
	// cursor is saved so the next sync goes on where this one stopped.
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync over an endless snapshot = %v", err)
	}
	mu.Lock()
	cursors := slices.Clone(snapshotCursors)
	calls := feedCalls
	mu.Unlock()
	if len(cursors) != 32 {
		t.Fatalf("snapshot pages fetched = %d, want the 32-page cap", len(cursors))
	}
	if cursors[0] != "" || cursors[31] != "page-31" {
		t.Errorf("snapshot cursors = %q ... %q, want the chain to follow next_cursor", cursors[0], cursors[31])
	}
	if calls != 0 {
		t.Errorf("feed fetched %d times before the snapshot finished", calls)
	}
	cur, found, err := fx.graph.LoadCursor(ctx, key)
	if err != nil || !found || cur.SnapshotDone || cur.SnapshotCursor != "page-32" {
		t.Fatalf("cursor after the capped snapshot = (%+v, %v, %v), want pending at page-32", cur, found, err)
	}

	// The next sync continues from that cursor and finishes the snapshot.
	mu.Lock()
	finishSnapshot = true
	mu.Unlock()
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync resuming the snapshot = %v", err)
	}
	mu.Lock()
	resumed := snapshotCursors[32]
	mu.Unlock()
	if resumed != "page-32" {
		t.Errorf("the snapshot resumed at cursor %q, want page-32", resumed)
	}
	cur, found, err = fx.graph.LoadCursor(ctx, key)
	if err != nil || !found || !cur.SnapshotDone {
		t.Fatalf("cursor after the snapshot finished = (%+v, %v, %v), want done", cur, found, err)
	}

	// A feed that always says there is more is read for one sync's worth of
	// pages; the next sync asks from the position reached.
	mu.Lock()
	feedMode, feedCalls, feedAfter = "many", 0, nil
	mu.Unlock()
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync over an endless feed = %v", err)
	}
	mu.Lock()
	feedPages := feedCalls
	mu.Unlock()
	if feedPages != 32 {
		t.Fatalf("feed pages fetched = %d, want the 32-page cap", feedPages)
	}
	cur, _, err = fx.graph.LoadCursor(ctx, key)
	if err != nil || cur.AfterSeq != 32 {
		t.Fatalf("cursor after the capped feed = (%+v, %v), want AfterSeq 32", cur, err)
	}

	mu.Lock()
	feedMode, feedCalls, feedAfter = "done", 0, nil
	mu.Unlock()
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync after the feed emptied = %v", err)
	}
	mu.Lock()
	asked := slices.Clone(feedAfter)
	mu.Unlock()
	if len(asked) != 1 || asked[0] != "32" {
		t.Errorf("the feed was asked after = %q, want the position reached (32)", asked)
	}
}

// stuckOutboxStore keeps offering one more pending row than a sync may push.
type stuckOutboxStore struct {
	memory.MirrorStore
	mu    sync.Mutex
	pages int
}

func (s *stuckOutboxStore) PendingOutbox(context.Context, string, int) ([]memory.OutboxEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pages++
	return []memory.OutboxEntry{{
		Seq:       int64(s.pages),
		JobID:     fmt.Sprintf("job-%d", s.pages),
		Op:        memory.OutboxOpAddEpisode,
		Message:   fmt.Sprintf("queued fact %d", s.pages),
		CreatedAt: time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC),
	}}, nil
}

func (s *stuckOutboxStore) MarkOutboxTaken(context.Context, int64) error { return nil }
func (s *stuckOutboxStore) AckOutbox(context.Context, int64) error       { return nil }

func TestOneSyncPushesAtMostTheOutboxPageLimit(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/backlog.git", 2*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	stuck := &stuckOutboxStore{MirrorStore: fx.graph}
	s := newSyncerWithStore(t, fx, srv.URL, 2*time.Second, stuck)
	if err := s.Sync(ctx); err != nil {
		t.Fatalf("Sync over a backlog that never empties: %v", err)
	}
	stuck.mu.Lock()
	pages := stuck.pages
	stuck.mu.Unlock()
	if pages != 32 {
		t.Fatalf("PendingOutbox asked %d times in one sync, want the 32-page cap", pages)
	}
	if got := len(fakeSrv.ingestedMessages()); got != 32 {
		t.Fatalf("pushed %d rows in one sync, want one per page it read", got)
	}

	// The next sync goes on with the backlog instead of waiting for a restart.
	if err := s.Sync(ctx); err != nil {
		t.Fatalf("second Sync over the backlog: %v", err)
	}
	if got := len(fakeSrv.ingestedMessages()); got != 64 {
		t.Errorf("pushed %d rows after two syncs, want the backlog continuing (64)", got)
	}
}
