package codeindex_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestRemoteSearchRefreshesRootAfterOtherSessionSyncsSameWorktree(t *testing.T) {
	t.Parallel()

	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"auth.go": "package auth\n\nfunc OldToken() string { return \"old\" }\n",
	})

	sessionA := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	sessionA.settle(t)
	if hits := remoteHits(sessionA.search(t, "OldToken")); len(hits) == 0 {
		t.Fatal("control: expected initial remote hit for OldToken")
	}

	// File changes on disk and another session using its own DB connection syncs first.
	writeTree(t, repo, map[string]string{
		"auth.go": "package auth\n\nfunc FreshToken() string { return \"fresh\" }\n",
	})
	otherDB := sqlite.NewLazy(sessionA.ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = otherDB.Close() })
	otherRoot, err := os.OpenRoot(sessionA.ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherRoot.Close() })
	sessionB := codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     sessionA.ws,
		WorkspaceRoot: otherRoot,
		Store:         codeindex.NewStore(otherDB),
	})
	t.Cleanup(func() { _ = sessionB.Close() })
	if _, err := sessionB.Sync(context.Background()); err != nil {
		t.Fatalf("sessionB.Sync: %v", err)
	}

	respFresh := sessionA.search(t, "FreshToken")
	if len(remoteHits(respFresh)) == 0 {
		t.Fatalf("session A missed FreshToken after session B synced state.db (hits=%+v, warning=%q)", respFresh.Hits, respFresh.Warning)
	}
	respOld := sessionA.search(t, "OldToken")
	if len(respOld.Hits) != 0 {
		t.Fatalf("session A still returned deleted OldToken from remote cache: %+v", respOld.Hits)
	}
}

func TestRemoteSearchRefreshesRootAfterCancelledMultiBatchSync(t *testing.T) {
	t.Parallel()

	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	homeDir := repo + "-home"
	for _, d := range []string{filepath.Join(repo, ".git"), homeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, repo, map[string]string{
		"f000.go": "package demo\n\nfunc OldSeed() {}\n",
	})

	ws, err := config.ResolveWorkspace(repo, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })
	db := sqlite.NewLazy(ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = db.Close() })

	var cancelAt atomic.Int32
	var parsed atomic.Int32
	var cancelSync atomic.Pointer[context.CancelFunc]

	remote := codeindex.NewRemoteSyncer(codeindex.RemoteOptions{
		Remote: config.RemoteConfig{
			Mode:          "sync",
			URL:           srv.URL,
			APIKey:        config.NewSecret(testBearer),
			SyncTimeout:   config.Duration(3 * time.Second),
			SearchTimeout: config.Duration(3 * time.Second),
		},
		Client:  remotesync.NewClient(remotesync.ClientOptions{BaseURL: srv.URL, APIKey: config.NewSecret(testBearer)}),
		RepoKey: func(context.Context, bool) (string, error) { return "kode-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil },
		Scrub:   memory.ScrubCode,
	})
	idx := codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Store:         codeindex.NewStore(db),
		Remote:        remote,
		OnFileParsed: func(string) {
			if target := cancelAt.Load(); target > 0 && parsed.Add(1) >= target {
				if fn := cancelSync.Load(); fn != nil {
					(*fn)()
				}
			}
		},
	})
	codeindex.SetRemoteRetryBase(idx, time.Millisecond)
	t.Cleanup(func() { _ = idx.Close() })

	// Settle initial tree and warm the cached root on search.
	if _, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "OldSeed", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	waitRemoteIdle(t, idx)
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "OldSeed", Limit: 5})
	if err != nil || len(remoteHits(resp)) == 0 {
		t.Fatalf("control: expected remote hit for OldSeed, got %+v err=%v", resp, err)
	}

	// Modify f000.go and add 204 files so batch 1 (200 files) commits before cancel fires in batch 2.
	files := map[string]string{
		"f000.go": "package demo\n\nfunc UpdatedBatchOne() {}\n",
	}
	for i := 1; i <= 204; i++ {
		files[fmt.Sprintf("f%03d.go", i)] = fmt.Sprintf("package demo\n\nfunc Extra%03d() {}\n", i)
	}
	writeTree(t, repo, files)

	ctx, cancel := context.WithCancel(context.Background())
	cancelSync.Store(&cancel)
	cancelAt.Store(202)
	if _, err := idx.Sync(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("control: Sync error = %v, want context.Canceled", err)
	}
	cancelAt.Store(0)

	// Delete the unindexed batch-2 files so the next Sync sees zero new files (only already-committed batch 1).
	for i := 200; i <= 204; i++ {
		_ = os.Remove(filepath.Join(repo, fmt.Sprintf("f%03d.go", i)))
	}

	// Trigger search: must detect batch 1 was committed to state.db and push to kode server.
	if _, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "UpdatedBatchOne", Limit: 5}); err != nil {
		t.Fatalf("Search UpdatedBatchOne: %v", err)
	}
	waitRemoteIdle(t, idx)
	resp, err = idx.Search(context.Background(), codeindex.SearchRequest{Query: "UpdatedBatchOne", Limit: 5})
	if err != nil || len(remoteHits(resp)) == 0 {
		t.Fatalf("remote search missed UpdatedBatchOne after cancelled sync: hits=%+v warning=%q err=%v", resp.Hits, resp.Warning, err)
	}
}

func waitRemoteIdle(t *testing.T, idx *codeindex.Indexer) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !codeindex.RemoteIdle(idx) {
		if time.Now().After(deadline) {
			t.Fatal("background upload still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRemoteSearchDetectsExternalConnectionWriteViaDataVersion writes directly
// through a separate SQLite connection (bypassing codeindex.Store, as another
// kode process does) and verifies PRAGMA data_version invalidates the cache.
func TestRemoteSearchDetectsExternalConnectionWriteViaDataVersion(t *testing.T) {
	t.Parallel()

	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"a.go": "package demo\n\nfunc KeepMe() {}\n",
		"b.go": "package demo\n\nfunc DropMe() {}\n",
	})

	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	fx.settle(t)
	if hits := remoteHits(fx.search(t, "DropMe")); len(hits) == 0 {
		t.Fatal("control: expected initial remote hit for DropMe")
	}

	// Simulate another process removing b.go on disk and from state.db directly.
	if err := os.Remove(filepath.Join(repo, "b.go")); err != nil {
		t.Fatal(err)
	}
	otherDB := sqlite.NewLazy(fx.ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = otherDB.Close() })
	rawDB, err := otherDB.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(context.Background(),
		`DELETE FROM code_files WHERE worktree_root = ? AND rel_path = ?;`,
		fx.ws.WorktreeRoot, "b.go",
	); err != nil {
		t.Fatal(err)
	}

	// Session A's Sync sees b.go already absent from code_files, so only
	// PRAGMA data_version tells syncForSearch that another process mutated state.db.
	resp := fx.search(t, "DropMe")
	if len(resp.Hits) != 0 {
		t.Fatalf("remote search still returned externally deleted DropMe: %+v", resp.Hits)
	}
}

type afterFirstSyncClient struct {
	inner codeindex.RemoteClient
	once  sync.Once
	after func()
}

func (c *afterFirstSyncClient) DoJSON(ctx context.Context, method, route string, reqBody, respOut any) error {
	err := c.inner.DoJSON(ctx, method, route, reqBody, respOut)
	if err == nil && route == "/code/sync" {
		c.once.Do(c.after)
	}
	return err
}

func TestRemoteCatchUpConvergesWhenFileChangesOrDeletesMidUpload(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(t *testing.T, repo string){
		"modified mid-upload": func(t *testing.T, repo string) {
			writeTree(t, repo, map[string]string{
				"z.go": "package demo\n\nfunc FreshZ() {}\n",
			})
		},
		"deleted mid-upload": func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, "z.go")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertRemoteCatchUpMidUpload(t, mutate)
		})
	}
}

func assertRemoteCatchUpMidUpload(t *testing.T, mutate func(t *testing.T, repo string)) {
	t.Helper()

	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	homeDir := repo + "-home"
	for _, d := range []string{filepath.Join(repo, ".git"), homeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, repo, map[string]string{
		"a.go": "package demo\n\nfunc KeepA() {}\n",
		"z.go": "package demo\n\nfunc OldZ() {}\n",
	})

	ws, err := config.ResolveWorkspace(repo, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })
	db := sqlite.NewLazy(ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = db.Close() })

	var idx *codeindex.Indexer
	var logMu sync.Mutex
	var logged []error
	client := &afterFirstSyncClient{
		inner: remotesync.NewClient(remotesync.ClientOptions{BaseURL: srv.URL, APIKey: config.NewSecret(testBearer)}),
		after: func() {
			mutate(t, repo)
			if _, err := idx.Sync(context.Background()); err != nil {
				t.Errorf("mid-upload Sync: %v", err)
			}
		},
	}
	remote := codeindex.NewRemoteSyncer(codeindex.RemoteOptions{
		Remote: config.RemoteConfig{
			Mode:          "sync",
			URL:           srv.URL,
			APIKey:        config.NewSecret(testBearer),
			SyncTimeout:   config.Duration(3 * time.Second),
			SearchTimeout: config.Duration(3 * time.Second),
		},
		Client:  client,
		RepoKey: func(context.Context, bool) (string, error) { return "kode-cccccccccccccccccccccccccccccccc", nil },
		Scrub:   memory.ScrubCode,
		OnError: func(err error) {
			logMu.Lock()
			logged = append(logged, err)
			logMu.Unlock()
		},
	})
	idx = codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Store:         codeindex.NewStore(db),
		Remote:        remote,
	})
	codeindex.SetRemoteRetryBase(idx, time.Millisecond)
	codeindex.SetRemoteBatchBytes(idx, 1)
	t.Cleanup(func() { _ = idx.Close() })

	if _, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "KeepA", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	waitRemoteIdle(t, idx)

	logMu.Lock()
	errs := append([]error(nil), logged...)
	logMu.Unlock()
	for _, err := range errs {
		if strings.Contains(err.Error(), "does not converge") {
			t.Fatalf("catchUp failed with non-converging root: %v", err)
		}
	}

	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "KeepA", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(remoteHits(resp)) == 0 {
		t.Fatalf("remote index did not converge after mid-upload change: warning=%q logged=%v", resp.Warning, errs)
	}
}
