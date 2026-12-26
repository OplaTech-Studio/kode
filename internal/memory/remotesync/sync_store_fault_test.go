package remotesync_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// errStoreBroken stands for the error of a local database that stops working.
var errStoreBroken = errors.New("store is unavailable")

// faultStore is the real MirrorStore with chosen methods made to fail, so a
// sync or a trust check meets the error a broken local database gives.
type faultStore struct {
	memory.MirrorStore
	mu    sync.Mutex
	fails map[string]int // method -> the call number to fail, or -1 for every call
	calls map[string]int
	err   error
}

func newFaultStore(store memory.MirrorStore, err error) *faultStore {
	return &faultStore{MirrorStore: store, fails: map[string]int{}, calls: map[string]int{}, err: err}
}

func (f *faultStore) failAt(method string, call int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails[method] = call
}

func (f *faultStore) failEvery(method string) { f.failAt(method, -1) }

func (f *faultStore) clear(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.fails, method)
}

func (f *faultStore) before(method string) error {
	f.mu.Lock()
	f.calls[method]++
	call := f.calls[method]
	at, failing := f.fails[method]
	f.mu.Unlock()
	if failing && (at < 0 || at == call) {
		return f.err
	}
	return nil
}

func (f *faultStore) ClaimUnkeyedOutbox(ctx context.Context, key string) error {
	if err := f.before("ClaimUnkeyedOutbox"); err != nil {
		return err
	}
	return f.MirrorStore.ClaimUnkeyedOutbox(ctx, key)
}

func (f *faultStore) CountOutboxForOtherKeys(ctx context.Context, key string) (int, error) {
	if err := f.before("CountOutboxForOtherKeys"); err != nil {
		return 0, err
	}
	return f.MirrorStore.CountOutboxForOtherKeys(ctx, key)
}

func (f *faultStore) DropOutboxForOtherKeys(ctx context.Context, key string) error {
	if err := f.before("DropOutboxForOtherKeys"); err != nil {
		return err
	}
	return f.MirrorStore.DropOutboxForOtherKeys(ctx, key)
}

func (f *faultStore) PendingOutbox(ctx context.Context, key string, limit int) ([]memory.OutboxEntry, error) {
	if err := f.before("PendingOutbox"); err != nil {
		return nil, err
	}
	return f.MirrorStore.PendingOutbox(ctx, key, limit)
}

func (f *faultStore) AckOutbox(ctx context.Context, seq int64) error {
	if err := f.before("AckOutbox"); err != nil {
		return err
	}
	return f.MirrorStore.AckOutbox(ctx, seq)
}

func (f *faultStore) MarkOutboxTaken(ctx context.Context, seq int64) error {
	if err := f.before("MarkOutboxTaken"); err != nil {
		return err
	}
	return f.MirrorStore.MarkOutboxTaken(ctx, seq)
}

func (f *faultStore) DeadLetterOutbox(ctx context.Context, seq int64, reason string) error {
	if err := f.before("DeadLetterOutbox"); err != nil {
		return err
	}
	return f.MirrorStore.DeadLetterOutbox(ctx, seq, reason)
}

func (f *faultStore) TakenOutbox(ctx context.Context, key string, limit int) ([]memory.OutboxEntry, error) {
	if err := f.before("TakenOutbox"); err != nil {
		return nil, err
	}
	return f.MirrorStore.TakenOutbox(ctx, key, limit)
}

func (f *faultStore) LoadCursor(ctx context.Context, key string) (memory.SyncCursor, bool, error) {
	if err := f.before("LoadCursor"); err != nil {
		return memory.SyncCursor{}, false, err
	}
	return f.MirrorStore.LoadCursor(ctx, key)
}

func (f *faultStore) PurgeServerFacts(ctx context.Context) error {
	if err := f.before("PurgeServerFacts"); err != nil {
		return err
	}
	return f.MirrorStore.PurgeServerFacts(ctx)
}

func (f *faultStore) ApplySnapshotPage(ctx context.Context, cursor memory.SyncCursor, facts []memory.ServerFact) error {
	if err := f.before("ApplySnapshotPage"); err != nil {
		return err
	}
	return f.MirrorStore.ApplySnapshotPage(ctx, cursor, facts)
}

func (f *faultStore) ApplyFeedBatch(ctx context.Context, cursor memory.SyncCursor, changes []memory.FeedChange) error {
	if err := f.before("ApplyFeedBatch"); err != nil {
		return err
	}
	return f.MirrorStore.ApplyFeedBatch(ctx, cursor, changes)
}

// lockDir takes write permission from dir for the test and gives it back.
func lockDir(t *testing.T, dir string, perm os.FileMode) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	restore := info.Mode().Perm()
	if err := os.Chmod(dir, perm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, restore) })
}

// trustedRepo is a checkout on a working fake server whose key is trusted.
func trustedRepo(t *testing.T) (*fakeKodeServer, *syncFixture, string) {
	t.Helper()
	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 2*time.Second)
	if err := fx.syncer.Confirm(t.Context()); err != nil {
		t.Fatal(err)
	}
	return fakeSrv, fx, srv.URL
}

// syncWithFault runs one sync whose local store fails at method.
func syncWithFault(t *testing.T, fx *syncFixture, serverURL, method string) error {
	t.Helper()
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failEvery(method)
	return newSyncerWithStore(t, fx, serverURL, 2*time.Second, faults).Sync(t.Context())
}

// queueFact records one local fact, which queues an episode for the outbox.
func queueFact(t *testing.T, fx *syncFixture, subject string) {
	t.Helper()
	if _, err := fx.graph.UpsertFact(t.Context(), memory.FactInput{Subject: subject, Relation: "is", Object: "fact"}); err != nil {
		t.Fatal(err)
	}
}

func TestTheFirstKeyIsNotRecordedWhenItsRowsCannotBeClaimed(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	fx := newSyncFixture(t, serverURL, "https://github.com/org/repo-a.git", time.Second)
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failEvery("ClaimUnkeyedOutbox")
	s := newSyncerWithStore(t, fx, serverURL, time.Second, faults)
	if err := s.Confirm(t.Context()); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Confirm = %v, want the store failure", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a broken store still prompted: %+v", reqs)
	}
	if _, err := os.Stat(filepath.Join(fx.ws.ProjectStateDir, "remote.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a broken store still recorded trust (stat err = %v)", err)
	}
}

func TestAChangedKeyIsNotAskedAboutWhenTheOldRowsCannotBeClaimed(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	fx := newSyncFixture(t, serverURL, "https://github.com/org/repo-a.git", time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	writeGitOriginConfig(t, fx.repoDir, "https://github.com/org/repo-b.git")
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failEvery("ClaimUnkeyedOutbox")
	s := newSyncerWithStore(t, fx, serverURL, time.Second, faults)
	if err := s.Confirm(ctx); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Confirm = %v, want the store failure", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("the prompt was shown before the old key's rows were claimed: %+v", reqs)
	}
}

func TestTheFirstCountOfOtherKeysRowsSkipsThePrompt(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	fx := newSyncFixture(t, serverURL, "https://github.com/org/repo-a.git", time.Second)
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failEvery("CountOutboxForOtherKeys")
	s := newSyncerWithStore(t, fx, serverURL, time.Second, faults)
	if err := s.Confirm(t.Context()); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Confirm = %v, want the store failure", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a broken store still prompted: %+v", reqs)
	}
}

func TestTheSecondCountOfOtherKeysRowsDecidesWhetherToAsk(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	const keyA = "github.com/org/repo-a"
	fx := newSyncFixture(t, serverURL, "https://github.com/org/repo-a.git", time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	queueFact(t, fx, "RepoA")
	writeGitOriginConfig(t, fx.repoDir, "https://github.com/org/repo-b.git")
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failAt("CountOutboxForOtherKeys", 2)
	s := newSyncerWithStore(t, fx, serverURL, time.Second, faults)
	if err := s.Confirm(ctx); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Confirm = %v, want the store failure", err)
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("the prompt was shown before the second count: %+v", reqs)
	}
	if pending, err := fx.graph.PendingOutbox(ctx, keyA, 10); err != nil || len(pending) != 1 {
		t.Errorf("rows queued for repo A = (%d, %v), want the row kept", len(pending), err)
	}
}

func TestAFailedDropLeavesTheTrustUnrecordedAndIsAskedAgain(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	const keyA = "github.com/org/repo-a"
	const keyB = "github.com/org/repo-b"
	fx := newSyncFixture(t, serverURL, "https://github.com/org/repo-a.git", time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	queueFact(t, fx, "RepoA")
	writeGitOriginConfig(t, fx.repoDir, "https://github.com/org/repo-b.git")
	fx.confirmer.set(true, true)
	faults := newFaultStore(fx.graph, errStoreBroken)
	faults.failEvery("DropOutboxForOtherKeys")
	s := newSyncerWithStore(t, fx, serverURL, time.Second, faults)
	if err := s.Confirm(ctx); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Confirm with a failing drop = %v, want the store failure", err)
	}
	reqs := fx.confirmer.seen()
	if len(reqs) != 1 || reqs[0].PendingForPreviousKey != 1 || reqs[0].PreviousKey != keyA {
		t.Fatalf("prompts = %+v, want one counting repo A's queued row", reqs)
	}
	if rt, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || !rt.Trusted || rt.RemoteRepoKey != keyA || rt.ServerURL != serverURL {
		t.Errorf("remote.yaml after a failed drop = %+v, %v; want repo A still trusted", rt, err)
	}
	if pending, err := fx.graph.PendingOutbox(ctx, keyA, 10); err != nil || len(pending) != 1 {
		t.Fatalf("rows left for repo A = (%d, %v), want the row kept", len(pending), err)
	}

	// With the store working again the user is asked once more and the row goes.
	faults.clear("DropOutboxForOtherKeys")
	if err := s.Confirm(ctx); err != nil {
		t.Fatalf("Confirm after the store works again: %v", err)
	}
	if reqs = fx.confirmer.seen(); len(reqs) != 2 || reqs[1].PendingForPreviousKey != 1 {
		t.Errorf("prompts = %+v, want the user asked again after the failed attempt", reqs)
	}
	if pending, err := fx.graph.PendingOutbox(ctx, keyA, 10); err != nil || len(pending) != 0 {
		t.Errorf("rows left for repo A after the drop = (%d, %v), want none", len(pending), err)
	}
	if rt, err := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); err != nil || !rt.Trusted || rt.RemoteRepoKey != keyB {
		t.Errorf("remote.yaml after the drop = %+v, %v; want repo B trusted", rt, err)
	}
}

func TestASyncStopsWhenTheTakenRowsCannotBeRead(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	queueFact(t, fx, "Queued")
	if err := syncWithFault(t, fx, serverURL, "TakenOutbox"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if got := len(fakeSrv.ingestedMessages()); got != 0 {
		t.Errorf("a sync that could not read its taken rows still pushed %d", got)
	}
}

func TestASyncStopsWhenTheOutboxCannotBeRead(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	queueFact(t, fx, "Queued")
	if err := syncWithFault(t, fx, serverURL, "PendingOutbox"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if got := len(fakeSrv.ingestedMessages()); got != 0 {
		t.Errorf("a sync that could not read the outbox still pushed %d", got)
	}
}

func TestASyncStopsWhenAPushedEpisodeCannotBeMarkedTaken(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	queueFact(t, fx, "Queued")
	if err := syncWithFault(t, fx, serverURL, "MarkOutboxTaken"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if got := len(fakeSrv.ingestedMessages()); got != 1 {
		t.Errorf("the server has %d episodes, want the one sent before the failure", got)
	}
	if st, err := fx.graph.Stats(t.Context()); err != nil || st.OutboxPending != 1 || st.OutboxTaken != 0 {
		t.Errorf("stats = %+v, %v; want the row still pending", st, err)
	}
}

func TestASyncStopsWhenAPushedInvalidationCannotBeAcknowledged(t *testing.T) {
	t.Parallel()
	const key = "github.com/org/repo"
	fakeSrv, fx, serverURL := trustedRepo(t)
	ctx := t.Context()
	fakeSrv.putServerFact(remotesync.ProjectIDForKey(key), fakeEdge{
		UUID: "edge-1", Name: "USES", Fact: "Svc uses Kafka", Source: "Svc", Target: "Kafka",
		CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z",
	})
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if queued, err := fx.graph.Invalidate(ctx, "edge-1", "moved off"); err != nil || !queued {
		t.Fatalf("Invalidate = (%v, %v)", queued, err)
	}
	if err := syncWithFault(t, fx, serverURL, "AckOutbox"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	fakeSrv.mu.Lock()
	invalidated := slices.Clone(fakeSrv.invalidated)
	fakeSrv.mu.Unlock()
	if len(invalidated) != 1 || invalidated[0] != "edge-1" {
		t.Errorf("server invalidations = %v, want edge-1", invalidated)
	}
	if pending, err := fx.graph.PendingOutbox(ctx, key, 10); err != nil || len(pending) != 1 {
		t.Errorf("pending rows after a failed ack = (%d, %v), want the invalidation kept", len(pending), err)
	}
}

func TestASyncStopsWhenARejectedEpisodeCannotBeDeadLettered(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	queueFact(t, fx, "BAD")
	fakeSrv.mu.Lock()
	fakeSrv.rejectContains = "BAD"
	fakeSrv.mu.Unlock()
	if err := syncWithFault(t, fx, serverURL, "DeadLetterOutbox"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if st, err := fx.graph.Stats(t.Context()); err != nil || st.OutboxPending != 1 || st.DeadLetter != 0 {
		t.Errorf("stats = %+v, %v; want the rejected row still pending", st, err)
	}
}

func TestASyncStopsWhenTheCursorCannotBeRead(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	if err := syncWithFault(t, fx, serverURL, "LoadCursor"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if got := fakeSrv.httpRequests.Load(); got != 1 {
		t.Errorf("a sync that could not read its cursor sent %d requests, want only the project provisioning", got)
	}
}

func TestASyncStopsWhenTheMirrorCannotBePurged(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	if err := syncWithFault(t, fx, serverURL, "PurgeServerFacts"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if got := fakeSrv.httpRequests.Load(); got != 1 {
		t.Errorf("a sync that could not purge its mirror sent %d requests, want only the project provisioning", got)
	}
}

func TestASyncStopsWhenASnapshotPageCannotBeApplied(t *testing.T) {
	t.Parallel()
	fakeSrv, fx, serverURL := trustedRepo(t)
	ctx := t.Context()
	fakeSrv.putServerFact(remotesync.ProjectIDForKey("github.com/org/repo"), fakeEdge{
		UUID: "srv-1", Name: "USES", Fact: "Svc uses Kafka", Source: "Svc", Target: "Kafka",
		CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z",
	})
	if err := syncWithFault(t, fx, serverURL, "ApplySnapshotPage"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if hits, err := fx.graph.Search(ctx, "Kafka", 5); err != nil || len(hits) != 0 {
		t.Errorf("facts after a failed snapshot page = %+v, %v; want none", hits, err)
	}
	if _, found, err := fx.graph.LoadCursor(ctx, "github.com/org/repo"); err != nil || found {
		t.Errorf("cursor after a failed snapshot page = (found %v, %v), want none saved", found, err)
	}
}

func TestASyncStopsWhenAFeedBatchCannotBeApplied(t *testing.T) {
	t.Parallel()
	const key = "github.com/org/repo"
	fakeSrv, fx, serverURL := trustedRepo(t)
	ctx := t.Context()
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	fakeSrv.putServerFact(remotesync.ProjectIDForKey(key), fakeEdge{
		UUID: "feed-1", Name: "USES", Fact: "Svc uses NATS", Source: "Svc", Target: "NATS",
		CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z",
	})
	if err := syncWithFault(t, fx, serverURL, "ApplyFeedBatch"); !errors.Is(err, errStoreBroken) {
		t.Fatalf("Sync = %v, want the store failure", err)
	}
	if hits, err := fx.graph.Search(ctx, "NATS", 5); err != nil || len(hits) != 0 {
		t.Errorf("facts after a failed feed batch = %+v, %v; want none", hits, err)
	}
	if cur, _, err := fx.graph.LoadCursor(ctx, key); err != nil || cur.AfterSeq != 0 {
		t.Errorf("cursor after a failed feed batch = (%+v, %v), want AfterSeq 0", cur, err)
	}
}

func TestAChangedServerURLIsRefusedWhenTheTrustFileCannotBeWritten(t *testing.T) {
	t.Parallel()

	_, srvA := newFakeKodeServer(t, "mz-fake-key")
	const key = "github.com/org/repo"
	fx := newSyncFixture(t, srvA.URL, "https://github.com/org/repo.git", time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	moved := fx.newSyncer(t, "http://127.0.0.1:9", time.Second)
	lockDir(t, fx.ws.ProjectStateDir, 0o500)
	err := moved.Confirm(ctx)
	if err == nil && os.Geteuid() != 0 {
		t.Fatalf("Confirm with an unwritable state dir = nil, want the remote.yaml write failure")
	}
	if err != nil {
		if !strings.Contains(err.Error(), "remote.yaml") {
			t.Errorf("Confirm err = %v, want the remote.yaml write failure", err)
		}
		if rt, loadErr := remotesync.LoadRemoteTrust(fx.ws.ProjectStateDir); loadErr != nil || rt.ServerURL != srvA.URL || rt.RemoteRepoKey != key {
			t.Errorf("remote.yaml after a failed write = (%+v, %v), want the old server %s kept", rt, loadErr, srvA.URL)
		}
	}
	if reqs := fx.confirmer.seen(); len(reqs) != 0 {
		t.Errorf("a trusted key asked a person again: %+v", reqs)
	}
}
